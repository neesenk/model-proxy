package web

import (
	"encoding/json"
	"io"
	"net/http"
)

// handlers_takeover.go — HTTP transport for /api/takeover: surface read,
// preview, run, and restore.

func (s *Server) handleTakeover(w http.ResponseWriter, _ *http.Request) {
	surface, err := s.reads.TakeoverSurface()
	if err != nil {
		writePortErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, surface)
}

func (s *Server) handleTakeoverRun(w http.ResponseWriter, r *http.Request) {
	var req TakeoverRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeJSONErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
		return
	}
	result, err := s.commands.RunTakeover(req)
	if err != nil {
		writePortErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleTakeoverPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TakeoverRunRequest
		ManagedOnly bool `json:"managed_only"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeJSONErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
		return
	}
	preview, err := s.reads.PreviewTakeover(req.TakeoverRunRequest, req.ManagedOnly)
	if err != nil {
		writePortErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleTakeoverRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Client string `json:"client"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeJSONErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
		return
	}
	result, err := s.commands.RestoreTakeover(req.Client)
	if err != nil {
		writePortErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
