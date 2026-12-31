package core

import (
	"strings"
	"testing"
	"time"
)

func TestAttentionState(t *testing.T) {
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	s := func(state string, at time.Time) AgentSession {
		return AgentSession{Machine: "machine-a", SessionID: "id-" + state, State: state, LastEventAt: at,
			Name: "SNTL-name", Repo: "SNTL-repo", Worktree: "SNTL-wt"}
	}
	cases := []struct {
		name       string
		in         []AgentSession
		state      HealthState
		msg        string
		needs, bad int
	}{
		{"empty", nil, StateOperational, "none need you", 0, 0},
		{"only working", []AgentSession{s(SessionWorking, ago(0))}, StateOperational, "none need you", 0, 0},
		{"one needs_you", []AgentSession{s(SessionNeedsYou, ago(time.Hour))}, StateDegraded, "1 needs you", 1, 0},
		{"two needs_you", []AgentSession{s(SessionNeedsYou, ago(0)), s(SessionNeedsYou, ago(48*time.Hour))}, StateDegraded, "2 need you", 2, 0},
		{"failed now", []AgentSession{s(SessionFailed, ago(0))}, StateDegraded, "1 failed", 0, 1},
		{"failed 14m59s", []AgentSession{s(SessionFailed, ago(14*time.Minute+59*time.Second))}, StateDegraded, "1 failed", 0, 1},
		{"failed exactly 15m", []AgentSession{s(SessionFailed, ago(15*time.Minute))}, StateDegraded, "1 failed", 0, 1},
		{"failed 15m and 1ns", []AgentSession{s(SessionFailed, ago(15*time.Minute+1))}, StateOperational, "none need you", 0, 0},
		{"failed a day ago", []AgentSession{s(SessionFailed, ago(24*time.Hour))}, StateOperational, "none need you", 0, 0},
		{"failed in the future (skew)", []AgentSession{s(SessionFailed, now.Add(time.Minute))}, StateDegraded, "1 failed", 0, 1},
		{"your_turn", []AgentSession{s(SessionYourTurn, ago(0))}, StateOperational, "none need you", 0, 0},
		{"stopped", []AgentSession{s(SessionStopped, ago(0))}, StateOperational, "none need you", 0, 0},
		{"gone", []AgentSession{s(SessionGone, ago(0))}, StateOperational, "none need you", 0, 0},
		{"mixed", []AgentSession{
			s(SessionNeedsYou, ago(0)), s(SessionNeedsYou, ago(time.Minute)), s(SessionFailed, ago(time.Minute)),
			s(SessionFailed, ago(time.Hour)), s(SessionWorking, ago(0)), s(SessionYourTurn, ago(0)),
		}, StateDegraded, "2 need you, 1 failed", 2, 1},
		{"one and one", []AgentSession{s(SessionNeedsYou, ago(0)), s(SessionFailed, ago(0))}, StateDegraded, "1 needs you, 1 failed", 1, 1},
		{"three failed", []AgentSession{s(SessionFailed, ago(0)), s(SessionFailed, ago(0)), s(SessionFailed, ago(0))}, StateDegraded, "3 failed", 0, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := AttentionState(c.in, now)
			if got.State != c.state || got.Message != c.msg || got.NeedsYou != c.needs || got.Failed != c.bad {
				t.Fatalf("got %+v, want state=%v msg=%q needs=%d failed=%d", got, c.state, c.msg, c.needs, c.bad)
			}
			if got.State == StateDown {
				t.Fatal("attention is never down")
			}
			for _, banned := range []string{"SNTL", "machine-a", "id-"} {
				if strings.Contains(got.Message, banned) {
					t.Fatalf("message %q leaks %q", got.Message, banned)
				}
			}
		})
	}
}

func TestIsAttentionKey(t *testing.T) {
	yes := []string{"claude.machine-a.attention", "claude.a.attention", "claude.m_1.attention", "claude." + strings.Repeat("a", 63) + ".attention"}
	no := []string{"", "claude.machine-a.heartbeat", "claude.machine-a.attention.x", "x.claude.machine-a.attention",
		"claude..attention", "claude.Machine.attention", "claude.a.b.attention", "claude." + strings.Repeat("a", 64) + ".attention",
		"claude.machine-a.attention\n", "claude.machine-a.Attention", "attention"}
	for _, k := range yes {
		if !IsAttentionKey(k) {
			t.Errorf("IsAttentionKey(%q) = false", k)
		}
	}
	for _, k := range no {
		if IsAttentionKey(k) {
			t.Errorf("IsAttentionKey(%q) = true", k)
		}
	}
	if got := AttentionKey("machine-a"); got != "claude.machine-a.attention" || !IsAttentionKey(got) {
		t.Errorf("AttentionKey = %q", got)
	}
}

func TestHeartbeatMachine(t *testing.T) {
	if m, ok := HeartbeatMachine("claude.machine-a.heartbeat"); !ok || m != "machine-a" {
		t.Errorf("got %q %v", m, ok)
	}
	for _, k := range []string{"", "claude.machine-a.sessions", "claude.a.b.heartbeat", "claude..heartbeat", "claude.machine-a.heartbeat.x"} {
		if _, ok := HeartbeatMachine(k); ok {
			t.Errorf("HeartbeatMachine(%q) matched", k)
		}
	}
}
