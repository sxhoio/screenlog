package webui

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
)

//go:embed static/*
var staticFS embed.FS

type staticAsset struct {
	relPath     string
	hashedPath  string
	contentType string
	etag        string
	data        []byte
}

// NewHandler serves the minimalist static Web timeline & search UI shell.
// It contains zero private data; all data requests go through Bearer-protected /v1/*.
//
// HTML responses ("/" and "/index.html") are served with Cache-Control: no-store
// and rewrite static asset references (e.g. /app.css, /app.js) to content-hashed
// immutable URLs (/assets/app.<hash>.css, /assets/app.<hash>.js) so a normal reload
// after deployment never pairs new HTML with stale browser or CDN assets.
func NewHandler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return http.NotFoundHandler()
	}
	return newHandlerFromFS(sub)
}

func newHandlerFromFS(sub fs.FS) http.Handler {
	rawIndex, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "ui asset missing", http.StatusInternalServerError)
		})
	}

	var relPaths []string
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || p == "." || p == "index.html" {
			return nil
		}
		relPaths = append(relPaths, p)
		return nil
	})
	sort.Strings(relPaths)

	hashedAssets := make(map[string]staticAsset, len(relPaths))
	legacyAssets := make(map[string]staticAsset, len(relPaths))
	replacements := make([]string, 0, len(relPaths)*4)

	for _, rel := range relPaths {
		data, readErr := fs.ReadFile(sub, rel)
		if readErr != nil {
			continue
		}
		sum := sha256.Sum256(data)
		fullHex := hex.EncodeToString(sum[:])
		shortHash := fullHex[:12]
		asset := staticAsset{
			relPath:     rel,
			hashedPath:  "/assets/" + insertContentHash(rel, shortHash),
			contentType: detectAssetContentType(rel, data),
			etag:        fmt.Sprintf("\"%s\"", fullHex[:16]),
			data:        data,
		}
		hashedAssets[asset.hashedPath] = asset
		legacyPath := "/" + rel
		legacyAssets[legacyPath] = asset

		replacements = append(replacements,
			`href="`+legacyPath+`"`, `href="`+asset.hashedPath+`"`,
			`src="`+legacyPath+`"`, `src="`+asset.hashedPath+`"`,
			`href='`+legacyPath+`'`, `href='`+asset.hashedPath+`'`,
			`src='`+legacyPath+`'`, `src='`+asset.hashedPath+`'`,
		)
	}

	indexHTML := []byte(strings.NewReplacer(replacements...).Replace(string(rawIndex)))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("CDN-Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Length", strconv.Itoa(len(indexHTML)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(indexHTML)
			return
		}

		if asset, ok := hashedAssets[r.URL.Path]; ok {
			serveAsset(w, r, asset, "public, max-age=31536000, immutable", false)
			return
		}

		if asset, ok := legacyAssets[r.URL.Path]; ok {
			serveAsset(w, r, asset, "no-store", true)
			return
		}

		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("CDN-Cache-Control", "no-store")
		http.NotFound(w, r)
	})
}

func serveAsset(w http.ResponseWriter, r *http.Request, asset staticAsset, cacheControl string, noCDN bool) {
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", cacheControl)
	if noCDN {
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("CDN-Cache-Control", "no-store")
	}
	w.Header().Set("ETag", asset.etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if etagMatches(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(asset.data)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(asset.data)
}

func insertContentHash(relPath, hash string) string {
	ext := path.Ext(relPath)
	if ext == "" {
		return relPath + "." + hash
	}
	return strings.TrimSuffix(relPath, ext) + "." + hash + ext
}

func detectAssetContentType(relPath string, data []byte) string {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	}
	if ct := mime.TypeByExtension(path.Ext(relPath)); ct != "" {
		return ct
	}
	return http.DetectContentType(data)
}

func etagMatches(headerVal, etag string) bool {
	if headerVal == "" {
		return false
	}
	for _, part := range strings.Split(headerVal, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" {
			return true
		}
		cand = strings.TrimPrefix(cand, "W/")
		if cand == etag {
			return true
		}
	}
	return false
}
