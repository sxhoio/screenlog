package webui

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"screenlog-client/internal/autostart"
	"screenlog-client/internal/capture"
	"screenlog-client/internal/config"
	"screenlog-client/internal/index"
	"screenlog-client/internal/recorder"
	"screenlog-client/internal/retention"
	"screenlog-client/internal/storage"
)

//go:embed static/*
var staticFS embed.FS

// RuntimeState reflects the live recording/pause status surfaced to the Web UI.
type RuntimeState struct {
	Running           bool   `json:"running"`
	Paused            bool   `json:"paused"`
	PauseReason       string `json:"pause_reason,omitempty"`
	PermissionMissing bool   `json:"permission_missing,omitempty"`
}

// UpdateState is the running version and the latest updater message.
type UpdateState struct {
	Version string `json:"version"`
	Status  string `json:"status"`
}

// Options wires storage, recorder control, settings persistence, and frame
// extraction into the localhost Web UI HTTP handler.
type Options struct {
	DB               *sql.DB
	Config           config.Config
	ConfigPath       string
	Autostart        autostart.Manager
	Extractor        *FrameExtractor
	MasterKey        []byte
	ExecPath         string
	ExecArgs         []string
	GetRuntimeState  func() RuntimeState
	SetUserPaused    func(paused bool) error
	OnSettingsSaved  func(cfg config.Config)
	OnAutostartSaved func(enabled bool)
	GetUpdateState   func() UpdateState
	CheckUpdate      func()
	Quit             func()
}

// Server serves the minimalist ScreenLog timeline, search, and settings UI
// plus its JSON API strictly over loopback (127.0.0.1).
type Server struct {
	mu      sync.RWMutex
	cfg     config.Config
	cfgPath string
	db      *sql.DB
	auto    autostart.Manager
	ext     *FrameExtractor
	opts    Options
	mux     *http.ServeMux
}

// NewHandler preserves the simple zero-argument constructor used by older callers.
func NewHandler() http.Handler {
	return NewServer(Options{Config: config.DefaultConfig()})
}

// NewServer constructs a fully wired Web UI HTTP handler.
func NewServer(opts Options) *Server {
	cfg := opts.Config
	if cfg.DataDir == "" {
		cfg = config.DefaultConfig()
	}
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = cfg.ConfigPath()
	}
	auto := opts.Autostart
	if auto == nil {
		auto = autostart.New()
	}
	ext := opts.Extractor
	if ext == nil {
		ext = NewFrameExtractor(cfg.HelperPath, cfg.FFmpegPath, opts.MasterKey)
	}
	s := &Server{
		cfg:     cfg,
		cfgPath: cfgPath,
		db:      opts.DB,
		auto:    auto,
		ext:     ext,
		opts:    opts,
		mux:     http.NewServeMux(),
	}
	s.routes()
	return s
}

// ServeHTTP delegates to the underlying ServeMux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("POST /api/pause", s.guardOrigin(s.handlePause))
	s.mux.HandleFunc("POST /api/autostart", s.guardOrigin(s.handleAutostart))
	s.mux.HandleFunc("GET /api/dates", s.handleDates)
	s.mux.HandleFunc("GET /api/day", s.handleDay)
	s.mux.HandleFunc("GET /api/frame/{frameID}", s.handleFrameDetail)
	s.mux.HandleFunc("GET /api/frame/{frameID}/image", s.handleFrameImage)
	s.mux.HandleFunc("GET /api/search", s.handleSearch)
	s.mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /api/settings", s.guardOrigin(s.handleSaveSettings))
	s.mux.HandleFunc("POST /api/settings", s.guardOrigin(s.handleSaveSettings))
	s.mux.HandleFunc("GET /api/update", s.handleUpdateState)
	s.mux.HandleFunc("POST /api/update/check", s.guardOrigin(s.handleUpdateCheck))
	s.mux.HandleFunc("POST /api/quit", s.guardOrigin(s.handleQuit))

	sub, err := fs.Sub(staticFS, "static")
	if err == nil {
		fileServer := http.FileServer(http.FS(sub))
		s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" || r.URL.Path == "/index.html" {
				data, err := fs.ReadFile(sub, "index.html")
				if err != nil {
					http.Error(w, "missing ui asset", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				_, _ = w.Write(data)
				return
			}
			fileServer.ServeHTTP(w, r)
		})
	} else {
		s.mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><title>ScreenLog</title><h1>ScreenLog</h1>"))
		})
	}
}

