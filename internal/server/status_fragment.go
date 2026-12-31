package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moosequest/console/internal/web"
)

// fragmentTTL is how long one rendered Status fragment is shared by every
// viewer. It is a constant, not configuration: it is also the floor of
// CONSOLE_STATUS_REFRESH (config.MinStatusRefresh), so a poll never asks for
// data the cache could not have refreshed.
const fragmentTTL = 5 * time.Second

// statusStampLayout is the "Updated" time: second precision, UTC.
const statusStampLayout = "15:04:05 UTC"

// fragmentCache holds the single rendered Status fragment. Builds run under mu,
// so concurrent viewers coalesce into one store read. gen is bumped by every
// in-process write; an entry built from an older generation is never served.
type fragmentCache struct {
	mu      sync.Mutex
	gen     atomic.Uint64
	valid   bool
	entryGn uint64
	body    []byte
	etag    string
	builtAt time.Time
}

// invalidateStatus drops the cached Status fragment. Every in-process write to
// components or checks calls it after the write, so a poll that follows Check
// now (or an ingest) cannot put the old result back. Writers outside this
// process wait for the TTL.
//
// It also drops the cached Sessions fragment: that page reads the attention
// components too, and an ingest write (which calls this) changes its rows.
func (s *Server) invalidateStatus() {
	s.frag.gen.Add(1)
	s.sessFrag.gen.Add(1)
}

// lostLadder is the set of "Updates have stopped" delay classes (seconds); the
// CSS defines one rule per entry.
var lostLadder = []int{15, 30, 45, 75, 150, 300, 750, 1500, 4500, 9000}

// lostDelayClass picks the CSS class whose delay is the smallest ladder step at
// or above 2.5 times the refresh interval (30 s gives lost-75).
func lostDelayClass(interval time.Duration) string {
	want := interval.Seconds() * 2.5
	step := lostLadder[len(lostLadder)-1]
	for _, n := range lostLadder {
		if float64(n) >= want {
			step = n
			break
		}
	}
	return "lost-" + strconv.Itoa(step)
}

// refreshView fills the auto-refresh fields of v from the configured interval.
func (s *Server) refreshView(v *statusData) {
	d := s.app.Config.StatusRefresh
	if d <= 0 {
		return
	}
	v.RefreshSeconds = int(math.Ceil(d.Seconds()))
	v.LostClass = lostDelayClass(d)
}

// renderFragment executes the "status-fragment" template for v.
func (s *Server) renderFragment(v statusData) ([]byte, error) {
	t, err := template.ParseFS(web.Templates, "templates/status.html")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "status-fragment", v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fragment returns the cached Status fragment body and ETag, building it first
// when the entry is missing, expired or invalidated. The build holds the cache
// mutex, so simultaneous first requests make one store read.
func (s *Server) fragment(ctx context.Context) (body []byte, etag string, err error) {
	return s.cachedFragment(ctx, &s.frag, func(ctx context.Context) ([]byte, error) {
		v, err := s.buildStatusView(ctx)
		if err != nil {
			return nil, err
		}
		v.OOB = true
		return s.renderFragment(v)
	})
}

// cachedFragment is the 5 s shared cache behind both dashboard fragments. build
// renders the body. The cache is shared by every viewer, so it is safe only
// because the routes that call it sit behind the auth middleware.
func (s *Server) cachedFragment(ctx context.Context, c *fragmentCache, build func(context.Context) ([]byte, error)) (body []byte, etag string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := s.app.Status.Now()
	if c.valid && c.entryGn == c.gen.Load() {
		if age := now.Sub(c.builtAt); age >= 0 && age <= fragmentTTL {
			return c.body, c.etag, nil
		}
	}
	// Read the generation before the store: a write that lands mid-build bumps
	// it and the entry below is then never served again.
	gen := c.gen.Load()
	b, err := build(ctx)
	if err != nil {
		c.valid = false
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	c.body, c.etag = b, `"`+hex.EncodeToString(sum[:8])+`"`
	c.builtAt, c.entryGn, c.valid = now, gen, true
	return c.body, c.etag, nil
}

// handleStatusFragment serves GET /status/fragment: the inner HTML of
// #component-groups, shared by all viewers through the 5 s cache. Every
// answer is a 200 with a fresh "Updated" time (or a 304 for an identical
// body), so the time doubles as a liveness signal.
func (s *Server) handleStatusFragment(w http.ResponseWriter, r *http.Request) {
	body, etag, err := s.fragment(r.Context())
	if err != nil {
		s.log.Error("status fragment failed", "request_id", RequestID(r.Context()), "err", err.Error())
		s.htmxError(w, r, http.StatusInternalServerError, "Dashboard refresh failed",
			"The status store could not be read.", true, err.Error())
		return
	}
	writeFragment(w, r, body, etag, "private, no-cache")
}

// writeFragment answers a fragment request: 304 for a matching If-None-Match,
// else the body with its ETag.
func writeFragment(w http.ResponseWriter, r *http.Request, body []byte, etag, cacheControl string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", cacheControl)
	h.Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(body)
}

// etagMatches reports whether an If-None-Match header lists etag (weak
// comparison, as RFC 9110 requires for If-None-Match) or is "*".
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

// refreshErrorData drives the refresh-error partial.
type refreshErrorData struct {
	Heading string
	Code    int
	Message string
	// Retrying adds the "showing the last update, retrying" tail, which only
	// applies to the poll.
	Retrying bool
	// Reload is the "Reload page" link: the page that owns the fragment.
	Reload string
}

// htmxError answers a failed dashboard request. An htmx request gets the
// refresh-error banner (htmx lifts it into #refresh-alert, see responseHandling
// in base.html); any other caller gets the plain-text error it always got.
func (s *Server) htmxError(w http.ResponseWriter, r *http.Request, code int, heading, message string, retrying bool, plain string) {
	s.htmxErrorAt(w, r, "/status", code, heading, message, retrying, plain)
}

// htmxErrorAt is htmxError for a page other than Status: reload is the page's
// own path, a fixed route and never user text.
func (s *Server) htmxErrorAt(w http.ResponseWriter, r *http.Request, reload string, code int, heading, message string, retrying bool, plain string) {
	if r.Header.Get("HX-Request") == "" {
		http.Error(w, plain, code)
		return
	}
	t, err := template.ParseFS(web.Templates, "templates/status.html")
	if err != nil {
		http.Error(w, plain, code)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "refresh-error", refreshErrorData{Heading: heading, Code: code, Message: message, Retrying: retrying, Reload: reload}); err != nil {
		http.Error(w, plain, code)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}
