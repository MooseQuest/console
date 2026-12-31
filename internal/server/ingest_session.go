package server

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/obs"
)

// sessionFieldNames are the documented fields of a session record. Any other
// field is rejected, and an error names only these.
var sessionFieldNames = map[string]bool{
	"kind": true, "seq": true, "observed_at": true,
	"machine": true, "session_id": true, "session_kind": true, "state": true,
	"waiting_for": true, "permission_mode": true, "model": true, "version": true,
	"name": true, "repo": true, "worktree": true,
	"started_at": true, "last_event_at": true,
	"cost_usd_est": true, "cost_source": true,
	"tokens_in": true, "tokens_out": true, "tokens_cache_read": true, "tokens_cache_creation": true,
	"api_errors": true, "retries_exhausted": true, "tool_failures": true, "permission_prompts": true,
	"subagents_running": true, "subagents_done": true, "workflow_runs": true, "compactions": true,
}

// Session no-op reasons for console_ingest_session_noop_total.
const (
	sessionNoopSeq   = "seq"
	sessionNoopStale = "stale"
)

// sessionRecord is the "session" kind: one coding-agent session, flat. The
// collector's own kind is sent as session_kind so kind stays the registry key.
// Every limit lives in core.ValidateSession; this type only decodes.
type sessionRecord struct {
	Kind           string  `json:"kind"`
	SeqN           *uint64 `json:"seq"`
	ObservedAtRaw  *string `json:"observed_at"`
	Machine        string  `json:"machine"`
	SessionID      string  `json:"session_id"`
	SessionKind    string  `json:"session_kind"`
	State          string  `json:"state"`
	WaitingFor     string  `json:"waiting_for"`
	PermissionMode string  `json:"permission_mode"`
	Model          string  `json:"model"`
	Version        string  `json:"version"`
	Name           string  `json:"name"`
	Repo           string  `json:"repo"`
	Worktree       string  `json:"worktree"`
	StartedAtRaw   *string `json:"started_at"`
	LastEventRaw   *string `json:"last_event_at"`

	CostUSDEst          *float64 `json:"cost_usd_est"`
	CostSource          string   `json:"cost_source"`
	TokensIn            *int64   `json:"tokens_in"`
	TokensOut           *int64   `json:"tokens_out"`
	TokensCacheRead     *int64   `json:"tokens_cache_read"`
	TokensCacheCreation *int64   `json:"tokens_cache_creation"`
	APIErrors           *int64   `json:"api_errors"`
	RetriesExhausted    *int64   `json:"retries_exhausted"`
	ToolFailures        *int64   `json:"tool_failures"`
	PermissionPrompts   *int64   `json:"permission_prompts"`
	SubagentsRunning    *int64   `json:"subagents_running"`
	SubagentsDone       *int64   `json:"subagents_done"`
	WorkflowRuns        *int64   `json:"workflow_runs"`
	Compactions         *int64   `json:"compactions"`

	observed *time.Time
	sess     core.AgentSession
}

func decodeSessionRecord(raw json.RawMessage) (ingestRecord, error) {
	var r sessionRecord
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *sessionRecord) Validate(now time.Time) error {
	obsAt, err := parseObservedAt(r.ObservedAtRaw, now)
	if err != nil {
		return err
	}
	s := core.AgentSession{
		Machine: r.Machine, SessionID: r.SessionID, SessionKind: r.SessionKind,
		State: r.State, WaitingFor: r.WaitingFor, PermissionMode: r.PermissionMode,
		Model: r.Model, Version: r.Version, Name: r.Name, Repo: r.Repo, Worktree: r.Worktree,
		CostSource: r.CostSource,
		Usage: core.SessionUsage{
			CostUSDEst: r.CostUSDEst, TokensIn: r.TokensIn, TokensOut: r.TokensOut,
			TokensCacheRead: r.TokensCacheRead, TokensCacheCreation: r.TokensCacheCreation,
			APIErrors: r.APIErrors, RetriesExhausted: r.RetriesExhausted, ToolFailures: r.ToolFailures,
			PermissionPrompts: r.PermissionPrompts, SubagentsRunning: r.SubagentsRunning,
			SubagentsDone: r.SubagentsDone, WorkflowRuns: r.WorkflowRuns, Compactions: r.Compactions,
		},
	}
	if r.LastEventRaw != nil {
		t, err := time.Parse(time.RFC3339, *r.LastEventRaw)
		if err != nil {
			return errors.New("last_event_at must be an RFC 3339 time")
		}
		s.LastEventAt = t.UTC()
	}
	if r.StartedAtRaw != nil {
		t, err := time.Parse(time.RFC3339, *r.StartedAtRaw)
		if err != nil {
			return errors.New("started_at must be an RFC 3339 time")
		}
		t = t.UTC()
		s.StartedAt = &t
	}
	if err := core.ValidateSession(s, now); err != nil {
		return errors.New(clip(strings.TrimPrefix(err.Error(), core.ErrInvalid.Error()+": "), ingestErrFieldBytes))
	}
	r.observed, r.sess = obsAt, s
	return nil
}

