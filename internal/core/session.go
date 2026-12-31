package core

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// SessionState is the coarse state of an agent session as a collector reports
// it. The values are the wire strings.
const (
	SessionWorking  = "working"
	SessionYourTurn = "your_turn"
	SessionNeedsYou = "needs_you"
	SessionFailed   = "failed"
	SessionStopped  = "stopped"
	// SessionGone marks a session that is no longer present. The row is kept
	// (a state, not a delete) and the store keeps it sticky at an equal
	// last_event_at, so a late replay cannot resurrect it.
	SessionGone = "gone"
)

// Limits shared by ValidateSession and its callers.
const (
	// SessionNameMaxRunes caps AgentSession.Name.
	SessionNameMaxRunes = 80
	// SessionBasenameMaxBytes caps AgentSession.Repo and Worktree.
	SessionBasenameMaxBytes = 100
	// SessionCostMax is the largest accepted CostUSDEst.
	SessionCostMax = 1e9
	// SessionCounterMax is the largest accepted usage counter.
	SessionCounterMax = int64(1e12)
	// SessionFutureSkew is how far ahead of now a session time may be.
	SessionFutureSkew = 5 * time.Minute
)

// sessionEpoch is the earliest accepted session time.
var sessionEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

var (
	sessionMachineRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	sessionIDRe      = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	sessionKindRe    = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	sessionTokenRe   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	sessionSourceRe  = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
)

