package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds self-hosted server settings. Tokens and cloud credentials are
// always supplied via environment variables or secret files, never hard-coded.
type Config struct {
	ListenAddr            string    `json:"listen_addr"` // Defaults to loopback 127.0.0.1:48080
	DataDir               string    `json:"data_dir"`
	AuthTokenEnv          string    `json:"auth_token_env"`
	AuthTokenFile         string    `json:"auth_token_file,omitempty"`
	AuthToken             string    `json:"-"` // Loaded at startup from env/file; never serialized.
	OCREngine             string    `json:"ocr_engine"` // "disabled" | "onnx_ppocrv5" | "external" | "command"
	OCRWorkers            int       `json:"ocr_workers"`
	OCRQueueSize          int       `json:"ocr_queue_size"`
	OCRRetentionHours     int       `json:"ocr_retention_hours"` // 0 = delete temporary image immediately after OCR
	OCRExternalURL        string    `json:"ocr_external_url,omitempty"`
	OCRExternalTokenEnv   string    `json:"ocr_external_token_env,omitempty"`
	OCRCmd                string    `json:"ocr_cmd,omitempty"` // Optional CLI command for OCR worker (receives image path as arg)
	RelayMode             string    `json:"relay_mode"`        // "none" | "local" | "s3" | "gdrive"
	LocalRelayDir         string    `json:"local_relay_dir,omitempty"`
	S3                    S3Config  `json:"s3,omitempty"`
	GDrive                GDriveCfg `json:"gdrive,omitempty"`
	RetentionDays         int       `json:"retention_days"`
	MaxDiskBytes          int64     `json:"max_disk_bytes"`
	UploadSessionTTLHours int       `json:"upload_session_ttl_hours"`
	PruneIntervalMinutes  int       `json:"prune_interval_minutes"`
	MaxBodyBytes          int64     `json:"max_body_bytes"`
	EnableWebUI           bool      `json:"enable_web_ui"`
}

// S3Config configures relaying opaque ciphertext segments to S3/R2/MinIO.
// Credentials are always resolved from environment variables.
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

// GDriveCfg stores non-secret Google Drive settings for optional server relay.
// No OAuth credentials are bundled in this repository.
type GDriveCfg struct {
	ClientID        string `json:"client_id,omitempty"`
	FolderID        string `json:"folder_id,omitempty"`
	ClientSecretEnv string `json:"client_secret_env,omitempty"`
	TokenFile       string `json:"token_file,omitempty"`
}

// DefaultConfig returns safe local-testing defaults (loopback only).
func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	return Config{
		ListenAddr:            "127.0.0.1:48080",
		DataDir:               filepath.Join(home, ".screenlog-server"),
		AuthTokenEnv:          "SCREENLOG_SERVER_TOKEN",
		OCREngine:             "disabled",
		OCRWorkers:            1,
		OCRQueueSize:          16,
		OCRRetentionHours:     0,
		RelayMode:             "none",
		RetentionDays:         30,
		MaxDiskBytes:          50 * 1024 * 1024 * 1024, // 50 GiB default cap
		UploadSessionTTLHours: 24,
		PruneIntervalMinutes:  15,
		MaxBodyBytes:          64 << 20, // 64 MiB per chunk
		EnableWebUI:           true,
	}
}

// DBPath returns the SQLite database path.
func (c Config) DBPath() string { return filepath.Join(c.DataDir, "server.db") }

// SegmentsDir returns the finalized ciphertext segments directory.
func (c Config) SegmentsDir() string { return filepath.Join(c.DataDir, "segments") }

// StagingDir returns the temporary upload/OCR staging directory.
func (c Config) StagingDir() string { return filepath.Join(c.DataDir, "staging") }

// UploadsDir returns the resumable upload part staging directory.
func (c Config) UploadsDir() string { return filepath.Join(c.StagingDir(), "uploads") }

// OCRStagingDir returns the temporary OCR image staging directory.
func (c Config) OCRStagingDir() string { return filepath.Join(c.StagingDir(), "ocr") }

// EnsureDirs creates required server data directories with restrictive permissions.
func (c Config) EnsureDirs() error {
	for _, dir := range []string{c.DataDir, c.SegmentsDir(), c.StagingDir(), c.UploadsDir(), c.OCRStagingDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	return nil
}

// Load reads a JSON config file merged over DefaultConfig, then applies env overrides.
// If path is empty or does not exist, DefaultConfig + env overrides are returned.
func Load(path string) (Config, error) {
	cfg := DefaultConfig()
	if strings.TrimSpace(path) != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return cfg, fmt.Errorf("read config %s: %w", path, err)
			}
		} else {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return cfg, fmt.Errorf("parse config %s: %w", path, err)
			}
		}
	}
	cfg.ApplyEnv()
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

