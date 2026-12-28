package ocr

import (
	"context"

	"screenlog-server/internal/contracts"
)

// Job represents one frame submitted for optional server-side OCR.
type Job struct {
	JobID     string
	FrameID   string
	ImageData []byte
	ImageMIME string
	Languages []string
}

// Result holds structured server OCR output.
type Result struct {
	Engine    string
	FullText  string
	Blocks    []contracts.OCRBlock
	LatencyMS int64
}

// Worker abstracts server-side OCR execution (e.g., PP-OCRv5 ONNX worker).
type Worker interface {
	Name() string
	Process(ctx context.Context, job Job) (Result, error)
}
