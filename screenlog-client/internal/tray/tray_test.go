package tray

import "testing"

func TestFormatStatusText(t *testing.T) {
	cases := []struct {
		name string
		st   State
		want string
	}{
		{"custom", State{StatusText: "自定义"}, "自定义"},
		{"stopped", State{Running: false}, "状态：未开启录制"},
		{"recording", State{Running: true, Paused: false}, "状态：录制中"},
		{"paused_user", State{Running: true, Paused: true, PauseReason: "user"}, "状态：已暂停（手动）"},
		{"paused_lock", State{Running: true, Paused: true, PauseReason: "lock"}, "状态：已暂停（锁屏）"},
		{"paused_excluded", State{Running: true, Paused: true, PauseReason: "excluded_app"}, "状态：已暂停（隐私应用）"},
		{"paused_other", State{Running: true, Paused: true, PauseReason: "custom_reason"}, "状态：已暂停（custom_reason）"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatStatusText(tc.st); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDispatchAction(t *testing.T) {
	var called []string
	actions := Actions{
		OnTogglePause:     func() { called = append(called, "toggle_pause") },
		OnOpenUI:          func() { called = append(called, "open_ui") },
		OnOpenSettings:    func() { called = append(called, "open_settings") },
		OnToggleAutostart: func() { called = append(called, "toggle_autostart") },
		OnQuit:            func() { called = append(called, "quit") },
	}
	for _, a := range []string{"toggle_pause", "open_ui", "open_settings", "toggle_autostart"} {
		if quit := dispatchAction(a, actions); quit {
			t.Fatalf("unexpected quit for %s", a)
		}
	}
	if quit := dispatchAction("quit", actions); !quit {
		t.Fatal("expected quit=true for quit action")
	}
	if len(called) != 5 {
		t.Fatalf("expected 5 callbacks, got %v", called)
	}

	// Fallback to OnOpenConfig when OnOpenSettings is nil.
	fallbackHit := false
	dispatchAction("open_settings", Actions{OnOpenConfig: func() { fallbackHit = true }})
	if !fallbackHit {
		t.Fatal("expected OnOpenConfig fallback")
	}
}
