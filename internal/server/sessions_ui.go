package server

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/web"
)

// Limits of the Sessions page. The page reads the newest sessionsReadLimit
// sessions in one call; the Needs you table and each machine table are capped
// below that, with a note saying how many rows exist.
const (
	sessionsReadLimit = core.SessionListMaxLimit
	needRowCap        = 50
	machineRowCap     = 25
)

// Modes of sessionsData: which body the page renders.
const (
	sessionsModeList        = "list"
	sessionsModeEmpty       = "empty"
	sessionsModeUnsupported = "unsupported"
	sessionsModeError       = "error"
)

// sessionsData drives the Sessions page and its fragment.
//
// Every string below that came from a session (names, repo, worktree, model,
// machine) is untrusted text: templates escape it, and it is never used in an
// id, href, selector, hx attribute, log line, metric label or <title>. Ids and
// anchors are built from the *ID fields, which are domID encodings.
type sessionsData struct {
	pageData
	Mode string

	// Need* describe the Needs you panel. NeedTotal counts every needs_you row
	// read; NeedRows is capped at needRowCap.
	NeedRows     []needRow
	NeedTotal    int
	NeedCapped   bool
	NeedCap      int
	MachineCount int
	Machines     []machineView
	// Truncated says more sessions exist than the one read returned.
	Truncated bool
	ReadLimit int

	RefreshSeconds int
	LostClass      string
	Updated        string
	UpdatedISO     string
	OOB            bool
}

// needRow is one row of the Needs you table.
type needRow struct {
	ID         string // domID(machine + "/" + session_id)
	MachineID  string // domID(machine)
	Machine    string
	Name       string
	RepoWt     string
	WaitingFor string
	Waiting    string
	// Stale marks a last-known row of a machine whose collector is silent.
	Stale     bool
	AgeShort  string
	AgeSpoken string
}

// sessionRow is one row of a machine table.
type sessionRow struct {
	ID         string
	Name       string
	RepoWt     string
	Model      string
	Label      string // "Needs you"
	LabelLower string // "needs you"
	Dot        string // operational, degraded, down or unknown
	WaitingFor string // only for needs_you
	LastText   string
	LastISO    string
	Stale      bool
}

// machineView is one machine section.
type machineView struct {
	Name string
	ID   string // domID(Name)
	// Dot and State are the attention state (the last reported one when stale
	// is shown separately through StaleState).
	State   string
	Message string
	Counts  string // "6 sessions"
	Rows    []sessionRow
	Total   int
	Capped  bool
	Cap     int
	GoneAll bool

	Stale        bool
	LastReported bool
	LastState    string
	AgeShort     string
	AgeSpoken    string
	AgeISO       string
	AgeRefISO    string
	AgeSince     bool
	// Jump is the text of the jump-list link.
	Jump string
	// attn orders machines needing attention first.
	attn bool
}

// sessionLabel maps a session state to its on-screen word and its dot class.
func sessionLabel(state string) (label, dot string) {
	switch state {
	case core.SessionWorking:
		return "Working", "operational"
	case core.SessionYourTurn:
		return "Your turn", "unknown"
	case core.SessionNeedsYou:
		return "Needs you", "degraded"
	case core.SessionFailed:
		return "Failed", "down"
	case core.SessionStopped:
		return "Stopped", "unknown"
	default:
		return "Gone", "unknown"
	}
}

// sessionRank orders rows inside a machine: most urgent first.
func sessionRank(state string) int {
	switch state {
	case core.SessionNeedsYou:
		return 0
	case core.SessionFailed:
		return 1
	case core.SessionYourTurn:
		return 2
	case core.SessionWorking:
		return 3
	case core.SessionStopped:
		return 4
	default:
		return 5
	}
}

// sessionID is the id stem of one session: injective over (machine, id).
func sessionID(machine, id string) string { return domID(machine + "/" + id) }

