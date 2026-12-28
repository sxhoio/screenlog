//go:build !darwin

package autostart

import "errors"

// ErrUnsupported is returned on platforms where launch-at-login is not yet implemented.
var ErrUnsupported = errors.New("autostart is only implemented for macOS (Windows Run registry is unverified)")

type stubManager struct{}

func newPlatformManager() Manager { return stubManager{} }

func (stubManager) Supported() bool             { return false }
func (stubManager) Enabled() (bool, error)      { return false, nil }
func (stubManager) SetEnabled(bool, string, []string) error { return ErrUnsupported }
func (stubManager) Path() string                { return "" }
