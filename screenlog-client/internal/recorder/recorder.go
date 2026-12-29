package recorder

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/codec"
	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
	"screenlog-client/internal/ocr"
	"screenlog-client/internal/retention"
)

// StatusSnapshot is written atomically to <data_dir>/recorder-status.json.
type StatusSnapshot struct {
	PID               int                     `json:"pid"`
	Running           bool                    `json:"running"`
	Paused            bool                    `json:"paused"`
	PauseReason       contracts.PauseReason   `json:"pause_reason,omitempty"`
	ActiveReasons     []contracts.PauseReason `json:"active_reasons,omitempty"`
	PermissionMissing bool                    `json:"permission_missing,omitempty"`
	FramesReceived    int64                   `json:"frames_received"`
	FramesRetained    int64                   `json:"frames_retained"`
	FramesSkipped     int64                   `json:"frames_skipped"`
	FramesExcluded    int64                   `json:"frames_excluded"`
	SegmentsSealed    int64                   `json:"segments_sealed"`
	SegmentsRecovered int                     `json:"segments_recovered"`
	ActiveSegmentID   string                  `json:"active_segment_id,omitempty"`
	ActiveSegFrames   int                     `json:"active_seg_frames,omitempty"`
	OCREngine         string                  `json:"ocr_engine,omitempty"`
	OCRQueueDepth     int                     `json:"ocr_queue_depth,omitempty"`
	OCRProcessed      int64                   `json:"ocr_processed,omitempty"`
	OCRFailed         int64                   `json:"ocr_failed,omitempty"`
	OCRDropped        int64                   `json:"ocr_dropped,omitempty"`
	OCRLastLatencyMS  int64                   `json:"ocr_last_latency_ms,omitempty"`
	DiskUsedBytes     int64                   `json:"disk_used_bytes"`
	DiskCapBytes      int64                   `json:"disk_cap_bytes"`
	FreeDiskBytes     int64                   `json:"free_disk_bytes,omitempty"`
	LastError         string                  `json:"last_error,omitempty"`
	UpdatedAt         string                  `json:"updated_at"`
}

// FrameHook is called with uncompressed pixels for each accepted (deduplicated,
// non-excluded) frame — used by Card 3 to run OCR before compression discards
// high-frequency text detail.
type FrameHook func(ctx context.Context, frame capture.CapturedFrame, frameID, segmentID string, frameIndex int)

// Options wires platform capture and encoder factories into Recorder.
type Options struct {
	Config          config.Config
	Engine          capture.Engine
	EncoderFactory  func() (codec.SegmentEncoder, error)
	MasterKey       []byte     // optional 32-byte key when Config.EncryptLocal is true
	OCRQueue        *ocr.Queue // optional async OCR worker queue
	OnFrame         FrameHook
	OnSegmentSealed func(ctx context.Context, seg index.SegmentRow)
	PruneInterval   time.Duration
}

type activeSegment struct {
	id         string
	start      time.Time
	lastTS     time.Time
	width      int
	height     int
	partPath   string
	journalP   string
	framesPath string
	encoder    codec.SegmentEncoder
	frames     []index.FrameRow
}

type pauseUpdate struct {
	reason contracts.PauseReason
	active bool
	ts     time.Time
}

// Recorder orchestrates background capture, pause gating, excluded-app filtering,
// static-frame deduplication, segmented compression, retention pruning, and
// crash-safe recovery.
type Recorder struct {
	cfg            config.Config
	engine         capture.Engine
	encoderFactory func() (codec.SegmentEncoder, error)
	masterKey       []byte
	ocrQueue        *ocr.Queue
	onFrame         FrameHook
	onSegmentSealed func(ctx context.Context, seg index.SegmentRow)
	pruneInterval   time.Duration

	filter    *capture.AppFilter
	dedup     *capture.Deduplicator
	pauses    *capture.PauseState
	pauseEv   chan pauseUpdate
	prevApp   string
	prevTitle string

	ocrMu        sync.Mutex
	pendingOCR   map[string]index.OCRUpdate
	pendingOrder []string

	mu                sync.Mutex
	db                *sql.DB
	lock              *InstanceLock
	active            *activeSegment
	status            StatusSnapshot
	permissionMissing bool
	lastError         string
	diskHalted        bool
}

