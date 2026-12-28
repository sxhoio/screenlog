//go:build !darwin

package main

import (
	"errors"
	"runtime"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/config"
	"screenlog-client/internal/recorder"
)

func buildCaptureEngine(_ config.Config, _ **recorder.Recorder) (capture.Engine, error) {
	return nil, errors.New("live screen capture is not yet implemented on " + runtime.GOOS)
}
