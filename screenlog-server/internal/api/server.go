package api

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"screenlog-server/internal/config"
	"screenlog-server/internal/contracts"
	srvmcp "screenlog-server/internal/mcp"
	"screenlog-server/internal/ocr"
	"screenlog-server/internal/relay"
	"screenlog-server/internal/store"
	"screenlog-server/internal/upload"
	"screenlog-server/internal/webui"
)

// Options configures the server HTTP router.
type Options struct {
	Config      config.Config
	AuthToken   string
	DB          *sql.DB
	Query       srvmcp.QueryService
	Uploads     *upload.Manager
	OCR         *ocr.Manager
	Relay       *relay.Dispatcher
	EnableWebUI bool
}

// NewHandler wires health, static Web UI shell, Bearer-protected /v1/* REST API,
// and Bearer-protected /mcp Streamable HTTP endpoint.
func NewHandler(opts Options) http.Handler {
	mux := http.NewServeMux()
	startedAt := time.Now().UTC()
	authToken := opts.AuthToken
	if authToken == "" {
		authToken = opts.Config.AuthToken
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"service":    "screenlog-server",
			"api":        contracts.APIVersion,
			"status":     "ok",
			"auth_ready": authToken != "",
			"ocr_engine": opts.Config.OCREngine,
			"relay_mode": opts.Config.RelayMode,
		})
	})

	protected := http.NewServeMux()
	protected.HandleFunc("GET /v1/status", handleStatus(opts, startedAt))
	protected.HandleFunc("POST /v1/devices/register", handleDeviceRegister(opts))
	protected.HandleFunc("GET /v1/devices", handleDeviceList(opts))

	protected.HandleFunc("POST /v1/segments/init", handleSegmentInit(opts))
	protected.HandleFunc("PUT /v1/segments/{uploadID}/parts/{part}", handleSegmentPart(opts))
	protected.HandleFunc("POST /v1/segments/{uploadID}/commit", handleSegmentCommit(opts))
	protected.HandleFunc("GET /v1/segments", handleSegmentList(opts))
	protected.HandleFunc("GET /v1/segments/{segmentID}", handleSegmentGet(opts))
	protected.HandleFunc("DELETE /v1/segments/{segmentID}", handleSegmentDelete(opts))
	protected.HandleFunc("GET /v1/uploads", handleUploadList(opts))

	protected.HandleFunc("POST /v1/ocr/jobs", handleOCRSubmit(opts))
	protected.HandleFunc("GET /v1/ocr/jobs", handleOCRList(opts))
	protected.HandleFunc("GET /v1/ocr/jobs/{jobID}", handleOCRGet(opts))

	protected.HandleFunc("POST /v1/index/frames", handleFrameSync(opts))
	protected.HandleFunc("GET /v1/dates", handleDates(opts))
	protected.HandleFunc("GET /v1/day", handleDay(opts))
	protected.HandleFunc("GET /v1/moment", handleMoment(opts))
	protected.HandleFunc("GET /v1/frames/{frameID}", handleFrameGet(opts))
	protected.HandleFunc("GET /v1/search", handleSearch(opts))
	protected.HandleFunc("GET /v1/timeline", handleTimeline(opts))

	protected.HandleFunc("POST /v1/admin/prune", handleAdminPrune(opts))
	protected.HandleFunc("POST /v1/admin/relay", handleAdminRelay(opts))

	protected.Handle("/mcp", srvmcp.NewHTTPHandler(opts.Query))

	mux.Handle("/v1/", requireBearer(authToken, protected))
	mux.Handle("/mcp", requireBearer(authToken, protected))

	if opts.EnableWebUI || opts.Config.EnableWebUI {
		mux.Handle("/", webui.NewHandler())
	}
	return mux
}

