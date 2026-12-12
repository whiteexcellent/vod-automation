package core

import "net/http"

func (s *Server) proxyRangePlan(w http.ResponseWriter, r *http.Request) {
	if s.PlanProxyRanges == nil {
		jsonResponse(w, http.StatusUnprocessableEntity, map[string]string{"error": "Proxy range planning unavailable"})
		return
	}
	var req ProxyRangeRequest
	if err := readJSON(w, r, &req); err != nil {
		s.failure(w, err)
		return
	}
	p, err := s.PlanProxyRanges(r.Context(), req)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, http.StatusOK, p)
}

func (s *Server) proxyStorage(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "Local library unavailable"})
		return
	}
	p := ProxyJobs{Library: s.Library}
	report, err := p.StoragePreview(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, http.StatusOK, report)
}
