package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/core"
)

// pageData is the common shell data every dashboard page carries: the page
// title and which nav entry is active. Page-specific fields are embedded by the
// concrete view structs below.
type pageData struct {
	Title string
	Nav   string
	// Auth is true when authentication is on, so the shell shows "Sign out".
	Auth bool
	// CSRF is the session's CSRF token (empty when auth is off or the caller
	// is not cookie-authenticated). Templates send it as X-CSRF-Token via
	// hx-headers on <body> and as a hidden field on plain forms.
	CSRF string
	// CanAdmin is true when the caller may use the admin pages (admin scope, or
	// auth disabled). It only decides whether the nav link shows; the routes
	// enforce the scope.
	CanAdmin bool
	// NoHistory marks the page hx-history="false" so htmx never snapshots it.
	NoHistory bool
}

// page builds the shell data for a dashboard page.
func (s *Server) page(r *http.Request, title, nav string) pageData {
	p, authed := PrincipalFrom(r.Context())
	return pageData{
		Title: title, Nav: nav, Auth: s.authn != nil, CSRF: csrfFrom(r.Context()),
		CanAdmin: s.authn == nil || (authed && p.Scope.Allows(auth.Admin)),
	}
}

// overviewData drives the Overview page: the aggregate health snapshot plus a
// few headline counts.
type overviewData struct {
	pageData
	Health           core.Health
	Checks           []core.Check
	FlagCount        int
	ComponentCount   int
	OperationalCount int
}

// handleOverview renders the Overview page.
func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	flags, err := s.app.Flags.List(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	comps, err := s.app.Status.ListComponents(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	health, err := s.app.Status.Snapshot(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	operational := 0
	for _, c := range health.Components {
		if c.State == core.StateOperational {
			operational++
		}
	}

	s.render(w, "overview", "overview.html", overviewData{
		pageData:         s.page(r, "Overview", "overview"),
		Health:           health,
		Checks:           health.Components,
		FlagCount:        len(flags),
		ComponentCount:   len(comps),
		OperationalCount: operational,
	})
}

// flagsData drives the Flags page.
type flagsData struct {
	pageData
	Flags []core.Flag
}

// handleFlagsPage renders the Flags table.
func (s *Server) handleFlagsPage(w http.ResponseWriter, r *http.Request) {
	flags, err := s.app.Flags.List(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, "flags", "flags.html", flagsData{
		pageData: s.page(r, "Flags", "flags"),
		Flags:    flags,
	})
}

// handleToggleFlag flips a flag's Enabled state and returns the updated row
// partial for htmx to swap in place.
func (s *Server) handleToggleFlag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := r.PathValue("key")

	f, err := s.app.Flags.Get(ctx, key)
	if err != nil {
		http.Error(w, err.Error(), statusFor(err))
		return
	}
	f.Enabled = !f.Enabled
	if err := s.app.Flags.Update(ctx, f); err != nil {
		http.Error(w, err.Error(), statusFor(err))
		return
	}
	s.renderPartial(w, "flag-row", "flags.html", f)
}

// componentView pairs a component with its latest check for table rendering.
// HasCheck is false when the component has never been checked.
type componentView struct {
	Key       string
	Name      string
	Group     string
	State     core.HealthState
	Latency   time.Duration
	CheckedAt time.Time
	// CheckedAtText is the short on-screen form (statusTimeLayout, UTC);
	// CheckedAtISO is the full RFC 3339 value for <time datetime> and title.
	CheckedAtText string
	CheckedAtISO  string
	HasCheck      bool
	// Stale and LastState mirror core.Check: a push component past its
	// stale_after shows its stale state with the last pushed state alongside.
	Stale     bool
	LastState core.HealthState
	// Push is true for components that report their own state; they have no
	// "Check now" button.
	Push bool

	// Age* describe the stale badge and are set only when Stale is true and the
	// reference time is known. AgeRef is the last result's time, or the
	// component's creation time when nothing was ever pushed (AgeSinceAdded).
	// They are a pure function of (AgeRef, now), floored to the minute, so the
	// rendered badge is identical for unchanged data within one minute.
	AgeRef        time.Time
	AgeRefISO     string
	AgeShort      string
	AgeSpoken     string
	AgeISO        string
	AgeSinceAdded bool

	// hasValues is true when the effective check carries numeric values; with a
	// non-operational or stale state it decides whether history is read.
	hasValues bool
	// Spark is the row's sparkline, nil when it has none. Trend is the
	// page-wide flag (set on every row by attachSparks) that makes the row
	// render its Trend cell, so an empty cell stays aligned with the others.
	Spark *sparkView
	Trend bool
}

// statusData drives the Status page.
type statusData struct {
	pageData
	Components []componentView
	// Groups is Components bucketed into sections in the fixed order described
	// in docs/status.md.
	Groups []groupView

	// Trend is true when at least one row has a sparkline: the Trend column
	// exists only then, so a page without charts is unchanged.
	Trend bool

	// RefreshSeconds is the poll interval rounded up to whole seconds; 0 means
	// auto-refresh is off and the page renders no polling attributes.
	RefreshSeconds int
	// LostClass is the delay class of the "Updates have stopped" alert (empty
	// when auto-refresh is off).
	LostClass string
	// Updated and UpdatedISO are when this view was built (engine clock, UTC):
	// the "Updated" note, and its <time datetime>.
	Updated    string
	UpdatedISO string
	// OOB adds the out-of-band empty #refresh-alert that clears the banner. Only
	// the fragment endpoint sets it: on the full page it would duplicate the id.
	OOB bool
}

// DOMID is the component key as a string that is safe inside an HTML id and a
// CSS id selector (see domID).
func (c componentView) DOMID() string { return domID(c.Key) }

// domID encodes s so it is safe inside an HTML id and a CSS id selector. htmx
// looks preserved elements up with "#"+id, so a "." in the id reads as a class
// and ":" as a pseudo-class, and the lookup fails (issue #175). ASCII letters
// and digits and "-" pass through; every other byte becomes "_" plus two
// upper-case hex digits (so "_" itself is "_5F"). The mapping is injective, so
// two inputs never share an id, and it is stable, so an id survives polls and
// the focus restore in status-live.js finds it again. Keys made of letters,
// digits and "-" keep their old ids. It is the one encoder for every id built
// from user-supplied text, on the Status and Sessions pages.
func domID(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte('_')
		b.WriteByte(hex[ch>>4])
		b.WriteByte(hex[ch&15])
	}
	return b.String()
}

