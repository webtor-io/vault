package services

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	awss3 "github.com/aws/aws-sdk-go/service/s3"
	"github.com/gin-gonic/gin"
	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const presignTTL = 1 * time.Hour

var webseedRequests = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Name:      "webseed_requests_total",
	Help:      "/webseed answers by method and outcome.",
}, []string{"method", "outcome"})

// deletionPending is true for a resource queued for deletion, being deleted
// or whose deletion failed. /webseed and the ~v mod serve nothing of it.
func deletionPending(st Status) bool {
	return st == StatusQueuedForDeletion || st == StatusDeleting || st == StatusDeleteError
}

// WebSeed handler — GET/HEAD /webseed/{id}/{path}
// @Summary      Webseed proxy
// @Description  Redirects to a presigned S3 URL for the stored file. Root path requires the whole resource to be stored; per-file paths are served as soon as the individual file is stored, even if the resource as a whole is still uploading.
// @Tags         webseed
// @Param        id    path      string  true  "Resource ID"
// @Param        path  path      string  true  "Path inside resource"
// @Success      302
// @Failure      404  {object}  ErrorResponse
// @Header       404  {string}  X-Vault-Partial  "1 on the root's 404 when the resource is in Vault, not being deleted and not wholly stored: some files may be, ask for the file"
// @Failure      500  {object}  ErrorResponse
// @Router       /webseed/{id}/{path} [get]
// @Router       /webseed/{id}/{path} [head]
func (s *Web) webSeed(c *gin.Context) {
	outcome := "found"
	defer func() {
		if len(c.Errors) > 0 {
			outcome = "error"
		}
		method := c.Request.Method
		if method != http.MethodGet && method != http.MethodHead {
			method = "other"
		}
		webseedRequests.WithLabelValues(method, outcome).Inc()
	}()
	if !s.validateWebSeedDependencies(c) {
		return
	}
	id := c.Param("id")
	p := c.Param("path")

	db := s.pg.Get()
	res, err := ResourceGetByID(c.Request.Context(), db, id)

	if err != nil {
		_ = c.Error(err)
		return
	}
	if res == nil {
		outcome = "not_found"
		c.Status(http.StatusNotFound)
		return
	}
	// A resource being deleted serves nothing: before, a per-file GET served
	// it until the worker got to it. The seeder takes such a torrent from disk
	// or the swarm; the ~v mod passes to the source.
	if deletionPending(res.Status) {
		outcome = "deleting"
		c.Status(http.StatusNotFound)
		return
	}

	// Root: signals "whole torrent is in vault" — used by clients to
	// short-circuit availability checks. Stays gated on resource status.
	if p == "" || p == "/" {
		if res.Status != StatusStored {
			// In Vault, not wholly stored: some files may be, so a client asks
			// for its file next. The code stays 404: the seeder and rest-api
			// read only the code.
			c.Header("X-Vault-Partial", "1")
			outcome = "not_found"
			c.Status(http.StatusNotFound)
			return
		}
		c.Status(http.StatusOK)
		return
	}

	// Per-file: serve as soon as this specific file finished uploading,
	// independent of the resource's aggregate status. Lets partially
	// uploaded torrents (e.g. a TV series mid-store) be streamed for
	// already-stored episodes.
	hash, ok, err := s.lookupStoredFileHash(c.Request.Context(), db, id, p)
	if err != nil {
		_ = c.Error(err)
		return
	}
	if !ok {
		outcome = "not_found"
		c.Status(http.StatusNotFound)
		return
	}

	if c.Request.Method == http.MethodHead {
		if err := s.headObject(c.Request.Context(), c.Writer.Header(), hash); err != nil {
			_ = c.Error(err)
			return
		}
		c.Status(http.StatusOK)
		return
	}

	// When s3-cache is wired in, route through it: stable URL (no presigned signature),
	// multi-range + chunk caching handled there. Falls back to direct presigned S3
	// when the env-flag is empty — keeps rollback a single env unset.
	//
	// s3-cache is single-tenant — the bucket is fixed on its side via AWS_BUCKET,
	// so the URL carries only the object key. Both deploys must point at the same
	// bucket or this silently serves wrong data.
	if s.s3CacheURL != "" {
		c.Redirect(http.StatusFound, s.s3CacheURL+"/"+hash)
		return
	}

	presignedURL, err := s.presignGetObject(c.Request.Context(), hash)
	if err != nil {
		_ = c.Error(err)
		return
	}
	c.Redirect(http.StatusFound, presignedURL)
}

