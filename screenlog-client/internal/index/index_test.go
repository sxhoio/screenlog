package index

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenSchemaAndCJKTokenizer(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	toks := TokenizeForFTS("屏幕录制回溯 AES-256 Go语言")
	for _, want := range []string{"屏幕", "幕录", "录制", "制回", "回溯", "屏幕录", "幕录制", "录制回", "制回溯", "aes", "256", "go", "语言"} {
		if !strings.Contains(toks, want) {
			t.Fatalf("expected token %q in %q", want, toks)
		}
	}
}

func TestMultilingualAndMixedSearch(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	seg := SegmentRow{
		SegmentID: "seg-1",
		DeviceID:  "dev-test",
		StartTSMs: base.UnixMilli(),
		EndTSMs:   base.Add(5 * time.Minute).UnixMilli(),
		Codec:     "hevc_hvc1",
		LocalPath: "/tmp/seg-1.mp4",
	}
	frames := []FrameRow{
		{
			FrameID:     "f-ide",
			FrameIndex:  0,
			TSMs:        base.UnixMilli(),
			AppName:     "Visual Studio Code",
			WindowTitle: "recorder.go — 屏幕回溯",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "正在使用Go语言实现ScreenLog屏幕录制与全文索引\nfunc BuildFTSQuery(q string)",
			OCRStatus:   "done",
		},
		{
			FrameID:     "f-multi",
			FrameIndex:  1,
			TSMs:        base.Add(30 * time.Second).UnixMilli(),
			AppName:     "Safari",
			WindowTitle: "Multilingual Notes",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "繁體中文辨識測試\nスクリーンショット検索\n한국어 화면 검색 테스트\nCafé français über für español\nПривет мир HTTP2 API",
			OCRStatus:   "done",
		},
		{
			FrameID:     "f-term",
			FrameIndex:  2,
			TSMs:        base.Add(60 * time.Second).UnixMilli(),
			AppName:     "Terminal",
			WindowTitle: "zsh — screenlog",
			OCREngine:   "apple_vision_accurate",
			OCRText:     "go test -race ./...\nERROR: foo-bar(123): \"timeout\"",
			OCRStatus:   "done",
		},
	}
	if err := SaveSegmentWithFrames(ctx, db, seg, frames); err != nil {
		t.Fatalf("SaveSegmentWithFrames failed: %v", err)
	}

	cases := []struct {
		name   string
		query  string
		app    string
		wantID string
	}{
		{"chinese bigram", "录制", "", "f-ide"},
		{"chinese trigram", "屏幕录", "", "f-ide"},
		{"chinese 4-char phrase", "全文索引", "", "f-ide"},
		{"mixed english+chinese", "Go语言", "", "f-ide"},
		{"mixed latin prefix+chinese", "ScreenLog屏幕", "", "f-ide"},
		{"window title match", "屏幕回溯", "", "f-ide"},
		{"single char cjk fallback", "溯", "", "f-ide"},
		{"traditional chinese", "辨識測試", "", "f-multi"},
		{"japanese katakana", "スクリーン", "", "f-multi"},
		{"korean hangul", "화면 검색", "", "f-multi"},
		{"french diacritic folded", "cafe francais", "", "f-multi"},
		{"german umlaut folded", "uber fur", "", "f-multi"},
		{"cyrillic", "Привет", "", "f-multi"},
		{"special fts5 chars safe", `foo-bar(123): "timeout"`, "", "f-term"},
		{"app filter", "HTTP2", "safari", "f-multi"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits, err := SearchFrames(ctx, db, SearchOptions{Query: tc.query, AppName: tc.app, Limit: 10})
			if err != nil {
				t.Fatalf("SearchFrames(%q) failed: %v", tc.query, err)
			}
			if len(hits) == 0 {
				t.Fatalf("SearchFrames(%q) returned 0 hits, want %s", tc.query, tc.wantID)
			}
			found := false
			for _, h := range hits {
				if h.FrameID == tc.wantID {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("SearchFrames(%q) hits=%v did not include %s", tc.query, hits, tc.wantID)
			}
		})
	}

	// Verify app filter excludes non-matching apps.
	none, err := SearchFrames(ctx, db, SearchOptions{Query: "HTTP2", AppName: "Terminal", Limit: 10})
	if err != nil {
		t.Fatalf("SearchFrames filtered failed: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("expected 0 hits for app=Terminal, got %d", len(none))
	}
}

func TestDuplicateTextMergingAndRetentionPromotion(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)

	// Segment 1 has canonical frame f1 + duplicate f2 (same app, title, normalized text).
	seg1 := SegmentRow{SegmentID: "seg-1", DeviceID: "dev", StartTSMs: base.UnixMilli(), EndTSMs: base.Add(30 * time.Second).UnixMilli(), Codec: "hevc_hvc1", LocalPath: "/tmp/s1.mp4"}
	err = SaveSegmentWithFrames(ctx, db, seg1, []FrameRow{
		{FrameID: "f1", FrameIndex: 0, TSMs: base.UnixMilli(), AppName: "Code", WindowTitle: "main.go", OCRText: "ScreenLog 重复文本合并测试\nLine Two", OCRStatus: "done"},
		{FrameID: "f2", FrameIndex: 1, TSMs: base.Add(10 * time.Second).UnixMilli(), AppName: "Code", WindowTitle: "main.go", OCRText: "  screenlog  重复文本合并测试\nline two  ", OCRStatus: "done"},
	})
	if err != nil {
		t.Fatalf("save seg1 failed: %v", err)
	}

	// Segment 2 continues the same duplicate text (f3) and then switches window (f4).
	seg2 := SegmentRow{SegmentID: "seg-2", DeviceID: "dev", StartTSMs: base.Add(40 * time.Second).UnixMilli(), EndTSMs: base.Add(90 * time.Second).UnixMilli(), Codec: "hevc_hvc1", LocalPath: "/tmp/s2.mp4"}
	err = SaveSegmentWithFrames(ctx, db, seg2, []FrameRow{
		{FrameID: "f3", FrameIndex: 0, TSMs: base.Add(40 * time.Second).UnixMilli(), AppName: "Code", WindowTitle: "main.go", OCRText: "ScreenLog 重复文本合并测试\nLine Two", OCRStatus: "done"},
		{FrameID: "f4", FrameIndex: 1, TSMs: base.Add(50 * time.Second).UnixMilli(), AppName: "Code", WindowTitle: "other.go", OCRText: "ScreenLog 重复文本合并测试\nLine Two", OCRStatus: "done"},
	})
	if err != nil {
		t.Fatalf("save seg2 failed: %v", err)
	}

	st, err := GetStats(ctx, db)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if st.FrameCount != 4 || st.UniqueOCRTexts != 1 || st.MergedDupFrames != 2 {
		t.Fatalf("unexpected dedup stats: %+v (want frames=4 unique=1 merged=2)", st)
	}

	hits, err := SearchFrames(ctx, db, SearchOptions{Query: "重复文本", Limit: 10})
	if err != nil {
		t.Fatalf("SearchFrames failed: %v", err)
	}
	// Expect 2 hits: merged (f1, f2, f3) on main.go + (f4) on other.go.
	if len(hits) != 2 {
		t.Fatalf("expected 2 merged hits, got %d: %+v", len(hits), hits)
	}
	var mainHit *SearchHit
	for i := range hits {
		if hits[i].FrameID == "f1" {
			mainHit = &hits[i]
		}
	}
	if mainHit == nil || mainHit.RepeatCount != 3 || mainHit.EndTime == "" {
		t.Fatalf("expected f1 with repeat_count=3 and EndTime, got %+v", mainHit)
	}

	// GetMoment at f2's timestamp must resolve f2's OCR text transparently via ocr_texts.
	mom, err := GetMoment(ctx, db, base.Add(10*time.Second), 5)
	if err != nil || mom == nil || mom.FrameID != "f2" || !strings.Contains(mom.OCRText, "重复文本合并测试") {
		t.Fatalf("GetMoment(f2) failed: %+v err=%v", mom, err)
	}

	// Deleting seg-1 (which owns canonical f1) must promote f3 to canonical
	// so searching still returns main.go without losing OCR text!
	if err := DeleteSegmentCascade(ctx, db, "seg-1"); err != nil {
		t.Fatalf("DeleteSegmentCascade(seg-1) failed: %v", err)
	}
	hitsAfter, err := SearchFrames(ctx, db, SearchOptions{Query: "重复文本", Limit: 10})
	if err != nil {
		t.Fatalf("SearchFrames after prune failed: %v", err)
	}
	if len(hitsAfter) != 2 {
		t.Fatalf("expected 2 surviving hits after promoting f3, got %d: %+v", len(hitsAfter), hitsAfter)
	}
	foundF3 := false
	for _, h := range hitsAfter {
		if h.FrameID == "f3" && strings.Contains(h.OCRText, "重复文本合并测试") {
			foundF3 = true
		}
	}
	if !foundF3 {
		t.Fatalf("expected f3 to be promoted with intact OCR text, got %+v", hitsAfter)
	}

	// Deleting seg-2 must clean up orphan ocr_texts rows.
	if err := DeleteSegmentCascade(ctx, db, "seg-2"); err != nil {
		t.Fatalf("DeleteSegmentCascade(seg-2) failed: %v", err)
	}
	stEnd, _ := GetStats(ctx, db)
	if stEnd.FrameCount != 0 || stEnd.UniqueOCRTexts != 0 {
		t.Fatalf("expected orphan ocr_texts cleanup, got %+v", stEnd)
	}
}