func requireBearer(expected string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expected == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "server auth token not configured",
			})
			return
		}
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing bearer token"})
			return
		}
		got := strings.TrimPrefix(auth, prefix)
		if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid bearer token"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func handleStatus(opts Options, startedAt time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		st, err := store.GetStats(r.Context(), opts.DB)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		used, _ := store.DirSize(opts.Config.DataDir)
		relayMode := opts.Config.RelayMode
		if relayMode == "" && opts.Relay != nil {
			relayMode = opts.Relay.Name()
		}
		ocrEngine := opts.Config.OCREngine
		if ocrEngine == "" && opts.OCR != nil {
			ocrEngine = opts.OCR.WorkerName()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"service":                  "screenlog-server",
			"api":                      contracts.APIVersion,
			"started_at":               startedAt.Format(time.RFC3339),
			"uptime_sec":               int64(time.Since(startedAt).Seconds()),
			"listen_addr":              opts.Config.ListenAddr,
			"data_dir":                 opts.Config.DataDir,
			"disk_used_bytes":          used,
			"disk_cap_bytes":           opts.Config.MaxDiskBytes,
			"retention_days":           opts.Config.RetentionDays,
			"ocr_engine":               ocrEngine,
			"ocr_workers":              opts.Config.OCRWorkers,
			"ocr_queue_size":           opts.Config.OCRQueueSize,
			"ocr_retention_hours":      opts.Config.OCRRetentionHours,
			"relay_mode":               relayMode,
			"local_relay_dir":          opts.Config.LocalRelayDir,
			"s3_endpoint":              opts.Config.S3.Endpoint,
			"s3_bucket":                opts.Config.S3.Bucket,
			"gdrive_configured":        strings.TrimSpace(opts.Config.GDrive.ClientID) != "",
			"upload_session_ttl_hours": opts.Config.UploadSessionTTLHours,
			"prune_interval_minutes":   opts.Config.PruneIntervalMinutes,
			"stats":                    st,
		})
	}
}

func handleDeviceRegister(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		var req contracts.DeviceRegisterRequest
		if err := decodeJSON(r, 64<<10, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		info, err := store.UpsertDevice(r.Context(), opts.DB, req, time.Now())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}

func handleDeviceList(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		devs, err := store.ListDevices(r.Context(), opts.DB)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
	}
}

func handleSegmentInit(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.Uploads == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "upload manager not configured"})
			return
		}
		var req contracts.SegmentUploadInitRequest
		if err := decodeJSON(r, 1<<20, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		res, err := opts.Uploads.Init(r.Context(), req)
		if err != nil {
			writeUploadErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleSegmentPart(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.Uploads == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "upload manager not configured"})
			return
		}
		uploadID := r.PathValue("uploadID")
		partIdx, err := strconv.Atoi(r.PathValue("part"))
		if err != nil || partIdx < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid part index"})
			return
		}
		defer r.Body.Close()
		res, err := opts.Uploads.PutPart(r.Context(), uploadID, partIdx, r.Body, r.Header.Get("X-Part-SHA256"))
		if err != nil {
			writeUploadErr(w, err)
			return
		}
		w.Header().Set("ETag", res.ETag)
		writeJSON(w, http.StatusOK, res)
	}
}

func handleSegmentCommit(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.Uploads == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "upload manager not configured"})
			return
		}
		uploadID := r.PathValue("uploadID")
		var req contracts.SegmentCommitRequest
		if r.ContentLength > 0 {
			if err := decodeJSON(r, 64<<10, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		res, err := opts.Uploads.Commit(r.Context(), uploadID, req)
		if err != nil {
			writeUploadErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleSegmentList(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		rows, err := store.ListSegments(r.Context(), opts.DB, r.URL.Query().Get("device_id"), r.URL.Query().Get("state"), limit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items := make([]contracts.SegmentSummary, 0, len(rows))
		for _, row := range rows {
			items = append(items, row.ToSummary())
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func handleSegmentGet(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		seg, err := store.GetSegment(r.Context(), opts.DB, r.PathValue("segmentID"))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if seg == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "segment not found"})
			return
		}
		writeJSON(w, http.StatusOK, seg.ToSummary())
	}
}

func handleSegmentDelete(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		segID := strings.TrimSpace(r.PathValue("segmentID"))
		freed, found, err := store.DeleteSegment(r.Context(), opts.DB, segID, time.Now())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "segment not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"segment_id":  segID,
			"deleted":     true,
			"freed_bytes": freed,
		})
	}
}

func handleUploadList(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		items, err := store.ListUploadSessions(r.Context(), opts.DB, q.Get("device_id"), q.Get("status"), limit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func handleOCRList(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		items, err := store.ListOCRJobs(r.Context(), opts.DB, q.Get("device_id"), q.Get("status"), limit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func handleOCRSubmit(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.OCR == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "server OCR is disabled"})
			return
		}
		var req contracts.OCRJobRequest
		if err := decodeJSON(r, 36<<20, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		res, err := opts.OCR.Submit(r.Context(), req)
		if err != nil {
			switch {
			case errors.Is(err, ocr.ErrDisabled):
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			case errors.Is(err, ocr.ErrInvalidJob):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
			}
			return
		}
		writeJSON(w, http.StatusAccepted, res)
	}
}

func handleOCRGet(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.OCR == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "server OCR is disabled"})
			return
		}
		res, err := opts.OCR.Get(r.Context(), r.PathValue("jobID"))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if res == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "ocr job not found"})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleFrameSync(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		var req contracts.FrameSyncRequest
		if err := decodeJSON(r, 16<<20, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		nFrames, err := store.UpsertFrames(r.Context(), opts.DB, req.DeviceID, req.Frames, time.Now())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		nPauses, err := store.InsertPauseEvents(r.Context(), opts.DB, req.DeviceID, req.PauseEvents)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, contracts.FrameSyncResponse{
			AcceptedFrames: nFrames,
			AcceptedPauses: nPauses,
		})
	}
}