// New constructs a Recorder from Options.
func New(opts Options) (*Recorder, error) {
	if err := opts.Config.Validate(); err != nil {
		return nil, err
	}
	if opts.Config.EncryptLocal && len(opts.MasterKey) != crypto.KeySize {
		return nil, fmt.Errorf("encrypt_local requires a %d-byte master key", crypto.KeySize)
	}
	if opts.Engine == nil {
		return nil, errors.New("capture engine is required")
	}
	factory := opts.EncoderFactory
	if factory == nil {
		cfg := opts.Config
		factory = func() (codec.SegmentEncoder, error) {
			gop := int(float64(cfg.FragmentSeconds) * cfg.CaptureFPS)
			if gop < 2 {
				gop = 10
			}
			if gop > 60 {
				gop = 60
			}
			return codec.NewSegmentEncoder(codec.Options{
				Codec:           cfg.Codec,
				Quality:         cfg.Quality,
				GOP:             gop,
				FPS:             cfg.CaptureFPS,
				FragmentSeconds: cfg.FragmentSeconds,
				FFmpegPath:      cfg.FFmpegPath,
				HelperPath:      cfg.HelperPath,
			})
		}
	}
	pruneInterval := opts.PruneInterval
	if pruneInterval <= 0 {
		pruneInterval = 5 * time.Minute
	}
	return &Recorder{
		cfg:            opts.Config,
		engine:         opts.Engine,
		encoderFactory: factory,
		masterKey:       opts.MasterKey,
		ocrQueue:        opts.OCRQueue,
		onFrame:         opts.OnFrame,
		onSegmentSealed: opts.OnSegmentSealed,
		pruneInterval:   pruneInterval,
		filter:         capture.NewAppFilter(opts.Config.ExcludedApps, opts.Config.ExcludedBundleIDs),
		dedup:          capture.NewDeduplicator(opts.Config.MinHammingDist),
		pauses:         capture.NewPauseState(),
		pauseEv:        make(chan pauseUpdate, 32),
		pendingOCR:     make(map[string]index.OCRUpdate),
		status: StatusSnapshot{
			PID:          os.Getpid(),
			DiskCapBytes: opts.Config.MaxDiskBytes,
		},
	}, nil
}

// NotifyPause pushes an external pause/resume signal (lock, sleep, display_off,
// user toggle, excluded_app) into the recorder state machine.
func (r *Recorder) NotifyPause(reason contracts.PauseReason, active bool, ts time.Time) {
	if ts.IsZero() {
		ts = time.Now()
	}
	select {
	case r.pauseEv <- pauseUpdate{reason: reason, active: active, ts: ts}:
	default:
	}
}

// SetUserPaused toggles manual user pause.
func (r *Recorder) SetUserPaused(paused bool) {
	r.NotifyPause(contracts.PauseUser, paused, time.Now())
}

// RestoreUserPause re-applies a manual pause synchronously. It must be called
// before Run so that not a single frame is kept while the user expects pause.
func (r *Recorder) RestoreUserPause() {
	r.pauses.Set(contracts.PauseUser, true)
}

// SetPermissionMissing records whether OS screen capture permission is absent.
func (r *Recorder) SetPermissionMissing(missing bool) {
	r.mu.Lock()
	r.permissionMissing = missing
	r.mu.Unlock()
}

// UpdateExcludedApps updates excluded app names/bundle IDs live.
func (r *Recorder) UpdateExcludedApps(names, bundleIDs []string) {
	r.filter.Update(names, bundleIDs)
	if setter, ok := r.engine.(interface{ SetExcluded([]string, []string) error }); ok {
		_ = setter.SetExcluded(names, bundleIDs)
	}
}

