// Package update implements signed self-update for packaged ScreenLog builds.
//
// A release publishes update.json (the manifest) and update.json.sig (base64
// Ed25519 signature over the exact manifest bytes). The manifest pins the
// version and the SHA-256 of every package, so verifying one signature
// authenticates the whole release and makes downgrades detectable.
package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Version is stamped by release builds with
// -ldflags "-X screenlog-client/internal/update.Version=x.y.z".
var Version = "0.0.0-dev"

const (
	// AppID guards against a validly signed manifest of another product.
	AppID = "screenlog"
	// ManifestName and SignatureName are the release asset names.
	ManifestName  = "update.json"
	SignatureName = "update.json.sig"

	PlatformDarwin  = "darwin-universal"
	PlatformWindows = "windows-amd64"
)

// Asset is one downloadable update package.
type Asset struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest describes the latest release.
type Manifest struct {
	App     string           `json:"app"`
	Version string           `json:"version"`
	Assets  map[string]Asset `json:"assets"`
}

// Sign returns the base64 signature file content for manifest bytes.
func Sign(priv ed25519.PrivateKey, manifest []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest))
}

// ParseManifest verifies the signature first and only then parses.
func ParseManifest(data, sig []byte, publicKeyB64 string) (Manifest, error) {
	var m Manifest
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKeyB64))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return m, errors.New("update: invalid public key")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), data, raw) {
		return m, ErrBadSignature
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("update: parse manifest: %w", err)
	}
	if m.App != AppID {
		return m, fmt.Errorf("update: manifest is for %q", m.App)
	}
	if _, ok := parseVersion(m.Version); !ok {
		return m, fmt.Errorf("update: invalid manifest version %q", m.Version)
	}
	for name, a := range m.Assets {
		if sum, err := hex.DecodeString(a.SHA256); err != nil || len(sum) != 32 || a.Size <= 0 || a.URL == "" {
			return m, fmt.Errorf("update: invalid asset entry %q", name)
		}
	}
	return m, nil
}

// ErrBadSignature means the manifest is unsigned, tampered with, or signed by
// another key.
var ErrBadSignature = errors.New("update: manifest signature verification failed")

// parseVersion accepts plain MAJOR.MINOR.PATCH release versions only.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// Newer reports whether candidate is a strictly higher release than current.
// Unparsable versions (development builds) are never considered updatable.
func Newer(candidate, current string) bool {
	a, ok1 := parseVersion(candidate)
	b, ok2 := parseVersion(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// IsRelease reports whether this binary was stamped with a release version.
func IsRelease() bool {
	_, ok := parseVersion(Version)
	return ok
}
