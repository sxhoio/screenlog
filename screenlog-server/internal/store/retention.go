package store

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// RetentionPolicy defines server-side expiration and disk-cap cleanup rules.
type RetentionPolicy struct {
	DataDir      string
	UploadsDir   string
	MaxAge       time.Duration
	MaxDiskBytes int64
	Now          time.Time
}

// PruneReport summarizes what a retention cleanup run deleted and reclaimed.
type PruneReport struct {
	ExpiredUploads   int      `json:"expired_uploads"`
	PurgedOCRImages  int      `json:"purged_ocr_images"`
	DeletedByAge     int      `json:"deleted_by_age"`
	DeletedByCap     int      `json:"deleted_by_cap"`
	FreedBytes       int64    `json:"freed_bytes"`
	DiskUsedBefore   int64    `json:"disk_used_before"`
	DiskUsedAfter    int64    `json:"disk_used_after"`
	DeletedSegIDs    []string `json:"deleted_segment_ids,omitempty"`
}

// DirSize sums regular file sizes under root (missing root returns 0).
func DirSize(root string) (int64, error) {
	if root == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, iErr := d.Info(); iErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// Prune removes expired upload sessions, expired temporary OCR images,
// segments older than MaxAge, and oldest segments while total disk usage
// exceeds MaxDiskBytes.
func Prune(ctx context.Context, db *sql.DB, pol RetentionPolicy) (PruneReport, error) {
	now := pol.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowMs := now.UnixMilli()
	var rep PruneReport
	rep.DiskUsedBefore, _ = DirSize(pol.DataDir)

	// 1. Expire abandoned resumable upload sessions and delete staged parts.
	uRows, err := db.QueryContext(ctx, `
		SELECT upload_id FROM upload_sessions
		WHERE status = 'open' AND expires_at_ms <= ?
	`, nowMs)
	if err != nil {
		return rep, err
	}
	var expiredIDs []string
	for uRows.Next() {
		var id string
		if err := uRows.Scan(&id); err == nil {
			expiredIDs = append(expiredIDs, id)
		}
	}
	uRows.Close()
	for _, id := range expiredIDs {
		if pol.UploadsDir != "" {
			dir := filepath.Join(pol.UploadsDir, id)
			sz, _ := DirSize(dir)
			if err := os.RemoveAll(dir); err == nil {
				rep.FreedBytes += sz
			}
		}
		_, _ = db.ExecContext(ctx, `UPDATE upload_sessions SET status = 'expired', updated_at_ms = ? WHERE upload_id = ?`, nowMs, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM upload_parts WHERE upload_id = ?`, id)
		rep.ExpiredUploads++
	}

	// 2. Purge expired temporary OCR images.
	oRows, err := db.QueryContext(ctx, `
		SELECT job_id, image_path FROM ocr_jobs
		WHERE image_path <> '' AND expires_at_ms > 0 AND expires_at_ms <= ?
	`, nowMs)
	if err != nil {
		return rep, err
	}
	type ocrFile struct{ jobID, path string }
	var expiredOCR []ocrFile
	for oRows.Next() {
		var of ocrFile
		if err := oRows.Scan(&of.jobID, &of.path); err == nil {
			expiredOCR = append(expiredOCR, of)
		}
	}
	oRows.Close()
	for _, of := range expiredOCR {
		if info, err := os.Stat(of.path); err == nil {
			rep.FreedBytes += info.Size()
		}
		_ = os.Remove(of.path)
		_, _ = db.ExecContext(ctx, `UPDATE ocr_jobs SET image_path = '', updated_at_ms = ? WHERE job_id = ?`, nowMs, of.jobID)
		rep.PurgedOCRImages++
	}

	// 3. Delete segments older than MaxAge.
	if pol.MaxAge > 0 {
		cutoffMs := now.Add(-pol.MaxAge).UnixMilli()
		rows, err := db.QueryContext(ctx, `
			SELECT segment_id, local_path FROM segments
			WHERE storage_state <> 'deleted' AND end_ts_ms < ?
			ORDER BY start_ts_ms ASC
		`, cutoffMs)
		if err != nil {
			return rep, err
		}
		type segFile struct{ id, path string }
		var oldSegs []segFile
		for rows.Next() {
			var sf segFile
			if err := rows.Scan(&sf.id, &sf.path); err == nil {
				oldSegs = append(oldSegs, sf)
			}
		}
		rows.Close()
		for _, sf := range oldSegs {
			freed, err := deleteSegmentLocal(ctx, db, sf.id, sf.path, nowMs)
			if err == nil {
				rep.FreedBytes += freed
				rep.DeletedByAge++
				rep.DeletedSegIDs = append(rep.DeletedSegIDs, sf.id)
			}
		}
		// Also expire standalone synced frames and pause events older than MaxAge
		// (e.g., when client syncs text index without uploading video segments to this server).
		_, _ = db.ExecContext(ctx, `DELETE FROM frames_fts WHERE frame_id IN (SELECT frame_id FROM frames WHERE ts_ms < ?)`, cutoffMs)
		if res, fErr := db.ExecContext(ctx, `DELETE FROM frames WHERE ts_ms < ?`, cutoffMs); fErr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				_, _ = db.ExecContext(ctx, `DELETE FROM ocr_texts WHERE text_hash NOT IN (SELECT text_hash FROM frames WHERE text_hash <> '')`)
			}
		}
		_, _ = db.ExecContext(ctx, `DELETE FROM pause_events WHERE ts_ms < ?`, cutoffMs)
	}

	// 4. Enforce disk cap by evicting oldest segments with local files.
	used, _ := DirSize(pol.DataDir)
	if pol.MaxDiskBytes > 0 && used > pol.MaxDiskBytes {
		rows, err := db.QueryContext(ctx, `
			SELECT segment_id, local_path FROM segments
			WHERE storage_state <> 'deleted' AND local_path <> ''
			ORDER BY start_ts_ms ASC
		`)
		if err != nil {
			return rep, err
		}
		type segFile struct{ id, path string }
		var candidates []segFile
		for rows.Next() {
			var sf segFile
			if err := rows.Scan(&sf.id, &sf.path); err == nil {
				candidates = append(candidates, sf)
			}
		}
		rows.Close()
		for _, sf := range candidates {
			if used <= pol.MaxDiskBytes {
				break
			}
			freed, err := deleteSegmentLocal(ctx, db, sf.id, sf.path, nowMs)
			if err == nil {
				used -= freed
				rep.FreedBytes += freed
				rep.DeletedByCap++
				rep.DeletedSegIDs = append(rep.DeletedSegIDs, sf.id)
			}
		}
	}

	// Clean orphaned ocr_texts no longer referenced by any frame.
	if rep.DeletedByAge > 0 || rep.DeletedByCap > 0 {
		_, _ = db.ExecContext(ctx, `DELETE FROM ocr_texts WHERE text_hash NOT IN (SELECT text_hash FROM frames WHERE text_hash <> '')`)
		_, _ = db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	}

	// Also clean empty directories under DataDir/segments.
	if pol.DataDir != "" {
		cleanEmptyDirs(filepath.Join(pol.DataDir, "segments"))
	}

	rep.DiskUsedAfter, _ = DirSize(pol.DataDir)
	return rep, nil
}

// DeleteSegment removes one segment's local ciphertext/manifest files, cascades its
// synced frames and FTS entries, and marks the segment deleted.
func DeleteSegment(ctx context.Context, db *sql.DB, segID string, now time.Time) (int64, bool, error) {
	seg, err := GetSegment(ctx, db, segID)
	if err != nil || seg == nil || seg.StorageState == "deleted" {
		return 0, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	freed, err := deleteSegmentLocal(ctx, db, seg.SegmentID, seg.LocalPath, now.UnixMilli())
	if err != nil {
		return freed, true, err
	}
	_, _ = db.ExecContext(ctx, `DELETE FROM ocr_texts WHERE text_hash NOT IN (SELECT text_hash FROM frames WHERE text_hash <> '')`)
	return freed, true, nil
}

func deleteSegmentLocal(ctx context.Context, db *sql.DB, segID, localPath string, nowMs int64) (int64, error) {
	var freed int64
	if localPath != "" {
		for _, p := range []string{localPath, manifestPathFor(localPath)} {
			if info, err := os.Stat(p); err == nil {
				if remErr := os.Remove(p); remErr == nil {
					freed += info.Size()
				}
			}
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return freed, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM frames_fts WHERE frame_id IN (SELECT frame_id FROM frames WHERE segment_id = ?)`, segID); err != nil {
		return freed, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM frames WHERE segment_id = ?`, segID); err != nil {
		return freed, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE segments SET storage_state = 'deleted', local_path = '', updated_at_ms = ?
		WHERE segment_id = ?
	`, nowMs, segID); err != nil {
		return freed, err
	}
	return freed, tx.Commit()
}

func manifestPathFor(segPath string) string {
	ext := filepath.Ext(segPath)
	if ext == ".slg" {
		base := segPath[:len(segPath)-len(ext)]
		if filepath.Ext(base) == ".mp4" {
			return base[:len(base)-len(".mp4")] + ".manifest.json"
		}
	}
	return segPath + ".manifest.json"
}

func cleanEmptyDirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != root {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dirs[i])
		}
	}
}
