//go:build !darwin

package ocr

import (
	"context"
	"errors"
	"image"
	"runtime"
)

// VisionConfig configures the macOS Vision OCR daemon (unsupported on non-darwin).
type VisionConfig struct {
	HelperPath string
	Level      string
	AutoDetect bool
	TempDir    string
}

type unsupportedEngine struct {
	name string
}

// NewVisionEngine returns an unsupported-platform error on non-darwin OSes.
func NewVisionEngine(_ VisionConfig) (Engine, error) {
	return nil, errors.New("apple vision ocr is only available on darwin, not " + runtime.GOOS)
}

func (u *unsupportedEngine) Name() string { return u.name }
func (u *unsupportedEngine) Recognize(_ context.Context, _ image.Image, _ []string) (Result, error) {
	return Result{}, errors.New("ocr engine unsupported on " + runtime.GOOS)
}
func (u *unsupportedEngine) Close() error { return nil }