// relAge renders an elapsed time: "20 s", "4 min", "1 h 5 min", "2 d 3 h". It
// floors, never shows a negative value, and is pure.
func relAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int64(d / time.Second)
	if secs < 60 {
		return strconv.FormatInt(secs, 10) + " s"
	}
	mins := secs / 60
	switch {
	case mins < 60:
		return strconv.FormatInt(mins, 10) + " min"
	case mins < 60*24:
		h, m := mins/60, mins%60
		if m == 0 {
			return strconv.FormatInt(h, 10) + " h"
		}
		return strconv.FormatInt(h, 10) + " h " + strconv.FormatInt(m, 10) + " min"
	}
	days, h := mins/(60*24), mins/60%24
	if h == 0 {
		return strconv.FormatInt(days, 10) + " d"
	}
	return strconv.FormatInt(days, 10) + " d " + strconv.FormatInt(h, 10) + " h"
}

// agoText is relAge for the Last event column, coarser past an hour so a row
// does not change text every minute for no reader benefit.
func agoText(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return strconv.FormatInt(int64(d/time.Second), 10) + " s ago"
	case d < time.Hour:
		return strconv.FormatInt(int64(d/time.Minute), 10) + " min ago"
	case d < 24*time.Hour:
		return strconv.FormatInt(int64(d/time.Hour), 10) + " h ago"
	}
	return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + " d ago"
}

func pluralSessions(n int) string {
	if n == 1 {
		return "1 session"
	}
	return strconv.Itoa(n) + " sessions"
}

func repoWorktree(s core.AgentSession) string {
	var parts []string
	if s.Repo != "" {
		parts = append(parts, s.Repo)
	}
	if s.Worktree != "" {
		parts = append(parts, s.Worktree)
	}
	return strings.Join(parts, " / ")
}

// machineAttention resolves the attention state of one machine for the header:
// from its claude.<machine>.attention component when Console derives it (so the
// page and Status say the same words, and a silent collector reads stale), else
// from the rows through core.AttentionState (live).
func (s *Server) machineAttention(ctx context.Context, m *machineView, rows []core.AgentSession, now time.Time) error {
	roll := core.AttentionState(rows, now)
	m.State, m.Message, m.attn = roll.State.String(), roll.Message, roll.State != core.StateOperational

	key := core.AttentionKey(m.Name)
	comp, err := s.app.Status.GetComponent(ctx, key)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if comp.Labels[core.LabelDerived] != core.DerivedAttention {
		return nil // a foreign component under the reserved key is not ours to show
	}
	check := s.app.Status.Evaluate(ctx, comp)
	latest, lerr := s.app.Store.LatestCheck(ctx, key)
	has := lerr == nil
	v := viewOf(comp, check, has, now)
	if !v.Stale {
		if has && check.Message != "" {
			m.State, m.Message = v.State.String(), check.Message
		} else {
			m.State = v.State.String()
		}
		m.attn = v.State == core.StateDegraded || v.State == core.StateDown
		return nil
	}
	m.Stale = true
	m.State = v.State.String()
	m.AgeShort, m.AgeSpoken, m.AgeISO = v.AgeShort, v.AgeSpoken, v.AgeISO
	m.AgeRefISO, m.AgeSince = v.AgeRefISO, v.AgeSinceAdded
	if has {
		m.LastReported = true
		m.LastState = latest.State.String()
		if latest.Message != "" {
			m.Message = latest.Message
		}
		m.attn = latest.State == core.StateDegraded || latest.State == core.StateDown
	}
	return nil
}

func isNotFound(err error) bool { return statusFor(err) == http.StatusNotFound }

