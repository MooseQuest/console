package server

import (
	"context"
	"sort"
	"time"

	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/status"
)

// attentionTimeout bounds the rollup refresh of one batch. The refresh runs
// detached from the request context: the batch is already stored, and a
// client that hung up should not leave the component stale.
const attentionTimeout = 5 * time.Second

// attentionMachiner is implemented by a record that proves a machine's
// collector is alive (a session record, or its heartbeat result): the batch
// refreshes that machine's attention rollup.
type attentionMachiner interface{ attentionMachine() string }

// attentionSet collects the machines of a batch, once each.
type attentionSet struct{ m map[string]struct{} }

func newAttentionSet() *attentionSet { return &attentionSet{m: map[string]struct{}{}} }

func (a *attentionSet) add(rc ingestRecord) {
	if am, ok := rc.(attentionMachiner); ok {
		if m := am.attentionMachine(); m != "" {
			a.m[m] = struct{}{}
		}
	}
}

// list returns the machines in a stable order.
func (a *attentionSet) list() []string {
	out := make([]string, 0, len(a.m))
	for m := range a.m {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// refreshAttention recomputes the attention component of each machine after
// the batch's records are stored. It is not part of the batch transaction: the
// value is derived from the session table and recomputed on every batch, so a
// failure here heals on the next one and never changes the response. With no
// session store (a store plugin) it does nothing and logs nothing.
//
// Nothing about a session or a machine reaches a log line, a metric label or
// an error: a failure logs a fixed class and step.
func (s *Server) refreshAttention(ctx context.Context, machines []string, rec obs.Recorder) {
	if len(machines) == 0 || !s.app.Status.HasSessions() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attentionTimeout)
	defer cancel()
	for _, m := range machines {
		out, err := s.app.Status.RefreshAttention(ctx, m)
		if err != nil {
			step := "unknown"
			if ae, ok := err.(*status.AttentionError); ok {
				step = ae.Step
			}
			s.log.Error("attention refresh failed", "class", "attention", "step", step, "request_id", RequestID(ctx))
			rec.Counter("console_attention_errors_total").Add(1)
			continue
		}
		switch out {
		case status.AttentionSkippedForeign:
			rec.Counter("console_attention_skipped_total", obs.L("reason", "not_derived")).Add(1)
		case status.AttentionSkippedCap:
			rec.Counter("console_attention_skipped_total", obs.L("reason", "cap")).Add(1)
		}
	}
	s.invalidateStatus()
}
