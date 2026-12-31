package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store"
)

// Limits for POST /api/ingest. The body cap is ingestBaseBodyBytes plus
// ingestPerRecordBytes for every record the configured batch size allows, so
// it scales with CONSOLE_INGEST_MAX_BATCH.
const (
	ingestBaseBodyBytes  = 4 << 10
	ingestPerRecordBytes = 2 << 10

	// ingestMaxKeyBytes is the longest component key a record may name.
	ingestMaxKeyBytes = 253

	// observed_at must fall inside [now-ingestObservedPast, now+ingestObservedFuture]
	// of the server clock.
	ingestObservedPast   = 24 * time.Hour
	ingestObservedFuture = 5 * time.Minute

	// ingestLogKeyBytes bounds a component key written to a log line.
	ingestLogKeyBytes = 128
	// ingestErrFieldBytes bounds a client-influenced fragment in an error body.
	ingestErrFieldBytes = 128
)

// Outcomes reported per record.
const (
	outcomeApplied      = "applied"
	outcomeDuplicate    = "duplicate"
	outcomeFailed       = "failed"
	outcomeNotAttempted = "not_attempted"
	outcomeRejected     = "rejected" // metrics only
)

// ingestRecord is one decoded, kind-specific record of an ingest batch.
// Registering a kind (see ingestKinds) is how a new record type is added; the
// envelope code never learns the kind's fields.
type ingestRecord interface {
	// Validate checks everything the client controls. now is the server clock.
	// The error text never echoes a field value.
	Validate(now time.Time) error
	// AuthKey is the resource name the per-key authorizer is asked about.
	AuthKey() string
	// Seq is the optional sequence number used for duplicate suppression.
	Seq() *uint64
	// ObservedAt is the validated client observation time, if any.
	ObservedAt() *time.Time
	// Apply stores the record. applied is false for a duplicate or a store
	// no-op; appliedAt is the server time of the write when applied.
	Apply(ctx context.Context, d ingestDeps) (appliedAt time.Time, applied bool, err error)
}

// ingestDeps is what a record may write to. Sessions is nil when the backend
// has no session store.
type ingestDeps struct {
	Status     *status.Engine
	Sessions   store.SessionStore
	SessionSeq *sessionSeqs
	Rec        obs.Recorder
}

// componentless is implemented by a record that is not a component: the
// existence check (404) skips it.
type componentless interface{ componentless() }

// preflight is implemented by a record that needs a capability of the store.
// A non-zero code rejects the whole batch before anything is applied.
type preflight interface {
	preflight(d ingestDeps) (code int, msg string)
}

// redactedStoreError is implemented by a record whose store error text may
// contain field values, so the log line carries a fixed class instead.
type redactedStoreError interface{ redactedStoreError() }

// recordKind decodes one record of a kind from its raw JSON. fields is the
// set of that kind's documented field names: a decode error names a field
// only when it is in this set.
type recordKind struct {
	decode func(raw json.RawMessage) (ingestRecord, error)
	fields map[string]bool
}

// ingestKinds is the kind registry.
var ingestKinds = map[string]recordKind{
	"result":  {decode: decodeResultRecord, fields: resultFieldNames},
	"session": {decode: decodeSessionRecord, fields: sessionFieldNames},
}

