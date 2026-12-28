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
	FrameIndex  int       `json:"frame_index"`
	CapturedAt  time.Time `json:"captured_at"`
	AppName     string    `json:"app_name"`
	AppBundleID string    `json:"app_bundle_id,omitempty"`
	WindowTitle string    `json:"window_title"`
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

// OCRBlock represents a recognized text line with normalized bounding box [0..1].
type OCRBlock struct {
	Text       string     `json:"text"`
	Confidence float32    `json:"confidence"`
	Box        [4]float32 `json:"box"`
}