// Snapshot returns a copy of the current Recorder status.
func (r *Recorder) Snapshot() StatusSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.status
	st.Paused = r.pauses.IsPaused()
	st.PauseReason = r.pauses.Effective()
	st.ActiveReasons = r.pauses.ActiveReasons()
	st.PermissionMissing = r.permissionMissing
	st.LastError = r.lastError
	st.FramesRetained = r.dedup.Retained
	st.FramesSkipped = r.dedup.Skipped
	if r.active != nil {
		st.ActiveSegmentID = r.active.id
		st.ActiveSegFrames = len(r.active.frames)
	} else {
		st.ActiveSegmentID = ""
		st.ActiveSegFrames = 0
	}
	if r.ocrQueue != nil {
		qs := r.ocrQueue.Stats()
		st.OCREngine = qs.Engine
		st.OCRQueueDepth = qs.QueueDepth
		st.OCRProcessed = qs.Processed
		st.OCRFailed = qs.Failed
		st.OCRDropped = qs.Dropped
		st.OCRLastLatencyMS = qs.LastLatencyMS
	}
	st.UpdatedAt = time.Now().Format(time.RFC3339)
	return st
}

// SetOCRQueue attaches an async OCR worker queue to the Recorder before Run.
func (r *Recorder) SetOCRQueue(q *ocr.Queue) {
	r.mu.Lock()
	r.ocrQueue = q
	r.mu.Unlock()
}

// ApplyOCRResult persists an asynchronous OCR result into SQLite, or buffers
// it safely until the frame's parent segment is flushed.
func (r *Recorder) ApplyOCRResult(ctx context.Context, completed ocr.CompletedJob) {
	upd := index.OCRUpdate{
		FrameID:   completed.Job.FrameID,
		Engine:    completed.Result.Engine,
		Lang:      completed.Result.DetectedLang,
		Text:      completed.Result.FullText,
		LatencyMS: completed.Result.LatencyMS,
	}
	if completed.Err != nil {
		upd.Status = "failed"
		upd.Error = completed.Err.Error()
	} else {
		upd.Status = "done"
	}

	r.ocrMu.Lock()
	defer r.ocrMu.Unlock()

	if r.db != nil {
		updated, err := index.UpdateFrameOCR(ctx, r.db, upd)
		if err != nil {
			log.Printf("update frame ocr %s failed: %v", upd.FrameID, err)
			return
		}
		if updated {
			return
		}
	}
	const maxPending = 512
	if _, exists := r.pendingOCR[upd.FrameID]; !exists {
		if len(r.pendingOrder) >= maxPending {
			evict := r.pendingOrder[0]
			r.pendingOrder = r.pendingOrder[1:]
			delete(r.pendingOCR, evict)
		}
		r.pendingOrder = append(r.pendingOrder, upd.FrameID)
	}
	r.pendingOCR[upd.FrameID] = upd
}

