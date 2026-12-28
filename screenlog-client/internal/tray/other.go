//go:build !darwin

package tray

import (
	"context"
	"errors"
)

// ErrUnsupported is returned when a native tray is unavailable on this OS.
var ErrUnsupported = errors.New("native tray is only implemented for macOS (Windows Shell_NotifyIconW is unverified)")

type stubController struct{}

// NewController returns a stub controller on non-macOS platforms.
func NewController(_ string) Controller { return &stubController{} }

func (s *stubController) Run(context.Context, Actions) error { return ErrUnsupported }
func (s *stubController) SetPaused(bool, string)             {}
func (s *stubController) SetState(State)                     {}
