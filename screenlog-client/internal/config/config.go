package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	DataDir            string  `json:"data_dir"`
	DeviceID           string  `json:"device_id,omitempty"`
	DisplayID          int     `json:"display_id"`
	CaptureFPS         float64 `json:"capture_fps"`
	SegmentSeconds     int     `json:"segment_seconds"`
	MaxSegmentFrames   int     `json:"max_segment_frames"`
	FragmentSeconds    int     `json:"fragment_seconds"`
	MinHammingDist     int     `json:"min_hamming_dist"`
	Codec              string  `json:"codec"` // "hevc_vt" | "svtav1" | "auto"
	Quality            int     `json:"quality"`
	RetentionDays      int     `json:"retention_days"`
	MaxDiskBytes       int64   `json:"max_disk_bytes"`
	MinFreeDiskBytes   int64   `json:"min_free_disk_bytes"`
	EncryptLocal       bool    `json:"encrypt_local"`
	FFmpegPath         string  `json:"ffmpeg_path,omitempty"`
	HelperPath         string  `json:"helper_path,omitempty"`
	OCRMode            OCRMode `json:"ocr_mode"`
	OCREnabled         bool    `json:"ocr_enabled"`
	OCRAutoDetectLang  bool    `json:"ocr_auto_detect_lang"`
	OCRWorkers         int     `json:"ocr_workers"`
	OCRQueueSize       int     `json:"ocr_queue_size"`
	OCRMergeDuplicates bool    `json:"ocr_merge_duplicates"`
	// AutoUpdate lets packaged builds install signed releases on their own.
	AutoUpdate          bool        `json:"auto_update"`
	OCRLanguages        []string    `json:"ocr_languages"`
	ExcludedApps        []string    `json:"excluded_apps"`
	ExcludedBundleIDs   []string    `json:"excluded_bundle_ids,omitempty"`
	StorageMode         StorageMode `json:"storage_mode"`
	LocalBackupDir      string      `json:"local_backup_dir,omitempty"`
	KeyID               string      `json:"key_id,omitempty"`
	ServerURL           string      `json:"server_url,omitempty"`
	ServerTokenEnv      string      `json:"server_token_env,omitempty"`
	ServerSyncIndex     bool        `json:"server_sync_index"` // default false: plaintext OCR stays local unless explicitly enabled
	ServerPartSizeBytes int64       `json:"server_part_size_bytes,omitempty"`
	MCPHTTPAddr         string      `json:"mcp_http_addr"` // Must stay 127.0.0.1 loopback.
	WebUIAddr           string      `json:"webui_addr"`    // Must stay 127.0.0.1 loopback.
	S3                  S3Config    `json:"s3,omitempty"`
	GDrive              GDriveCfg   `json:"gdrive,omitempty"`
	EncryptionMode      string      `json:"encryption_mode"` // "e2ee" | "relay_ocr_envelope"
	UploadRetryMax      time.Duration
}

// S3Config supports Amazon S3, Cloudflare R2, MinIO, and S3-compatible stores.
// Credentials are always resolved from environment variables, never stored here.
type S3Config struct {
	Endpoint                string `json:"endpoint,omitempty"`
	Region                  string `json:"region,omitempty"`
	Bucket                  string `json:"bucket,omitempty"`
	Prefix                  string `json:"prefix,omitempty"`
	PathStyle               bool   `json:"path_style,omitempty"`
	AccessKeyEnv            string `json:"access_key_env,omitempty"`
	SecretKeyEnv            string `json:"secret_key_env,omitempty"`
	SessionTokenEnv         string `json:"session_token_env,omitempty"`
	MultipartThresholdBytes int64  `json:"multipart_threshold_bytes,omitempty"`
	PartSizeBytes           int64  `json:"part_size_bytes,omitempty"`
}

// GDriveCfg stores non-secret Google Drive settings. Users supply their own
// OAuth Desktop App client ID (no credentials are bundled in this repository).
type GDriveCfg struct {
	ClientID        string `json:"client_id,omitempty"`
	FolderID        string `json:"folder_id,omitempty"`
	ClientSecretEnv string `json:"client_secret_env,omitempty"`
	TokenFile       string `json:"token_file,omitempty"`
}

// DefaultConfig returns safe defaults aligned with REQUIREMENTS.md.
func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	dataDir := filepath.Join(home, ".screenlog")
	return Config{
		DataDir:          dataDir,
		DeviceID:         defaultDeviceID(),
		DisplayID:        1,
		CaptureFPS:       1.0,
		SegmentSeconds:   300,
		MaxSegmentFrames: 300,
		FragmentSeconds:  10,
		MinHammingDist:   4,
		Codec:            "auto",
		Quality:          65,
		RetentionDays:    30,
		MaxDiskBytes:     20 * 1024 * 1024 * 1024, // 20 GiB default cap
		MinFreeDiskBytes: 2 * 1024 * 1024 * 1024,  // 2 GiB safety floor
		OCRMode:          OCRLocalVision,
		OCREnabled:       true,
		// Disabled by default because VNRecognizeTextRequest.automaticallyDetectsLanguage
		// can stall >90s on cold start on macOS 27.2.1; explicit multilingual OCRLanguages
		// starts in <0.3s and processes 1080p frames in ~100-220ms. Users can opt in via
		// config/Settings for automatic 33-language detection.
		OCRAutoDetectLang:  false,
		OCRWorkers:         1,
		OCRQueueSize:       8,
		OCRMergeDuplicates: true,
		AutoUpdate:         true,
		OCRLanguages:       []string{"zh-Hans", "zh-Hant", "en-US", "ja-JP", "ko-KR"},
		ExcludedApps: []string{
			"1Password",
			"Bitwarden",
			"KeePassXC",
			"Keychain Access",
			"Passwords",
			"LastPass",
			"Dashlane",
		},
		ExcludedBundleIDs: []string{
			"com.agilebits.onepassword7",
			"com.1password.1password",
			"com.bitwarden.desktop",
			"org.keepassxc.keepassxc",
			"com.apple.keychainaccess",
			"com.apple.Passwords",
			"com.lastpass.LastPass",
			"com.dashlane.Dashlane",
		},
		StorageMode:    StorageLocal,
		MCPHTTPAddr:    "127.0.0.1:47890",
		WebUIAddr:      "127.0.0.1:47891",
		EncryptionMode: "e2ee",
		UploadRetryMax: 5 * time.Minute,
	}
}

