package recorder

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"screenlog-client/internal/codec"
	"screenlog-client/internal/index"
)

// SegmentJournal describes an in-progress recording segment so a crash restart
// can either recover valid flushed fragments or clean up corrupted stubs.
type SegmentJournal struct {
	SegmentID  string `json:"segment_id"`
	DeviceID   string `json:"device_id"`
	DisplayID  int    `json:"display_id"`
	Codec      string `json:"codec"`
	StartTSMs  int64  `json:"start_ts_ms"`
	LastTSMs   int64  `json:"last_ts_ms"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	FrameCount int    `json:"frame_count"`
	PartPath   string `json:"part_path"`
	FramesPath string `json:"frames_path"`
}

// RecoveryReport summarizes what crash recovery found in staging/.
type RecoveryReport struct {
	JournalsFound     int      `json:"journals_found"`
	SegmentsRecovered int      `json:"segments_recovered"`
	CorruptRemoved    int      `json:"corrupt_removed"`
	TempFilesRemoved  int      `json:"temp_files_removed"`
	RecoveredIDs      []string `json:"recovered_ids,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
}

func writeJournal(path string, j SegmentJournal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func appendFrameLog(path string, f index.FrameRow) error {
	line, err := json.Marshal(f)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.Write(line)
	return err
}

func readFrameLog(path string) []index.FrameRow {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var frames []index.FrameRow
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row index.FrameRow
		if err := json.Unmarshal([]byte(line), &row); err == nil {
			frames = append(frames, row)
		}
	}
	return frames
}

// SegmentTargetPath returns <segmentsDir>/YYYY/MM/DD/<segmentID>.mp4 in UTC.
func SegmentTargetPath(segmentsDir string, start time.Time, segmentID string, encrypted bool) string {
	utc := start.UTC()
	ext := ".mp4"
	if encrypted {
		ext = ".mp4.slg"
	}
	return filepath.Join(
		segmentsDir,
		fmt.Sprintf("%04d", utc.Year()),
		fmt.Sprintf("%02d", int(utc.Month())),
		fmt.Sprintf("%02d", utc.Day()),
		segmentID+ext,
	)
}

// RecoverStaging inspects stagingDir after a crash or abrupt exit.
// Valid partial fragmented MP4 files are promoted into segmentsDir and indexed
// into SQLite; empty or corrupted stubs and leftover capture temp files are removed.
func RecoverStaging(ctx context.Context, db *sql.DB, stagingDir, segmentsDir string) (RecoveryReport, error) {
	var rep RecoveryReport
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		if os.IsNotExist(err) {
			return rep, nil
		}
		return rep, err
	}

	handled := make(map[string]bool)

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".journal.json") {
			continue
		}
		rep.JournalsFound++
		jPath := filepath.Join(stagingDir, e.Name())
		handled[jPath] = true

		raw, err := os.ReadFile(jPath)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("read journal %s: %v", e.Name(), err))
			_ = os.Remove(jPath)
			continue
		}
		var j SegmentJournal
		if err := json.Unmarshal(raw, &j); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("invalid journal %s: %v", e.Name(), err))
			_ = os.Remove(jPath)
			continue
		}
		if j.PartPath != "" {
			handled[j.PartPath] = true
		}
		if j.FramesPath != "" {
			handled[j.FramesPath] = true
		}

		frames := readFrameLog(j.FramesPath)
		startTime := time.UnixMilli(j.StartTSMs)
		endTS := j.LastTSMs
		if endTS <= 0 {
			endTS = j.StartTSMs
		}
		if len(frames) > 0 && frames[len(frames)-1].TSMs > endTS {
			endTS = frames[len(frames)-1].TSMs
		}
		if len(frames) > j.FrameCount {
			j.FrameCount = len(frames)
		}

		insp, inspErr := codec.InspectMP4(j.PartPath)
		if inspErr != nil || !insp.Recoverable() || insp.ValidBytes <= 0 {
			_ = os.Remove(j.PartPath)
			_ = os.Remove(j.FramesPath)
			_ = os.Remove(jPath)
			rep.CorruptRemoved++
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("discarded incomplete segment %s (valid_bytes=%d)", j.SegmentID, insp.ValidBytes))
			continue
		}

		// Trim any trailing truncated box bytes so the promoted MP4 is clean.
		if insp.ValidBytes < insp.FileBytes {
			_ = os.Truncate(j.PartPath, insp.ValidBytes)
		}

		finalPath := SegmentTargetPath(segmentsDir, startTime, j.SegmentID, false)
		if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("mkdir for recovered segment %s: %v", j.SegmentID, err))
			continue
		}
		if err := os.Rename(j.PartPath, finalPath); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("promote recovered segment %s: %v", j.SegmentID, err))
			continue
		}
		size, sha, err := codec.FileSizeAndSHA256(finalPath)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("hash recovered segment %s: %v", j.SegmentID, err))
			continue
		}

		segCodec := j.Codec
		if segCodec == "" || segCodec == "auto" {
			segCodec = "hevc_hvc1"
		}
		segRow := index.SegmentRow{
			SegmentID:      j.SegmentID,
			DeviceID:       j.DeviceID,
			DisplayID:      j.DisplayID,
			StartTSMs:      j.StartTSMs,
			EndTSMs:        endTS,
			Codec:          segCodec,
			FrameCount:     j.FrameCount,
			Width:          j.Width,
			Height:         j.Height,
			LocalPath:      finalPath,
			PlaintextBytes: size,
			SHA256Plain:    sha,
			UploadState:    "local",
			CreatedAtMs:    time.Now().UnixMilli(),
		}
		if err := index.SaveSegmentWithFrames(ctx, db, segRow, frames); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("index recovered segment %s: %v", j.SegmentID, err))
			continue
		}
		_ = index.RecordPauseEvent(ctx, db, endTS, "paused", "crash_recovery")
		_ = index.RecordPauseEvent(ctx, db, time.Now().UnixMilli(), "resumed", "crash_recovery")

		_ = os.Remove(j.FramesPath)
		_ = os.Remove(jPath)
		rep.SegmentsRecovered++
		rep.RecoveredIDs = append(rep.RecoveredIDs, j.SegmentID)
	}

	// Clean up any stray temp files (cap-*.png, *.tmp, orphan *.part, orphan *.frames.ndjson).
	entries, _ = os.ReadDir(stagingDir)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Join(stagingDir, e.Name())
		if handled[p] {
			continue
		}
		if strings.HasPrefix(e.Name(), "cap-") ||
			strings.HasSuffix(e.Name(), ".tmp") ||
			strings.HasSuffix(e.Name(), ".part") ||
			strings.HasSuffix(e.Name(), ".frames.ndjson") {
			if err := os.Remove(p); err == nil {
				rep.TempFilesRemoved++
			}
		}
	}

	return rep, nil
}
