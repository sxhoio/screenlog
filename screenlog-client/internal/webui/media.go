package webui

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/codec"
	"screenlog-client/internal/crypto"
)

var (
	ErrEncryptedNoKey = errors.New("segment encrypted; set SCREENLOG_MASTER_KEY to preview")
	ErrFileMissing    = errors.New("segment file missing on disk")
	ErrExtractorMiss  = errors.New("no frame extractor available (darwin helper or ffmpeg)")
)

// FrameRef describes where a single frame lives inside its parent segment.
type FrameRef struct {
	FrameID     string
	SegmentID   string
	LocalPath   string
	FrameIndex  int
	FrameCount  int
	CipherBytes int64
}

// FrameExtractor extracts a JPEG preview for a single frame from a segment video,
// with bounded in-memory LRU caching so timeline scrubbing feels instant.
type FrameExtractor struct {
	helperPath string
	ffmpegPath string
	masterKey  []byte
	maxCache   int
	maxBytes   int

	mu         sync.Mutex
	cache      map[string]*list.Element
	order      *list.List
	cacheBytes int
}

type cacheEntry struct {
	key  string
	data []byte
}

// NewFrameExtractor creates an extractor with an in-memory LRU cache (default 48 frames / 16 MiB).
func NewFrameExtractor(helperPath, ffmpegPath string, masterKey []byte) *FrameExtractor {
	return &FrameExtractor{
		helperPath: helperPath,
		ffmpegPath: ffmpegPath,
		masterKey:  masterKey,
		maxCache:   48,
		maxBytes:   16 * 1024 * 1024,
		cache:      make(map[string]*list.Element),
		order:      list.New(),
	}
}

// ExtractJPEG returns JPEG bytes for the requested frame.
func (fe *FrameExtractor) ExtractJPEG(ctx context.Context, ref FrameRef) ([]byte, error) {
	if cached := fe.getCache(ref.FrameID); cached != nil {
		return cached, nil
	}
	if ref.LocalPath == "" {
		return nil, ErrFileMissing
	}
	if _, err := os.Stat(ref.LocalPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrFileMissing
		}
		return nil, err
	}

	videoPath := ref.LocalPath
	var cleanupFiles []string
	defer func() {
		for _, p := range cleanupFiles {
			_ = os.Remove(p)
		}
	}()

	if isEncryptedSegment(ref) {
		if len(fe.masterKey) != crypto.KeySize {
			return nil, ErrEncryptedNoKey
		}
		plainPath, err := decryptToTemp(ref.LocalPath, ref.SegmentID, fe.masterKey)
		if err != nil {
			return nil, fmt.Errorf("decrypt segment %s: %w", ref.SegmentID, err)
		}
		videoPath = plainPath
		cleanupFiles = append(cleanupFiles, plainPath)
	}

	tmpOut, err := os.CreateTemp("", "screenlog-frame-*.jpg")
	if err != nil {
		return nil, err
	}
	outPath := tmpOut.Name()
	_ = tmpOut.Close()
	cleanupFiles = append(cleanupFiles, outPath)

	total := ref.FrameCount
	if total < 1 {
		total = ref.FrameIndex + 1
	}

	var extractErr error
	// Prefer native macOS AVAssetImageGenerator (zero external deps, hardware HEVC).
	if runtime.GOOS == "darwin" {
		if helper, err := capture.FindDarwinHelper(fe.helperPath); err == nil {
			extractErr = extractWithDarwinHelper(ctx, helper, videoPath, outPath, ref.FrameIndex, total)
			if extractErr == nil {
				data, err := os.ReadFile(outPath)
				if err == nil && len(data) > 0 {
					fe.putCache(ref.FrameID, data)
					return data, nil
				}
			}
		}
	}

	// Fallback to working ffmpeg binary.
	ffBin, _, ffErr := codec.FindWorkingFFmpeg(fe.ffmpegPath)
	if ffErr == nil {
		if err := extractWithFFmpeg(ctx, ffBin, videoPath, outPath, ref.FrameIndex); err == nil {
			data, err := os.ReadFile(outPath)
			if err == nil && len(data) > 0 {
				fe.putCache(ref.FrameID, data)
				return data, nil
			}
		} else {
			extractErr = err
		}
	}

	if extractErr != nil {
		return nil, extractErr
	}
	return nil, ErrExtractorMiss
}