func ingestKindNames() string {
	names := make([]string, 0, len(ingestKinds))
	for k := range ingestKinds {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// resultRecord is the "result" kind: the same payload as
// POST /api/components/{key}/result plus a key, an optional seq and an
// optional observed_at. checked_at is deliberately not a field, so a client
// that sends one is rejected as an unknown field.
type resultRecord struct {
	Kind          string             `json:"kind"`
	Key           string             `json:"key"`
	State         *int               `json:"state"`
	Message       string             `json:"message"`
	Values        map[string]float64 `json:"values"`
	Unit          string             `json:"unit"`
	SeqN          *uint64            `json:"seq"`
	ObservedAtRaw *string            `json:"observed_at"`

	observed *time.Time
}

func decodeResultRecord(raw json.RawMessage) (ingestRecord, error) {
	var r resultRecord
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *resultRecord) Validate(now time.Time) error {
	switch {
	case r.Key == "":
		return errors.New("key is required")
	case len(r.Key) > ingestMaxKeyBytes:
		return fmt.Errorf("key is longer than %d bytes", ingestMaxKeyBytes)
	case !validIngestKey(r.Key):
		return errors.New("key contains invalid characters")
	case core.IsAttentionKey(r.Key):
		// The attention rollup is derived by Console; no client may write it.
		return errors.New("key is reserved for a derived component")
	case r.State == nil:
		return errors.New("state is required (0..3)")
	}
	if err := status.ValidateIngest(core.HealthState(*r.State), r.Message, r.Values, r.Unit); err != nil {
		return errors.New(clip(strings.TrimPrefix(err.Error(), status.ErrInvalidIngest.Error()+": "), ingestErrFieldBytes))
	}
	t, err := parseObservedAt(r.ObservedAtRaw, now)
	if err != nil {
		return err
	}
	r.observed = t
	return nil
}

// parseObservedAt validates an optional observed_at against the server clock
// and returns it in UTC. Shared by every kind.
func parseObservedAt(raw *string, now time.Time) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		return nil, errors.New("observed_at must be an RFC 3339 time")
	}
	if t.Before(now.Add(-ingestObservedPast)) || t.After(now.Add(ingestObservedFuture)) {
		return nil, fmt.Errorf("observed_at is outside the accepted window (%s ago to %s ahead)", ingestObservedPast, ingestObservedFuture)
	}
	t = t.UTC()
	return &t, nil
}

func (r *resultRecord) AuthKey() string        { return r.Key }
func (r *resultRecord) Seq() *uint64           { return r.SeqN }
func (r *resultRecord) ObservedAt() *time.Time { return r.observed }

func (r *resultRecord) Apply(ctx context.Context, d ingestDeps) (time.Time, bool, error) {
	check, applied, err := d.Status.IngestAt(ctx, r.Key, core.HealthState(*r.State), r.Message, r.Values, r.Unit, r.SeqN, r.observed)
	return check.CheckedAt, applied, err
}

// attentionMachine is the machine whose attention rollup a heartbeat result
// refreshes: the collector pushes claude.<machine>.heartbeat every cycle, so a
// machine with no sessions still keeps its component fresh.
func (r *resultRecord) attentionMachine() string {
	m, _ := core.HeartbeatMachine(r.Key)
	return m
}

