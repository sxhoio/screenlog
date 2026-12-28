package tray

import "context"

// Actions maps user clicks in the menu bar / system tray icon.
type Actions struct {
	OnTogglePause func()
	OnOpenUI      func()
	OnOpenConfig  func()
	OnQuit        func()
}

// Controller manages the native macOS menu bar or Windows system tray icon.
type Controller interface {
	Run(ctx context.Context, actions Actions) error
	SetPaused(paused bool, reason string)
}
