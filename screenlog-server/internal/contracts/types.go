package contracts

import "time"

// APIVersion matches screenlog-client wire contract version.
const APIVersion = "v1"

// SegmentManifest mirrors the client manifest contract.
type SegmentManifest struct {
	SchemaVersion  int       `json:"schema_version"`
	SegmentID      string    `json:"segment_id"`
	DeviceID       string    `json:"device_id"`
	DisplayID      int       `json:"display_id"`
	StartTime      time.Time `json:"start_time"`
	EndTime        time.Time `json:"end_time"`
	Codec          string    `json:"codec"`
	FrameCount     int       `json:"frame_count"`
	Width          int       `json:"width"`
	Height         int       `json:"height"`
	PlaintextBytes int64     `json:"plaintext_bytes"`
	CipherBytes    int64     `json:"cipher_bytes"`
	SHA256Plain    string    `json:"sha256_plain"`
	SHA256Cipher   string    `json:"sha256_cipher"`
	EncryptionMode string    `json:"encryption_mode"`
	KeyID          string    `json:"key_id,omitempty"`
	WrappedDEK     string    `json:"wrapped_dek,omitempty"`
	StorageKey     string    `json:"storage_key,omitempty"`
}

// FrameRecord mirrors indexed OCR frame metadata.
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

// TimelineBlock represents a merged contiguous activity interval.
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

// DeviceRegisterRequest registers or updates a client device.
type DeviceRegisterRequest struct {
	DeviceID    string `json:"device_id"`
	DisplayName string `json:"display_name,omitempty"`
	Platform    string `json:"platform,omitempty"`
}

// DeviceInfo summarizes a registered device on the server.
type DeviceInfo struct {
	DeviceID     string `json:"device_id"`
	DisplayName  string `json:"display_name"`
	Platform     string `json:"platform"`
	CreatedAt    string `json:"created_at"`
	LastSeenAt   string `json:"last_seen_at"`
	SegmentCount int    `json:"segment_count"`
	FrameCount   int    `json:"frame_count"`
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

// SegmentPartResponse acknowledges one uploaded ciphertext chunk.
type SegmentPartResponse struct {
	UploadID string `json:"upload_id"`
	Part     int    `json:"part"`
	Size     int64  `json:"size_bytes"`
	SHA256   string `json:"sha256"`
	ETag     string `json:"etag"`
}

// SegmentCommitRequest finalizes a chunked segment upload.
type SegmentCommitRequest struct {
	SHA256Cipher string `json:"sha256_cipher"`
	TotalParts   int    `json:"total_parts"`
}

// SegmentCommitResponse reports commit and relay status for a segment.
type SegmentCommitResponse struct {
	SegmentID    string `json:"segment_id"`
	StorageState string `json:"storage_state"` // staged | relayed | relay_failed | auth_paused | deleted
	RemoteKey    string `json:"remote_key,omitempty"`
	CipherBytes  int64  `json:"cipher_bytes"`
	SHA256Cipher string `json:"sha256_cipher"`
}

// SegmentSummary exposes server-stored segment metadata without decrypting it.
type SegmentSummary struct {
	SegmentID      string `json:"segment_id"`
	DeviceID       string `json:"device_id"`
	DisplayID      int    `json:"display_id"`
	StartTime      string `json:"start_time"`
	EndTime        string `json:"end_time"`
	Codec          string `json:"codec"`
	FrameCount     int    `json:"frame_count"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	PlaintextBytes int64  `json:"plaintext_bytes"`
	CipherBytes    int64  `json:"cipher_bytes"`
	SHA256Cipher   string `json:"sha256_cipher"`
	EncryptionMode string `json:"encryption_mode"`
	KeyID          string `json:"key_id,omitempty"`
	StorageState   string `json:"storage_state"`
	RemoteKey      string `json:"remote_key,omitempty"`
	RelayError     string `json:"relay_error,omitempty"`
	RelayAttempts  int    `json:"relay_attempts,omitempty"`
	RelayedAt      string `json:"relayed_at,omitempty"`
	CreatedAt      string `json:"created_at,omitempty"`
}

// UploadSessionSummary summarizes a resumable chunked upload session.
type UploadSessionSummary struct {
	UploadID      string `json:"upload_id"`
	SegmentID     string `json:"segment_id"`
	DeviceID      string `json:"device_id"`
	ChunkSize     int64  `json:"chunk_size"`
	TotalParts    int    `json:"total_parts"`
	ReceivedParts int    `json:"received_parts"`
	Status        string `json:"status"` // open | committed | expired
	ExpiresAt     string `json:"expires_at"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

// OCRJobSummary summarizes a server-side cloud OCR job for management views.
type OCRJobSummary struct {
	JobID          string     `json:"job_id"`
	FrameID        string     `json:"frame_id"`
	DeviceID       string     `json:"device_id"`
	CapturedAt     string     `json:"captured_at,omitempty"`
	AppName        string     `json:"app_name,omitempty"`
	WindowTitle    string     `json:"window_title,omitempty"`
	Status         string     `json:"status"` // queued | done | failed | purged
	Engine         string     `json:"engine"`
	FullText       string     `json:"full_text,omitempty"`
	Blocks         []OCRBlock `json:"blocks,omitempty"`
	LatencyMS      int64      `json:"latency_ms,omitempty"`
	Error          string     `json:"error,omitempty"`
	SkipIndex      bool       `json:"skip_index,omitempty"`
	RetentionHours int        `json:"retention_hours,omitempty"`
	CreatedAt      string     `json:"created_at"`
	UpdatedAt      string     `json:"updated_at"`
}

// PauseEventRecord represents a synced pause/resume audit event.
type PauseEventRecord struct {
	DeviceID   string    `json:"device_id"`
	OccurredAt time.Time `json:"occurred_at"`
	State      string    `json:"state"` // "paused" | "resumed"
	Reason     string    `json:"reason"`
}

// FrameSyncRequest uploads pre-OCR'd frame metadata/text and optional pause events
// so the server can provide multi-device full-text search, web timeline, and MCP.
type FrameSyncRequest struct {
	DeviceID    string             `json:"device_id"`
	Frames      []FrameRecord      `json:"frames,omitempty"`
	PauseEvents []PauseEventRecord `json:"pause_events,omitempty"`
}

// FrameSyncResponse reports accepted sync counts.
type FrameSyncResponse struct {
	AcceptedFrames int `json:"accepted_frames"`
	AcceptedPauses int `json:"accepted_pauses"`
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
	Box        [4]float32 `json:"box"`
}

// OCRJobResponse returns structured OCR output from a server worker.
type OCRJobResponse struct {
	JobID     string     `json:"job_id"`
	FrameID   string     `json:"frame_id"`
	Status    string     `json:"status"` // "queued" | "done" | "failed" | "purged"
	Engine    string     `json:"engine"`
	FullText  string     `json:"full_text,omitempty"`
	Blocks    []OCRBlock `json:"blocks,omitempty"`
	LatencyMS int64      `json:"latency_ms,omitempty"`
	Error     string     `json:"error,omitempty"`
}
