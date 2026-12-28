package config

import (
	"os"
	"path/filepath"
)

// Config holds self-hosted server settings. Tokens are always supplied via
// environment variable or secret file, never hard-coded.
type Config struct {
	ListenAddr   string `json:"listen_addr"` // Defaults to loopback 127.0.0.1:48080
	DataDir      string `json:"data_dir"`
	AuthTokenEnv string `json:"auth_token_env"`
	AuthToken    string `json:"-"` // Loaded at startup from env; never serialized.
	OCREngine    string `json:"ocr_engine"` // "disabled" | "onnx_ppocrv5" | "external"
	RelayMode    string `json:"relay_mode"` // "none" | "s3" | "gdrive"
	MaxBodyBytes int64  `json:"max_body_bytes"`
}

// DefaultConfig returns safe local-testing defaults (loopback only).
func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	return Config{
		ListenAddr:   "127.0.0.1:48080",
		DataDir:      filepath.Join(home, ".screenlog-server"),
		AuthTokenEnv: "SCREENLOG_SERVER_TOKEN",
		AuthToken:    os.Getenv("SCREENLOG_SERVER_TOKEN"),
		OCREngine:    "disabled",
		RelayMode:    "none",
		MaxBodyBytes: 64 << 20, // 64 MiB per chunk
	}
}