// groupView is one section of the Status page: a named group (or the trailing
// Ungrouped bucket) with its rows and worst-state summary.
type groupView struct {
	// Slug builds the section id ("group-"+Slug) and heading id; Ungrouped is
	// "-none", which no real group can produce.
	Slug      string
	Name      string
	Ungrouped bool
	// Headless is true when no component has a group at all: the page renders
	// one section without a header, as it did before groups existed.
	Headless bool
	Worst    core.HealthState
	// Counts lists per-state totals ("1 degraded, 2 operational"); empty unless
	// the states are mixed.
	Counts string
	Count  int
	// Trend mirrors statusData.Trend (page-wide, not per section), so every
	// section has the same columns.
	Trend bool
	Rows  []componentView
}

// Plural returns "component" or "components" for the section count.
func (g groupView) Plural() string {
	if g.Count == 1 {
		return "component"
	}
	return "components"
}

// severity ranks states for the worst-state rule shared with Snapshot: down >
// degraded > operational, with unknown below operational.
func severity(s core.HealthState) int {
	if s == core.StateUnknown {
		return -1
	}
	return int(s)
}

// groupComponents buckets views by trimmed Group. Named groups sort by
// lower-cased name with raw byte order as tie-break; Ungrouped (empty or
// whitespace-only) is always last. Rows sort by Key. It is pure, so output is
// identical for identical input.
func groupComponents(views []componentView) []groupView {
	buckets := map[string][]componentView{}
	var none []componentView
	for _, v := range views {
		name := strings.TrimSpace(v.Group)
		if name == "" {
			none = append(none, v)
			continue
		}
		buckets[name] = append(buckets[name], v)
	}
	names := make([]string, 0, len(buckets))
	for n := range buckets {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		li, lj := strings.ToLower(names[i]), strings.ToLower(names[j])
		if li != lj {
			return li < lj
		}
		return names[i] < names[j]
	})

	used := map[string]bool{"-none": true}
	out := make([]groupView, 0, len(names)+1)
	for _, n := range names {
		g := newGroupView(n, buckets[n])
		g.Slug = uniqueSlug(slugify(n), used)
		out = append(out, g)
	}
	if len(none) > 0 {
		g := newGroupView("Ungrouped", none)
		g.Slug, g.Ungrouped = "-none", true
		g.Headless = len(out) == 0
		out = append(out, g)
	}
	return out
}