// Run executes the recorder loop until ctx is canceled or the engine stops.
func (r *Recorder) Run(ctx context.Context) error {
	if err := r.cfg.EnsureDirs(); err != nil {
		return err
	}
	lock, err := AcquireLock(r.cfg.DataDir)
	if err != nil {
		return err
	}
	r.lock = lock
	defer lock.Release()

	db, err := index.Open(ctx, r.cfg.DBPath())
	if err != nil {
		return err
	}
	r.ocrMu.Lock()
	r.db = db
	r.ocrMu.Unlock()
	defer func() {
		if r.ocrQueue != nil {
			drainCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = r.ocrQueue.Close(drainCtx)
			cancel()
		}
		r.ocrMu.Lock()
		r.db = nil
		r.ocrMu.Unlock()
		_ = db.Close()
	}()

	// 1. Recover any crashed/incomplete segments left in staging/.
	recRep, err := RecoverStaging(ctx, db, r.cfg.StagingDir(), r.cfg.SegmentsDir())
	if err != nil {
		log.Printf("staging recovery error: %v", err)
	} else if recRep.JournalsFound > 0 || recRep.TempFilesRemoved > 0 {
		log.Printf("recovery: journals=%d recovered=%d corrupt_removed=%d temp_removed=%d",
			recRep.JournalsFound, recRep.SegmentsRecovered, recRep.CorruptRemoved, recRep.TempFilesRemoved)
	}
	r.mu.Lock()
	r.status.Running = true
	r.status.SegmentsRecovered = recRep.SegmentsRecovered
	r.mu.Unlock()

	// 2. Run initial retention & disk-cap prune before opening new segments.
	r.runPrune(ctx)
	r.writeStatusFile()

	// 3. Start capture engine.
	framesCh, enginePauseCh, err := r.engine.Start(ctx)
	if err != nil {
		r.setError(err.Error())
		r.setRunning(false)
		r.writeStatusFile()
		return err
	}
	defer func() { _ = r.engine.Stop() }()

	pruneTicker := time.NewTicker(r.pruneInterval)
	defer pruneTicker.Stop()
	statusTicker := time.NewTicker(5 * time.Second)
	defer statusTicker.Stop()

	var framesDone, pauseDone bool
	for {
		select {
		case <-ctx.Done():
			r.flushActiveSegment(context.Background(), true)
			r.setRunning(false)
			r.writeStatusFile()
			return nil

		case upd := <-r.pauseEv:
			r.applyPause(ctx, upd.reason, upd.active, upd.ts)

		case reason, ok := <-enginePauseCh:
			if !ok {
				pauseDone = true
				enginePauseCh = nil
				if framesDone {
					r.flushActiveSegment(context.Background(), true)
					r.setRunning(false)
					r.writeStatusFile()
					return nil
				}
				continue
			}
			if reason == contracts.PauseNone {
				// Fallback channel only carries generic resume if engine didn't call NotifyPause.
				continue
			}
			r.applyPause(ctx, reason, true, time.Now())

		case frame, ok := <-framesCh:
			if !ok {
				framesDone = true
				framesCh = nil
				if pauseDone || enginePauseCh == nil {
					r.flushActiveSegment(context.Background(), true)
					r.setRunning(false)
					r.writeStatusFile()
					return nil
				}
				continue
			}
			r.handleFrame(ctx, frame)

		case <-pruneTicker.C:
			r.runPrune(ctx)
			r.writeStatusFile()

		case <-statusTicker.C:
			r.writeStatusFile()
		}
	}
}

func (r *Recorder) applyPause(ctx context.Context, reason contracts.PauseReason, active bool, ts time.Time) {
	changed, paused, eff := r.pauses.Set(reason, active)
	if !changed {
		return
	}
	if paused {
		_ = index.RecordPauseEvent(ctx, r.db, ts.UnixMilli(), "paused", string(eff))
		// Seal active segment on pause so gaps stay cleanly bounded and staging stays empty.
		r.flushActiveSegment(ctx, true)
		r.dedup.Reset()
		r.prevApp = ""
		r.prevTitle = ""
		log.Printf("recording paused (reason=%s)", eff)
	} else {
		_ = index.RecordPauseEvent(ctx, r.db, ts.UnixMilli(), "resumed", string(reason))
		log.Printf("recording resumed (cleared=%s)", reason)
	}
	if pauser, ok := r.engine.(interface{ SetPaused(bool) error }); ok {
		// Do not pause the helper when excluded_app is the only reason, otherwise
		// we stop seeing foreground-app frames that tell us the user switched away.
		onlyExcluded := len(r.pauses.ActiveReasons()) == 1 && eff == contracts.PauseExcluded
		_ = pauser.SetPaused(paused && !onlyExcluded)
	}
	r.writeStatusFile()
}