// ApplyEnv applies supported SCREENLOG_* environment variable overrides and loads AuthToken.
func (c *Config) ApplyEnv() {
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_LISTEN_ADDR")); v != "" {
		c.ListenAddr = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_DATA_DIR")); v != "" {
		c.DataDir = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_SERVER_TOKEN_FILE")); v != "" {
		c.AuthTokenFile = v
	}
	if strings.TrimSpace(c.AuthTokenEnv) == "" {
		c.AuthTokenEnv = "SCREENLOG_SERVER_TOKEN"
	}
	if tok := strings.TrimSpace(os.Getenv(c.AuthTokenEnv)); tok != "" {
		c.AuthToken = tok
	} else if c.AuthTokenFile != "" {
		if raw, err := os.ReadFile(c.AuthTokenFile); err == nil {
			c.AuthToken = strings.TrimSpace(string(raw))
		}
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_OCR_ENGINE")); v != "" {
		c.OCREngine = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_OCR_EXTERNAL_URL")); v != "" {
		c.OCRExternalURL = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_OCR_EXTERNAL_TOKEN_ENV")); v != "" {
		c.OCRExternalTokenEnv = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_OCR_CMD")); v != "" {
		c.OCRCmd = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_OCR_RETENTION_HOURS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.OCRRetentionHours = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_RELAY_MODE")); v != "" {
		c.RelayMode = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_LOCAL_RELAY_DIR")); v != "" {
		c.LocalRelayDir = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_S3_ENDPOINT")); v != "" {
		c.S3.Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_S3_REGION")); v != "" {
		c.S3.Region = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_S3_BUCKET")); v != "" {
		c.S3.Bucket = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_S3_PREFIX")); v != "" {
		c.S3.Prefix = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_S3_PATH_STYLE")); v != "" {
		c.S3.PathStyle = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_GDRIVE_CLIENT_ID")); v != "" {
		c.GDrive.ClientID = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_GDRIVE_FOLDER_ID")); v != "" {
		c.GDrive.FolderID = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_GDRIVE_TOKEN_FILE")); v != "" {
		c.GDrive.TokenFile = v
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.RetentionDays = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_MAX_DISK_BYTES")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			c.MaxDiskBytes = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("SCREENLOG_ENABLE_WEB_UI")); v != "" {
		c.EnableWebUI = !(strings.EqualFold(v, "false") || v == "0")
	}

	if c.OCRWorkers < 1 {
		c.OCRWorkers = 1
	}
	if c.OCRQueueSize < 1 {
		c.OCRQueueSize = 16
	}
	if c.RetentionDays < 1 {
		c.RetentionDays = 30
	}
	if c.MaxDiskBytes <= 0 {
		c.MaxDiskBytes = 50 * 1024 * 1024 * 1024
	}
	if c.UploadSessionTTLHours < 1 {
		c.UploadSessionTTLHours = 24
	}
	if c.PruneIntervalMinutes < 1 {
		c.PruneIntervalMinutes = 15
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = 64 << 20
	}
}

// Validate checks configuration values and prevents unsafe states.
func (c Config) Validate() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("listen_addr must not be empty")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data_dir must not be empty")
	}
	switch c.OCREngine {
	case "", "disabled", "onnx_ppocrv5", "external", "command":
	default:
		return fmt.Errorf("unsupported ocr_engine %q", c.OCREngine)
	}
	if c.OCREngine == "external" {
		u, err := url.Parse(strings.TrimSpace(c.OCRExternalURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("ocr_engine=external requires valid http(s) ocr_external_url, got %q", c.OCRExternalURL)
		}
	}
	if c.OCREngine == "command" && strings.TrimSpace(c.OCRCmd) == "" {
		return errors.New("ocr_engine=command requires ocr_cmd")
	}
	switch c.RelayMode {
	case "", "none", "local", "s3", "gdrive":
	default:
		return fmt.Errorf("unsupported relay_mode %q", c.RelayMode)
	}
	if c.RelayMode == "local" && strings.TrimSpace(c.LocalRelayDir) == "" {
		return errors.New("relay_mode=local requires local_relay_dir")
	}
	if c.RetentionDays < 1 {
		return fmt.Errorf("retention_days must be >= 1, got %d", c.RetentionDays)
	}
	if c.MaxDiskBytes <= 0 {
		return fmt.Errorf("max_disk_bytes must be > 0, got %d", c.MaxDiskBytes)
	}
	return nil
}
