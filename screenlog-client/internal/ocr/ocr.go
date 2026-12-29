package ocr

import (
	"context"
	"fmt"
	"image"
	"os"
	"strings"

	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
)

// Result holds structured OCR output for one pre-compression frame.
type Result struct {
	Engine       string
	FullText     string
	Blocks       []contracts.OCRBlock
	DetectedLang string
	LatencyMS    int64
}

// Engine defines a pluggable OCR backend (local macOS Vision, Windows.Media.Ocr,
// ONNX PP-OCRv5, or optional cloud_relay server worker).
type Engine interface {
	Name() string
	Recognize(ctx context.Context, img image.Image, languages []string) (Result, error)
	Close() error
}

// NewEngine constructs the configured OCR engine. Local engines operate fully
// offline; cloud_relay delegates recognition to the user's self-hosted server.
func NewEngine(cfg config.Config) (Engine, error) {
	switch cfg.OCRMode {
	case "", config.OCRLocalVision:
		return NewVisionEngine(VisionConfig{
			HelperPath: cfg.HelperPath,
			AutoDetect: cfg.OCRAutoDetectLang,
			Level:      "accurate",
			TempDir:    cfg.StagingDir(),
		})
	case config.OCRCloudRelay:
		tokenEnv := strings.TrimSpace(cfg.ServerTokenEnv)
		if tokenEnv == "" {
			tokenEnv = "SCREENLOG_SERVER_TOKEN"
		}
		token := strings.TrimSpace(os.Getenv(tokenEnv))
		return NewCloudRelayEngine(CloudRelayConfig{
			ServerURL: cfg.ServerURL,
			Token:     token,
			DeviceID:  cfg.DeviceID,
			SyncIndex: cfg.ServerSyncIndex,
		})
	case config.OCRLocalWindows:
		return nil, fmt.Errorf("ocr_mode %q (Windows.Media.Ocr) is not implemented on this build", cfg.OCRMode)
	case config.OCRLocalONNX:
		return nil, fmt.Errorf("ocr_mode %q (PP-OCRv5 ONNX) requires an external ONNX runtime & model bundle (not bundled)", cfg.OCRMode)
	default:
		return nil, fmt.Errorf("unsupported ocr_mode %q", cfg.OCRMode)
	}
}
