package config

import (
	"os"
	"path/filepath"
	"time"
)

// StorageMode selects where finalized encrypted segments are stored.
type StorageMode string

const (
	StorageLocal  StorageMode = "local"
	StorageS3     StorageMode = "s3"
	StorageGDrive StorageMode = "gdrive"
	StorageRelay  StorageMode = "relay"
)

// OCRMode selects where optical character recognition executes.
type OCRMode string

const (
	OCRLocalVision  OCRMode = "local_vision"
	OCRLocalWindows OCRMode = "local_windows"
	OCRLocalONNX    OCRMode = "local_onnx"
	OCRCloudRelay   OCRMode = "cloud_relay"
)

// Config holds client runtime settings. Secrets and OAuth client IDs are
// loaded from environment or OS keychain, never hard-coded in source.
type Config struct {
	DataDir          string      `json:"data_dir"`
	CaptureFPS       float64     `json:"capture_fps"`
	SegmentSeconds   int         `json:"segment_seconds"`
	MinHammingDist   int         `json:"min_hamming_dist"`
	Codec            string      `json:"codec"` // "hevc_vt" | "svtav1" | "auto"
	Quality          int         `json:"quality"`
	RetentionDays    int         `json:"retention_days"`
	MaxDiskBytes     int64       `json:"max_disk_bytes"`
	OCRMode          OCRMode     `json:"ocr_mode"`
	OCRLanguages     []string    `json:"ocr_languages"`
	ExcludedApps     []string    `json:"excluded_apps"`
	StorageMode      StorageMode `json:"storage_mode"`
	ServerURL        string      `json:"server_url,omitempty"`
	ServerTokenEnv   string      `json:"server_token_env,omitempty"`
	MCPHTTPAddr      string      `json:"mcp_http_addr"` // Must stay 127.0.0.1 loopback.
	WebUIAddr        string      `json:"webui_addr"`    // Must stay 127.0.0.1 loopback.
	S3               S3Config    `json:"s3,omitempty"`
	GDrive           GDriveCfg   `json:"gdrive,omitempty"`
	EncryptionMode   string      `json:"encryption_mode"` // "e2ee" | "relay_ocr_envelope"
	UploadRetryMax   time.Duration
}

// S3Config supports Amazon S3, Cloudflare R2, MinIO, and S3-compatible stores.
type S3Config struct {
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
}

// GDriveCfg stores non-secret Google Drive settings. Users supply their own
// OAuth Desktop App client ID (no credentials are bundled in this repository).
type GDriveCfg struct {
	ClientID string `json:"client_id,omitempty"`
	FolderID string `json:"folder_id,omitempty"`
}

// DefaultConfig returns safe defaults aligned with REQUIREMENTS.md.
func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	dataDir := filepath.Join(home, ".screenlog")
	return Config{
		DataDir:        dataDir,
		CaptureFPS:     1.0,
		SegmentSeconds: 300,
		MinHammingDist: 4,
		Codec:          "auto",
		Quality:        65,
		RetentionDays:  30,
		MaxDiskBytes:   20 * 1024 * 1024 * 1024, // 20 GiB default cap
		OCRMode:        OCRLocalVision,
		OCRLanguages:   []string{"zh-Hans", "zh-Hant", "en-US", "ja-JP", "ko-KR"},
		ExcludedApps: []string{
			"1Password",
			"Bitwarden",
			"KeePassXC",
			"Keychain Access",
			"Passwords",
			"LastPass",
			"Dashlane",
		},
		StorageMode:    StorageLocal,
		MCPHTTPAddr:    "127.0.0.1:47890",
		WebUIAddr:      "127.0.0.1:47891",
		EncryptionMode: "e2ee",
		UploadRetryMax: 5 * time.Minute,
	}
}
