package ocr

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"screenlog-server/internal/contracts"
	"screenlog-server/internal/store"
)

const maxDecodedImageBytes = 24 << 20 // 24 MiB single frame cap

// ErrInvalidJob indicates a malformed OCR job request.
var ErrInvalidJob = errors.New("invalid OCR job request")

// Manager runs optional asynchronous server-side OCR jobs, persists metadata
// in SQLite, enforces temporary image cleanup (retention_hours=0 deletes
// immediately after recognition), and optionally indexes completed text.
type Manager struct {
	db                   *sql.DB
	worker               Worker
	stagingDir           string
	defaultRetentionHrs  int
	workers              int
	maxQueue             int
	now                  func() time.Time

	ch   chan queuedJob
	wg   sync.WaitGroup
	once sync.Once
	stop chan struct{}
}

type queuedJob struct {
	row store.OCRJobRow
}

// ManagerOptions configures the server OCR manager.
type ManagerOptions struct {
	DB                    *sql.DB
	Worker                Worker
	StagingDir            string
	DefaultRetentionHours int
	Workers               int
	QueueSize             int
	Now                   func() time.Time
}

// NewManager starts a bounded background worker pool for OCR jobs.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.DB == nil {
		return nil, errors.New("ocr manager requires SQLite DB")
	}
	if opts.Worker == nil {
		opts.Worker = DisabledWorker{}
	}
	if opts.StagingDir == "" {
		return nil, errors.New("ocr manager requires stagingDir")
	}
	if err := os.MkdirAll(opts.StagingDir, 0o700); err != nil {
		return nil, err
	}
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	if opts.QueueSize < 1 {
		opts.QueueSize = 16
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	m := &Manager{
		db:                  opts.DB,
		worker:              opts.Worker,
		stagingDir:          opts.StagingDir,
		defaultRetentionHrs: opts.DefaultRetentionHours,
		workers:             opts.Workers,
		maxQueue:            opts.QueueSize,
		now:                 opts.Now,
		ch:                  make(chan queuedJob, opts.QueueSize),
		stop:                make(chan struct{}),
	}
	for i := 0; i < m.workers; i++ {
		m.wg.Add(1)
		go m.runWorker()
	}
	return m, nil
}

// WorkerName returns the active OCR engine name.
func (m *Manager) WorkerName() string {
	return m.worker.Name()
}

// Close stops workers gracefully after draining pending channel items.
func (m *Manager) Close() {
	m.once.Do(func() {
		close(m.stop)
		close(m.ch)
	})
	m.wg.Wait()
}

// Submit validates and enqueues an OCR job. Returns the queued OCRJobResponse.
func (m *Manager) Submit(ctx context.Context, req contracts.OCRJobRequest) (contracts.OCRJobResponse, error) {
	if strings.TrimSpace(req.ImageBase64) == "" {
		return contracts.OCRJobResponse{}, fmt.Errorf("%w: image_base64 is required", ErrInvalidJob)
	}
	mime := strings.ToLower(strings.TrimSpace(req.ImageMIME))
	ext := ""
	switch mime {
	case "", "image/png":
		mime = "image/png"
		ext = ".png"
	case "image/jpeg", "image/jpg":
		mime = "image/jpeg"
		ext = ".jpg"
	case "image/webp":
		mime = "image/webp"
		ext = ".webp"
	default:
		return contracts.OCRJobResponse{}, fmt.Errorf("%w: unsupported image_mime %q", ErrInvalidJob, req.ImageMIME)
	}

	if m.worker.Name() == "disabled" {
		return contracts.OCRJobResponse{}, ErrDisabled
	}

	imgBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.ImageBase64))
	if err != nil {
		return contracts.OCRJobResponse{}, fmt.Errorf("%w: invalid base64 image: %v", ErrInvalidJob, err)
	}
	if len(imgBytes) == 0 || len(imgBytes) > maxDecodedImageBytes {
		return contracts.OCRJobResponse{}, fmt.Errorf("%w: decoded image size %d out of bounds", ErrInvalidJob, len(imgBytes))
	}

	now := m.now()
	nowMs := now.UnixMilli()
	jobID := newJobID()
	frameID := strings.TrimSpace(req.FrameID)
	if frameID == "" {
		frameID = jobID
	}
	deviceID := strings.TrimSpace(req.DeviceID)
	if deviceID == "" {
		deviceID = "unknown-device"
	}
	retHrs := req.RetentionHours
	if retHrs <= 0 {
		retHrs = m.defaultRetentionHrs
	}
	if retHrs < 0 {
		retHrs = 0
	}
	var expiresMs int64
	if retHrs > 0 {
		expiresMs = now.Add(time.Duration(retHrs) * time.Hour).UnixMilli()
	}

	imgPath := filepath.Join(m.stagingDir, jobID+ext)
	if err := os.WriteFile(imgPath, imgBytes, 0o600); err != nil {
		return contracts.OCRJobResponse{}, fmt.Errorf("stage ocr image: %w", err)
	}

	var capMs int64
	if !req.CapturedAt.IsZero() {
		capMs = req.CapturedAt.UnixMilli()
	}
	row := store.OCRJobRow{
		JobID:          jobID,
		FrameID:        frameID,
		DeviceID:       deviceID,
		CapturedAtMs:   capMs,
		AppName:        strings.TrimSpace(req.AppName),
		WindowTitle:    strings.TrimSpace(req.WindowTitle),
		Languages:      req.Languages,
		Status:         "queued",
		Engine:         m.worker.Name(),
		ImagePath:      imgPath,
		ImageMIME:      mime,
		RetentionHours: retHrs,
		SkipIndex:      req.SkipIndex,
		ExpiresAtMs:    expiresMs,
		CreatedAtMs:    nowMs,
		UpdatedAtMs:    nowMs,
	}
	if err := store.InsertOCRJob(ctx, m.db, row); err != nil {
		_ = os.Remove(imgPath)
		return contracts.OCRJobResponse{}, err
	}

	select {
	case m.ch <- queuedJob{row: row}:
		return toResponse(row), nil
	default:
		_ = os.Remove(imgPath)
		row.Status = "failed"
		row.ImagePath = ""
		row.Error = "ocr queue is full"
		row.UpdatedAtMs = m.now().UnixMilli()
		_ = store.UpdateOCRJob(ctx, m.db, row)
		return contracts.OCRJobResponse{}, errors.New("ocr queue is full")
	}
}