// buildSessionsView reads the newest sessions and the attention components and
// builds the page view. The page and the fragment both call it, so they cannot
// drift. The caller fills pageData and the refresh fields.
func (s *Server) buildSessionsView(ctx context.Context) (sessionsData, error) {
	now := s.app.Status.Now().UTC()
	v := sessionsData{
		Mode: sessionsModeList, NeedCap: needRowCap, ReadLimit: sessionsReadLimit,
		Updated: now.Format(statusStampLayout), UpdatedISO: now.Format(time.RFC3339),
	}
	rows, err := s.app.Sessions.ListSessions(ctx, core.SessionFilter{Limit: sessionsReadLimit + 1})
	if err != nil {
		return sessionsData{}, err
	}
	list := core.NewSessionList(rows, sessionsReadLimit, now)
	v.Truncated = list.Truncated
	if len(list.Sessions) == 0 {
		v.Mode = sessionsModeEmpty
		return v, nil
	}

	byMachine := map[string][]core.AgentSession{}
	for _, r := range list.Sessions {
		byMachine[r.Machine] = append(byMachine[r.Machine], r)
	}
	var needs []needRow
	var needSort []struct {
		stale bool
		at    time.Time
		key   string
	}
	for name, rs := range byMachine {
		m := machineView{Name: name, ID: domID(name), Total: len(rs), Counts: pluralSessions(len(rs)), Cap: machineRowCap}
		if err := s.machineAttention(ctx, &m, rs, now); err != nil {
			return sessionsData{}, err
		}
		// ListSessions is newest first; a stable sort keeps that inside a rank.
		sorted := append([]core.AgentSession(nil), rs...)
		sort.SliceStable(sorted, func(i, j int) bool { return sessionRank(sorted[i].State) < sessionRank(sorted[j].State) })
		live := false
		for _, r := range sorted {
			if r.State != core.SessionGone {
				live = true
			}
		}
		m.GoneAll = !live
		m.Capped = len(sorted) > machineRowCap
		shown := sorted
		if m.Capped {
			shown = sorted[:machineRowCap]
		}
		for _, r := range shown {
			label, dot := sessionLabel(r.State)
			row := sessionRow{
				ID: sessionID(r.Machine, r.SessionID), Name: r.Name, RepoWt: repoWorktree(r), Model: r.Model,
				Label: label, LabelLower: strings.ToLower(label), Dot: dot,
				LastText: agoText(now.Sub(r.LastEventAt)), LastISO: r.LastEventAt.UTC().Format(time.RFC3339),
				Stale: m.Stale,
			}
			if r.State == core.SessionNeedsYou {
				row.WaitingFor = r.WaitingFor
			}
			m.Rows = append(m.Rows, row)
		}
		// Needs you rows come from every row read, not only the shown ones.
		ref := now
		if m.Stale && m.AgeRefISO != "" {
			if t, err := time.Parse(time.RFC3339, m.AgeRefISO); err == nil && t.Before(now) {
				ref = t // a silent collector's waits are measured at its last report
			}
		}
		for _, r := range rs {
			if r.State != core.SessionNeedsYou {
				continue
			}
			wf := r.WaitingFor
			if wf == "" {
				wf = "other"
			}
			needs = append(needs, needRow{
				ID: sessionID(r.Machine, r.SessionID), MachineID: m.ID, Machine: m.Name,
				Name: r.Name, RepoWt: repoWorktree(r), WaitingFor: wf,
				Waiting: relAge(ref.Sub(r.LastEventAt)), Stale: m.Stale, AgeShort: m.AgeShort, AgeSpoken: m.AgeSpoken,
			})
			needSort = append(needSort, struct {
				stale bool
				at    time.Time
				key   string
			}{m.Stale, r.LastEventAt, r.Machine + "/" + r.SessionID})
		}
		m.Jump = m.jumpText()
		v.Machines = append(v.Machines, m)
	}
	sort.Slice(v.Machines, func(i, j int) bool {
		a, b := v.Machines[i], v.Machines[j]
		if a.attn != b.attn {
			return a.attn
		}
		return a.Name < b.Name
	})

	idx := make([]int, len(needs))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool {
		a, b := needSort[idx[i]], needSort[idx[j]]
		if a.stale != b.stale {
			return !a.stale // live machines first, then last-known rows
		}
		if !a.at.Equal(b.at) {
			return a.at.Before(b.at) // oldest wait first
		}
		return a.key < b.key
	})
	v.NeedTotal = len(needs)
	for n, i := range idx {
		if n == needRowCap {
			v.NeedCapped = true
			break
		}
		v.NeedRows = append(v.NeedRows, needs[i])
	}
	v.MachineCount = len(v.Machines)
	return v, nil
}

// jumpText is the jump-list link text: "name: 2 need you, 1 failed".
func (m machineView) jumpText() string {
	if m.Stale {
		return m.Name + ": stale, " + m.Message
	}
	return m.Name + ": " + m.Message
}

// Plural helpers for the template.
func (v sessionsData) NeedHeading() string {
	if v.NeedTotal == 0 {
		return "Needs you"
	}
	return "Needs you (" + strconv.Itoa(v.NeedTotal) + ")"
}

