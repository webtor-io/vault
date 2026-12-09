package services

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/lazymap"
	ts "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The ~v mod of THP's chain: whether a link's Vault copy is served instead of
// its source. Its numbers hold for links only (contract §2.8).
const (
	modTTL            = 30 * time.Second
	modErrorTTL       = 5 * time.Second
	modLoadTimeout    = 3 * time.Second
	modVerdictTimeout = time.Second
	modCapacity       = 10000
	// modConcurrency bounds the PG connections the mod holds, below the
	// pool's default 5: /webseed and the worker keep the rest.
	modConcurrency = 2
)

var modOutcomes = []string{"location", "query", "off", "class", "none", "deleting", "not_stored", "refused", "no_verdict", "verdict_error", "db_error", "s3_error", "method", "bad_request"}

var modSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Namespace: metricsNamespace,
	Name:      "mod_seconds",
	Help:      "Loads of a ~v mod decision (cache misses) by outcome.",
}, []string{"outcome"})

type modFile struct{ hash, location string }

// modDecision is a link id's decision; files (path → file) only at location.
type modDecision struct {
	outcome string
	files   map[string]modFile
}

// modError is a failed decision: db_error, verdict_error or s3_error. err
// carries no address, path or object key.
type modError struct {
	outcome string
	err     error
}

func (e modError) Error() string { return e.outcome + ": " + e.err.Error() }

type Mod struct {
	w     *Web
	ts    *TorrentStore
	cache *lazymap.LazyMap[modDecision]
	// slots bounds the loads running at once. lazymap's Concurrency does
	// not: a second caller of a key being loaded runs the loader itself,
	// without a slot.
	slots chan struct{}
}

func newMod(w *Web, store *TorrentStore) *Mod {
	return &Mod{
		w:  w,
		ts: store,
		cache: lazymap.New[modDecision](&lazymap.Config{
			Expire:      modTTL,
			ErrorExpire: modErrorTTL,
			StoreErrors: true,
			Capacity:    modCapacity,
		}),
		slots: make(chan struct{}, modConcurrency),
	}
}

// decision is id's decision, cached by id alone: the path is checked against
// the decision's files, so random paths cost no load.
func (m *Mod) decision(id string) (modDecision, error) {
	d, err := m.cache.Get(id, func() (modDecision, error) { return m.load(id) })
	if err != nil && !errors.As(err, &modError{}) {
		log.WithError(err).WithField("id", id).Error("vault mod: decision failed")
	}
	return d, err
}

// load times a decision and warns of a failed one, once per load.
func (m *Mod) load(id string) (modDecision, error) {
	start := time.Now()
	d, err := m.decide(id)
	modSeconds.WithLabelValues(modOutcome(d, err)).Observe(time.Since(start).Seconds())
	var e modError
	if errors.As(err, &e) {
		log.WithError(e.err).WithFields(log.Fields{"id": id, "outcome": e.outcome}).Warn("vault mod: no decision")
	}
	return d, err
}

// decide runs contract §2.3 steps 7a–7e in order, cheap ones first. It runs
// on its own context, not a request's: a client that leaves must not cache
// an error for everyone waiting on the same id.
func (m *Mod) decide(id string) (modDecision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), modLoadTimeout)
	defer cancel()
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		return modDecision{}, modError{"db_error", errors.Wrap(ctx.Err(), "waiting for a load slot")}
	}
	db := m.w.pg.Get()
	if db == nil {
		return modDecision{}, modError{"db_error", errors.New("DB not configured")}
	}
	res, err := ResourceGetByID(ctx, db, id)
	if err != nil {
		return modDecision{}, modError{"db_error", errors.Wrap(err, "failed to get resource")}
	}
	if res == nil {
		return modDecision{outcome: "none"}, nil
	}
	if deletionPending(res.Status) {
		return modDecision{outcome: "deleting"}, nil
	}
	stored, err := m.w.listStoredFiles(ctx, db, id)
	if err != nil {
		return modDecision{}, modError{"db_error", errors.Wrap(err, "failed to list stored files")}
	}
	if len(stored) == 0 {
		return modDecision{outcome: "not_stored"}, nil
	}
	cl, err := m.ts.Get()
	if err == nil {
		vctx, vcancel := context.WithTimeout(ctx, modVerdictTimeout)
		_, err = cl.Files(vctx, &ts.FilesRequest{InfoHash: id, Caller: &ts.Caller{Internal: true}})
		vcancel()
	}
	// The store's message is left out: an Internal one is a descriptor's
	// parse error and may carry the source's address.
	switch code := status.Code(err); code {
	case codes.OK:
	case codes.PermissionDenied:
		return modDecision{outcome: "refused"}, nil
	case codes.NotFound:
		return modDecision{outcome: "no_verdict"}, nil
	default:
		return modDecision{}, modError{"verdict_error", errors.Errorf("torrent-store files: %s", code)}
	}
	files := make(map[string]modFile, len(stored))
	for p, hash := range stored {
		var loc string
		switch {
		case m.w.s3CacheURL != "":
			loc = m.w.s3CacheURL + "/" + hash
		case m.w.s3 == nil || m.w.bucket == "":
			return modDecision{}, modError{"s3_error", errors.New("presign: S3 is not configured")}
		default:
			if loc, err = m.w.presignGetObject(ctx, hash); err != nil {
				// Only the class: aws errors carry the object's address.
				return modDecision{}, modError{"s3_error", errors.Errorf("presign: %s", awsCode(err))}
			}
		}
		files[p] = modFile{hash, loc}
	}
	return modDecision{outcome: "location", files: files}, nil
}

// modOutcome is the outcome of a decision or of its error; an error the
// loader did not make (a panic) is a db_error.
func modOutcome(d modDecision, err error) string {
	if err == nil {
		return d.outcome
	}
	var e modError
	if errors.As(err, &e) {
		return e.outcome
	}
	return "db_error"
}

// awsCode is the code of the first aws error in err's chain.
func awsCode(err error) string {
	var ae awserr.Error
	if errors.As(err, &ae) {
		return ae.Code()
	}
	return "other"
}