// withTrend sets the page-wide Trend flag on every section.
func withTrend(gs []groupView, trend bool) []groupView {
	for i := range gs {
		gs[i].Trend = trend
	}
	return gs
}

func newGroupView(name string, rows []componentView) groupView {
	rows = append([]componentView(nil), rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	g := groupView{Name: name, Rows: rows, Count: len(rows), Worst: rows[0].State}
	tally := map[core.HealthState]int{}
	for _, r := range rows {
		tally[r.State]++
		if severity(r.State) > severity(g.Worst) {
			g.Worst = r.State
		}
	}
	if len(tally) > 1 {
		states := make([]core.HealthState, 0, len(tally))
		for st := range tally {
			states = append(states, st)
		}
		sort.Slice(states, func(i, j int) bool { return severity(states[i]) > severity(states[j]) })
		parts := make([]string, 0, len(states))
		for _, st := range states {
			parts = append(parts, fmt.Sprintf("%d %s", tally[st], st.String()))
		}
		g.Counts = strings.Join(parts, ", ")
	}
	return g
}

// slugify lower-cases s and collapses runs of non [a-z0-9] bytes to "-",
// trimmed; an empty result falls back to "x".
func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		} else {
			dash = true
		}
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}

// uniqueSlug appends -2, -3, ... in sort order until the slug is unused.
func uniqueSlug(slug string, used map[string]bool) string {
	cand := slug
	for i := 2; used[cand]; i++ {
		cand = fmt.Sprintf("%s-%d", slug, i)
	}
	used[cand] = true
	return cand
}

// buildStatusView reads every component with its effective check and buckets
// them into sections. The Status page and the fragment endpoint both call it,
// so they cannot drift. The caller fills pageData.
func (s *Server) buildStatusView(ctx context.Context) (statusData, error) {
	now := s.app.Status.Now().UTC()
	comps, err := s.app.Status.ListComponents(ctx)
	if err != nil {
		return statusData{}, err
	}
	views := make([]componentView, 0, len(comps))
	for _, c := range comps {
		views = append(views, s.componentViewFor(ctx, c))
	}
	trend := s.attachSparks(ctx, views)
	v := statusData{
		Components: views,
		Groups:     withTrend(groupComponents(views), trend),
		Trend:      trend,
		Updated:    now.Format(statusStampLayout),
		UpdatedISO: now.Format(time.RFC3339),
	}
	s.refreshView(&v)
	return v, nil
}

