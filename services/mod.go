package services

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	"github.com/webtor-io/lazymap"
	ts "github.com/webtor-io/torrent-store/proto"
	"github.com/webtor-io/vault/services/links"
	"github.com/webtor-io/vault/services/uploads"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The ~v mod of THP's chain: whether a link's or a torrent's Vault copy is
// served instead of its source.
const (
	modTTL            = 30 * time.Second
	modErrorTTL       = 5 * time.Second
	modLoadTimeout    = 3 * time.Second
	modVerdictTimeout = time.Second
	modCapacity       = 10000
	// modConcurrency bounds the PG connections the mod holds, below the
	// pool's default 5: /webseed and the worker keep the rest.
	modConcurrency = 2
	// modClassConcurrency is lazymap's Concurrency of each class's cache:
	// the loads of a class running at once, so its store calls. PG is not
	// its bound: a load holds one of the modConcurrency slots over its two
	// reads only, and loads past them wait for a slot within the load's 3 s.
	// Above the slots for that reason: lazymap's queue is before the loader,
	// with no deadline. 10, lazymap's default the mod ran with: one slow
	// Pull (up to 3 s) does not stop the other ids of its class.
	modClassConcurrency = 10
)

const (
	modPortFlag = "mod-port"
	// modHeader names the outcome on every answer of the mod.
	modHeader = "X-Vault-Mod"
)

// RegisterModFlags registers the mod's port. Not VAULT_MOD_PORT: a Service
// named vault-mod sets that one to tcp://… for every pod of the namespace.
func RegisterModFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.IntFlag{
		Name:   modPortFlag,
		Usage:  "listening port of thp's ~v mod (0: off)",
		EnvVar: "MOD_PORT",
	})
}

var modOutcomes = []string{"location", "query", "off", "class", "none", "deleting", "not_stored", "refused", "no_verdict", "verdict_error", "db_error", "s3_error", "method", "bad_request"}

var modClasses = []string{"link", "torrent", "other"}

var modTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Name:      "mod_total",
	Help:      "~v mod answers by outcome.",
}, []string{"class", "outcome"})

var modSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Namespace: metricsNamespace,
	Name:      "mod_seconds",
	Help:      "Loads of a ~v mod decision (cache misses) by outcome.",
}, []string{"class", "outcome"})

// modClass is the class the mod decides for: links and torrents; uploads
// and anything else are "other" and answered 404 class. rest-api's
// VaultCopies.For tests the same, so both sides agree on every id.
func modClass(id string) string {
	switch {
	case links.Is(id):
		return "link"
	case len(id) == 40 && strings.Trim(id, "0123456789abcdef") == "" && !uploads.HomeHosted(id):
		return "torrent"
	}
	return "other"
}

// modDecision is an id's decision; files (path → object hash) only at
// location. The copy's address is made per request.
type modDecision struct {
	outcome string
	files   map[string]string
}

// modError is a failed decision: db_error or verdict_error. err
// carries no address, path or object key.
type modError struct {
	outcome string
	err     error
}

func (e modError) Error() string { return e.outcome + ": " + e.err.Error() }

type Mod struct {
	w  *Web
	ts *TorrentStore
	// caches is a decision cache per class: lazymap's Concurrency queues a
	// cold id before its loader, so with one cache a wave of slow torrent
	// Pulls held the links' decisions behind it.
	caches map[string]*lazymap.LazyMap[modDecision]
	// slots bounds the loads running at once. lazymap's Concurrency does
	// not: a second caller of a key being loaded runs the loader itself,
	// without a slot. It is held over the PG reads only (stored).
	slots chan struct{}
	addr  string
	gs    *cs.GracefulServer
}

// NewMod is nil without MOD_PORT. Its one start line names what the mod does
// with the dependencies it has.
func NewMod(c *cli.Context, w *Web, store *TorrentStore) *Mod {
	port := c.Int(modPortFlag)
	if port == 0 {
		log.Info("vault mod: off, MOD_PORT is not set")
		return nil
	}
	m := newMod(w, store)
	m.addr = fmt.Sprintf("%s:%d", w.host, port)
	m.gs = cs.NewGracefulServer(cs.ShutdownTimeout(c))
	switch {
	case store == nil:
		log.Infof("vault mod: on %s, copies off: TORRENT_STORE_SERVICE_HOST is not set", m.addr)
	case w.s3CacheURL != "":
		log.Infof("vault mod: on %s, copies through s3-cache", m.addr)
	default:
		log.Infof("vault mod: on %s, copies through presigned S3", m.addr)
	}
	return m
}

