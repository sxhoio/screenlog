package contracts

import "time"

// APIVersion defines the client-server wire contract version.
const APIVersion = "v1"

// PauseReason identifies why capture is paused.
type PauseReason string

const (
	PauseNone     PauseReason = ""
	PauseUser     PauseReason = "user"
	PauseLock     PauseReason = "lock"
	PauseSleep    PauseReason = "sleep"
	PauseDisplay  PauseReason = "display_off"
	PauseExcluded PauseReason = "excluded_app"
)

// SegmentManifest describes a finalized video segment and its encrypted payload.
type SegmentManifest struct {
	SchemaVersion  int       `json:"schema_version"`
	SegmentID      string    `json:"segment_id"`
	DeviceID       string    `json:"device_id"`
	DisplayID      int       `json:"display_id"`
	StartTime      time.Time `json:"start_time"`
	EndTime        time.Time `json:"end_time"`
	Codec          string    `json:"codec"` // "hevc_hvc1" | "av1"
	FrameCount     int       `json:"frame_count"`
	Width          int       `json:"width"`
	Height         int       `json:"height"`
	PlaintextBytes int64     `json:"plaintext_bytes"`
	CipherBytes    int64     `json:"cipher_bytes"`
	SHA256Plain    string    `json:"sha256_plain"`
	SHA256Cipher   string    `json:"sha256_cipher"`
	EncryptionMode string    `json:"encryption_mode"` // "e2ee" | "relay_ocr_envelope"
	KeyID          string    `json:"key_id,omitempty"`
	WrappedDEK     string    `json:"wrapped_dek,omitempty"` // base64url when envelope-encrypted
	StorageKey     string    `json:"storage_key,omitempty"`
}

// FrameRecord stores metadata and OCR text for one retained (deduplicated) frame.
type FrameRecord struct {
	FrameID     string    `json:"frame_id"`
	SegmentID   string    `json:"segment_id"`
	DeviceID    string    `json:"device_id,omitempty"`
	FrameIndex  int       `json:"frame_index"`
	CapturedAt  time.Time `json:"captured_at"`
	AppName     string    `json:"app_name"`
	AppBundleID string    `json:"app_bundle_id,omitempty"`
	WindowTitle string    `json:"window_title"`
	DHash       uint64    `json:"dhash"`
	OCREngine   string    `json:"ocr_engine"`
	OCRLang     string    `json:"ocr_lang,omitempty"`
	OCRText     string    `json:"ocr_text"`
}

// PauseEventRecord represents a pause/resume audit event synced to the server.
type PauseEventRecord struct {
	DeviceID   string    `json:"device_id"`
	OccurredAt time.Time `json:"occurred_at"`
	State      string    `json:"state"` // "paused" | "resumed"
	Reason     string    `json:"reason"`
}

// FrameSyncRequest uploads pre-OCR'd frame metadata/text and pause events to POST /v1/index/frames.
type FrameSyncRequest struct {
	DeviceID    string             `json:"device_id"`
	Frames      []FrameRecord      `json:"frames,omitempty"`
	PauseEvents []PauseEventRecord `json:"pause_events,omitempty"`
}

// FrameSyncResponse reports accepted sync counts from POST /v1/index/frames.
type FrameSyncResponse struct {
	AcceptedFrames int `json:"accepted_frames"`
	AcceptedPauses int `json:"accepted_pauses"`
}

// TimelineBlock represents a merged contiguous activity interval for MCP/UI output.
type TimelineBlock struct {
	StartTime   time.Time `json:"start_time"`
	EndTime     time.Time `json:"end_time"`
	DurationSec int       `json:"duration_sec"`
	AppName     string    `json:"app_name"`
	WindowTitle string    `json:"window_title"`
	FrameCount  int       `json:"frame_count"`
	SummaryText string    `json:"summary_text"`
	SegmentIDs  []string  `json:"segment_ids"`
}

// SegmentUploadInitRequest initializes a chunked segment upload to the server.
type SegmentUploadInitRequest struct {
	Manifest   SegmentManifest `json:"manifest"`
	ChunkSize  int64           `json:"chunk_size"`
	TotalParts int             `json:"total_parts"`
}

// SegmentUploadInitResponse returns the upload session identifier and target.
type SegmentUploadInitResponse struct {
	UploadID     string   `json:"upload_id"`
	AlreadySaved bool     `json:"already_saved,omitempty"`
	Received     []int    `json:"received_parts,omitempty"`
	ExpiresAt    string   `json:"expires_at"`
	StorageState string   `json:"storage_state,omitempty"`
	RemoteKey    string   `json:"remote_key,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

// OCRJobRequest submits a single frame image (or server-side ref) for cloud OCR.
type OCRJobRequest struct {
	FrameID        string    `json:"frame_id"`
	DeviceID       string    `json:"device_id"`
	CapturedAt     time.Time `json:"captured_at"`
	AppName        string    `json:"app_name"`
	WindowTitle    string    `json:"window_title"`
	Languages      []string  `json:"languages,omitempty"`
	ImageMIME      string    `json:"image_mime"`
	ImageBase64    string    `json:"image_base64"`
	RetentionHours int       `json:"retention_hours,omitempty"`
	SkipIndex      bool      `json:"skip_index,omitempty"`
}

// OCRBlock represents a recognized text line with normalized bounding box [0..1].
type OCRBlock struct {
	Text       string     `json:"text"`
	Confidence float32    `json:"confidence"`
	Box        [4]float32 `json:"box"` // x, y, width, height
}

// OCRJobResponse returns structured OCR output from a server worker.
type OCRJobResponse struct {
	JobID     string     `json:"job_id"`
	FrameID   string     `json:"frame_id"`
	Status    string     `json:"status"` // "queued" | "done" | "failed"
	Engine    string     `json:"engine"`
	FullText  string     `json:"full_text,omitempty"`
	Blocks    []OCRBlock `json:"blocks,omitempty"`
	LatencyMS int64      `json:"latency_ms,omitempty"`
	Error     string     `json:"error,omitempty"`
}
