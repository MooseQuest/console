package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/moosequest/console/internal/core"
)

// sessionParams are the only query parameters GET /api/sessions accepts.
var sessionParams = map[string]bool{"machine": true, "state": true, "order": true, "limit": true}

// handleListSessions serves GET /api/sessions: agent sessions as an envelope
// {sessions, count, truncated, generated_at}. A store without session support
// (a plugin store) answers 501 before any parsing, never an empty 200.
//
// Privacy: the body holds user-influenced text (name, repo, worktree). It is
// returned only to read-scope callers with Cache-Control: no-store, and no
// session value or query value is logged, labelled or echoed in an error.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if s.app.Sessions == nil {
		writeJSON(w, http.StatusNotImplemented, errBody{Error: "sessions are not available on this storage backend"})
		return
	}
	f, limit, err := parseSessionQuery(r.URL.RawQuery)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	// Ask for one extra row to learn whether the cap cut the list.
	f.Limit = limit + 1
	rows, err := s.app.Sessions.ListSessions(r.Context(), f)
	if err != nil {
		// A store error can include the failing row, so the text is fixed and
		// the log carries only the class.
		s.log.Error("list sessions failed", "class", "store", "request_id", RequestID(r.Context()))
		writeJSON(w, http.StatusInternalServerError, errBody{Error: "failed to list sessions"})
		return
	}
	list := core.NewSessionList(rows, limit, time.Now())
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, list)
}

// parseSessionQuery turns the raw query into a validated filter and the row
// cap. Every parameter may appear once; unknown or repeated parameters and bad
// values are errors whose text never echoes a value.
func parseSessionQuery(raw string) (core.SessionFilter, int, error) {
	var f core.SessionFilter
	limit := core.SessionListDefaultLimit
	q, err := url.ParseQuery(raw)
	if err != nil {
		return f, 0, errors.New("query string is malformed")
	}
	for k, vs := range q {
		if !sessionParams[k] {
			return f, 0, errors.New("unknown query parameter; allowed: machine, state, order, limit")
		}
		if len(vs) != 1 {
			return f, 0, errors.New("each query parameter may appear only once")
		}
	}
	if v, ok := q["machine"]; ok {
		if v[0] == "" {
			// An empty value would otherwise read as "no filter".
			return f, 0, errors.New("machine must not be empty")
		}
		f.Machine = v[0]
	}
	if v, ok := q["state"]; ok {
		if f.States, err = core.ParseSessionStates(v[0]); err != nil {
			return f, 0, err
		}
	}
	if v, ok := q["order"]; ok {
		switch v[0] {
		case "newest":
		case "oldest":
			f.OldestFirst = true
		default:
			return f, 0, errors.New("order must be newest or oldest")
		}
	}
	if v, ok := q["limit"]; ok {
		n, err := strconv.Atoi(v[0])
		if err != nil || n < 1 || n > core.SessionListMaxLimit || v[0][0] == '+' {
			return f, 0, errors.New("limit must be a whole number from 1 to " + strconv.Itoa(core.SessionListMaxLimit))
		}
		limit = n
	}
	if err := f.Validate(); err != nil {
		return f, 0, err
	}
	return f, limit, nil
}