// normalizeContentType maps S3's default "binary/octet-stream" (not a
// registered MIME type; legacy vault uploads carry it) to a valid one.
// New uploads store a real Content-Type (see worker.contentTypeForPath),
// so this is a legacy-object fallback.
func normalizeContentType(ct *string) string {
	if ct != nil && *ct != "" && *ct != "binary/octet-stream" {
		return *ct
	}
	return "application/octet-stream"
}

// headObject sets the object's headers in h, only when its HEAD succeeds.
// /webseed and the ~v mod answer a HEAD with them.
func (s *Web) headObject(ctx context.Context, h http.Header, hash string) error {
	out, err := s.s3.Get().HeadObjectWithContext(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(hash),
	})
	if err != nil {
		return err
	}
	if out.ContentLength != nil {
		h.Set("Content-Length", fmt.Sprintf("%d", *out.ContentLength))
	}
	// Content-Type is normalized and ETag/Last-Modified are exposed to match
	// what s3-cache emits on GET: players key stream-resume on these
	// validators.
	h.Set("Content-Type", normalizeContentType(out.ContentType))
	if out.ETag != nil {
		h.Set("ETag", *out.ETag)
	}
	if out.LastModified != nil {
		h.Set("Last-Modified", out.LastModified.UTC().Format(http.TimeFormat))
	}
	h.Set("Accept-Ranges", "bytes")
	return nil
}

func (s *Web) validateWebSeedDependencies(c *gin.Context) bool {
	if s.pg.Get() == nil {
		_ = c.Error(errors.New("DB not configured"))
		return false
	}
	if s.s3 == nil {
		_ = c.Error(errors.New("S3 not configured"))
		return false
	}
	if s.bucket == "" {
		_ = c.Error(errors.New("aws-bucket is not configured"))
		return false
	}
	return true
}

func (s *Web) lookupStoredFileHash(ctx context.Context, db *pg.DB, id, path string) (string, bool, error) {
	rf := &ResourceFile{}
	err := db.Model(rf).
		Context(ctx).
		Relation("File").
		Where("resource_file.resource_id = ?", id).
		Where("resource_file.path = ?", path).
		Select()
	if err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	if rf.File == nil || rf.File.Status != StatusStored {
		return "", false, nil
	}
	return rf.FileHash, true, nil
}

// listStoredFiles maps each path of id whose file is stored to the file's
// hash: lookupStoredFileHash without the path condition.
func (s *Web) listStoredFiles(ctx context.Context, db *pg.DB, id string) (map[string]string, error) {
	var rfs []ResourceFile
	err := db.Model(&rfs).
		Context(ctx).
		Relation("File").
		Where("resource_file.resource_id = ?", id).
		Select()
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for _, rf := range rfs {
		if rf.File != nil && rf.File.Status == StatusStored {
			files[rf.Path] = rf.FileHash
		}
	}
	return files, nil
}

func (s *Web) presignGetObject(ctx context.Context, hash string) (string, error) {
	s3cl := s.s3.Get()
	// ResponseContentType keeps the raw-S3 fallback consistent with the
	// normalized HEAD above — without it, rolling back s3-cache (unsetting
	// S3_CACHE_URL) would resurface the HEAD/GET Content-Type mismatch that
	// confuses stream-resume in players.
	head, err := s3cl.HeadObjectWithContext(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(hash),
	})
	if err != nil {
		return "", errors.Wrap(err, "failed to head object for presign")
	}
	req, _ := s3cl.GetObjectRequest(&awss3.GetObjectInput{
		Bucket:              aws.String(s.bucket),
		Key:                 aws.String(hash),
		ResponseContentType: aws.String(normalizeContentType(head.ContentType)),
	})
	return req.Presign(presignTTL)
}
