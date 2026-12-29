package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testManifest(t *testing.T, version string, asset Asset) ([]byte, []byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(Manifest{App: AppID, Version: version, Assets: map[string]Asset{PlatformDarwin: asset}})
	if err != nil {
		t.Fatal(err)
	}
	return data, []byte(Sign(priv, data)), base64.StdEncoding.EncodeToString(pub)
}

var sample = Asset{URL: "p.zip", SHA256: hex.EncodeToString(make([]byte, 32)), Size: 1}

func TestParseManifestSignature(t *testing.T) {
	data, sig, key := testManifest(t, "1.2.3", sample)
	if _, err := ParseManifest(data, sig, key); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	tampered := bytes.Replace(data, []byte("1.2.3"), []byte("9.2.3"), 1)
	_, _, otherKey := testManifest(t, "1.2.3", sample)
	for name, c := range map[string]struct {
		data, sig []byte
		key       string
	}{
		"tampered": {tampered, sig, key},
		"unsigned": {data, nil, key},
		"garbage":  {data, []byte("AAAA"), key},
		"foreign":  {data, sig, otherKey},
		"embedded": {data, sig, releasePublicKey},
	} {
		if _, err := ParseManifest(c.data, c.sig, c.key); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: got %v, want ErrBadSignature", name, err)
		}
	}
}

func TestNewerNeverDowngrades(t *testing.T) {
	for _, c := range []struct {
		candidate, current string
		want               bool
	}{
		{"0.1.1", "0.1.0", true},
		{"0.10.0", "0.9.9", true},
		{"1.0.0", "0.9.9", true},
		{"0.1.0", "0.1.0", false},
		{"0.1.0", "0.1.1", false},
		{"0.9.9", "1.0.0", false},
		{"1.0.0", "0.0.0-dev", false},
		{"1.0.0-rc1", "0.1.0", false},
		{"v1.0.0", "0.1.0", false},
	} {
		if got := Newer(c.candidate, c.current); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.candidate, c.current, got, c.want)
		}
	}
}

func TestDownloadRejectsTamperedPackage(t *testing.T) {
	payload := []byte("package contents")
	sum := sha256.Sum256(payload)
	served := payload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(served) }))
	defer srv.Close()
	c := &Client{FeedURL: srv.URL + "/update.json"}
	asset := Asset{URL: "p.zip", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(payload))}
	dest := filepath.Join(t.TempDir(), "p.zip")

	if err := c.Download(context.Background(), asset, dest); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"flipped":   []byte("package contentz"),
		"truncated": payload[:4],
		"appended":  append(append([]byte{}, payload...), 'x'),
	} {
		served = body
		if err := c.Download(context.Background(), asset, dest); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("%s: rejected package left on disk", name)
		}
	}
	served = payload
	c.RequireHTTPS = true
	if err := c.Download(context.Background(), asset, dest); err == nil {
		t.Error("plain HTTP accepted by a release client")
	}
}

func TestExtractRejectsTraversal(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "evil.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("../escape")
	_, _ = w.Write([]byte("x"))
	_ = zw.Close()
	_ = f.Close()
	if err := extractZip(archive, filepath.Join(t.TempDir(), "out")); err == nil {
		t.Fatal("path traversal accepted")
	}
}

// watchdogFixture lays out an installed 1.0.0 and a staged 1.0.1.
func watchdogFixture(t *testing.T) (data string, in Install, plan Plan) {
	t.Helper()
	root := t.TempDir()
	data = filepath.Join(root, "data")
	in = Install{Target: filepath.Join(root, "app"), Platform: PlatformWindows}
	staged := filepath.Join(in.workDir(), "new", "app")
	if err := os.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{in.Target: "1.0.0", staged: "1.0.1"} {
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// PID 1<<30 is never a live process.
	plan = Plan{Install: in, Staged: staged, From: "1.0.0", To: "1.0.1", ParentPID: 1 << 30, UserPaused: true, Created: time.Now()}
	if err := writeJSONFile(planPath(data), plan); err != nil {
		t.Fatal(err)
	}
	return data, in, plan
}

var fast = watchdogTimeouts{parent: time.Second, start: 500 * time.Millisecond, ready: time.Second}

func installed(t *testing.T, in Install) string {
	t.Helper()
	b, err := os.ReadFile(in.Target)
	if err != nil {
		t.Fatalf("no install left: %v", err)
	}
	return string(b)
}

func TestWatchdogKeepsWorkingUpdate(t *testing.T) {
	data, in, _ := watchdogFixture(t)
	err := runWatchdog(data, func(Install, []string) error {
		return writeJSONFile(healthPath(data), health{PID: os.Getpid(), Version: "1.0.1", Ready: true})
	}, fast)
	if err != nil {
		t.Fatal(err)
	}
	if got := installed(t, in); got != "1.0.1" {
		t.Fatalf("installed %q", got)
	}
	if _, err := os.Stat(in.workDir()); !os.IsNotExist(err) {
		t.Error("old version not cleaned up after success")
	}
	if r, ok := LastResult(data); !ok || !r.OK {
		t.Errorf("result = %+v", r)
	}
}

func TestWatchdogRollsBack(t *testing.T) {
	for name, newVersion := range map[string]func(data string) error{
		"cannot start": func(string) error { return errors.New("exec format error") },
		"never starts": func(string) error { return nil },
		"crashes": func(data string) error {
			return writeJSONFile(healthPath(data), health{PID: 1 << 30, Version: "1.0.1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			data, in, _ := watchdogFixture(t)
			var starts []string
			err := runWatchdog(data, func(Install, []string) error {
				starts = append(starts, installed(t, in))
				if len(starts) == 1 {
					return newVersion(data)
				}
				return nil
			}, fast)
			if err == nil {
				t.Fatal("expected failure")
			}
			if got := installed(t, in); got != "1.0.0" {
				t.Fatalf("installed %q after rollback", got)
			}
			if len(starts) != 2 || starts[1] != "1.0.0" {
				t.Fatalf("starts = %v", starts)
			}
			if r, ok := LastResult(data); !ok || r.OK || r.Version != "1.0.1" {
				t.Errorf("result = %+v", r)
			}
			var p Plan
			if err := readJSONFile(planPath(data), &p); err != nil || !p.UserPaused || p.To != "1.0.0" {
				t.Errorf("paused state not handed back to the old version: %+v %v", p, err)
			}
		})
	}
}

func TestStartupRestoresPause(t *testing.T) {
	data, _, plan := watchdogFixture(t)
	old := Version
	defer func() { Version = old }()

	Version = "1.0.1"
	s := BeginStartup(data)
	if !s.Updating || !s.UserPaused {
		t.Fatalf("startup = %+v", s)
	}
	s.Ready()
	var h health
	if err := readJSONFile(healthPath(data), &h); err != nil || !h.Ready {
		t.Fatalf("health = %+v %v", h, err)
	}

	plan.Created = time.Now().Add(-time.Hour)
	if err := writeJSONFile(planPath(data), plan); err != nil {
		t.Fatal(err)
	}
	if s := BeginStartup(data); s.Updating || !s.UserPaused {
		t.Fatalf("stale plan: %+v", s)
	}
	if s := BeginStartup(data); s.UserPaused {
		t.Fatal("stale plan applied twice")
	}
}