func (v sessionsData) MachinesHeading() string {
	return "Machines (" + strconv.Itoa(v.MachineCount) + ")"
}

func (v sessionsData) MachinePlural() string {
	if v.MachineCount == 1 {
		return "machine"
	}
	return "machines"
}

// refreshFields fills the auto-refresh fields from the configured interval,
// the same interval Status uses.
func (s *Server) sessionsRefresh(v *sessionsData) {
	d := s.app.Config.StatusRefresh
	if d <= 0 {
		return
	}
	v.RefreshSeconds = int(d.Seconds())
	if float64(v.RefreshSeconds) < d.Seconds() {
		v.RefreshSeconds++
	}
	v.LostClass = lostDelayClass(d)
}

// renderSessions executes one template of sessions.html for v.
func (s *Server) renderSessions(name string, v sessionsData) ([]byte, error) {
	t, err := template.ParseFS(web.Templates, "templates/sessions.html")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeSessionsPage renders the full page (base layout plus content) with the
// given status code.
func (s *Server) writeSessionsPage(w http.ResponseWriter, code int, v sessionsData) {
	t, err := s.tmpl.Clone()
	if err == nil {
		t, err = t.ParseFS(web.Templates, "templates/sessions.html")
	}
	var buf bytes.Buffer
	if err == nil {
		err = t.ExecuteTemplate(&buf, "sessions", v)
	}
	if err != nil {
		s.log.Error("render failed", "page", "sessions", "class", "template")
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

// handleSessionsPage serves GET /sessions. It always reads the store (never the
// fragment cache), so a manual reload is authoritative.
//
// Privacy: session text is rendered escaped into the body only. Logs carry the
// request id and a class; the client sees fixed text, never an error string.
func (s *Server) handleSessionsPage(w http.ResponseWriter, r *http.Request) {
	pd := s.page(r, "Sessions", "sessions")
	pd.NoHistory = true // the page shows session text: never snapshot it into history
	if s.app.Sessions == nil {
		w.Header().Set("Cache-Control", "no-store")
		s.writeSessionsPage(w, http.StatusOK, sessionsData{pageData: pd, Mode: sessionsModeUnsupported})
		return
	}
	v, err := s.buildSessionsView(r.Context())
	if err != nil {
		s.log.Error("sessions page failed", "class", "store", "request_id", RequestID(r.Context()))
		s.writeSessionsPage(w, http.StatusInternalServerError, sessionsData{pageData: pd, Mode: sessionsModeError})
		return
	}
	v.pageData = pd
	s.sessionsRefresh(&v)
	s.writeSessionsPage(w, http.StatusOK, v)
}

// sessionsFragment returns the cached fragment body and ETag, building it first
// when the entry is missing, expired or invalidated.
func (s *Server) sessionsFragment(ctx context.Context) ([]byte, string, error) {
	return s.cachedFragment(ctx, &s.sessFrag, func(ctx context.Context) ([]byte, error) {
		v, err := s.buildSessionsView(ctx)
		if err != nil {
			return nil, err
		}
		s.sessionsRefresh(&v)
		v.OOB = true
		return s.renderSessions("sessions-fragment", v)
	})
}

// handleSessionsFragment serves GET /sessions/fragment: the inner HTML of
// #session-groups, shared by every viewer through a 5 s cache. The route sits
// behind the same session-auth middleware as the page, so the shared cache is
// never served to an anonymous request.
func (s *Server) handleSessionsFragment(w http.ResponseWriter, r *http.Request) {
	const heading = "Dashboard refresh failed"
	if s.app.Sessions == nil {
		s.htmxErrorAt(w, r, "/sessions", http.StatusNotImplemented, heading,
			"This storage backend does not keep sessions.", false, "sessions are not available")
		return
	}
	body, etag, err := s.sessionsFragment(r.Context())
	if err != nil {
		s.log.Error("sessions fragment failed", "class", "store", "request_id", RequestID(r.Context()))
		s.htmxErrorAt(w, r, "/sessions", http.StatusInternalServerError, heading,
			"The session store could not be read.", true, "sessions fragment failed")
		return
	}
	writeFragment(w, r, body, etag, "no-store")
}
