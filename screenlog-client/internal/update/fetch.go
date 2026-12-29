package update

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxManifestBytes = 1 << 20
	maxPackageBytes  = 1 << 30
)

// Client fetches signed releases from one feed.
type Client struct {
	FeedURL      string
	PublicKey    string
	RequireHTTPS bool
	HTTP         *http.Client
}

// NewClient returns a client for the feed compiled into this binary.
func NewClient() *Client {
	feed, key, secure := feedSource()
	return &Client{FeedURL: feed, PublicKey: key, RequireHTTPS: secure}
}

func (c *Client) get(ctx context.Context, rawURL string) (*http.Response, error) {
	hc := http.Client{Timeout: 15 * time.Minute}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	secure := c.RequireHTTPS
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if secure && req.URL.Scheme != "https" {
			return errors.New("update: refusing non-HTTPS redirect")
		}
		if len(via) >= 10 {
			return errors.New("update: too many redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if secure && req.URL.Scheme != "https" {
		return nil, fmt.Errorf("update: refusing non-HTTPS URL %s", rawURL)
	}
	req.Header.Set("User-Agent", "screenlog-updater")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("update: %s returned %s", rawURL, resp.Status)
	}
	return resp, nil
}

func (c *Client) getSmall(ctx context.Context, rawURL string) ([]byte, error) {
	resp, err := c.get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes {
		return nil, errors.New("update: manifest too large")
	}
	return data, nil
}

// Latest downloads and verifies the current manifest.
func (c *Client) Latest(ctx context.Context) (Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	data, err := c.getSmall(ctx, c.FeedURL)
	if err != nil {
		return Manifest{}, err
	}
	sig, err := c.getSmall(ctx, c.FeedURL+".sig")
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	return ParseManifest(data, sig, c.PublicKey)
}

// Download saves the asset to dest and checks its size and SHA-256 against the
// signed manifest. dest is removed on any failure.
func (c *Client) Download(ctx context.Context, a Asset, dest string) (err error) {
	base, err := url.Parse(c.FeedURL)
	if err != nil {
		return err
	}
	ref, err := url.Parse(a.URL)
	if err != nil {
		return err
	}
	if a.Size > maxPackageBytes {
		return errors.New("update: package too large")
	}
	resp, err := c.get(ctx, base.ResolveReference(ref).String())
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(dest)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, a.Size+1))
	if err != nil {
		return err
	}
	if n != a.Size {
		return fmt.Errorf("update: package size mismatch (got %d, want %d)", n, a.Size)
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), a.SHA256) {
		return errors.New("update: package SHA-256 mismatch")
	}
	return nil
}

// extractZip unpacks a verified package into dir, rejecting path traversal and
// symlinks (ScreenLog packages contain neither).
func extractZip(archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	var total uint64
	for _, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("update: unsafe path in package: %q", f.Name)
		}
		target := filepath.Join(dir, name)
		mode := f.Mode()
		if mode.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("update: unsupported entry in package: %q", f.Name)
		}
		total += f.UncompressedSize64
		if total > maxPackageBytes {
			return errors.New("update: package expands too large")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := extractFile(f, target, mode.Perm()|0o600); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(f *zip.File, target string, perm os.FileMode) error {
	src, err := f.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}