// validIngestKey rejects control characters, which have no business in a
// component key and would be awkward in logs.
func validIngestKey(k string) bool {
	if !utf8.ValidString(k) {
		return false
	}
	for _, r := range k {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ingestAuthorizer decides whether a principal may push to a component key.
// The default is defaultIngestAuthz (the per-key allow-list); it only runs
// when a principal exists, so with auth disabled nothing is restricted.
type ingestAuthorizer func(ctx context.Context, p auth.Principal, key string) error

// defaultIngestAuthz applies the key's ingest allow-list (auth.Principal.MayIngest).
func defaultIngestAuthz(_ context.Context, p auth.Principal, key string) error {
	return p.MayIngest(key)
}

// WithIngestAuthorizer replaces the default per-key authorizer consulted for
// every record of a batch before anything is applied. Call before Handler.
func (s *Server) WithIngestAuthorizer(a func(ctx context.Context, p auth.Principal, key string) error) *Server {
	s.ingestAuthz = a
	return s
}

// ingestEnvelope is the request body.
type ingestEnvelope struct {
	Records []json.RawMessage `json:"records"`
}

// ingestResult is one per-record entry of the response.
type ingestResult struct {
	Index      int        `json:"index"`
	Key        string     `json:"key"`
	Outcome    string     `json:"outcome"`
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

// ingestResponse is the 200 body, and the 500 body when a store error stops
// the batch part-way.
type ingestResponse struct {
	Error   string         `json:"error,omitempty"`
	Results []ingestResult `json:"results"`
}

// handleIngest is POST /api/ingest. The whole batch is validated (shape,
// caps, authorization, existence) before any record is applied; records are
// then applied in order through status.Engine.IngestAt, the same path the
// single-result route uses.
func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	maxBatch := s.app.Config.EffectiveIngestMaxBatch()
	l := ingestLine{status: http.StatusOK}
	if p, ok := PrincipalFrom(r.Context()); ok {
		l.principal, l.keyID = p.Name, p.KeyID
	}
	rec := s.app.Obs
	if rec == nil {
		rec = obs.Nop
	}
	reply := func(code int, v any) {
		l.status = code
		writeJSON(w, code, v)
	}
	reject := func(code int, n int, msg string) {
		l.rejected = n
		reply(code, errBody{Error: msg})
	}
	defer func() {
		attrs := []any{
			"principal", dash(l.principal),
			"key_id", dash(l.keyID),
			"records", l.records,
			"applied", l.applied,
			"duplicate", l.duplicate,
			"status", l.status,
			"request_id", RequestID(r.Context()),
		}
		if l.badKey != "" {
			attrs = append(attrs, "key", l.badKey)
		}
		if l.reason != "" {
			attrs = append(attrs, "reason", l.reason)
		}
		s.log.Info("ingest", attrs...)
		for outcome, n := range map[string]int{outcomeApplied: l.applied, outcomeDuplicate: l.duplicate, outcomeRejected: l.rejected} {
			if n > 0 {
				rec.Counter("console_ingest_records_total", obs.L("outcome", outcome)).Add(float64(n))
			}
		}
	}()

	body := http.MaxBytesReader(w, r.Body, int64(ingestBaseBodyBytes+maxBatch*ingestPerRecordBytes))
	var env ingestEnvelope
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	err := dec.Decode(&env)
	if err == nil {
		if _, terr := dec.Token(); terr != io.EOF {
			err = errors.New("trailing data")
			if terr != nil {
				var tooBig *http.MaxBytesError
				if errors.As(terr, &tooBig) {
					err = terr
				}
			}
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			reject(http.StatusRequestEntityTooLarge, 1, "request body too large")
			return
		}
		reject(http.StatusBadRequest, 1, "invalid ingest JSON")
		return
	}
	n := len(env.Records)
	l.records = n
	switch {
	case env.Records == nil:
		reject(http.StatusBadRequest, 1, "records is required")
		return
	case n == 0:
		reject(http.StatusBadRequest, 1, "records must not be empty")
		return
	case n > maxBatch:
		reject(http.StatusBadRequest, n, fmt.Sprintf("records: at most %d", maxBatch))
		return
	}

	now := time.Now().UTC()
	recs := make([]ingestRecord, n)
	for i, raw := range env.Records {
		rc, err := decodeRecord(raw)
		if err == nil {
			err = rc.Validate(now)
		}
		if err != nil {
			reject(http.StatusBadRequest, n, fmt.Sprintf("records[%d]: %s", i, err))
			return
		}
		recs[i] = rc
	}

	deps := ingestDeps{Status: s.app.Status, Sessions: s.app.Sessions, SessionSeq: s.sessionSeqs, Rec: rec}
	for _, rc := range recs {
		if pf, ok := rc.(preflight); ok {
			if code, msg := pf.preflight(deps); code != 0 {
				reject(code, n, msg)
				return
			}
		}
	}

	keys := make([]string, n)
	for i, rc := range recs {
		keys[i] = rc.AuthKey()
	}
	if p, ok := PrincipalFrom(r.Context()); ok && s.ingestAuthz != nil {
		for i, k := range keys {
			if err := s.ingestAuthz(r.Context(), p, k); err != nil {
				l.badKey = clip(k, ingestLogKeyBytes)
				l.reason = "not_allowed"
				reject(http.StatusForbidden, n, fmt.Sprintf("records[%d]: key %q is not permitted for this credential", i, clip(k, ingestErrFieldBytes)))
				return
			}
		}
	}
	// Only records that are components need to exist.
	compKeys := make([]string, 0, n)
	for i, rc := range recs {
		if _, free := rc.(componentless); !free {
			compKeys = append(compKeys, keys[i])
		}
	}
	missing, err := s.app.Status.HasComponents(r.Context(), compKeys)
	if err != nil {
		s.log.Error("ingest lookup failed", "request_id", RequestID(r.Context()))
		reject(http.StatusInternalServerError, n, "internal error")
		return
	}
	if missing != "" {
		l.badKey = clip(missing, ingestLogKeyBytes)
		reject(http.StatusNotFound, n, fmt.Sprintf("component %q not found", clip(missing, ingestErrFieldBytes)))
		return
	}

	results := make([]ingestResult, 0, n)
	machines := newAttentionSet()
	for i, rc := range recs {
		appliedAt, applied, err := rc.Apply(r.Context(), deps)
		s.invalidateStatus()
		if err == nil {
			machines.add(rc)
		}
		if err != nil {
			if _, redact := rc.(redactedStoreError); redact {
				s.log.Error("ingest store error", "index", i, "class", "store", "request_id", RequestID(r.Context()))
			} else {
				s.log.Error("ingest store error", "index", i, "err", err.Error(), "request_id", RequestID(r.Context()))
			}
			results = append(results, ingestResult{Index: i, Key: keys[i], Outcome: outcomeFailed})
			for j := i + 1; j < n; j++ {
				results = append(results, ingestResult{Index: j, Key: keys[j], Outcome: outcomeNotAttempted})
			}
			l.rejected = n - i
			// Records before the failure are stored, so their rollup is refreshed.
			s.refreshAttention(r.Context(), machines.list(), rec)
			reply(http.StatusInternalServerError, ingestResponse{Error: "failed to store result", Results: results})
			return
		}
		res := ingestResult{Index: i, Key: keys[i], Outcome: outcomeDuplicate, ObservedAt: rc.ObservedAt()}
		if applied {
			res.Outcome = outcomeApplied
			t := appliedAt
			res.CheckedAt = &t
			l.applied++
		} else {
			l.duplicate++
		}
		results = append(results, res)
	}
	s.refreshAttention(r.Context(), machines.list(), rec)
	reply(http.StatusOK, ingestResponse{Results: results})
}

// ingestLine accumulates the fields of the per-request "ingest" log line and
// the metric deltas. It never holds message text, bodies, tokens or
// observed_at.
type ingestLine struct {
	principal, keyID string
	records          int
	applied          int
	duplicate        int
	rejected         int
	status           int
	badKey           string
	reason           string
}

// decodeRecord reads the kind of a raw record, then decodes it strictly with
// the registered kind. A new kind never loosens another's strictness.
func decodeRecord(raw json.RawMessage) (ingestRecord, error) {
	var probe struct {
		Kind *string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, errors.New("record must be a JSON object")
	}
	if probe.Kind == nil || *probe.Kind == "" {
		return nil, errors.New("kind is required")
	}
	k, ok := ingestKinds[*probe.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown kind (supported: %s)", ingestKindNames())
	}
	rc, err := k.decode(raw)
	if err != nil {
		return nil, describeDecodeError(err, k.fields)
	}
	return rc, nil
}

// decodeStrict decodes raw into dst, rejecting unknown fields.
func decodeStrict(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// resultFieldNames are the documented fields of a result record. An error
// names a field only when it belongs to the record's kind, so error text never
// repeats a name the client made up (an unknown field, or a key inside values).
var resultFieldNames = map[string]bool{
	"kind": true, "key": true, "state": true, "message": true,
	"values": true, "unit": true, "seq": true, "observed_at": true,
}

// describeDecodeError turns a decoding error into text that names a field of
// the kind (fields) but never echoes a value.
func describeDecodeError(err error, fields map[string]bool) error {
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) && ute.Field != "" {
		top, _, _ := strings.Cut(ute.Field, ".")
		if fields[top] {
			return fmt.Errorf("field %q has the wrong type", top)
		}
		return errors.New("a field has the wrong type")
	}
	if strings.HasPrefix(err.Error(), "json: unknown field ") {
		return errors.New("unknown field")
	}
	return errors.New("malformed record")
}

// clip truncates s to at most max bytes without splitting a rune.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
