package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/moosequest/console/internal/core"
)

// History limits for GET /api/components/{key}/checks.
const (
	historyDefaultLimit = 100
	historyMaxLimit     = 1000
)

// historyResponse is the body of GET /api/components/{key}/checks.
type historyResponse struct {
	Checks []core.Check `json:"checks"`
}

// handleListChecks returns a component's stored checks newest first. since is
// an RFC 3339 time compared (inclusively) to checked_at, the server clock;
// limit defaults to 100 and must be 1..1000. A backend without check history
// (a plugin store) answers 501.
func (s *Server) handleListChecks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			badRequest(w, "since must be an RFC 3339 time")
			return
		}
		since = t.UTC()
	}
	limit := historyDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > historyMaxLimit {
			badRequest(w, "limit must be a whole number from 1 to "+strconv.Itoa(historyMaxLimit))
			return
		}
		limit = n
	}
	key := r.PathValue("key")
	if _, err := s.app.Status.GetComponent(r.Context(), key); err != nil {
		writeError(w, err)
		return
	}
	if s.app.History == nil {
		writeJSON(w, http.StatusNotImplemented, errBody{Error: "check history is not available on this storage backend"})
		return
	}
	checks, err := s.app.History.ListChecks(r.Context(), key, since, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	if checks == nil {
		checks = []core.Check{}
	}
	writeJSON(w, http.StatusOK, historyResponse{Checks: checks})
}
