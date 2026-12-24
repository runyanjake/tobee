package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

type route map[string]http.HandlerFunc

func (s *Server) routes() http.Handler {
	table := map[string]route{
		"/healthz":            {http.MethodGet: s.healthz},
		"/v1/discord/install": {http.MethodGet: s.discordInstall},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods, ok := table[r.URL.Path]
		if !ok {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		h, ok := methods[r.Method]
		if !ok {
			for m := range methods {
				w.Header().Add("Allow", m)
			}
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		h(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		slog.Warn("api: write failed", "err", err)
	}
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
