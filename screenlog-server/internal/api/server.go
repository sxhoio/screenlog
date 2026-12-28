package api

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"screenlog-server/internal/contracts"
	srvmcp "screenlog-server/internal/mcp"
)

// Options configures the server HTTP router.
type Options struct {
	AuthToken string
	Query     srvmcp.QueryService
}

// NewHandler wires health, v1 stub endpoints, and token-authenticated MCP.
func NewHandler(opts Options) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"service": "screenlog-server",
			"api":     contracts.APIVersion,
			"status":  "skeleton",
		})
	})

	protected := http.NewServeMux()
	protected.HandleFunc("POST /v1/devices/register", notImplemented("devices/register"))
	protected.HandleFunc("POST /v1/segments/init", notImplemented("segments/init"))
	protected.HandleFunc("PUT /v1/segments/{uploadID}/parts/{part}", notImplemented("segments/part"))
	protected.HandleFunc("POST /v1/segments/{uploadID}/commit", notImplemented("segments/commit"))
	protected.HandleFunc("POST /v1/ocr/jobs", notImplemented("ocr/jobs"))
	protected.HandleFunc("GET /v1/ocr/jobs/{jobID}", notImplemented("ocr/jobs/get"))
	protected.HandleFunc("GET /v1/search", notImplemented("search"))
	protected.HandleFunc("GET /v1/timeline", notImplemented("timeline"))
	protected.Handle("/mcp", srvmcp.NewHTTPHandler(opts.Query))

	mux.Handle("/v1/", requireBearer(opts.AuthToken, protected))
	mux.Handle("/mcp", requireBearer(opts.AuthToken, protected))
	return mux
}

func requireBearer(expected string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expected == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "server auth token not configured",
			})
			return
		}
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing bearer token"})
			return
		}
		got := strings.TrimPrefix(auth, prefix)
		if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid bearer token"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func notImplemented(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "not implemented in skeleton",
			"op":    op,
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
