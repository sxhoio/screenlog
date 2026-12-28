//go:build darwin

package autostart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinManagerEnableDisable(t *testing.T) {
	dir := t.TempDir()
	plist := filepath.Join(dir, "Library", "LaunchAgents", "com.screenlog.test.plist")
	mgr := NewDarwinManager("com.screenlog.test", plist)

	if !mgr.Supported() {
		t.Fatal("expected darwin autostart to be supported")
	}
	en, err := mgr.Enabled()
	if err != nil || en {
		t.Fatalf("expected initially disabled, got enabled=%v err=%v", en, err)
	}

	if err := mgr.SetEnabled(true, "/Applications/ScreenLog & Co/screenlog-client", []string{"run", "--data-dir", "/tmp/a<b"}); err != nil {
		t.Fatalf("enable failed: %v", err)
	}
	en, err = mgr.Enabled()
	if err != nil || !en {
		t.Fatalf("expected enabled, got enabled=%v err=%v", en, err)
	}
	raw, err := os.ReadFile(plist)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	content := string(raw)
	for _, want := range []string{
		"<string>com.screenlog.test</string>",
		"ScreenLog &amp; Co/screenlog-client",
		"/tmp/a&lt;b",
		"<key>RunAtLoad</key>",
		"<true/>",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("plist missing %q:\n%s", want, content)
		}
	}

	if err := mgr.SetEnabled(false, "", nil); err != nil {
		t.Fatalf("disable failed: %v", err)
	}
	en, err = mgr.Enabled()
	if err != nil || en {
		t.Fatalf("expected disabled after remove, got enabled=%v err=%v", en, err)
	}
	// Removing again should be idempotent.
	if err := mgr.SetEnabled(false, "", nil); err != nil {
		t.Fatalf("second disable should be idempotent: %v", err)
	}
}
