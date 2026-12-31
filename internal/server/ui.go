package server

import (
	"errors"
	"net/http"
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
	State     core.HealthState
	Latency   time.Duration
	CheckedAt time.Time
	HasCheck  bool
	// Stale and LastState mirror core.Check: a push component past its
	// stale_after shows its stale state with the last pushed state alongside.
	Stale     bool
	LastState core.HealthState
	// Push is true for components that report their own state; they have no
	// "Check now" button.
	Push bool
}

// statusData drives the Status page.
type statusData struct {
	pageData
	Components []componentView
}

// handleStatusPage renders the components table with each component's latest
// known state.
func (s *Server) handleStatusPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	comps, err := s.app.Status.ListComponents(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	views := make([]componentView, 0, len(comps))
	for _, c := range comps {
		views = append(views, s.componentViewFor(r, c))
	}
	s.render(w, "status", "status.html", statusData{
		pageData:   s.page(r, "Status", "status"),
		Components: views,
	})
}

// handleCheckComponentUI runs a check and returns the updated row partial.
func (s *Server) handleCheckComponentUI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	comp, err := s.app.Status.GetComponent(ctx, r.PathValue("key"))
	if err != nil {
		http.Error(w, err.Error(), statusFor(err))
		return
	}
	check := s.app.Status.Run(ctx, comp)
	if comp.Provider == core.ProviderPush {
		s.renderPartial(w, "component-row", "status.html", s.componentViewFor(r, comp))
		return
	}
	s.renderPartial(w, "component-row", "status.html", viewOf(comp, check, true))
}

// viewOf builds the table view from a component and its effective check.
func viewOf(comp core.Component, check core.Check, hasCheck bool) componentView {
	v := componentView{
		Key:       comp.Key,
		Name:      comp.Name,
		State:     check.State,
		Latency:   check.Latency,
		CheckedAt: check.CheckedAt,
		HasCheck:  hasCheck,
		Stale:     check.Stale,
		Push:      comp.Provider == core.ProviderPush,
	}
	if check.LastState != nil {
		v.LastState = *check.LastState
	}
	return v
}

// componentViewFor builds the table view for one component from its effective
// check. A component with no stored check shows "never" for the last-checked
// time, even when it is a stale push component.
func (s *Server) componentViewFor(r *http.Request, c core.Component) componentView {
	_, err := s.app.Store.LatestCheck(r.Context(), c.Key)
	return viewOf(c, s.app.Status.Evaluate(r.Context(), c), err == nil)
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