func TestUpdateFrameOCRAndTimeline(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	base := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	seg := SegmentRow{SegmentID: "seg-t", DeviceID: "dev", StartTSMs: base.UnixMilli(), EndTSMs: base.Add(10 * time.Minute).UnixMilli(), Codec: "hevc_hvc1", LocalPath: "/tmp/st.mp4"}
	err = SaveSegmentWithFrames(ctx, db, seg, []FrameRow{
		{FrameID: "t1", FrameIndex: 0, TSMs: base.UnixMilli(), AppName: "Code", WindowTitle: "app.go", OCRStatus: "pending"},
		{FrameID: "t2", FrameIndex: 1, TSMs: base.Add(60 * time.Second).UnixMilli(), AppName: "Code", WindowTitle: "app.go", OCRStatus: "pending"},
		{FrameID: "t3", FrameIndex: 2, TSMs: base.Add(5 * time.Minute).UnixMilli(), AppName: "Code", WindowTitle: "app.go", OCRStatus: "pending"},
	})
	if err != nil {
		t.Fatalf("save seg-t failed: %v", err)
	}
	// Insert a pause event between t2 and t3 to force a timeline split.
	if err := RecordPauseEvent(ctx, db, base.Add(2*time.Minute).UnixMilli(), "paused", "lock"); err != nil {
		t.Fatalf("RecordPauseEvent failed: %v", err)
	}

	// Updating missing frame returns (false, nil).
	updated, err := UpdateFrameOCR(ctx, db, OCRUpdate{FrameID: "missing", Text: "x", Status: "done"})
	if err != nil || updated {
		t.Fatalf("expected missing frame updated=false err=nil, got %v %v", updated, err)
	}

	for _, u := range []OCRUpdate{
		{FrameID: "t1", Engine: "apple_vision_accurate", Lang: "mul:han+latin", Text: "Header\n开发时间轴界面", Status: "done", LatencyMS: 120},
		{FrameID: "t2", Engine: "apple_vision_accurate", Lang: "mul:han+latin", Text: "Header\n编写单元测试", Status: "done", LatencyMS: 95},
		{FrameID: "t3", Engine: "apple_vision_accurate", Lang: "mul:han+latin", Text: "Header\n完成验证提交", Status: "done", LatencyMS: 80},
	} {
		ok, err := UpdateFrameOCR(ctx, db, u)
		if err != nil || !ok {
			t.Fatalf("UpdateFrameOCR(%s) failed: ok=%v err=%v", u.FrameID, ok, err)
		}
	}

	blocks, err := GetDailyTimeline(ctx, db, "2026-12-29", "UTC", 30)
	if err != nil {
		t.Fatalf("GetDailyTimeline failed: %v", err)
	}
	if len(blocks) != 2 {
		t.Fatalf("expected 2 timeline blocks split by lock pause, got %d: %+v", len(blocks), blocks)
	}
	if strings.Count(blocks[0].SummaryText, "Header") != 1 {
		t.Fatalf("expected repeated 'Header' line merged once, got %q", blocks[0].SummaryText)
	}
	if blocks[0].FrameCount != 2 || blocks[1].FrameCount != 1 {
		t.Fatalf("unexpected block frame counts: %+v", blocks)
	}
}

