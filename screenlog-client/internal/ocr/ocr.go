package ocr

import (
	"context"
	"image"

	"screenlog-client/internal/contracts"
)

// Result holds structured OCR output for one pre-compression frame.
type Result struct {
	Engine    string
	FullText  string
	Blocks    []contracts.OCRBlock
	LatencyMS int64
}

// Engine defines a pluggable OCR backend (local macOS Vision, Windows.Media.Ocr,
// ONNX PP-OCRv5, or optional cloud_relay server worker).
type Engine interface {
	Name() string
	Recognize(ctx context.Context, img image.Image, languages []string) (Result, error)
	Close() error
}
