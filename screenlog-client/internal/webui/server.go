package webui

import (
	"encoding/json"
	"net/http"
)

// NewHandler builds the lightweight localhost-only HTTP API used by the
// timeline web UI. Must be bound strictly to 127.0.0.1.
func NewHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"service": "screenlog-client",
			"status":  "skeleton",
		})
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><title>ScreenLog</title><h1>ScreenLog Client</h1><p>Skeleton ready. Timeline UI will be added in card 4.</p>"))
	})
	return mux
}