// Serve serves the mod alone on its port: no gin, so the work port's API is
// not reachable through THP.
func (m *Mod) Serve() error {
	ln, err := net.Listen("tcp", m.addr)
	if err != nil {
		return errors.Wrap(err, "failed to listen for the ~v mod")
	}
	return m.gs.Serve(&http.Server{Handler: m}, ln)
}

func (m *Mod) Close() {
	m.gs.Close()
}

// ServeHTTP runs contract §2.3 steps 1–10 in order. It reads THP's headers
// only: the URL's path and Range play no part.
func (m *Mod) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	src := r.Header.Get("X-Source-Url")
	id := r.Header.Get("X-Info-Hash")
	p := r.Header.Get("X-Path")
	class := modClass(id)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		m.reply(w, class, "method", http.StatusMethodNotAllowed)
		return
	}
	if u, err := url.Parse(src); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		m.reply(w, class, "bad_request", http.StatusBadRequest)
		return
	}
	// Before the query step: an id of another class (an upload, upper case)
	// never gets a 302.
	if class == "other" {
		m.reply(w, class, "class", http.StatusNotFound)
		return
	}
	// A nested ~v: rest-api adds ~v to no path with "~", so "~v/" here comes
	// only from nesting, and each level passed to the source would be a new
	// request of THP to itself.
	if strings.Contains(p, "~v/") || strings.Contains(p, "~v:") || strings.HasSuffix(p, "~v") {
		m.reply(w, class, "bad_request", http.StatusBadRequest)
		return
	}
	if q := r.URL.Query(); q.Has("stats") || q.Has("warmup") || q.Has("done") {
		m.redirect(w, class, "query", src)
		return
	}
	if m.ts == nil {
		m.redirect(w, class, "off", src)
		return
	}
	d, err := m.decision(id)
	if o := modOutcome(d, err); o != "location" {
		m.pass(w, class, o, src)
		return
	}
	hash, ok := d.files[p]
	if !ok {
		m.redirect(w, class, "not_stored", src)
		return
	}
	if m.w.s3CacheURL != "" {
		m.redirect(w, class, "location", m.w.s3CacheURL+"/"+hash)
		return
	}
	// Presigned: one file per request, as /webseed does. Signing in the
	// decision would HEAD every file of a torrent within the load's 3 s.
	op, code := "presign", "S3 is not configured"
	if r.Method == http.MethodHead {
		op = "head"
	}
	if m.w.s3 != nil && m.w.bucket != "" {
		if op == "head" {
			if err = m.w.headObject(r.Context(), w.Header(), hash); err == nil {
				m.reply(w, class, "location", http.StatusOK)
				return
			}
		} else {
			var loc string
			if loc, err = m.w.presignGetObject(r.Context(), hash); err == nil {
				m.redirect(w, class, "location", loc)
				return
			}
		}
		// Only the code: aws errors carry the object's address.
		code = awsCode(err)
	}
	log.WithError(errors.Errorf("%s: %s", op, code)).WithFields(log.Fields{"id": id, "outcome": "s3_error"}).Warn("vault mod: copy failed")
	m.pass(w, class, "s3_error", src)
}

// pass answers every outcome but location. A failure is a 424 for a link,
// whose copy may be all that is left of it, and a 302 to the source for a
// torrent: its seeder serves from disk or the swarm and asks Vault itself.
func (m *Mod) pass(w http.ResponseWriter, class, outcome, src string) {
	if class == "link" && (outcome == "verdict_error" || outcome == "db_error" || outcome == "s3_error") {
		m.reply(w, class, outcome, http.StatusFailedDependency)
		return
	}
	m.redirect(w, class, outcome, src)
}