// AuthKey is the virtual resource name the per-key authorizer is asked about.
// It is computed from the record's own machine (already constrained by
// Validate: no dot), so a client cannot name another machine's key.
func (r *sessionRecord) AuthKey() string        { return "claude." + r.Machine + ".sessions" }
func (r *sessionRecord) Seq() *uint64           { return r.SeqN }
func (r *sessionRecord) ObservedAt() *time.Time { return r.observed }

func (r *sessionRecord) attentionMachine() string { return r.Machine }
func (r *sessionRecord) componentless()           {}
func (r *sessionRecord) redactedStoreError()      {}

func (r *sessionRecord) preflight(d ingestDeps) (int, string) {
	if d.Sessions == nil {
		return http.StatusNotImplemented, "session ingest is not supported by this store"
	}
	return 0, ""
}

func (r *sessionRecord) Apply(ctx context.Context, d ingestDeps) (time.Time, bool, error) {
	rec := d.Rec
	if rec == nil {
		rec = obs.Nop
	}
	noop := func(reason string) {
		rec.Counter("console_ingest_session_noop_total", obs.L("reason", reason)).Add(1)
	}
	var rollback func()
	if r.SeqN != nil {
		ok, rb := d.SessionSeq.reserve(r.Machine, r.SessionID, *r.SeqN, time.Now())
		if !ok {
			noop(sessionNoopSeq)
			return time.Time{}, false, nil
		}
		rollback = rb
	}
	applied, err := d.Sessions.UpsertSession(ctx, r.sess)
	if err != nil {
		if rollback != nil {
			rollback()
		}
		return time.Time{}, false, err
	}
	if !applied {
		// An older last_event_at, or a gone session at an equal time. The seq
		// mark stays: the record was seen and the store guard is the backstop.
		noop(sessionNoopStale)
		return time.Time{}, false, nil
	}
	return time.Now().UTC(), true, nil
}

// Bounds of the in-memory seq table.
const (
	// sessionSeqMax is the hard cap on tracked (machine, session_id) pairs.
	// At the cap the least recently used entry is evicted.
	sessionSeqMax  = 65536
	sessionSeqIdle = 48 * time.Hour
)

type sessionSeqKey struct{ machine, id string }

type sessionSeqMark struct {
	key sessionSeqKey
	seq uint64
	at  time.Time
}

// sessionSeqs holds the highest seq applied per (machine, session_id), in
// memory only: a map plus a recency list (front = most recently used), so
// every operation is O(1) amortized and the table never exceeds
// sessionSeqMax entries. A restart clears it; the store's last_event_at guard
// is the durable backstop. Reserve-before-write and rollback-on-error mirror
// status.Engine.IngestAt.
//
// Eviction (capacity or 48 h idle) drops a session's seq mark. A replayed old
// seq for an evicted session can then be applied once instead of reported as
// a duplicate. That is harmless: the store's conditional upsert on
// last_event_at turns a write carrying stale data into a no-op.
type sessionSeqs struct {
	mu  sync.Mutex
	m   map[sessionSeqKey]*list.Element // value: *sessionSeqMark
	lru *list.List
}

func newSessionSeqs() *sessionSeqs {
	return &sessionSeqs{m: map[sessionSeqKey]*list.Element{}, lru: list.New()}
}

// reserve marks seq as taken and returns ok=false when it is not higher than
// the stored mark. rollback releases the mark if the write then fails.
func (q *sessionSeqs) reserve(machine, id string, seq uint64, now time.Time) (ok bool, rollback func()) {
	k := sessionSeqKey{machine, id}
	q.mu.Lock()
	defer q.mu.Unlock()
	// Drop idle entries from the cold end; each pop is paid for by its insert.
	for e := q.lru.Back(); e != nil; e = q.lru.Back() {
		if now.Sub(e.Value.(*sessionSeqMark).at) <= sessionSeqIdle {
			break
		}
		q.remove(e)
	}
	el, had := q.m[k]
	var prev sessionSeqMark
	if had {
		mk := el.Value.(*sessionSeqMark)
		if seq <= mk.seq {
			q.lru.MoveToFront(el)
			return false, nil
		}
		prev = *mk
		mk.seq, mk.at = seq, now
		q.lru.MoveToFront(el)
	} else {
		if q.lru.Len() >= sessionSeqMax {
			q.remove(q.lru.Back())
		}
		el = q.lru.PushFront(&sessionSeqMark{key: k, seq: seq, at: now})
		q.m[k] = el
	}
	return true, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		cur, present := q.m[k]
		if !present || cur != el {
			return // evicted (and maybe re-added) since; leave it alone
		}
		mk := el.Value.(*sessionSeqMark)
		if mk.seq != seq {
			return // a newer reserve took over
		}
		if had {
			mk.seq, mk.at = prev.seq, prev.at
		} else {
			q.remove(el)
		}
	}
}

func (q *sessionSeqs) remove(e *list.Element) {
	delete(q.m, e.Value.(*sessionSeqMark).key)
	q.lru.Remove(e)
}
