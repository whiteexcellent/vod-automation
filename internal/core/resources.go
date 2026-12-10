package core

import (
	"net/http"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func (s *Server) getResources(w http.ResponseWriter, r *http.Request) {
	v, err := s.Store.Resources(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, v.Plan())
}
func (s *Server) putResources(w http.ResponseWriter, r *http.Request) {
	var v resource.Settings
	if err := readJSON(w, r, &v); err != nil {
		s.failure(w, err)
		return
	}
	if err := s.Store.SetResources(r.Context(), v); err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "refresh"})
	jsonResponse(w, 200, v.Plan())
}
func (s *Server) changeResourceProfile(w http.ResponseWriter, r *http.Request) {
	v, err := s.Store.SetResourceProfile(r.Context(), r.PathValue("profile"))
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "refresh"})
	jsonResponse(w, 200, v.Plan())
}