// redirect is a 302 without the body http.Redirect writes.
func (m *Mod) redirect(w http.ResponseWriter, class, outcome, loc string) {
	w.Header().Set("Location", loc)
	m.reply(w, class, outcome, http.StatusFound)
}

// reply never writes a body; only a HEAD's 200 keeps the copy's length. A 424
// tells THP's page the verdict is unknown for now.
func (m *Mod) reply(w http.ResponseWriter, class, outcome string, code int) {
	h := w.Header()
	h.Set(modHeader, outcome)
	if code == http.StatusFailedDependency {
		h.Set("X-Link-Error", "verdict")
		h.Set("Retry-After", "5")
	}
	if code != http.StatusOK {
		h.Set("Content-Length", "0")
	}
	w.WriteHeader(code)
	modTotal.WithLabelValues(class, outcome).Inc()
}

func newMod(w *Web, store *TorrentStore) *Mod {
	for _, c := range modClasses {
		for _, o := range modOutcomes {
			modTotal.WithLabelValues(c, o)
		}
	}
	return &Mod{
		w:  w,
		ts: store,
		caches: map[string]*lazymap.LazyMap[modDecision]{
			"link":    newModCache(),
			"torrent": newModCache(),
		},
		slots: make(chan struct{}, modConcurrency),
	}
}

func newModCache() *lazymap.LazyMap[modDecision] {
	return lazymap.New[modDecision](&lazymap.Config{
		Concurrency: modClassConcurrency,
		Expire:      modTTL,
		ErrorExpire: modErrorTTL,
		StoreErrors: true,
		Capacity:    modCapacity,
	})
}

// decision is id's decision, cached by id alone in its class's cache: the
// path is checked against the decision's files, so random paths cost no load.
// Only a link's or a torrent's id gets here (step 3).
func (m *Mod) decision(id string) (modDecision, error) {
	d, err := m.caches[modClass(id)].Get(id, func() (modDecision, error) { return m.load(id) })
	if err != nil && !errors.As(err, &modError{}) {
		log.WithError(err).WithField("id", id).Error("vault mod: decision failed")
	}
	return d, err
}

// load times a decision and warns of a failed one, once per load.
func (m *Mod) load(id string) (modDecision, error) {
	start := time.Now()
	d, err := m.decide(id)
	modSeconds.WithLabelValues(modClass(id), modOutcome(d, err)).Observe(time.Since(start).Seconds())
	var e modError
	if errors.As(err, &e) {
		log.WithError(e.err).WithFields(log.Fields{"id": id, "outcome": e.outcome}).Warn("vault mod: no decision")
	}
	return d, err
}

// decide runs contract §2.3 steps 7a–7d in order, cheap ones first. It runs
// on its own context, not a request's: a client that leaves must not cache
// an error for everyone waiting on the same id.
func (m *Mod) decide(id string) (modDecision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), modLoadTimeout)
	defer cancel()
	d, err := m.stored(ctx, id)
	if err != nil || d.outcome != "location" {
		return d, err
	}
	call := "files"
	if modClass(id) == "torrent" {
		call = "pull"
	}
	cl, err := m.ts.Get()
	if err == nil {
		c := &ts.Caller{Internal: true}
		if call == "pull" {
			// Pull derives the payload fingerprint from the bytes; Files checks
			// it in the store's cache only. On what is left of the load, not
			// 1 s: the store loads a hash once, on its first caller's context,
			// and a cancel would fail the seeder's Pull joined to it.
			_, err = cl.Pull(ctx, &ts.PullRequest{InfoHash: id, Caller: c})
		} else {
			vctx, vcancel := context.WithTimeout(ctx, modVerdictTimeout)
			_, err = cl.Files(vctx, &ts.FilesRequest{InfoHash: id, Caller: c})
			vcancel()
		}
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
		return modDecision{}, modError{"verdict_error", errors.Errorf("torrent-store %s: %s", call, code)}
	}
	return d, nil
}

// stored runs steps 7a–7c holding a load slot. The slot bounds the mod's PG
// connections, so it is let go before torrent-store is asked: a slow store
// would hold both slots and fail the decisions of either class with db_error.
func (m *Mod) stored(ctx context.Context, id string) (modDecision, error) {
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
	return modDecision{outcome: "location", files: stored}, nil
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