// Get returns the current status and recognized text of an OCR job.
func (m *Manager) Get(ctx context.Context, jobID string) (*contracts.OCRJobResponse, error) {
	row, err := store.GetOCRJob(ctx, m.db, strings.TrimSpace(jobID))
	if err != nil || row == nil {
		return nil, err
	}
	resp := toResponse(*row)
	return &resp, nil
}

func (m *Manager) runWorker() {
	defer m.wg.Done()
	for qj := range m.ch {
		m.processOne(qj.row)
	}
}

func (m *Manager) processOne(row store.OCRJobRow) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	imgBytes, err := os.ReadFile(row.ImagePath)
	if err != nil {
		row.Status = "failed"
		row.Error = fmt.Sprintf("read staged image: %v", err)
		row.ImagePath = ""
		row.UpdatedAtMs = m.now().UnixMilli()
		_ = store.UpdateOCRJob(ctx, m.db, row)
		return
	}

	res, err := m.worker.Process(ctx, Job{
		JobID:     row.JobID,
		FrameID:   row.FrameID,
		ImageData: imgBytes,
		ImageMIME: row.ImageMIME,
		ImagePath: row.ImagePath,
		Languages: row.Languages,
	})

	now := m.now()
	row.UpdatedAtMs = now.UnixMilli()
	row.LatencyMS = res.LatencyMS
	if res.Engine != "" {
		row.Engine = res.Engine
	}
	if err != nil {
		row.Status = "failed"
		row.Error = err.Error()
	} else {
		row.Status = "done"
		row.FullText = res.FullText
		row.Blocks = res.Blocks
		// Index recognized text only when client allows server-side indexing (!SkipIndex)
		// and a frame timestamp was provided.
		if !row.SkipIndex && row.CapturedAtMs > 0 && row.DeviceID != "" && strings.TrimSpace(res.FullText) != "" {
			_, _ = store.UpsertFrames(ctx, m.db, row.DeviceID, []contracts.FrameRecord{{
				FrameID:     row.FrameID,
				DeviceID:    row.DeviceID,
				CapturedAt:  time.UnixMilli(row.CapturedAtMs),
				AppName:     row.AppName,
				WindowTitle: row.WindowTitle,
				OCREngine:   row.Engine,
				OCRText:     res.FullText,
			}}, now)
		}
	}

	// Respect retention_hours: 0 means delete temporary image immediately after OCR.
	if row.RetentionHours <= 0 {
		_ = os.Remove(row.ImagePath)
		row.ImagePath = ""
		row.ExpiresAtMs = 0
	} else if row.ExpiresAtMs <= 0 {
		row.ExpiresAtMs = now.Add(time.Duration(row.RetentionHours) * time.Hour).UnixMilli()
	}
	_ = store.UpdateOCRJob(ctx, m.db, row)
}

func toResponse(r store.OCRJobRow) contracts.OCRJobResponse {
	return contracts.OCRJobResponse{
		JobID:     r.JobID,
		FrameID:   r.FrameID,
		Status:    r.Status,
		Engine:    r.Engine,
		FullText:  r.FullText,
		Blocks:    r.Blocks,
		LatencyMS: r.LatencyMS,
		Error:     r.Error,
	}
}

func newJobID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "ocr_" + hex.EncodeToString(b[:])
}
