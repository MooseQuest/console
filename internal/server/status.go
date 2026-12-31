package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/status"
)

// handleHealth returns the aggregate status snapshot.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	health, err := s.app.Status.Snapshot(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, health)
}

// handleListComponents returns every component as a JSON array.
func (s *Server) handleListComponents(w http.ResponseWriter, r *http.Request) {
	comps, err := s.app.Status.ListComponents(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, core.RedactComponents(comps))
}

// handleCreateComponent creates a component from the body and returns 201.
func (s *Server) handleCreateComponent(w http.ResponseWriter, r *http.Request) {
	var c core.Component
	if err := decodeJSON(r, &c); err != nil {
		badRequest(w, "invalid component JSON")
		return
	}
	err := s.app.Status.CreateComponent(r.Context(), c)
	s.invalidateStatus()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c.Redacted())
}

// handleGetComponent returns one component by key, or 404.
func (s *Server) handleGetComponent(w http.ResponseWriter, r *http.Request) {
	c, err := s.app.Status.GetComponent(r.Context(), r.PathValue("key"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c.Redacted())
}

// handleUpdateComponent replaces a component. The path key is authoritative.
func (s *Server) handleUpdateComponent(w http.ResponseWriter, r *http.Request) {
	var c core.Component
	if err := decodeJSON(r, &c); err != nil {
		badRequest(w, "invalid component JSON")
		return
	}
	c.Key = r.PathValue("key")
	err := s.app.Status.UpdateComponent(r.Context(), c)
	s.invalidateStatus()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c.Redacted())
}

// handleDeleteComponent removes a component and returns 204.
func (s *Server) handleDeleteComponent(w http.ResponseWriter, r *http.Request) {
	err := s.app.Status.DeleteComponent(r.Context(), r.PathValue("key"))
	s.invalidateStatus()
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleCheckComponent runs a check now and returns the resulting core.Check.
func (s *Server) handleCheckComponent(w http.ResponseWriter, r *http.Request) {
	comp, err := s.app.Status.GetComponent(r.Context(), r.PathValue("key"))
	if err != nil {
		writeError(w, err)
		return
	}
	check := s.app.Status.Run(r.Context(), comp)
	s.invalidateStatus()
	writeJSON(w, http.StatusOK, check)
}

// maxResultBodyBytes caps a pushed result body; the message is capped lower by
// status.MaxIngestMessage.
const maxResultBodyBytes = 8 << 10

// resultRequest is the body of POST /api/components/{key}/result. CheckedAt is
// accepted only so a client that sends it is not rejected; it is ignored, and
// the stored time is always the server's.
type resultRequest struct {
	State     *int               `json:"state"`
	Message   string             `json:"message"`
	CheckedAt json.RawMessage    `json:"checked_at"`
	Values    map[string]float64 `json:"values"`
	Unit      string             `json:"unit"`
}

// handlePushResult records an externally pushed result for an existing
// component and returns the stored core.Check.
func (s *Server) handlePushResult(w http.ResponseWriter, r *http.Request) {
	var req resultRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxResultBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	if err == nil {
		// Reject trailing content after the object.
		if _, terr := dec.Token(); terr != io.EOF {
			err = errors.New("trailing data")
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errBody{Error: "request body too large"})
			return
		}
		badRequest(w, "invalid result JSON")
		return
	}
	if req.State == nil {
		badRequest(w, "state is required (0..3)")
		return
	}
	check, err := s.app.Status.Ingest(r.Context(), r.PathValue("key"), core.HealthState(*req.State), req.Message, req.Values, req.Unit)
	s.invalidateStatus()
	if err != nil {
		if errors.Is(err, status.ErrInvalidIngest) {
			badRequest(w, err.Error())
			return
		}
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, check)
}
