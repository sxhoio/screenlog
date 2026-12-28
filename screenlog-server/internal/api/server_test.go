package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBearerAuthRequired(t *testing.T) {
	h := NewHandler(Options{AuthToken: "test-token-123"})

	// Health endpoint is public.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d", rec.Code)
	}

	// Protected routes reject missing token.
	for _, path := range []string{"/v1/search", "/mcp"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected %s without token -> 401, got %d", path, rec.Code)
		}
	}

	// Wrong token rejected.
	req := httptest.NewRequest(http.MethodGet, "/v1/search", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected wrong token -> 401, got %d", rec.Code)
	}

	// Valid token passes auth middleware and hits skeleton 501.
	req = httptest.NewRequest(http.MethodGet, "/v1/search", nil)
	req.Header.Set("Authorization", "Bearer test-token-123")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected valid token -> 501 skeleton, got %d", rec.Code)
	}
}