func isEncryptedSegment(ref FrameRef) bool {
	return strings.HasSuffix(strings.ToLower(ref.LocalPath), ".slg")
}

func decryptToTemp(slgPath, segmentID string, masterKey []byte) (string, error) {
	sealed, err := os.ReadFile(slgPath)
	if err != nil {
		return "", err
	}
	dek, err := crypto.DeriveDEK(masterKey, segmentID)
	if err != nil {
		return "", err
	}
	plain, err := crypto.OpenBytes(dek, segmentID, sealed)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "screenlog-dec-*.mp4")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := f.Write(plain); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return path, nil
}

func extractWithDarwinHelper(ctx context.Context, helper, inPath, outPath string, frameIdx, totalFrames int) error {
	cmd := exec.CommandContext(ctx, helper,
		"--extract-frame",
		"--input", inPath,
		"--out", outPath,
		"--frame", strconv.Itoa(max(0, frameIdx)),
		"--total", strconv.Itoa(max(1, totalFrames)),
		"--quality", "82",
		"--max-width", "1920",
	)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("darwin extract-frame failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out, &resp); err == nil && !resp.OK {
		return fmt.Errorf("darwin extract-frame error: %s", resp.Error)
	}
	return nil
}

func extractWithFFmpeg(ctx context.Context, ffBin, inPath, outPath string, frameIdx int) error {
	idx := max(0, frameIdx)
	// select='eq(n,idx)' extracts the exact frame index even on variable FPS/fragmented MP4.
	filter := fmt.Sprintf("select='eq(n\\,%d)'", idx)
	cmd := exec.CommandContext(ctx, ffBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", inPath,
		"-vf", filter,
		"-fps_mode", "passthrough",
		"-frames:v", "1",
		"-q:v", "4",
		outPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg extract failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	info, err := os.Stat(outPath)
	if err != nil || info.Size() == 0 {
		// Retry frame 0 if index exceeded decoded frame count.
		cmd2 := exec.CommandContext(ctx, ffBin,
			"-hide_banner", "-loglevel", "error", "-y",
			"-i", inPath,
			"-frames:v", "1",
			"-q:v", "4",
			outPath,
		)
		out2, err2 := cmd2.CombinedOutput()
		if err2 != nil {
			return fmt.Errorf("ffmpeg fallback frame 0 failed: %w: %s", err2, strings.TrimSpace(string(out2)))
		}
		if fi, e := os.Stat(outPath); e != nil || fi.Size() == 0 {
			return fmt.Errorf("ffmpeg produced empty output for %s frame %d", filepath.Base(inPath), frameIdx)
		}
	}
	return nil
}

func (fe *FrameExtractor) getCache(key string) []byte {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if el, ok := fe.cache[key]; ok {
		fe.order.MoveToFront(el)
		return el.Value.(*cacheEntry).data
	}
	return nil
}

func (fe *FrameExtractor) putCache(key string, data []byte) {
	if len(data) == 0 || len(data) > fe.maxBytes/2 {
		return
	}
	cp := make([]byte, len(data))
	copy(cp, data)

	fe.mu.Lock()
	defer fe.mu.Unlock()
	if el, ok := fe.cache[key]; ok {
		old := el.Value.(*cacheEntry)
		fe.cacheBytes -= len(old.data)
		old.data = cp
		fe.cacheBytes += len(cp)
		fe.order.MoveToFront(el)
		return
	}
	el := fe.order.PushFront(&cacheEntry{key: key, data: cp})
	fe.cache[key] = el
	fe.cacheBytes += len(cp)
	for fe.order.Len() > fe.maxCache || fe.cacheBytes > fe.maxBytes {
		tail := fe.order.Back()
		if tail == nil {
			break
		}
		ent := tail.Value.(*cacheEntry)
		fe.order.Remove(tail)
		delete(fe.cache, ent.key)
		fe.cacheBytes -= len(ent.data)
	}
}