func (s *Server) currentConfig() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "screenlog-client",
		"status":  "ok",
	})
}

func (s *Server) handleUpdateState(w http.ResponseWriter, _ *http.Request) {
	if s.opts.GetUpdateState == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "此模式不支持更新"})
		return
	}
	writeJSON(w, http.StatusOK, s.opts.GetUpdateState())
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, _ *http.Request) {
	if s.opts.CheckUpdate == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "此模式不支持更新"})
		return
	}
	s.opts.CheckUpdate()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func (s *Server) handleQuit(w http.ResponseWriter, _ *http.Request) {
	if s.opts.Quit == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "此模式不支持退出"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
	time.AfterFunc(200*time.Millisecond, s.opts.Quit)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	ctx := r.Context()

	var rt RuntimeState
	if s.opts.GetRuntimeState != nil {
		rt = s.opts.GetRuntimeState()
	} else {
		locked, _ := recorder.IsLocked(cfg.DataDir)
		rt.Running = locked
		if raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "recorder-status.json")); err == nil {
			var snap recorder.StatusSnapshot
			if json.Unmarshal(raw, &snap) == nil {
				rt.Paused = snap.Paused
				rt.PauseReason = string(snap.PauseReason)
				rt.PermissionMissing = snap.PermissionMissing
			}
		}
	}

	autoEn, _ := s.auto.Enabled()
	diskUsed, _ := retention.DirSize(cfg.DataDir)
	freeDisk, _ := recorder.FreeDiskBytes(cfg.DataDir)

	var stats index.Stats
	var queueStats storage.QueueStats
	var syncStatus storage.IndexSyncStatus
	if s.db != nil {
		stats, _ = index.GetStats(ctx, s.db)
		queueStats, _ = storage.GetQueueStats(ctx, s.db, "")
		syncStatus, _ = storage.GetIndexSyncStatus(ctx, s.db, cfg.ServerSyncIndex)
	} else {
		syncStatus = storage.IndexSyncStatus{Enabled: cfg.ServerSyncIndex, Status: "disabled"}
		if cfg.ServerSyncIndex {
			syncStatus.Status = "idle"
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"running":             rt.Running,
		"paused":              rt.Paused,
		"pause_reason":        rt.PauseReason,
		"permission_missing":  rt.PermissionMissing,
		"autostart":           autoEn,
		"autostart_supported": s.auto.Supported(),
		"disk_used_bytes":     diskUsed,
		"disk_cap_bytes":      cfg.MaxDiskBytes,
		"free_disk_bytes":     freeDisk,
		"retention_days":      cfg.RetentionDays,
		"ocr_mode":            cfg.OCRMode,
		"ocr_enabled":         cfg.OCREnabled,
		"storage_mode":        cfg.StorageMode,
		"server_sync_index":   cfg.ServerSyncIndex,
		"data_dir":            cfg.DataDir,
		"index":               stats,
		"upload_queue":        queueStats,
		"index_sync":          syncStatus,
	})
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	if s.opts.SetUserPaused == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "当前仅以回溯浏览模式运行，未连接录制引擎"})
		return
	}
	if err := s.opts.SetUserPaused(req.Paused); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	reason := ""
	if req.Paused {
		reason = "user"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"paused":       req.Paused,
		"pause_reason": reason,
	})
}

func (s *Server) handleAutostart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	if !s.auto.Supported() {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "当前平台暂不支持开机自启（Windows 未验证）"})
		return
	}
	if err := s.auto.SetEnabled(req.Enabled, s.opts.ExecPath, s.opts.ExecArgs); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if s.opts.OnAutostartSaved != nil {
		s.opts.OnAutostartSaved(req.Enabled)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"autostart": req.Enabled,
		"path":      s.auto.Path(),
	})
}