func TestMigrateV1DatabaseToV2(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	_, err = rawDB.ExecContext(ctx, `
		CREATE TABLE segments (
			segment_id TEXT PRIMARY KEY, device_id TEXT NOT NULL, display_id INTEGER NOT NULL DEFAULT 1,
			start_ts_ms INTEGER NOT NULL, end_ts_ms INTEGER NOT NULL, codec TEXT NOT NULL,
			frame_count INTEGER NOT NULL DEFAULT 0, width INTEGER NOT NULL DEFAULT 0, height INTEGER NOT NULL DEFAULT 0,
			local_path TEXT NOT NULL, plaintext_bytes INTEGER NOT NULL DEFAULT 0, cipher_bytes INTEGER NOT NULL DEFAULT 0,
			sha256_plain TEXT NOT NULL DEFAULT '', sha256_cipher TEXT NOT NULL DEFAULT '',
			upload_state TEXT NOT NULL DEFAULT 'local', remote_key TEXT NOT NULL DEFAULT '',
			deleted_local INTEGER NOT NULL DEFAULT 0, created_at_ms INTEGER NOT NULL
		);
		CREATE TABLE frames (
			frame_id TEXT PRIMARY KEY, segment_id TEXT NOT NULL REFERENCES segments(segment_id) ON DELETE CASCADE,
			frame_index INTEGER NOT NULL, ts_ms INTEGER NOT NULL, app_name TEXT NOT NULL DEFAULT '',
			app_bundle_id TEXT NOT NULL DEFAULT '', window_title TEXT NOT NULL DEFAULT '', dhash INTEGER NOT NULL DEFAULT 0,
			ocr_engine TEXT NOT NULL DEFAULT '', ocr_lang TEXT NOT NULL DEFAULT '', ocr_text TEXT NOT NULL DEFAULT '',
			ocr_tokens TEXT NOT NULL DEFAULT '', ocr_status TEXT NOT NULL DEFAULT 'done'
		);
		CREATE VIRTUAL TABLE frames_fts USING fts5(frame_id UNINDEXED, app_name, window_title, ocr_tokens, tokenize = 'unicode61 remove_diacritics 2');
		INSERT INTO segments(segment_id, device_id, start_ts_ms, end_ts_ms, codec, local_path, created_at_ms)
		VALUES ('old-seg', 'dev', 1000, 2000, 'hevc_hvc1', '/tmp/old.mp4', 1000);
		INSERT INTO frames(frame_id, segment_id, frame_index, ts_ms, app_name, window_title, ocr_text, ocr_tokens, ocr_status)
		VALUES ('old-f', 'old-seg', 0, 1500, 'Notes', 'Legacy', '旧版数据迁移', '旧版 版数 数据 据迁 迁移', 'done');
		INSERT INTO frames_fts(frame_id, app_name, window_title, ocr_tokens)
		VALUES ('old-f', 'notes', 'legacy', '旧版 版数 数据 据迁 迁移');
	`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed v1 db failed: %v", err)
	}

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(v1) migration failed: %v", err)
	}
	defer db.Close()

	// Legacy v1 frame text must still be readable and searchable.
	hits, err := SearchFrames(ctx, db, SearchOptions{Query: "迁移", Limit: 5})
	if err != nil || len(hits) != 1 || hits[0].OCRText != "旧版数据迁移" {
		t.Fatalf("expected legacy v1 hit intact after migration, got %+v err=%v", hits, err)
	}
}
