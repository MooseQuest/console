package core

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

var sessNow = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func validSession() AgentSession {
	return AgentSession{Machine: "machine-a", SessionID: "00000000-0000-4000-8000-000000000001", State: SessionWorking, LastEventAt: sessNow}
}

func ip(v int64) *int64     { return &v }
func fp(v float64) *float64 { return &v }

func TestValidateSession(t *testing.T) {
	full := validSession()
	started := sessNow.Add(-time.Hour)
	full.SessionKind, full.State, full.WaitingFor = "interactive", SessionNeedsYou, "permission"
	full.PermissionMode, full.Model, full.Version = "default", "model-x", "1.2.3"
	full.Name, full.Repo, full.Worktree, full.StartedAt, full.CostSource = "example", "example-repo", "wt-1", &started, "subscription"
	full.Usage = SessionUsage{CostUSDEst: fp(1.5), TokensIn: ip(0), Compactions: ip(SessionCounterMax)}
	if err := ValidateSession(full, sessNow); err != nil {
		t.Fatalf("full record: %v", err)
	}
	if err := ValidateSession(validSession(), sessNow); err != nil {
		t.Fatalf("minimal record: %v", err)
	}

	rep := func(c string, n int) string { return strings.Repeat(c, n) }
	cases := []struct {
		name string
		mut  func(*AgentSession)
		ok   bool
	}{
		{"machine 63 chars", func(s *AgentSession) { s.Machine = "a" + rep("b", 62) }, true},
		{"machine 64 chars", func(s *AgentSession) { s.Machine = "a" + rep("b", 63) }, false},
		{"machine empty", func(s *AgentSession) { s.Machine = "" }, false},
		{"machine dot", func(s *AgentSession) { s.Machine = "a.b" }, false},
		{"machine upper", func(s *AgentSession) { s.Machine = "Machine" }, false},
		{"machine leading dash", func(s *AgentSession) { s.Machine = "-a" }, false},
		{"machine underscore", func(s *AgentSession) { s.Machine = "a_b-c" }, true},
		{"session_id 128", func(s *AgentSession) { s.SessionID = rep("a", 128) }, true},
		{"session_id 129", func(s *AgentSession) { s.SessionID = rep("a", 129) }, false},
		{"session_id empty", func(s *AgentSession) { s.SessionID = "" }, false},
		{"session_id punctuation", func(s *AgentSession) { s.SessionID = "A.b_c:d-1" }, true},
		{"session_id space", func(s *AgentSession) { s.SessionID = "a b" }, false},
		{"session_id slash", func(s *AgentSession) { s.SessionID = "a/b" }, false},
		{"kind 32", func(s *AgentSession) { s.SessionKind = rep("k", 32) }, true},
		{"kind 33", func(s *AgentSession) { s.SessionKind = rep("k", 33) }, false},
		{"kind upper", func(s *AgentSession) { s.SessionKind = "Kind" }, false},
		{"state each: your_turn", func(s *AgentSession) { s.State = SessionYourTurn }, true},
		{"state each: failed", func(s *AgentSession) { s.State = SessionFailed }, true},
		{"state each: stopped", func(s *AgentSession) { s.State = SessionStopped }, true},
		{"state each: gone", func(s *AgentSession) { s.State = SessionGone }, true},
		{"state empty", func(s *AgentSession) { s.State = "" }, false},
		{"state unknown", func(s *AgentSession) { s.State = "idle" }, false},
		{"state case", func(s *AgentSession) { s.State = "Working" }, false},
		{"waiting_for with needs_you", func(s *AgentSession) { s.State, s.WaitingFor = SessionNeedsYou, "input" }, true},
		{"waiting_for other", func(s *AgentSession) { s.State, s.WaitingFor = SessionNeedsYou, "other" }, true},
		{"waiting_for without needs_you", func(s *AgentSession) { s.WaitingFor = "permission" }, false},
		{"waiting_for bad value", func(s *AgentSession) { s.State, s.WaitingFor = SessionNeedsYou, "later" }, false},
		{"permission_mode 64", func(s *AgentSession) { s.PermissionMode = rep("p", 64) }, true},
		{"permission_mode 65", func(s *AgentSession) { s.PermissionMode = rep("p", 65) }, false},
		{"model 65", func(s *AgentSession) { s.Model = rep("m", 65) }, false},
		{"model space", func(s *AgentSession) { s.Model = "model x" }, false},
		{"version 65", func(s *AgentSession) { s.Version = rep("1", 65) }, false},
		{"name 80 runes", func(s *AgentSession) { s.Name = rep("é", 80) }, true},
		{"name 81 runes", func(s *AgentSession) { s.Name = rep("é", 81) }, false},
		{"name newline", func(s *AgentSession) { s.Name = "a\nb" }, false},
		{"name tab", func(s *AgentSession) { s.Name = "a\tb" }, false},
		{"name NUL", func(s *AgentSession) { s.Name = "a\x00b" }, false},
		{"name DEL", func(s *AgentSession) { s.Name = "a\x7fb" }, false},
		{"name bad utf8", func(s *AgentSession) { s.Name = "a\xffb" }, false},
		{"name spaces and unicode", func(s *AgentSession) { s.Name = "my session \u2014 one" }, true},
		{"repo 100 bytes", func(s *AgentSession) { s.Repo = rep("r", 100) }, true},
		{"repo 101 bytes", func(s *AgentSession) { s.Repo = rep("r", 101) }, false},
		{"repo multibyte over bytes", func(s *AgentSession) { s.Repo = rep("é", 51) }, false},
		{"repo slash", func(s *AgentSession) { s.Repo = "a/b" }, false},
		{"repo backslash", func(s *AgentSession) { s.Repo = `a\b` }, false},
		{"repo control", func(s *AgentSession) { s.Repo = "a\x01" }, false},
		{"repo bad utf8", func(s *AgentSession) { s.Repo = "a\xff" }, false},
		{"worktree slash", func(s *AgentSession) { s.Worktree = "/abs" }, false},
		{"worktree 101", func(s *AgentSession) { s.Worktree = rep("w", 101) }, false},
		{"worktree dots ok", func(s *AgentSession) { s.Worktree = "wt.1 copy" }, true},
		{"cost_source 32", func(s *AgentSession) { s.CostSource = rep("c", 32) }, true},
		{"cost_source 33", func(s *AgentSession) { s.CostSource = rep("c", 33) }, false},
		{"cost_source upper", func(s *AgentSession) { s.CostSource = "API" }, false},
		{"cost_source space", func(s *AgentSession) { s.CostSource = "a b" }, false},
		{"last_event_at zero", func(s *AgentSession) { s.LastEventAt = time.Time{} }, false},
		{"last_event_at epoch", func(s *AgentSession) { s.LastEventAt = sessionEpoch }, true},
		{"last_event_at before epoch", func(s *AgentSession) { s.LastEventAt = sessionEpoch.Add(-time.Nanosecond) }, false},
		{"last_event_at now+5m", func(s *AgentSession) { s.LastEventAt = sessNow.Add(5 * time.Minute) }, true},
		{"last_event_at now+5m1ns", func(s *AgentSession) { s.LastEventAt = sessNow.Add(5*time.Minute + time.Nanosecond) }, false},
		{"started_at future", func(s *AgentSession) { s.StartedAt = ptrTime(sessNow.Add(time.Hour)) }, false},
		{"started_at before epoch", func(s *AgentSession) { s.StartedAt = ptrTime(sessionEpoch.Add(-time.Second)) }, false},
		{"started_at ok", func(s *AgentSession) { s.StartedAt = ptrTime(sessNow.Add(-time.Hour)) }, true},
		{"cost 0", func(s *AgentSession) { s.Usage.CostUSDEst = fp(0) }, true},
		{"cost 1e9", func(s *AgentSession) { s.Usage.CostUSDEst = fp(1e9) }, true},
		{"cost past 1e9", func(s *AgentSession) { s.Usage.CostUSDEst = fp(math.Nextafter(1e9, 2e9)) }, false},
		{"cost negative", func(s *AgentSession) { s.Usage.CostUSDEst = fp(-0.01) }, false},
		{"cost NaN", func(s *AgentSession) { s.Usage.CostUSDEst = fp(math.NaN()) }, false},
		{"cost +Inf", func(s *AgentSession) { s.Usage.CostUSDEst = fp(math.Inf(1)) }, false},
		{"cost -Inf", func(s *AgentSession) { s.Usage.CostUSDEst = fp(math.Inf(-1)) }, false},
	}
	for _, c := range cases {
		s := validSession()
		c.mut(&s)
		err := ValidateSession(s, sessNow)
		if c.ok && err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
		if !c.ok {
			if err == nil {
				t.Errorf("%s: want an error", c.name)
			} else if !errors.Is(err, ErrInvalid) {
				t.Errorf("%s: error does not wrap ErrInvalid: %v", c.name, err)
			}
		}
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestValidateSessionCounters(t *testing.T) {
	names := validSession().Usage.Counters()
	if len(names) != 12 {
		t.Fatalf("counters = %d, want 12", len(names))
	}
	for i, c := range names {
		set := func(v int64) AgentSession {
			s := validSession()
			vals := []**int64{&s.Usage.TokensIn, &s.Usage.TokensOut, &s.Usage.TokensCacheRead, &s.Usage.TokensCacheCreation,
				&s.Usage.APIErrors, &s.Usage.RetriesExhausted, &s.Usage.ToolFailures, &s.Usage.PermissionPrompts,
				&s.Usage.SubagentsRunning, &s.Usage.SubagentsDone, &s.Usage.WorkflowRuns, &s.Usage.Compactions}
			*vals[i] = &v
			return s
		}
		for _, v := range []int64{0, 1, SessionCounterMax} {
			if err := ValidateSession(set(v), sessNow); err != nil {
				t.Errorf("%s=%d: %v", c.Name, v, err)
			}
		}
		for _, v := range []int64{-1, SessionCounterMax + 1, math.MaxInt64, math.MinInt64} {
			err := ValidateSession(set(v), sessNow)
			if err == nil || !strings.Contains(err.Error(), c.Name) {
				t.Errorf("%s=%d: error = %v, want one naming the field", c.Name, v, err)
			}
		}
	}
}

// TestValidateSessionErrorsEchoNoValue plants a sentinel in every text field in
// turn and checks the error text never contains it.
func TestValidateSessionErrorsEchoNoValue(t *testing.T) {
	const sentinel = "SENTINEL-d3adb33f"
	bad := map[string]func(*AgentSession){
		"machine":         func(s *AgentSession) { s.Machine = sentinel },
		"session_id":      func(s *AgentSession) { s.SessionID = sentinel + "/" },
		"session_kind":    func(s *AgentSession) { s.SessionKind = sentinel },
		"state":           func(s *AgentSession) { s.State = sentinel },
		"waiting_for":     func(s *AgentSession) { s.WaitingFor = sentinel },
		"permission_mode": func(s *AgentSession) { s.PermissionMode = sentinel + " " },
		"model":           func(s *AgentSession) { s.Model = sentinel + " " },
		"version":         func(s *AgentSession) { s.Version = sentinel + " " },
		"name":            func(s *AgentSession) { s.Name = sentinel + "\n" },
		"repo":            func(s *AgentSession) { s.Repo = sentinel + "/" },
		"worktree":        func(s *AgentSession) { s.Worktree = sentinel + `\` },
		"cost_source":     func(s *AgentSession) { s.CostSource = sentinel },
	}
	for field, mut := range bad {
		s := validSession()
		mut(&s)
		err := ValidateSession(s, sessNow)
		if err == nil {
			t.Errorf("%s: want an error", field)
			continue
		}
		if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "d3adb33f") {
			t.Errorf("%s: error echoes the value: %v", field, err)
		}
		if !strings.Contains(err.Error(), field) {
			t.Errorf("%s: error does not name the field: %v", field, err)
		}
	}
}

func TestIsSessionState(t *testing.T) {
	for _, s := range []string{"working", "your_turn", "needs_you", "failed", "stopped", "gone"} {
		if !IsSessionState(s) {
			t.Errorf("%q should be a state", s)
		}
	}
	for _, s := range []string{"", "idle", "WORKING"} {
		if IsSessionState(s) {
			t.Errorf("%q should not be a state", s)
		}
	}
}

// TestAgentSessionFieldAllowList pins the stored and serialized field set. A
// new field (a prompt, a path, an email) must be added here on purpose, with
// the privacy review that implies.
func TestAgentSessionFieldAllowList(t *testing.T) {
	tags := func(v any) []string {
		var out []string
		rt := reflect.TypeOf(v)
		for i := 0; i < rt.NumField(); i++ {
			out = append(out, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
		}
		return out
	}
	if got, want := tags(AgentSession{}), []string{"machine", "session_id", "session_kind", "state", "waiting_for",
		"permission_mode", "model", "version", "name", "repo", "worktree", "started_at", "last_event_at", "updated_at",
		"usage", "cost_source"}; !reflect.DeepEqual(got, want) {
		t.Errorf("AgentSession fields = %v", got)
	}
	if got, want := tags(SessionUsage{}), []string{"cost_usd_est", "tokens_in", "tokens_out", "tokens_cache_read",
		"tokens_cache_creation", "api_errors", "retries_exhausted", "tool_failures", "permission_prompts",
		"subagents_running", "subagents_done", "workflow_runs", "compactions"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SessionUsage fields = %v", got)
	}

	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	b, err := json.Marshal(AgentSession{Machine: "machine-a", SessionID: "s1", State: SessionGone, StartedAt: &started,
		LastEventAt: started, UpdatedAt: started, Usage: SessionUsage{TokensIn: ip(7)}})
	if err != nil {
		t.Fatal(err)
	}
	const golden = `{"machine":"machine-a","session_id":"s1","state":"gone","started_at":"2026-01-02T03:04:05Z",` +
		`"last_event_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z","usage":{"tokens_in":7}}`
	if string(b) != golden {
		t.Errorf("JSON = %s\nwant   %s", b, golden)
	}
}

func TestParseSessionStates(t *testing.T) {
	const all = "working,your_turn,needs_you,failed,stopped,gone"
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"working", 1, true},
		{"needs_you,your_turn", 2, true},
		{all, 6, true},
		{"", 0, false},
		{",", 0, false},
		{"working,", 0, false},
		{",working", 0, false},
		{"working,,gone", 0, false},
		{"working,working", 0, false},
		{"working, gone", 0, false},
		{"Working", 0, false},
		{"bogus", 0, false},
		{"working,bogus", 0, false},
		{all + ",working", 0, false},
	} {
		got, err := ParseSessionStates(tc.in)
		if tc.ok != (err == nil) || len(got) != tc.want && tc.ok {
			t.Errorf("ParseSessionStates(%q) = %v, %v", tc.in, got, err)
		}
		if err != nil {
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("%q: error does not match ErrInvalid", tc.in)
			}
		}
	}
	if _, err := ParseSessionStates("working,SNTL-state-1"); err == nil || strings.Contains(err.Error(), "SNTL") {
		t.Errorf("error echoes the value: %v", err)
	}
}

func TestSessionFilterValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    SessionFilter
		ok   bool
	}{
		{"zero", SessionFilter{}, true},
		{"machine", SessionFilter{Machine: "machine-a"}, true},
		{"bad machine", SessionFilter{Machine: "Machine A"}, false},
		{"state", SessionFilter{State: SessionGone}, true},
		{"bad state", SessionFilter{State: "bogus"}, false},
		{"states", SessionFilter{States: []string{SessionNeedsYou, SessionYourTurn}}, true},
		{"duplicate states", SessionFilter{States: []string{SessionGone, SessionGone}}, false},
		{"unknown state in states", SessionFilter{States: []string{SessionGone, "x"}}, false},
		{"empty element", SessionFilter{States: []string{""}}, false},
		{"seven states", SessionFilter{States: []string{"working", "your_turn", "needs_you", "failed", "stopped", "gone", "gone"}}, false},
		{"state and states", SessionFilter{State: SessionGone, States: []string{SessionWorking}}, false},
		{"oldest", SessionFilter{OldestFirst: true}, true},
		{"limit 500", SessionFilter{Limit: 500}, true},
		{"limit 501", SessionFilter{Limit: 501}, false},
		{"limit negative", SessionFilter{Limit: -1}, false},
	} {
		err := tc.f.Validate()
		if tc.ok != (err == nil) {
			t.Errorf("%s: Validate() = %v", tc.name, err)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: error does not match ErrInvalid", tc.name)
		}
	}
}

func TestSessionFilterEffectiveStates(t *testing.T) {
	if got := (SessionFilter{}).EffectiveStates(); got != nil {
		t.Errorf("zero filter: %v", got)
	}
	if got := (SessionFilter{State: SessionGone}).EffectiveStates(); len(got) != 1 || got[0] != SessionGone {
		t.Errorf("State: %v", got)
	}
	if got := (SessionFilter{States: []string{"working", "gone"}}).EffectiveStates(); len(got) != 2 {
		t.Errorf("States: %v", got)
	}
}

func TestSessionListJSONShape(t *testing.T) {
	b, err := json.Marshal(SessionList{Sessions: []AgentSession{}, GeneratedAt: time.Date(2026, 12, 31, 0, 5, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"sessions":[],"count":0,"truncated":false,"generated_at":"2026-12-31T00:05:00Z"}`
	if string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}