func (r *Recorder) handleFrame(ctx context.Context, frame capture.CapturedFrame) {
	if frame.Image == nil {
		return
	}
	ts := frame.CapturedAt
	if ts.IsZero() {
		ts = time.Now()
	}

	r.mu.Lock()
	r.status.FramesReceived++
	r.mu.Unlock()

	// Defense-in-depth exclusion check BEFORE hashing, OCR, or encoding.
	if r.filter.IsExcluded(frame.AppName, frame.AppBundleID) {
		r.mu.Lock()
		r.status.FramesExcluded++
		r.mu.Unlock()
		r.applyPause(ctx, contracts.PauseExcluded, true, ts)
		return
	}
	// If we previously paused only because of an excluded app, receiving a
	// non-excluded frame resumes recording immediately.
	if r.pauses.Effective() == contracts.PauseExcluded {
		r.applyPause(ctx, contracts.PauseExcluded, false, ts)
	}
	if r.pauses.IsPaused() {
		return
	}

	if r.diskHalted {
		// Re-check disk headroom periodically before resuming writes.
		if r.checkDiskHeadroom(ctx) {
			r.diskHalted = false
			r.setError("")
		} else {
			return
		}
	}

	// Static / near-duplicate frame skip via dHash64. Always retain when the
	// foreground app or window title changed so switching between minimalist
	// or text-heavy windows is never silently dropped.
	ctxChanged := frame.AppName != r.prevApp || frame.WindowTitle != r.prevTitle
	if ctxChanged {
		r.dedup.Reset()
	}
	hash, keep, _ := r.dedup.Check(frame.Image)
	if !keep {
		return
	}
	r.prevApp = frame.AppName
	r.prevTitle = frame.WindowTitle

	b := frame.Image.Bounds()
	w := codec.EvenDim(b.Dx())
	h := codec.EvenDim(b.Dy())
	if w < 2 || h < 2 {
		return
	}

	// Rotate segment on resolution change, duration cap, or frame cap.
	if r.active != nil {
		elapsed := ts.Sub(r.active.start)
		if r.active.width != w || r.active.height != h ||
			elapsed >= time.Duration(r.cfg.SegmentSeconds)*time.Second ||
			len(r.active.frames) >= r.cfg.MaxSegmentFrames {
			r.flushActiveSegment(ctx, false)
			if !r.checkDiskHeadroom(ctx) {
				r.diskHalted = true
				return
			}
		}
	}

	if r.active == nil {
		if err := r.openSegment(ts, w, h, frame.DisplayID); err != nil {
			r.setError(err.Error())
			log.Printf("open segment failed: %v", err)
			return
		}
	}

	seg := r.active
	frameIdx := len(seg.frames)
	frameID := newUUIDv4()

	// Hook for external consumers & async pre-compression OCR queue.
	if r.onFrame != nil {
		r.onFrame(ctx, frame, frameID, seg.id, frameIdx)
	}
	if r.ocrQueue != nil {
		if ok := r.ocrQueue.Submit(ocr.Job{
			FrameID:     frameID,
			SegmentID:   seg.id,
			FrameIndex:  frameIdx,
			CapturedAt:  ts,
			AppName:     frame.AppName,
			WindowTitle: frame.WindowTitle,
			Image:       frame.Image,
			Languages:   r.cfg.OCRLanguages,
		}); !ok {
			log.Printf("ocr queue full; frame %s left pending for backfill", frameID)
		}
	}

	if err := seg.encoder.WriteFrame(ctx, ts, frame.Image); err != nil {
		r.setError(err.Error())
		log.Printf("encode frame failed in segment %s: %v", seg.id, err)
		r.flushActiveSegment(ctx, true)
		return
	}

	fRow := index.FrameRow{
		FrameID:     frameID,
		SegmentID:   seg.id,
		FrameIndex:  frameIdx,
		TSMs:        ts.UnixMilli(),
		AppName:     frame.AppName,
		AppBundleID: frame.AppBundleID,
		WindowTitle: frame.WindowTitle,
		DHash:       hash,
		OCRStatus:   "pending",
	}
	seg.frames = append(seg.frames, fRow)
	seg.lastTS = ts

	_ = appendFrameLog(seg.framesPath, fRow)
	_ = writeJournal(seg.journalP, SegmentJournal{
		SegmentID:  seg.id,
		DeviceID:   r.cfg.DeviceID,
		DisplayID:  frame.DisplayID,
		Codec:      r.cfg.Codec,
		StartTSMs:  seg.start.UnixMilli(),
		LastTSMs:   seg.lastTS.UnixMilli(),
		Width:      seg.width,
		Height:     seg.height,
		FrameCount: len(seg.frames),
		PartPath:   seg.partPath,
		FramesPath: seg.framesPath,
	})
}

