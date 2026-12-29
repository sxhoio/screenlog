//go:build !darwin

package capture

import (
	"context"
	"errors"
	"runtime"
)

// PermissionStatus mirrors the macOS permission status on non-darwin platforms.
type PermissionStatus struct {
	ScreenRecordingGranted bool   `json:"screen_recording_granted"`
	ScreenLocked           bool   `json:"screen_locked"`
	FrontmostApp           string `json:"frontmost_app"`
	BundleID               string `json:"bundle_id"`
	WindowTitle            string `json:"window_title"`
	MacOSVersion           string `json:"macos_version"`
}

// CheckScreenPermission returns an unsupported error outside macOS.
func CheckScreenPermission(_ context.Context, _ string) (PermissionStatus, error) {
	return PermissionStatus{}, errors.New("screen capture helper is only implemented on darwin (current: " + runtime.GOOS + ")")
}

// FindDarwinHelper reports that there is no macOS helper on this platform.
func FindDarwinHelper(string) (string, error) {
	return "", errors.New("screen capture helper is only implemented on darwin (current: " + runtime.GOOS + ")")
}
