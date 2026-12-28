package capture

import (
	"image/color"
	"testing"

	"screenlog-client/internal/contracts"
)

func TestDeduplicator(t *testing.T) {
	d := NewDeduplicator(4)
	g1 := gradientImage(false)
	g2 := gradientImage(true)

	if _, keep, _ := d.Check(g1); !keep {
		t.Fatal("first frame must be retained")
	}
	if _, keep, _ := d.Check(g1); keep {
		t.Fatal("duplicate frame must be skipped")
	}
	if _, keep, _ := d.Check(g2); !keep {
		t.Fatal("changed frame must be retained")
	}
	if d.Retained != 2 || d.Skipped != 1 {
		t.Fatalf("unexpected counts retained=%d skipped=%d", d.Retained, d.Skipped)
	}
	d.Reset()
	if _, keep, _ := d.Check(g2); !keep {
		t.Fatal("first frame after reset must be retained")
	}
	_ = solidImage(color.RGBA{})
}

func TestAppFilter(t *testing.T) {
	f := NewAppFilter(
		[]string{"1Password", "Bitwarden", "Keychain Access"},
		[]string{"com.1password.1password", "com.apple.Passwords"},
	)
	if !f.IsExcluded("1password", "") {
		t.Fatal("expected case-insensitive app name match")
	}
	if !f.IsExcluded("Unknown", "com.1password.1password.helper") {
		t.Fatal("expected bundle ID prefix match")
	}
	if !f.IsExcluded("Something", "com.apple.passwords") {
		t.Fatal("expected case-insensitive bundle ID match")
	}
	if f.IsExcluded("Visual Studio Code", "com.microsoft.VSCode") {
		t.Fatal("did not expect VS Code to be excluded")
	}
	f.Update([]string{"SecretApp"}, nil)
	if f.IsExcluded("1Password", "") {
		t.Fatal("expected updated filter to remove old entries")
	}
	if !f.IsExcluded("SecretApp", "") {
		t.Fatal("expected updated filter to include new entries")
	}
}

func TestPauseStatePriority(t *testing.T) {
	p := NewPauseState()
	if p.IsPaused() {
		t.Fatal("expected initial state active")
	}
	changed, paused, eff := p.Set(contracts.PauseExcluded, true)
	if !changed || !paused || eff != contracts.PauseExcluded {
		t.Fatalf("unexpected: changed=%v paused=%v eff=%q", changed, paused, eff)
	}
	// Higher priority lock overrides excluded_app.
	changed, paused, eff = p.Set(contracts.PauseLock, true)
	if !changed || !paused || eff != contracts.PauseLock {
		t.Fatalf("unexpected: changed=%v paused=%v eff=%q", changed, paused, eff)
	}
	// Lower priority user override test.
	changed, paused, eff = p.Set(contracts.PauseUser, true)
	if !changed || !paused || eff != contracts.PauseUser {
		t.Fatalf("unexpected: changed=%v paused=%v eff=%q", changed, paused, eff)
	}
	// Unlocking must NOT resume while user pause is active.
	changed, paused, eff = p.Set(contracts.PauseLock, false)
	if changed || !paused || eff != contracts.PauseUser {
		t.Fatalf("expected user pause to remain effective, got changed=%v paused=%v eff=%q", changed, paused, eff)
	}
	// Removing user pause falls back to excluded_app.
	changed, paused, eff = p.Set(contracts.PauseUser, false)
	if !changed || !paused || eff != contracts.PauseExcluded {
		t.Fatalf("expected fallback to excluded_app, got changed=%v paused=%v eff=%q", changed, paused, eff)
	}
	// Clearing excluded_app resumes.
	changed, paused, eff = p.Set(contracts.PauseExcluded, false)
	if !changed || paused || eff != contracts.PauseNone {
		t.Fatalf("expected resume, got changed=%v paused=%v eff=%q", changed, paused, eff)
	}
}