func (r *Recorder) openSegment(start time.Time, width, height, displayID int) error {
	if displayID <= 0 {
		displayID = r.cfg.DisplayID
	}
	enc, err := r.encoderFactory()
	if err != nil {
		return fmt.Errorf("create segment encoder: %w", err)
	}
	id := newUUIDv4()
	partPath := filepath.Join(r.cfg.StagingDir(), id+".mp4.part")
	journalP := filepath.Join(r.cfg.StagingDir(), id+".journal.json")
	framesPath := filepath.Join(r.cfg.StagingDir(), id+".frames.ndjson")

	if err := enc.Open(partPath, width, height); err != nil {
		return fmt.Errorf("open segment encoder: %w", err)
	}
	seg := &activeSegment{
		id:         id,
		start:      start,
		lastTS:     start,
		width:      width,
		height:     height,
		partPath:   partPath,
		journalP:   journalP,
		framesPath: framesPath,
		encoder:    enc,
	}
	_ = writeJournal(journalP, SegmentJournal{
		SegmentID:  id,
		DeviceID:   r.cfg.DeviceID,
		DisplayID:  displayID,
		Codec:      r.cfg.Codec,
		StartTSMs:  start.UnixMilli(),
		LastTSMs:   start.UnixMilli(),
		Width:      width,
		Height:     height,
		PartPath:   partPath,
		FramesPath: framesPath,
	})
	r.mu.Lock()
	r.active = seg
	r.mu.Unlock()
	return nil
}

func (r *Recorder) flushActiveSegment(ctx context.Context, resetDedup bool) {
	r.mu.Lock()
	seg := r.active
	r.active = nil
	r.mu.Unlock()

	if seg == nil {
		return
	}
	if resetDedup {
		r.dedup.Reset()
	}

	out, err := seg.encoder.Close(ctx)
	if err != nil || len(seg.frames) == 0 {
		if err != nil && len(seg.frames) > 0 {
			log.Printf("close segment %s failed: %v", seg.id, err)
			r.setError(err.Error())
		}
		_ = os.Remove(seg.partPath)
		_ = os.Remove(seg.framesPath)
		_ = os.Remove(seg.journalP)
		return
	}

	finalPath := SegmentTargetPath(r.cfg.SegmentsDir(), seg.start, seg.id, r.cfg.EncryptLocal)
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
		log.Printf("mkdir segment dir failed: %v", err)
		return
	}

	var plainBytes, cipherBytes int64
	var shaPlain, shaCipher string
	plainBytes = out.ByteSize
	shaPlain = out.SHA256Hex

	if r.cfg.EncryptLocal {
		raw, err := os.ReadFile(seg.partPath)
		if err != nil {
			log.Printf("read segment for encryption failed: %v", err)
			return
		}
		dek, err := crypto.DeriveDEK(r.masterKey, seg.id)
		if err != nil {
			log.Printf("derive DEK failed: %v", err)
			return
		}
		sealed, err := crypto.SealBytes(dek, seg.id, raw)
		if err != nil {
			log.Printf("encrypt segment failed: %v", err)
			return
		}
		tmpOut := finalPath + ".tmp"
		if err := os.WriteFile(tmpOut, sealed, 0o600); err != nil {
			log.Printf("write encrypted segment failed: %v", err)
			return
		}
		if err := os.Rename(tmpOut, finalPath); err != nil {
			log.Printf("rename encrypted segment failed: %v", err)
			_ = os.Remove(tmpOut)
			return
		}
		_ = os.Remove(seg.partPath)
		cipherBytes = int64(len(sealed))
		sum := sha256.Sum256(sealed)
		shaCipher = hex.EncodeToString(sum[:])
	} else {
		if err := os.Rename(seg.partPath, finalPath); err != nil {
			log.Printf("promote segment %s failed: %v", seg.id, err)
			return
		}
	}

	row := index.SegmentRow{
		SegmentID:      seg.id,
		DeviceID:       r.cfg.DeviceID,
		DisplayID:      r.cfg.DisplayID,
		StartTSMs:      seg.start.UnixMilli(),
		EndTSMs:        seg.lastTS.UnixMilli(),
		Codec:          out.Codec,
		FrameCount:     len(seg.frames),
		Width:          out.Width,
		Height:         out.Height,
		LocalPath:      finalPath,
		PlaintextBytes: plainBytes,
		CipherBytes:    cipherBytes,
		SHA256Plain:    shaPlain,
		SHA256Cipher:   shaCipher,
		UploadState:    "local",
		CreatedAtMs:    time.Now().UnixMilli(),
	}
	r.ocrMu.Lock()
	for i := range seg.frames {
		if upd, ok := r.pendingOCR[seg.frames[i].FrameID]; ok {
			seg.frames[i].OCREngine = upd.Engine
			seg.frames[i].OCRLang = upd.Lang
			seg.frames[i].OCRText = upd.Text
			seg.frames[i].OCRStatus = upd.Status
			seg.frames[i].OCRLatencyMS = upd.LatencyMS
			seg.frames[i].OCRError = upd.Error
			delete(r.pendingOCR, seg.frames[i].FrameID)
		}
	}
	saveErr := index.SaveSegmentWithFrames(ctx, r.db, row, seg.frames)
	r.ocrMu.Unlock()
	if saveErr != nil {
		log.Printf("save segment %s to sqlite failed: %v", seg.id, saveErr)
		r.setError(saveErr.Error())
		return
	}

	_ = os.Remove(seg.framesPath)
	_ = os.Remove(seg.journalP)

	r.mu.Lock()
	r.status.SegmentsSealed++
	r.mu.Unlock()

	if r.onSegmentSealed != nil {
		r.onSegmentSealed(ctx, row)
	}

	r.runPrune(ctx)
	r.writeStatusFile()
}