// ConfigPath returns the standard config file path inside DataDir.
func (c Config) ConfigPath() string {
	return filepath.Join(c.DataDir, "config.json")
}

// SegmentsDir returns the finalized segments root directory.
func (c Config) SegmentsDir() string {
	return filepath.Join(c.DataDir, "segments")
}

// StagingDir returns the temporary recording staging directory.
func (c Config) StagingDir() string {
	return filepath.Join(c.DataDir, "staging")
}

// LogsDir returns the client logs directory.
func (c Config) LogsDir() string {
	return filepath.Join(c.DataDir, "logs")
}

// DBPath returns the SQLite index database path.
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "index.db")
}

// EnsureDirs creates required data directories with restrictive permissions.
func (c Config) EnsureDirs() error {
	for _, dir := range []string{c.DataDir, c.SegmentsDir(), c.StagingDir(), c.LogsDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	return nil
}

// Validate checks configuration bounds and security invariants.
func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data_dir must not be empty")
	}
	if c.CaptureFPS <= 0 || c.CaptureFPS > 5 {
		return fmt.Errorf("capture_fps must be in (0, 5], got %v", c.CaptureFPS)
	}
	if c.SegmentSeconds < 5 || c.SegmentSeconds > 3600 {
		return fmt.Errorf("segment_seconds must be in [5, 3600], got %d", c.SegmentSeconds)
	}
	if c.MaxSegmentFrames < 1 {
		return fmt.Errorf("max_segment_frames must be >= 1, got %d", c.MaxSegmentFrames)
	}
	if c.MinHammingDist < 0 || c.MinHammingDist > 64 {
		return fmt.Errorf("min_hamming_dist must be in [0, 64], got %d", c.MinHammingDist)
	}
	if c.RetentionDays < 1 {
		return fmt.Errorf("retention_days must be >= 1, got %d", c.RetentionDays)
	}
	if c.MaxDiskBytes <= 0 {
		return fmt.Errorf("max_disk_bytes must be > 0, got %d", c.MaxDiskBytes)
	}
	if c.MinFreeDiskBytes < 0 {
		return fmt.Errorf("min_free_disk_bytes must be >= 0, got %d", c.MinFreeDiskBytes)
	}
	switch c.Codec {
	case "auto", "hevc_vt", "svtav1", "x265":
	default:
		return fmt.Errorf("unsupported codec %q", c.Codec)
	}
	switch c.StorageMode {
	case "", StorageLocal, StorageS3, StorageGDrive, StorageRelay:
	default:
		return fmt.Errorf("unsupported storage_mode %q", c.StorageMode)
	}
	if u := strings.TrimSpace(c.ServerURL); u != "" {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return fmt.Errorf("server_url must start with http:// or https://, got %q", c.ServerURL)
		}
	}
	if c.ServerPartSizeBytes < 0 {
		return fmt.Errorf("server_part_size_bytes must be >= 0, got %d", c.ServerPartSizeBytes)
	}
	for _, addr := range []string{c.MCPHTTPAddr, c.WebUIAddr} {
		if addr != "" && !strings.HasPrefix(addr, "127.0.0.1:") && !strings.HasPrefix(addr, "localhost:") && !strings.HasPrefix(addr, "[::1]:") {
			return fmt.Errorf("loopback address required, got %q", addr)
		}
	}
	return nil
}

// Load reads a JSON config file merged over DefaultConfig.
// If the file does not exist, DefaultConfig is returned without error.
func Load(path string) (Config, error) {
	cfg := DefaultConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	if strings.TrimSpace(cfg.DeviceID) == "" {
		cfg.DeviceID = defaultDeviceID()
	}
	if cfg.MaxSegmentFrames <= 0 {
		cfg.MaxSegmentFrames = 300
	}
	if cfg.FragmentSeconds <= 0 {
		cfg.FragmentSeconds = 10
	}
	if cfg.DisplayID <= 0 {
		cfg.DisplayID = 1
	}
	if cfg.UploadRetryMax <= 0 {
		cfg.UploadRetryMax = 5 * time.Minute
	}
	return cfg, nil
}

// Save writes cfg atomically as pretty JSON with 0600 permissions.
func Save(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func defaultDeviceID() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		var b [4]byte
		_, _ = rand.Read(b[:])
		host = hex.EncodeToString(b[:])
	}
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.ReplaceAll(host, " ", "-")
	host = strings.TrimSuffix(host, ".local")
	return fmt.Sprintf("dev-%s-%s", runtime.GOOS, host)
}