func handleDates(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		dates, err := store.ListDates(r.Context(), opts.DB, r.URL.Query().Get("device_id"), r.URL.Query().Get("tz"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"dates": dates})
	}
}

func handleDay(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		data, err := store.GetDayData(r.Context(), opts.DB, r.URL.Query().Get("device_id"), r.URL.Query().Get("date"), r.URL.Query().Get("tz"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, data)
	}
}

func handleMoment(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		q := r.URL.Query()
		rawTS := strings.TrimSpace(q.Get("timestamp"))
		if rawTS == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "timestamp (RFC3339) is required"})
			return
		}
		ts, err := time.Parse(time.RFC3339, rawTS)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid timestamp (expected RFC3339)"})
			return
		}
		winSec, _ := strconv.Atoi(q.Get("window_sec"))
		if winSec <= 0 {
			winSec = 60
		}
		if winSec > 3600 {
			winSec = 3600
		}
		rec, err := store.GetMoment(r.Context(), opts.DB, q.Get("device_id"), ts, winSec)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if rec == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"found":      false,
				"timestamp":  rawTS,
				"window_sec": winSec,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"found":      true,
			"timestamp":  rawTS,
			"window_sec": winSec,
			"frame":      rec,
		})
	}
}

func handleFrameGet(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		fr, err := store.GetFrame(r.Context(), opts.DB, r.PathValue("frameID"))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if fr == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "frame not found"})
			return
		}
		writeJSON(w, http.StatusOK, fr)
	}
}

func handleSearch(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		q := r.URL.Query()
		var startMs, endMs int64
		if s := strings.TrimSpace(q.Get("start_time")); s != "" {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				startMs = t.UnixMilli()
			} else {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid start_time"})
				return
			}
		}
		if s := strings.TrimSpace(q.Get("end_time")); s != "" {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				endMs = t.UnixMilli()
			} else {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid end_time"})
				return
			}
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		hits, err := store.SearchFrames(r.Context(), opts.DB, store.SearchOptions{
			DeviceID:    q.Get("device_id"),
			Query:       q.Get("q"),
			StartTimeMs: startMs,
			EndTimeMs:   endMs,
			AppName:     q.Get("app_name"),
			Limit:       limit,
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items := make([]contracts.FrameRecord, len(hits))
		for i, h := range hits {
			items[i] = h.FrameRecord
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func handleTimeline(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		q := r.URL.Query()
		date := strings.TrimSpace(q.Get("date"))
		if date == "" {
			date = time.Now().Format("2006-01-02")
		}
		minBlock, _ := strconv.Atoi(q.Get("min_block_sec"))
		blocks, err := store.GetDailyTimeline(r.Context(), opts.DB, q.Get("device_id"), date, q.Get("tz"), minBlock)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"blocks": blocks})
	}
}

func handleAdminPrune(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database not configured"})
			return
		}
		rep, err := store.Prune(r.Context(), opts.DB, store.RetentionPolicy{
			DataDir:      opts.Config.DataDir,
			UploadsDir:   opts.Config.UploadsDir(),
			MaxAge:       time.Duration(opts.Config.RetentionDays) * 24 * time.Hour,
			MaxDiskBytes: opts.Config.MaxDiskBytes,
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, rep)
	}
}

func handleAdminRelay(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.DB == nil || opts.Relay == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "relay not configured"})
			return
		}
		if r.URL.Query().Get("retry_auth") == "1" {
			_, _ = store.ResetAuthPausedRelay(r.Context(), opts.DB, time.Now().UnixMilli())
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		n := opts.Relay.ProcessDue(ctx)
		writeJSON(w, http.StatusOK, map[string]any{
			"relay_mode": opts.Relay.Name(),
			"relayed":    n,
		})
	}
}

func writeUploadErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, upload.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, upload.ErrExpired):
		writeJSON(w, http.StatusGone, map[string]string{"error": err.Error()})
	case errors.Is(err, upload.ErrChecksumMismatch):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
	case errors.Is(err, upload.ErrBadRequest):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func decodeJSON(r *http.Request, maxBytes int64, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBytes))
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