func (r *Recorder) runPrune(ctx context.Context) {
	rep, err := retention.Prune(ctx, r.db, retention.Policy{
		DataDir:      r.cfg.DataDir,
		SegmentsDir:  r.cfg.SegmentsDir(),
		MaxAge:       time.Duration(r.cfg.RetentionDays) * 24 * time.Hour,
		MaxDiskBytes: r.cfg.MaxDiskBytes,
	})
	if err != nil {
		log.Printf("retention prune failed: %v", err)
		return
	}
	if rep.ExpiredDeleted > 0 || rep.CapDeleted > 0 || rep.OrphansDeleted > 0 {
		log.Printf("prune: expired=%d cap=%d orphans=%d freed=%dB remaining=%dB",
			rep.ExpiredDeleted, rep.CapDeleted, rep.OrphansDeleted, rep.BytesFreed, rep.RemainingBytes)
	}
	r.mu.Lock()
	r.status.DiskUsedBytes = rep.RemainingBytes
	r.mu.Unlock()
}

func (r *Recorder) checkDiskHeadroom(ctx context.Context) bool {
	if r.cfg.MinFreeDiskBytes <= 0 {
		return true
	}
	free, err := FreeDiskBytes(r.cfg.DataDir)
	if err != nil {
		return true
	}
	r.mu.Lock()
	r.status.FreeDiskBytes = free
	r.mu.Unlock()
	if free >= r.cfg.MinFreeDiskBytes {
		return true
	}
	r.runPrune(ctx)
	free, err = FreeDiskBytes(r.cfg.DataDir)
	if err == nil && free >= r.cfg.MinFreeDiskBytes {
		return true
	}
	msg := fmt.Sprintf("free disk %d bytes below safety floor %d bytes; pausing new segments", free, r.cfg.MinFreeDiskBytes)
	r.setError(msg)
	log.Print("recorder warning: " + msg)
	return false
}

func (r *Recorder) setRunning(running bool) {
	r.mu.Lock()
	r.status.Running = running
	r.mu.Unlock()
}

func (r *Recorder) setError(msg string) {
	r.mu.Lock()
	r.lastError = msg
	r.mu.Unlock()
}

func (r *Recorder) writeStatusFile() {
	snap := r.Snapshot()
	if used, err := retention.DirSize(r.cfg.DataDir); err == nil {
		snap.DiskUsedBytes = used
	}
	if free, err := FreeDiskBytes(r.cfg.DataDir); err == nil {
		snap.FreeDiskBytes = free
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	data = append(data, '\n')
	path := filepath.Join(r.cfg.DataDir, "recorder-status.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// ParseMasterKeyHex decodes a 64-hex-char AES-256 master key.
func ParseMasterKeyHex(hexStr string) ([]byte, error) {
	s := strings.TrimSpace(hexStr)
	key, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid master key hex: %w", err)
	}
	if len(key) != crypto.KeySize {
		return nil, fmt.Errorf("master key must be %d bytes (%d hex chars)", crypto.KeySize, crypto.KeySize*2)
	}
	return key, nil
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
