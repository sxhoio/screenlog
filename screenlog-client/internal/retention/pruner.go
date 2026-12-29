package retention

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"screenlog-client/internal/index"
)

// Policy controls automatic expiration and disk-cap pruning.
type Policy struct {
	DataDir      string
	SegmentsDir  string
	MaxAge       time.Duration
	MaxDiskBytes int64
	Now          func() time.Time
}

// Report summarizes what a prune pass deleted and how much disk remains used.
type Report struct {
	ExpiredDeleted    int      `json:"expired_deleted"`
	CapDeleted        int      `json:"cap_deleted"`
	OrphansDeleted    int      `json:"orphans_deleted"`
	UnuploadedEvicted int      `json:"unuploaded_evicted"`
	BytesFreed        int64    `json:"bytes_freed"`
	InitialBytes      int64    `json:"initial_bytes"`
	RemainingBytes    int64    `json:"remaining_bytes"`
	Warnings          []string `json:"warnings,omitempty"`
}

// Prune enforces retention age first, then deletes oldest local segments until
// total DataDir usage is at or below MaxDiskBytes. Unuploaded segments may be
// evicted when enforcing MaxDiskBytes (logged as warnings) so the disk never
// fills up.
func Prune(ctx context.Context, db *sql.DB, policy Policy) (Report, error) {
	var rep Report
	now := time.Now()
	if policy.Now != nil {
		now = policy.Now()
	}
	if policy.SegmentsDir == "" && policy.DataDir != "" {
		policy.SegmentsDir = filepath.Join(policy.DataDir, "segments")
	}

	initialBytes, err := DirSize(policy.DataDir)
	if err != nil {
		return rep, fmt.Errorf("measure data dir: %w", err)
	}
	rep.InitialBytes = initialBytes

	// 1. Delete segments older than MaxAge.
	if policy.MaxAge > 0 {
		cutoffMs := now.Add(-policy.MaxAge).UnixMilli()
		expired, err := index.ListExpiredLocalSegments(ctx, db, cutoffMs)
		if err != nil {
			return rep, fmt.Errorf("list expired segments: %w", err)
		}
		for _, seg := range expired {
			freed := removeSegmentFiles(seg.LocalPath)
			if err := index.DeleteSegmentCascade(ctx, db, seg.SegmentID); err != nil {
				return rep, fmt.Errorf("delete expired segment %s: %w", seg.SegmentID, err)
			}
			rep.ExpiredDeleted++
			rep.BytesFreed += freed
		}
	}

	// 2. Remove orphan segment files not tracked in DB (only finalized files in segments/).
	if policy.SegmentsDir != "" {
		activePaths, err := index.ListActiveLocalPaths(ctx, db)
		if err == nil {
			freed, count := removeOrphanSegments(policy.SegmentsDir, activePaths, now.Add(-2*time.Minute))
			rep.OrphansDeleted += count
			rep.BytesFreed += freed
		}
	}

	if rep.ExpiredDeleted > 0 {
		_ = index.CheckpointWAL(ctx, db)
	}

	// 3. Enforce MaxDiskBytes by deleting oldest local segments first.
	// Checkpoint WAL before measuring so uncheckpointed WAL pages do not
	// cause unnecessary eviction of recent segments.
	if policy.MaxDiskBytes > 0 {
		_ = index.CheckpointWAL(ctx, db)
	}
	currentBytes, err := DirSize(policy.DataDir)
	if err != nil {
		return rep, fmt.Errorf("remeasure data dir: %w", err)
	}
	if policy.MaxDiskBytes > 0 && currentBytes > policy.MaxDiskBytes {
		for currentBytes > policy.MaxDiskBytes {
			oldest, err := index.ListOldestLocalSegments(ctx, db, 16)
			if err != nil {
				return rep, fmt.Errorf("list oldest segments: %w", err)
			}
			if len(oldest) == 0 {
				break
			}
			progressed := false
			for _, seg := range oldest {
				if currentBytes <= policy.MaxDiskBytes {
					break
				}
				if seg.UploadState == "pending" || seg.UploadState == "uploading" || seg.UploadState == "failed" {
					rep.UnuploadedEvicted++
					msg := fmt.Sprintf("evicting unuploaded segment %s (state=%s) to enforce disk cap", seg.SegmentID, seg.UploadState)
					rep.Warnings = append(rep.Warnings, msg)
					log.Print("retention warning: " + msg)
				}
				freed := removeSegmentFiles(seg.LocalPath)
				if err := index.DeleteSegmentCascade(ctx, db, seg.SegmentID); err != nil {
					return rep, fmt.Errorf("delete segment %s for disk cap: %w", seg.SegmentID, err)
				}
				rep.CapDeleted++
				rep.BytesFreed += freed
				progressed = true
				currentBytes -= freed
				if currentBytes < 0 {
					currentBytes = 0
				}
			}
			if !progressed {
				break
			}
		}
		// Remove any empty YYYY/MM/DD directories left behind.
		removeEmptyDirs(policy.SegmentsDir)
	}

	if rep.ExpiredDeleted > 0 || rep.CapDeleted > 0 {
		_ = index.IncrementalVacuum(ctx, db, 512)
		_ = index.CheckpointWAL(ctx, db)
	}

	remaining, err := DirSize(policy.DataDir)
	if err == nil {
		rep.RemainingBytes = remaining
	}
	return rep, nil
}

// DirSize returns total byte size of all regular files under root.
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
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		total += info.Size()
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return total, err
}

func removeSegmentFiles(localPath string) int64 {
	var freed int64
	candidates := []string{localPath}
	if localPath != "" {
		candidates = append(candidates, localPath+".manifest.json")
	}
	for _, p := range candidates {
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil {
			freed += info.Size()
		}
		_ = os.Remove(p)
	}
	return freed
}

func removeOrphanSegments(segRoot string, activePaths map[string]bool, olderThan time.Time) (int64, int) {
	var freed int64
	var count int
	_ = filepath.WalkDir(segRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(olderThan) {
			return nil
		}
		abs, _ := filepath.Abs(path)
		if activePaths[path] || activePaths[abs] {
			return nil
		}
		// Keep manifest companions of active segments.
		ext := filepath.Ext(path)
		if strings.HasSuffix(path, ".manifest.json") {
			base := strings.TrimSuffix(path, ".manifest.json")
			if len(base) > 0 && (activePaths[base] || activePaths[filepath.Clean(base)]) {
				return nil
			}
		}
		if ext == ".mp4" || ext == ".slg" || ext == ".part" || ext == ".json" {
			freed += info.Size()
			if err := os.Remove(path); err == nil {
				count++
			}
		}
		return nil
	})
	return freed, count
}

func removeEmptyDirs(root string) {
	if root == "" {
		return
	}
	var dirs []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && path != root {
			dirs = append(dirs, path)
		}
		return nil
	})
	// Walk deepest first so nested empty date dirs collapse cleanly.
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dirs[i])
		}
	}
}
