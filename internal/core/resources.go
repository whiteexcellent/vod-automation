package core

import (
	"encoding/hex"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

// Resource routes accept legacy clients without identity headers. If a
// header is supplied it must identify exactly one current scope; modern
// patches additionally require the data ID in the Store CAS transaction.
func (s *Server) resourceIdentity(r *http.Request) (string, error) {
	data, instance := r.Header.Values("X-VOD-Data-ID"), r.Header.Values("X-VOD-Instance-ID")
	if len(data) > 1 || len(instance) > 1 {
		return "", jobs.ErrInvalid
	}
	if len(instance) == 1 {
		if instance[0] == "" || len(instance[0]) > 128 || strings.Contains(instance[0], ",") {
			return "", jobs.ErrInvalid
		}
		if instance[0] != s.InstanceID {
			return "", jobs.ErrConflict
		}
	}
	if len(data) == 0 {
		return "", nil
	}
	id := data[0]
	if len(id) != 32 || id != strings.ToLower(id) {
		return "", jobs.ErrInvalid
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", jobs.ErrInvalid
	}
	return id, nil
}

func (s *Server) getResources(w http.ResponseWriter, r *http.Request) {
	expected, err := s.resourceIdentity(r)
	if err != nil {
		s.failure(w, err)
		return
	}
	optIn := s.Capabilities["local_transfer_budget"].Available && s.Remote == nil && s.Agent == nil
	v, budget, err := s.Store.ResourceRuntimeSnapshot(r.Context(), optIn)
	if err != nil {
		s.failure(w, err)
		return
	}
	// Compare against the actual returned snapshot, not a separate pre-read.
	if expected != "" && v.DataID != expected {
		s.failure(w, jobs.ErrConflict)
		return
	}
	jsonResponse(w, 200, struct {
		resource.VersionedPlan
		TransferBudgetStatus jobs.ResourceBudgetRuntimeView `json:"transfer_budget_status"`
	}{v.Plan(), budget})
}
func (s *Server) putResources(w http.ResponseWriter, r *http.Request) {
	expected, err := s.resourceIdentity(r)
	if err != nil {
		s.failure(w, err)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, resource.MaxSettingsJSONBytes))
	if err != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	patch, err := resource.DecodePatch(raw)
	if err != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	var v resource.Snapshot
	if s.Remote != nil || s.Agent != nil {
		v, err = s.Store.PatchResourcesWithUnaccountedRemote(r.Context(), expected, patch)
	} else {
		v, err = s.Store.PatchResources(r.Context(), expected, patch)
	}
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "refresh"})
	jsonResponse(w, 200, v.Plan())
}
func (s *Server) changeResourceProfile(w http.ResponseWriter, r *http.Request) {
	expected, err := s.resourceIdentity(r)
	if err != nil {
		s.failure(w, err)
		return
	}
	v, err := s.Store.SetResourceProfileSnapshot(r.Context(), expected, r.PathValue("profile"))
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "refresh"})
	jsonResponse(w, 200, v.Plan())
}
