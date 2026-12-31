package core

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Attention rollup: Console keeps one derived push component per machine,
// claude.<machine>.attention, that says whether any session of the machine
// needs a person.
const (
	// AttentionFailedWindow is how long a failed session counts toward
	// attention, measured from its last_event_at. Exactly this age still counts.
	AttentionFailedWindow = 15 * time.Minute
	// AttentionStaleAfter is the stale_after of a derived attention component.
	AttentionStaleAfter = 2 * time.Minute
	// AttentionMaxComponents caps how many derived attention components exist.
	AttentionMaxComponents = 256

	// LabelDerived marks a component that Console writes itself. Its value
	// names the kind (DerivedAttention).
	LabelDerived     = "console.derived"
	DerivedAttention = "attention"
	// LabelMachine carries the machine of an attention component.
	LabelMachine = "machine"
	// AttentionGroup is the Status page group of attention components.
	AttentionGroup = "Agent sessions"
)

var (
	attentionKeyRe = regexp.MustCompile(`^claude\.[a-z0-9][a-z0-9_-]{0,62}\.attention$`)
	heartbeatKeyRe = regexp.MustCompile(`^claude\.([a-z0-9][a-z0-9_-]{0,62})\.heartbeat$`)
)

// AttentionKey is the component key of a machine's attention rollup. The
// machine must already satisfy ValidateSession's machine rule.
func AttentionKey(machine string) string { return "claude." + machine + ".attention" }

// IsAttentionKey reports whether key is in the reserved attention namespace,
// which only Console may write.
func IsAttentionKey(key string) bool { return attentionKeyRe.MatchString(key) }

// HeartbeatMachine returns the machine of a collector heartbeat key
// (claude.<machine>.heartbeat), and false for any other key.
func HeartbeatMachine(key string) (string, bool) {
	m := heartbeatKeyRe.FindStringSubmatch(key)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// IsDerived reports whether c is a component Console derives itself.
func IsDerived(c Component) bool { return c.Labels[LabelDerived] != "" }

// AttentionRollup is the result of AttentionState.
type AttentionRollup struct {
	State    HealthState
	Message  string
	NeedsYou int
	Failed   int
}

// AttentionState maps the sessions of one machine to the state of its
// attention component. A session counts when it is needs_you, or failed with
// now-LastEventAt <= AttentionFailedWindow (a last_event_at in the future
// counts as recent). Every other state is ignored. Any counted session is
// degraded, never down. The message holds counts only: it never carries a
// name, repo, worktree or session id.
func AttentionState(sessions []AgentSession, now time.Time) AttentionRollup {
	var r AttentionRollup
	for _, s := range sessions {
		switch s.State {
		case SessionNeedsYou:
			r.NeedsYou++
		case SessionFailed:
			if now.Sub(s.LastEventAt) <= AttentionFailedWindow {
				r.Failed++
			}
		}
	}
	var parts []string
	if r.NeedsYou == 1 {
		parts = append(parts, "1 needs you")
	} else if r.NeedsYou > 1 {
		parts = append(parts, fmt.Sprintf("%d need you", r.NeedsYou))
	}
	if r.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", r.Failed))
	}
	if len(parts) == 0 {
		r.State, r.Message = StateOperational, "none need you"
		return r
	}
	r.State, r.Message = StateDegraded, strings.Join(parts, ", ")
	return r
}