// AgentSession is one coding-agent session as reported by a collector, keyed
// by (Machine, SessionID). Every field is allow-listed: there is no prompt,
// transcript, path or email, and Repo and Worktree hold single basenames.
type AgentSession struct {
	Machine        string `json:"machine"`
	SessionID      string `json:"session_id"`
	SessionKind    string `json:"session_kind,omitempty"`
	State          string `json:"state"`
	WaitingFor     string `json:"waiting_for,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	Model          string `json:"model,omitempty"`
	Version        string `json:"version,omitempty"`
	Name           string `json:"name,omitempty"`
	Repo           string `json:"repo,omitempty"`
	Worktree       string `json:"worktree,omitempty"`

	// StartedAt is when the session began; nil when the collector does not
	// know. The store keeps the earliest non-nil value it has seen.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// LastEventAt is the collector's time of the session's latest event. It
	// orders writes: the store ignores a record older than the stored one.
	LastEventAt time.Time `json:"last_event_at"`
	// UpdatedAt is the server clock at the last applied write. It is set by
	// the store and ignored on write.
	UpdatedAt time.Time `json:"updated_at"`

	Usage SessionUsage `json:"usage"`
	// CostSource says where CostUSDEst came from (for example "subscription"
	// or "api"). Empty means unknown; on write, empty keeps the stored value.
	CostSource string `json:"cost_source,omitempty"`
}

// SessionUsage holds a session's counters. On write a nil pointer means "not
// supplied, keep the stored value" (0 on first insert), so a collector that
// reports no counters cannot zero ones another source reported. On read every
// field is non-nil.
type SessionUsage struct {
	CostUSDEst          *float64 `json:"cost_usd_est,omitempty"`
	TokensIn            *int64   `json:"tokens_in,omitempty"`
	TokensOut           *int64   `json:"tokens_out,omitempty"`
	TokensCacheRead     *int64   `json:"tokens_cache_read,omitempty"`
	TokensCacheCreation *int64   `json:"tokens_cache_creation,omitempty"`
	APIErrors           *int64   `json:"api_errors,omitempty"`
	RetriesExhausted    *int64   `json:"retries_exhausted,omitempty"`
	ToolFailures        *int64   `json:"tool_failures,omitempty"`
	PermissionPrompts   *int64   `json:"permission_prompts,omitempty"`
	SubagentsRunning    *int64   `json:"subagents_running,omitempty"`
	SubagentsDone       *int64   `json:"subagents_done,omitempty"`
	WorkflowRuns        *int64   `json:"workflow_runs,omitempty"`
	Compactions         *int64   `json:"compactions,omitempty"`
}

// Counters returns the integer counters by wire name, in a fixed order, for
// validation and tests. The cost is not included.
func (u SessionUsage) Counters() []NamedCounter {
	return []NamedCounter{
		{"tokens_in", u.TokensIn}, {"tokens_out", u.TokensOut},
		{"tokens_cache_read", u.TokensCacheRead}, {"tokens_cache_creation", u.TokensCacheCreation},
		{"api_errors", u.APIErrors}, {"retries_exhausted", u.RetriesExhausted},
		{"tool_failures", u.ToolFailures}, {"permission_prompts", u.PermissionPrompts},
		{"subagents_running", u.SubagentsRunning}, {"subagents_done", u.SubagentsDone},
		{"workflow_runs", u.WorkflowRuns}, {"compactions", u.Compactions},
	}
}

// NamedCounter pairs a counter's wire name with its (possibly nil) value.
type NamedCounter struct {
	Name  string
	Value *int64
}

// Limits of a session listing (GET /api/sessions and the MCP tools).
const (
	// SessionListDefaultLimit is the row cap when a caller names none.
	SessionListDefaultLimit = 100
	// SessionListMaxLimit is the largest row cap a caller may ask for.
	SessionListMaxLimit = 500
)

// SessionFilter selects sessions for listing. Empty fields match everything.
type SessionFilter struct {
	Machine string
	// State matches one state. It means a one-element States; setting both is
	// a validation error.
	State string
	// States matches any of the listed states (at most six, distinct).
	States []string
	// OldestFirst reverses the primary order to last_event_at ascending; the
	// machine and session_id tie-break is the same either way.
	OldestFirst bool
	// Limit is clamped by the store to 1..1000; zero means 100.
	Limit int
}

// EffectiveStates returns the states the filter matches (State as one
// element, or States); nil means every state.
func (f SessionFilter) EffectiveStates() []string {
	if f.State != "" {
		return []string{f.State}
	}
	return f.States
}

// Validate checks a filter against the shared listing rules, so the HTTP
// handler and the MCP tools cannot disagree. Errors wrap ErrInvalid, name the
// parameter and never echo a value. A zero Limit is allowed (the default).
func (f SessionFilter) Validate() error {
	if f.Machine != "" && !sessionMachineRe.MatchString(f.Machine) {
		return paramError("machine must match " + sessionMachineRe.String())
	}
	if f.State != "" && len(f.States) > 0 {
		return paramError("state and states cannot both be set")
	}
	if f.State != "" && !IsSessionState(f.State) {
		return errSessionStates
	}
	if len(f.States) > 0 {
		if _, err := checkSessionStates(f.States); err != nil {
			return err
		}
	}
	if f.Limit < 0 || f.Limit > SessionListMaxLimit {
		return paramError(fmt.Sprintf("limit must be a whole number from 1 to %d", SessionListMaxLimit))
	}
	return nil
}

var errSessionStates = paramError("state must be one or more of: " + strings.Join(sessionStateNames, ", "))

// paramError is a listing-parameter error: its text is the bare message (it is
// sent to clients as is, and never contains a value) and it matches ErrInvalid.
type paramError string

func (e paramError) Error() string        { return string(e) }
func (e paramError) Is(target error) bool { return target == ErrInvalid }

var sessionStateNames = []string{SessionWorking, SessionYourTurn, SessionNeedsYou, SessionFailed, SessionStopped, SessionGone}

// checkSessionStates requires 1 to 6 distinct, known states.
func checkSessionStates(states []string) ([]string, error) {
	if len(states) == 0 || len(states) > len(sessionStateNames) {
		return nil, errSessionStates
	}
	seen := map[string]bool{}
	for _, s := range states {
		if !IsSessionState(s) || seen[s] {
			return nil, errSessionStates
		}
		seen[s] = true
	}
	return states, nil
}

// ParseSessionStates parses the comma-separated state parameter: one to six
// distinct session states, no empty element, no spaces. The error names the
// parameter and never echoes the value.
func ParseSessionStates(raw string) ([]string, error) {
	return checkSessionStates(strings.Split(raw, ","))
}

// NewSessionList builds the listing envelope from rows read with a limit of
// limit+1: more than limit rows means the cap cut the list, so the extra row
// is dropped and Truncated is set. A nil rows slice becomes an empty one.
func NewSessionList(rows []AgentSession, limit int, now time.Time) SessionList {
	if rows == nil {
		rows = []AgentSession{}
	}
	l := SessionList{Sessions: rows, GeneratedAt: now.UTC()}
	if len(rows) > limit {
		l.Sessions, l.Truncated = rows[:limit], true
	}
	l.Count = len(l.Sessions)
	return l
}

// SessionList is a page of sessions with the server clock, shared by the HTTP
// route, the MCP engine backend and the HTTP backend.
type SessionList struct {
	// Sessions is never nil on a successful read.
	Sessions []AgentSession `json:"sessions"`
	Count    int            `json:"count"`
	// Truncated is true when more rows matched than the limit allowed.
	Truncated bool `json:"truncated"`
	// GeneratedAt is the server clock when the list was read; clients compute
	// waiting time against it, not against their own clock.
	GeneratedAt time.Time `json:"generated_at"`
}

// IsSessionState reports whether s is one of the six session states.
func IsSessionState(s string) bool {
	switch s {
	case SessionWorking, SessionYourTurn, SessionNeedsYou, SessionFailed, SessionStopped, SessionGone:
		return true
	}
	return false
}

func sessionErr(field, why string) error {
	// Never echo the value: it may be user-influenced text.
	return fmt.Errorf("%w: session %s %s", ErrInvalid, field, why)
}

// hasControl reports whether s contains a control character.
func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func checkToken(field, v string, re *regexp.Regexp) error {
	if v != "" && !re.MatchString(v) {
		return sessionErr(field, fmt.Sprintf("must match %s", re.String()))
	}
	return nil
}

func checkSessionTime(field string, t, now time.Time) error {
	if t.Before(sessionEpoch) {
		return sessionErr(field, "is before 2000-01-01")
	}
	if t.After(now.Add(SessionFutureSkew)) {
		return sessionErr(field, "is more than 5 minutes in the future")
	}
	return nil
}

// ValidateSession is the single owner of agent-session limits. It is used by
// the ingest decoder and is reusable by other callers. Errors wrap ErrInvalid
// and name the field and the rule, never the value. UpdatedAt is ignored (the
// store sets it).
func ValidateSession(s AgentSession, now time.Time) error {
	if !sessionMachineRe.MatchString(s.Machine) {
		return sessionErr("machine", "must match "+sessionMachineRe.String())
	}
	if !sessionIDRe.MatchString(s.SessionID) {
		return sessionErr("session_id", "must match "+sessionIDRe.String())
	}
	if err := checkToken("session_kind", s.SessionKind, sessionKindRe); err != nil {
		return err
	}
	if !IsSessionState(s.State) {
		return sessionErr("state", "must be one of working, your_turn, needs_you, failed, stopped, gone")
	}
	switch s.WaitingFor {
	case "":
	case "permission", "input", "other":
		if s.State != SessionNeedsYou {
			return sessionErr("waiting_for", "is only allowed with state needs_you")
		}
	default:
		return sessionErr("waiting_for", "must be permission, input or other")
	}
	for _, f := range []struct{ name, v string }{
		{"permission_mode", s.PermissionMode}, {"model", s.Model}, {"version", s.Version},
	} {
		if err := checkToken(f.name, f.v, sessionTokenRe); err != nil {
			return err
		}
	}
	if !utf8.ValidString(s.Name) {
		return sessionErr("name", "must be valid UTF-8")
	}
	if utf8.RuneCountInString(s.Name) > SessionNameMaxRunes {
		return sessionErr("name", fmt.Sprintf("must be at most %d characters", SessionNameMaxRunes))
	}
	if hasControl(s.Name) {
		return sessionErr("name", "must not contain control characters")
	}
	for _, f := range []struct{ name, v string }{{"repo", s.Repo}, {"worktree", s.Worktree}} {
		if len(f.v) > SessionBasenameMaxBytes {
			return sessionErr(f.name, fmt.Sprintf("must be at most %d bytes", SessionBasenameMaxBytes))
		}
		if !utf8.ValidString(f.v) {
			return sessionErr(f.name, "must be valid UTF-8")
		}
		for _, r := range f.v {
			if r == '/' || r == '\\' || unicode.IsControl(r) {
				return sessionErr(f.name, "must be a single name without slashes or control characters")
			}
		}
	}
	if err := checkToken("cost_source", s.CostSource, sessionSourceRe); err != nil {
		return err
	}
	if s.LastEventAt.IsZero() {
		return sessionErr("last_event_at", "is required")
	}
	if err := checkSessionTime("last_event_at", s.LastEventAt, now); err != nil {
		return err
	}
	if s.StartedAt != nil {
		if err := checkSessionTime("started_at", *s.StartedAt, now); err != nil {
			return err
		}
	}
	if c := s.Usage.CostUSDEst; c != nil {
		if math.IsNaN(*c) || math.IsInf(*c, 0) || *c < 0 || *c > SessionCostMax {
			return sessionErr("cost_usd_est", "must be a finite number from 0 to 1e9")
		}
	}
	for _, c := range s.Usage.Counters() {
		if c.Value != nil && (*c.Value < 0 || *c.Value > SessionCounterMax) {
			return sessionErr(c.Name, "must be from 0 to 1e12")
		}
	}
	return nil
}
