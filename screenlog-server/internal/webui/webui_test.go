package webui

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

var (
	reHashedCSS = regexp.MustCompile(`href="(/assets/app\.[0-9a-f]{12}\.css)"`)
	reHashedJS  = regexp.MustCompile(`src="(/assets/app\.[0-9a-f]{12}\.js)"`)
)

func TestNewHandlerRewritesAssetsWithContentHash(t *testing.T) {
	h := NewHandler()

	// Both "/" and "/index.html" serve no-store HTML pointing to hashed assets.
	var cssPath, jsPath string
	for _, p := range []string{"/", "/index.html"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", p, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s: expected Cache-Control no-store, got %q", p, got)
		}
		if got := rec.Header().Get("CDN-Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s: expected CDN-Cache-Control no-store, got %q", p, got)
		}
		if got := rec.Header().Get("Pragma"); got != "no-cache" {
			t.Fatalf("GET %s: expected Pragma no-cache, got %q", p, got)
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
			t.Fatalf("GET %s: expected text/html, got %q", p, got)
		}

		body := rec.Body.String()
		if strings.Contains(body, `href="/app.css"`) || strings.Contains(body, `src="/app.js"`) {
			t.Fatalf("GET %s: HTML still contains unhashed /app.css or /app.js references", p)
		}
		cssMatch := reHashedCSS.FindStringSubmatch(body)
		jsMatch := reHashedJS.FindStringSubmatch(body)
		if len(cssMatch) != 2 || len(jsMatch) != 2 {
			t.Fatalf("GET %s: expected hashed CSS/JS refs in HTML, got css=%v js=%v", p, cssMatch, jsMatch)
		}
		cssPath, jsPath = cssMatch[1], jsMatch[1]
	}

	// Verify hashed assets match embedded files and carry immutable cache headers + ETag.
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	wantCSS, _ := fs.ReadFile(sub, "app.css")
	wantJS, _ := fs.ReadFile(sub, "app.js")

	cases := []struct {
		url      string
		wantCT   string
		wantBody []byte
	}{
		{cssPath, "text/css; charset=utf-8", wantCSS},
		{jsPath, "text/javascript; charset=utf-8", wantJS},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", tc.url, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != tc.wantCT {
			t.Fatalf("GET %s: expected Content-Type %q, got %q", tc.url, tc.wantCT, got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("GET %s: expected immutable Cache-Control, got %q", tc.url, got)
		}
		etag := rec.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s: expected non-empty ETag", tc.url)
		}
		if !bytes.Equal(rec.Body.Bytes(), tc.wantBody) {
			t.Fatalf("GET %s: body mismatch (got %d bytes, want %d)", tc.url, rec.Body.Len(), len(tc.wantBody))
		}

		// Conditional request with exact ETag -> 304 Not Modified.
		condReq := httptest.NewRequest(http.MethodGet, tc.url, nil)
		condReq.Header.Set("If-None-Match", etag)
		condRec := httptest.NewRecorder()
		h.ServeHTTP(condRec, condReq)
		if condRec.Code != http.StatusNotModified || condRec.Body.Len() != 0 {
			t.Fatalf("If-None-Match %s: expected 304 empty body, got %d (%d bytes)", tc.url, condRec.Code, condRec.Body.Len())
		}

		// Conditional request with weak ETag -> 304 Not Modified.
		weakReq := httptest.NewRequest(http.MethodGet, tc.url, nil)
		weakReq.Header.Set("If-None-Match", "W/"+etag)
		weakRec := httptest.NewRecorder()
		h.ServeHTTP(weakRec, weakReq)
		if weakRec.Code != http.StatusNotModified {
			t.Fatalf("weak If-None-Match %s: expected 304, got %d", tc.url, weakRec.Code)
		}

		// HEAD request returns headers with empty body.
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, tc.url, nil))
		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
			t.Fatalf("HEAD %s: expected 200 empty body, got %d (%d bytes)", tc.url, headRec.Code, headRec.Body.Len())
		}
	}

	// Non-GET/HEAD methods are rejected.
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/", nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /: expected 405, got %d", postRec.Code)
	}
}

func TestLegacyPathsAndUnknownPathsAreNonCacheable(t *testing.T) {
	h := NewHandler()

	for _, p := range []string{"/app.css", "/app.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", p, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s: expected Cache-Control no-store, got %q", p, got)
		}
		if got := rec.Header().Get("CDN-Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s: expected CDN-Cache-Control no-store, got %q", p, got)
		}
		if rec.Header().Get("ETag") == "" {
			t.Fatalf("GET %s: expected ETag", p)
		}
	}

	for _, p := range []string{"/assets/app.000000000000.css", "/assets/app.deadbeefcafe.js", "/missing.txt"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404, got %d", p, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s 404: expected Cache-Control no-store, got %q", p, got)
		}
	}
}