// handleStatusPage renders the components table with each component's latest
// known state. It always reads the store (never the fragment cache), so a
// manual reload is authoritative.
func (s *Server) handleStatusPage(w http.ResponseWriter, r *http.Request) {
	v, err := s.buildStatusView(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	v.pageData = s.page(r, "Status", "status")
	s.render(w, "status", "status.html", v)
}

// handleCheckComponentUI runs a check and returns the refreshed group-section
// partial for the component's group, so the section summary never goes stale.
func (s *Server) handleCheckComponentUI(w http.ResponseWriter, r *http.Request) {
	const heading = "Check now failed"
	ctx := r.Context()
	comp, err := s.app.Status.GetComponent(ctx, r.PathValue("key"))
	if err != nil {
		code := statusFor(err)
		msg := "The check could not be run."
		if code == http.StatusNotFound {
			msg = "That component no longer exists."
		}
		s.htmxError(w, r, code, heading, msg, false, err.Error())
		return
	}
	check := s.app.Status.Run(ctx, comp)
	s.invalidateStatus()
	all, err := s.app.Status.ListComponents(ctx)
	if err != nil {
		s.htmxError(w, r, http.StatusInternalServerError, heading,
			"The status store could not be read.", false, err.Error())
		return
	}
	views := make([]componentView, 0, len(all))
	for _, c := range all {
		if c.Key == comp.Key {
			if comp.Provider == core.ProviderPush {
				views = append(views, s.componentViewFor(ctx, c))
			} else {
				views = append(views, viewOf(c, check, true, s.app.Status.Now()))
			}
			continue
		}
		views = append(views, s.componentViewFor(ctx, c))
	}
	trend := s.attachSparks(ctx, views)
	for _, g := range withTrend(groupComponents(views), trend) {
		for _, row := range g.Rows {
			if row.Key == comp.Key {
				s.renderPartial(w, "group-section", "status.html", g)
				return
			}
		}
	}
	s.htmxError(w, r, http.StatusNotFound, heading, "That component no longer exists.", false, "component not found")
}

// statusTimeLayout is the Last checked column format: second precision, UTC,
// no fractional seconds or monotonic noise, one line at 1280 px.
const statusTimeLayout = "2006-01-02 15:04:05 UTC"

// viewOf builds the table view from a component and its effective check.
// now is the engine clock that decided staleness; it only feeds the stale badge.
func viewOf(comp core.Component, check core.Check, hasCheck bool, now time.Time) componentView {
	v := componentView{
		Key:       comp.Key,
		Name:      comp.Name,
		Group:     comp.Group,
		State:     check.State,
		Latency:   check.Latency,
		CheckedAt: check.CheckedAt,
		HasCheck:  hasCheck,
		Stale:     check.Stale,
		Push:      comp.Provider == core.ProviderPush,
		hasValues: len(check.Values) > 0,
	}
	if hasCheck {
		v.CheckedAtText = check.CheckedAt.UTC().Format(statusTimeLayout)
		v.CheckedAtISO = check.CheckedAt.UTC().Format(time.RFC3339)
	}
	if check.LastState != nil {
		v.LastState = *check.LastState
	}
	// For a stale check, CheckedAt is the last result's time or, when nothing
	// was pushed, the component's creation time (see core.EvaluateStale).
	if check.Stale && !check.CheckedAt.IsZero() {
		v.AgeRef = check.CheckedAt.UTC()
		v.AgeRefISO = v.AgeRef.Format(time.RFC3339)
		v.AgeShort, v.AgeSpoken, v.AgeISO = formatAge(now.Sub(check.CheckedAt))
		v.AgeSinceAdded = !hasCheck
	}
	return v
}

// formatAge renders an age for the stale badge: a short form ("4m", "1h 5m",
// "2d 3h"), a spoken form for screen readers ("4 minutes") and an ISO 8601
// duration for <time datetime> at minute precision. The age is floored, never
// rounded up; seconds are never shown; under a minute (or a zero or negative
// age from clock skew) is "<1m". It is pure.
func formatAge(d time.Duration) (short, spoken, iso string) {
	mins := int64(d / time.Minute)
	if mins <= 0 {
		return "<1m", "less than a minute", "PT0M"
	}
	days, hours, m := mins/(60*24), mins/60%24, mins%60
	plural := func(n int64, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return strconv.FormatInt(n, 10) + " " + unit + "s"
	}
	switch {
	case days > 0:
		short = fmt.Sprintf("%dd", days)
		spoken = plural(days, "day")
		if hours > 0 {
			short += fmt.Sprintf(" %dh", hours)
			spoken += " " + plural(hours, "hour")
		}
	case hours > 0:
		short = fmt.Sprintf("%dh", hours)
		spoken = plural(hours, "hour")
		if m > 0 {
			short += fmt.Sprintf(" %dm", m)
			spoken += " " + plural(m, "minute")
		}
	default:
		short = fmt.Sprintf("%dm", m)
		spoken = plural(m, "minute")
	}
	// ISO keeps the minutes (exact to the minute), dropping zero components.
	iso = "P"
	if days > 0 {
		iso += fmt.Sprintf("%dD", days)
	}
	if hours > 0 || m > 0 {
		iso += "T"
		if hours > 0 {
			iso += fmt.Sprintf("%dH", hours)
		}
		if m > 0 {
			iso += fmt.Sprintf("%dM", m)
		}
	}
	return short, spoken, iso
}

// componentViewFor builds the table view for one component from its effective
// check. A component with no stored check shows "never" for the last-checked
// time, even when it is a stale push component.
func (s *Server) componentViewFor(ctx context.Context, c core.Component) componentView {
	_, err := s.app.Store.LatestCheck(ctx, c.Key)
	return viewOf(c, s.app.Status.Evaluate(ctx, c), err == nil, s.app.Status.Now())
}

// statusFor maps a core error to an HTTP status for the HTML routes (which emit
// plain-text errors rather than JSON).
func statusFor(err error) int {
	switch {
	case errors.Is(err, core.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, core.ErrConflict):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}