func (s *Server) handleDates(w http.ResponseWriter, r *http.Request) {
	tz := r.URL.Query().Get("tz")
	dates, err := queryDates(r.Context(), s.db, tz)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dates": dates})
}

func (s *Server) handleDay(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	tz := r.URL.Query().Get("tz")
	resp, err := queryDay(r.Context(), s.db, date, tz)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFrameDetail(w http.ResponseWriter, r *http.Request) {
	frameID := r.PathValue("frameID")
	tz := r.URL.Query().Get("tz")
	fd, _, err := queryFrameDetail(r.Context(), s.db, frameID, tz)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if fd == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "frame not found"})
		return
	}
	writeJSON(w, http.StatusOK, fd)
}

func (s *Server) handleFrameImage(w http.ResponseWriter, r *http.Request) {
	frameID := r.PathValue("frameID")
	fd, ref, err := queryFrameDetail(r.Context(), s.db, frameID, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if fd == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "frame not found"})
		return
	}
	if fd.DeletedLocal {
		writeJSON(w, http.StatusGone, map[string]any{"error": "本地视频分段已按保留策略清理"})
		return
	}
	etag := `"` + frameID + `"`
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	data, err := s.ext.ExtractJPEG(ctx, ref)
	if err != nil {
		switch {
		case errors.Is(err, ErrEncryptedNoKey):
			writeJSON(w, http.StatusLocked, map[string]any{"error": err.Error()})
		case errors.Is(err, ErrFileMissing):
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "分段视频文件不存在"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		}
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	app := r.URL.Query().Get("app")
	date := r.URL.Query().Get("date")
	tz := r.URL.Query().Get("tz")
	limit := 30
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	loc, err := resolveLocation(tz)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	var startMs, endMs int64
	if strings.TrimSpace(date) != "" {
		dayStart, err := time.ParseInLocation("2006-01-02", date, loc)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid date"})
			return
		}
		startMs = dayStart.UnixMilli()
		endMs = dayStart.Add(24*time.Hour).UnixMilli() - 1
	}
	if raw := r.URL.Query().Get("start"); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			startMs = t.UnixMilli()
		}
	}
	if raw := r.URL.Query().Get("end"); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			endMs = t.UnixMilli()
		}
	}

	if s.db == nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []searchResultItem{}, "query": q})
		return
	}

	hits, err := index.SearchFrames(r.Context(), s.db, index.SearchOptions{
		Query:       q,
		StartTimeMs: startMs,
		EndTimeMs:   endMs,
		AppName:     app,
		Limit:       limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	items := make([]searchResultItem, 0, len(hits))
	for _, h := range hits {
		tsLocal := h.CapturedAt.In(loc)
		items = append(items, searchResultItem{
			FrameID:     h.FrameID,
			SegmentID:   h.SegmentID,
			FrameIndex:  h.FrameIndex,
			TSMs:        tsLocal.UnixMilli(),
			Date:        tsLocal.Format("2006-01-02"),
			EndTime:     h.EndTime,
			AppName:     h.AppName,
			WindowTitle: h.WindowTitle,
			Snippet:     makeSnippet(h.OCRText, q, 140),
			RepeatCount: h.RepeatCount,
			Rank:        h.Rank,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query": q,
		"items": items,
	})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	autoEn, _ := s.auto.Enabled()
	var perm *capture.PermissionStatus
	if st, err := capture.CheckScreenPermission(r.Context(), cfg.HelperPath); err == nil {
		perm = &st
	}
	diskUsed, _ := retention.DirSize(cfg.DataDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"config":              cfg,
		"config_path":         s.cfgPath,
		"autostart":           autoEn,
		"autostart_supported": s.auto.Supported(),
		"autostart_path":      s.auto.Path(),
		"disk_used_bytes":     diskUsed,
		"permission":          perm,
	})
}

type settingsPatch struct {
	CaptureFPS          *float64 `json:"capture_fps"`
	SegmentSeconds      *int     `json:"segment_seconds"`
	MinHammingDist      *int     `json:"min_hamming_dist"`
	Codec               *string  `json:"codec"`
	Quality             *int     `json:"quality"`
	RetentionDays       *int     `json:"retention_days"`
	MaxDiskBytes        *int64   `json:"max_disk_bytes"`
	EncryptLocal        *bool    `json:"encrypt_local"`
	OCREnabled          *bool    `json:"ocr_enabled"`
	OCRMode             *string  `json:"ocr_mode"`
	OCRAutoDetectLang   *bool    `json:"ocr_auto_detect_lang"`
	OCRMergeDuplicates  *bool    `json:"ocr_merge_duplicates"`
	AutoUpdate          *bool    `json:"auto_update"`
	OCRLanguages        []string `json:"ocr_languages"`
	ExcludedApps        []string `json:"excluded_apps"`
	ExcludedBundleIDs   []string `json:"excluded_bundle_ids"`
	StorageMode         *string  `json:"storage_mode"`
	LocalBackupDir      *string  `json:"local_backup_dir"`
	KeyID               *string  `json:"key_id"`
	ServerURL           *string  `json:"server_url"`
	ServerTokenEnv      *string  `json:"server_token_env"`
	ServerSyncIndex     *bool    `json:"server_sync_index"`
	ServerPartSizeBytes *int64   `json:"server_part_size_bytes"`
	MCPHTTPAddr         *string  `json:"mcp_http_addr"`
	WebUIAddr           *string  `json:"webui_addr"`
	EncryptionMode      *string  `json:"encryption_mode"`
	S3                  *struct {
		Endpoint                string `json:"endpoint"`
		Region                  string `json:"region"`
		Bucket                  string `json:"bucket"`
		Prefix                  string `json:"prefix"`
		PathStyle               bool   `json:"path_style"`
		AccessKeyEnv            string `json:"access_key_env"`
		SecretKeyEnv            string `json:"secret_key_env"`
		SessionTokenEnv         string `json:"session_token_env"`
		MultipartThresholdBytes int64  `json:"multipart_threshold_bytes"`
		PartSizeBytes           int64  `json:"part_size_bytes"`
	} `json:"s3"`
	GDrive *struct {
		ClientID        string `json:"client_id"`
		FolderID        string `json:"folder_id"`
		ClientSecretEnv string `json:"client_secret_env"`
		TokenFile       string `json:"token_file"`
	} `json:"gdrive"`
	Autostart *bool `json:"autostart"`
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var patch settingsPatch
	if err := json.NewDecoder(io.LimitReader(r.Body, 128*1024)).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "JSON 格式无效"})
		return
	}

	s.mu.Lock()
	next := s.cfg
	if patch.CaptureFPS != nil {
		next.CaptureFPS = *patch.CaptureFPS
	}
	if patch.SegmentSeconds != nil {
		next.SegmentSeconds = *patch.SegmentSeconds
	}
	if patch.MinHammingDist != nil {
		next.MinHammingDist = *patch.MinHammingDist
	}
	if patch.Codec != nil {
		next.Codec = strings.TrimSpace(*patch.Codec)
	}
	if patch.Quality != nil {
		next.Quality = *patch.Quality
	}
	if patch.RetentionDays != nil {
		next.RetentionDays = *patch.RetentionDays
	}
	if patch.MaxDiskBytes != nil {
		next.MaxDiskBytes = *patch.MaxDiskBytes
	}
	if patch.EncryptLocal != nil {
		next.EncryptLocal = *patch.EncryptLocal
	}
	if patch.OCREnabled != nil {
		next.OCREnabled = *patch.OCREnabled
	}
	if patch.OCRMode != nil {
		next.OCRMode = config.OCRMode(strings.TrimSpace(*patch.OCRMode))
	}
	if patch.OCRAutoDetectLang != nil {
		next.OCRAutoDetectLang = *patch.OCRAutoDetectLang
	}
	if patch.OCRMergeDuplicates != nil {
		next.OCRMergeDuplicates = *patch.OCRMergeDuplicates
	}
	if patch.AutoUpdate != nil {
		next.AutoUpdate = *patch.AutoUpdate
	}
	if patch.OCRLanguages != nil {
		next.OCRLanguages = cleanList(patch.OCRLanguages)
	}
	if patch.ExcludedApps != nil {
		next.ExcludedApps = cleanList(patch.ExcludedApps)
	}
	if patch.ExcludedBundleIDs != nil {
		next.ExcludedBundleIDs = cleanList(patch.ExcludedBundleIDs)
	}
	if patch.StorageMode != nil {
		next.StorageMode = config.StorageMode(strings.TrimSpace(*patch.StorageMode))
	}
	if patch.LocalBackupDir != nil {
		next.LocalBackupDir = strings.TrimSpace(*patch.LocalBackupDir)
	}
	if patch.KeyID != nil {
		next.KeyID = strings.TrimSpace(*patch.KeyID)
	}
	if patch.ServerURL != nil {
		next.ServerURL = strings.TrimSpace(*patch.ServerURL)
	}
	if patch.ServerTokenEnv != nil {
		next.ServerTokenEnv = strings.TrimSpace(*patch.ServerTokenEnv)
	}
	if patch.ServerSyncIndex != nil {
		next.ServerSyncIndex = *patch.ServerSyncIndex
	}
	if patch.ServerPartSizeBytes != nil {
		next.ServerPartSizeBytes = *patch.ServerPartSizeBytes
	}
	if patch.MCPHTTPAddr != nil {
		next.MCPHTTPAddr = strings.TrimSpace(*patch.MCPHTTPAddr)
	}
	if patch.WebUIAddr != nil {
		next.WebUIAddr = strings.TrimSpace(*patch.WebUIAddr)
	}
	if patch.EncryptionMode != nil {
		next.EncryptionMode = strings.TrimSpace(*patch.EncryptionMode)
	}
	if patch.S3 != nil {
		next.S3 = config.S3Config{
			Endpoint:                strings.TrimSpace(patch.S3.Endpoint),
			Region:                  strings.TrimSpace(patch.S3.Region),
			Bucket:                  strings.TrimSpace(patch.S3.Bucket),
			Prefix:                  strings.TrimSpace(patch.S3.Prefix),
			PathStyle:               patch.S3.PathStyle,
			AccessKeyEnv:            strings.TrimSpace(patch.S3.AccessKeyEnv),
			SecretKeyEnv:            strings.TrimSpace(patch.S3.SecretKeyEnv),
			SessionTokenEnv:         strings.TrimSpace(patch.S3.SessionTokenEnv),
			MultipartThresholdBytes: patch.S3.MultipartThresholdBytes,
			PartSizeBytes:           patch.S3.PartSizeBytes,
		}
	}
	if patch.GDrive != nil {
		next.GDrive = config.GDriveCfg{
			ClientID:        strings.TrimSpace(patch.GDrive.ClientID),
			FolderID:        strings.TrimSpace(patch.GDrive.FolderID),
			ClientSecretEnv: strings.TrimSpace(patch.GDrive.ClientSecretEnv),
			TokenFile:       strings.TrimSpace(patch.GDrive.TokenFile),
		}
	}

	if err := next.Validate(); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := config.Save(s.cfgPath, next); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	s.cfg = next
	s.mu.Unlock()

	if patch.Autostart != nil && s.auto.Supported() {
		if err := s.auto.SetEnabled(*patch.Autostart, s.opts.ExecPath, s.opts.ExecArgs); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "配置已保存，但更新开机自启失败: " + err.Error()})
			return
		}
		if s.opts.OnAutostartSaved != nil {
			s.opts.OnAutostartSaved(*patch.Autostart)
		}
	}
	if s.opts.OnSettingsSaved != nil {
		s.opts.OnSettingsSaved(next)
	}

	autoEn, _ := s.auto.Enabled()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"config":    next,
		"autostart": autoEn,
	})
}

func (s *Server) guardOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			u, err := url.Parse(origin)
			if err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "invalid origin"})
				return
			}
			host := u.Hostname()
			if host != "127.0.0.1" && host != "localhost" && host != "::1" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-origin request blocked"})
				return
			}
		}
		next(w, r)
	}
}

func cleanList(in []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