func TestCacheBustingAcrossReleasesWithStickyCache(t *testing.T) {
	// Simulate an aggressive browser/CDN cache that caches every response lacking "no-store"
	// (including legacy cb1a48e-style /app.css and /app.js with no Cache-Control header).
	type cachedEntry struct {
		body []byte
	}
	cache := map[string]cachedEntry{}

	var origin http.Handler
	fetchViaCache := func(path string) (int, string, bool) {
		if entry, hit := cache[path]; hit {
			return http.StatusOK, string(entry.body), true
		}
		rec := httptest.NewRecorder()
		origin.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		res := rec.Result()
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		cc := strings.ToLower(res.Header.Get("Cache-Control"))
		if res.StatusCode == http.StatusOK && !strings.Contains(cc, "no-store") {
			cache[path] = cachedEntry{body: body}
		}
		return res.StatusCode, string(body), false
	}

	// Phase 1: Legacy release (like cb1a48e) with unhashed /app.css, /app.js and no Cache-Control on assets.
	origin = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(`<link rel="stylesheet" href="/app.css"><script src="/app.js"></script>`))
		case "/app.css":
			w.Header().Set("Content-Type", "text/css")
			_, _ = w.Write([]byte(`/* legacy-css-v0 */`))
		case "/app.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write([]byte(`/* legacy-js-v0 */`))
		default:
			http.NotFound(w, r)
		}
	})

	_, html0, _ := fetchViaCache("/")
	if !strings.Contains(html0, `href="/app.css"`) {
		t.Fatalf("unexpected legacy html: %s", html0)
	}
	_, css0, _ := fetchViaCache("/app.css")
	_, js0, _ := fetchViaCache("/app.js")
	if css0 != "/* legacy-css-v0 */" || js0 != "/* legacy-js-v0 */" {
		t.Fatalf("unexpected legacy assets: %q %q", css0, js0)
	}
	if _, _, hit := fetchViaCache("/app.css"); !hit {
		t.Fatalf("expected legacy /app.css to be stuck in cache")
	}

	// Phase 2: Upgrade origin to v1 using newHandlerFromFS.
	origin = newHandlerFromFS(fstest.MapFS{
		"index.html": {Data: []byte(`<link rel="stylesheet" href="/app.css" /><script src="/app.js"></script>`)},
		"app.css":    {Data: []byte(`.auth-shell { display: grid; } /* v1 */`)},
		"app.js":     {Data: []byte(`console.log("v1");`)},
	})

	code, html1, hit := fetchViaCache("/")
	if code != http.StatusOK || hit {
		t.Fatalf("expected fresh HTML on reload, got code=%d hit=%v", code, hit)
	}
	cssURL1 := reHashedCSS.FindStringSubmatch(html1)[1]
	jsURL1 := reHashedJS.FindStringSubmatch(html1)[1]
	_, css1, hitCSS1 := fetchViaCache(cssURL1)
	_, js1, hitJS1 := fetchViaCache(jsURL1)
	if hitCSS1 || hitJS1 {
		t.Fatalf("expected cache miss for new hashed v1 assets")
	}
	if !strings.Contains(css1, "/* v1 */") || !strings.Contains(js1, `"v1"`) {
		t.Fatalf("expected v1 assets, got css=%q js=%q", css1, js1)
	}
	// Repeat request hits cache for immutable v1 assets.
	if _, _, hitAgain := fetchViaCache(cssURL1); !hitAgain {
		t.Fatalf("expected immutable v1 CSS to be cached")
	}

	// Phase 3: Upgrade origin to v2 with modified CSS and JS.
	origin = newHandlerFromFS(fstest.MapFS{
		"index.html": {Data: []byte(`<link rel="stylesheet" href="/app.css" /><script src="/app.js"></script>`)},
		"app.css":    {Data: []byte(`.auth-shell { display: flex; } /* v2 */`)},
		"app.js":     {Data: []byte(`console.log("v2");`)},
	})

	_, html2, hit2 := fetchViaCache("/")
	if hit2 {
		t.Fatalf("expected fresh HTML for v2")
	}
	cssURL2 := reHashedCSS.FindStringSubmatch(html2)[1]
	jsURL2 := reHashedJS.FindStringSubmatch(html2)[1]
	if cssURL2 == cssURL1 || jsURL2 == jsURL1 {
		t.Fatalf("expected content hashes to change between v1 and v2: css %s==%s, js %s==%s", cssURL1, cssURL2, jsURL1, jsURL2)
	}
	_, css2, hitCSS2 := fetchViaCache(cssURL2)
	_, js2, hitJS2 := fetchViaCache(jsURL2)
	if hitCSS2 || hitJS2 {
		t.Fatalf("expected cache miss for new hashed v2 assets")
	}
	if !strings.Contains(css2, "/* v2 */") || !strings.Contains(js2, `"v2"`) {
		t.Fatalf("expected v2 assets, got css=%q js=%q", css2, js2)
	}

	// Old v1 hashed URL now returns 404 directly from origin.
	staleRec := httptest.NewRecorder()
	origin.ServeHTTP(staleRec, httptest.NewRequest(http.MethodGet, cssURL1, nil))
	if staleRec.Code != http.StatusNotFound {
		t.Fatalf("expected stale hashed URL %s -> 404, got %d", cssURL1, staleRec.Code)
	}
}
