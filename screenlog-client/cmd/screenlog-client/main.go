package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/config"
	"screenlog-client/internal/index"
	clmcp "screenlog-client/internal/mcp"
	"screenlog-client/internal/ocr"
	"screenlog-client/internal/recorder"
	"screenlog-client/internal/retention"
	"screenlog-client/internal/webui"
)

const version = "0.3.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "version":
		fmt.Println("screenlog-client", version)
	case "config":
		cfg := config.DefaultConfig()
		printJSON(cfg)
	case "check-permission":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := capture.CheckScreenPermission(ctx, "")
		if err != nil {
			log.Fatalf("check-permission failed: %v", err)
		}
		printJSON(st)
	case "record":
		runRecord(os.Args[2:])
	case "status":
		runStatus(os.Args[2:])
	case "prune":
		runPrune(os.Args[2:])
	case "recover":
		runRecover(os.Args[2:])
	case "ocr":
		runOCR(os.Args[2:])
	case "search":
		runSearch(os.Args[2:])
	case "timeline":
		runTimeline(os.Args[2:])
	case "mcp-stdio":
		fs := flag.NewFlagSet("mcp-stdio", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.json")
		dataDir := fs.String("data-dir", "", "override data directory")
		_ = fs.Parse(os.Args[2:])
		qs, cleanup := openOptionalQueryService(*cfgPath, *dataDir)
		defer cleanup()
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := clmcp.RunStdio(ctx, qs); err != nil {
			log.Fatalf("mcp-stdio failed: %v", err)
		}
	case "serve-stub":
		fs := flag.NewFlagSet("serve-stub", flag.ExitOnError)
		cfg := config.DefaultConfig()
		addr := fs.String("addr", cfg.WebUIAddr, "loopback listen address")
		cfgPath := fs.String("config", "", "path to config.json")
		dataDir := fs.String("data-dir", "", "override data directory")
		_ = fs.Parse(os.Args[2:])
		qs, cleanup := openOptionalQueryService(*cfgPath, *dataDir)
		defer cleanup()
		mux := http.NewServeMux()
		mux.Handle("/mcp", clmcp.NewLoopbackHTTPHandler(qs))
		mux.Handle("/", webui.NewHandler())
		srv := &http.Server{
			Addr:              *addr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		log.Printf("screenlog-client listening on http://%s (MCP at /mcp)", *addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	default:
		printUsage()
		os.Exit(2)
	}
}

func loadConfigWithFlags(cfgPath, dataDir string) (config.Config, error) {
	if cfgPath == "" && dataDir != "" {
		cfgPath = filepath.Join(dataDir, "config.json")
	} else if cfgPath == "" {
		cfgPath = config.DefaultConfig().ConfigPath()
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return cfg, err
	}
	if dataDir != "" {
		cfg.DataDir = dataDir
	}
	return cfg, nil
}

func runRecord(args []string) {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	fps := fs.Float64("fps", 0, "override capture FPS")
	segSec := fs.Int("segment-sec", 0, "override segment duration in seconds")
	maxDiskMB := fs.Int64("max-disk-mb", 0, "override disk cap in MiB")
	retDays := fs.Int("retention-days", 0, "override retention days")
	codecPref := fs.String("codec", "", "override codec (auto|hevc_vt|svtav1|x265)")
	ocrMode := fs.String("ocr-mode", "", "override OCR mode (local_vision|cloud_relay)")
	noOCR := fs.Bool("no-ocr", false, "disable async OCR during recording")
	duration := fs.Duration("duration", 0, "optional bounded run duration (e.g. 30s)")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *fps > 0 {
		cfg.CaptureFPS = *fps
	}
	if *segSec > 0 {
		cfg.SegmentSeconds = *segSec
	}
	if *maxDiskMB > 0 {
		cfg.MaxDiskBytes = *maxDiskMB * 1024 * 1024
	}
	if *retDays > 0 {
		cfg.RetentionDays = *retDays
	}
	if *codecPref != "" {
		cfg.Codec = *codecPref
	}
	if *ocrMode != "" {
		cfg.OCRMode = config.OCRMode(*ocrMode)
	}
	if *noOCR {
		cfg.OCREnabled = false
	}

	var masterKey []byte
	if cfg.EncryptLocal {
		keyHex := os.Getenv("SCREENLOG_MASTER_KEY")
		if keyHex == "" {
			log.Fatalf("encrypt_local is enabled but SCREENLOG_MASTER_KEY is unset")
		}
		masterKey, err = recorder.ParseMasterKeyHex(keyHex)
		if err != nil {
			log.Fatalf("invalid SCREENLOG_MASTER_KEY: %v", err)
		}
	}

	if st, err := capture.CheckScreenPermission(context.Background(), cfg.HelperPath); err == nil && !st.ScreenRecordingGranted {
		log.Printf("WARNING: macOS Screen Recording permission is NOT granted. Grant it in System Settings -> Privacy & Security -> Screen Recording. Recorder will wait for permission while tracking pause/lock/sleep events.")
	}

	var recRef *recorder.Recorder
	eng, err := buildCaptureEngine(cfg, &recRef)
	if err != nil {
		log.Fatalf("init capture engine: %v", err)
	}
	rec, err := recorder.New(recorder.Options{
		Config:    cfg,
		Engine:    eng,
		MasterKey: masterKey,
	})
	if err != nil {
		log.Fatalf("init recorder: %v", err)
	}
	recRef = rec

	if cfg.OCREnabled {
		ocrEng, err := ocr.NewEngine(cfg)
		if err != nil {
			log.Printf("WARNING: OCR engine disabled (%v); recording will continue without OCR", err)
		} else {
			q := ocr.NewQueue(ocr.QueueOptions{
				Engine:    ocrEng,
				Workers:   cfg.OCRWorkers,
				QueueSize: cfg.OCRQueueSize,
				Languages: cfg.OCRLanguages,
				OnResult: func(ctx context.Context, completed ocr.CompletedJob) {
					rec.ApplyOCRResult(ctx, completed)
				},
			})
			rec.SetOCRQueue(q)
			log.Printf("async OCR queue enabled: mode=%s engine=%s workers=%d queue=%d auto_detect=%v",
				cfg.OCRMode, ocrEng.Name(), max(1, cfg.OCRWorkers), max(1, cfg.OCRQueueSize), cfg.OCRAutoDetectLang)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	log.Printf("starting recorder: data_dir=%s fps=%.2f segment=%ds codec=%s max_disk=%dMiB retention=%dd",
		cfg.DataDir, cfg.CaptureFPS, cfg.SegmentSeconds, cfg.Codec, cfg.MaxDiskBytes/(1024*1024), cfg.RetentionDays)
	if err := rec.Run(ctx); err != nil {
		log.Fatalf("recorder failed: %v", err)
	}
	log.Printf("recorder stopped cleanly")
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	locked, pid := recorder.IsLocked(cfg.DataDir)
	diskUsed, _ := retention.DirSize(cfg.DataDir)
	freeDisk, _ := recorder.FreeDiskBytes(cfg.DataDir)

	out := map[string]any{
		"data_dir":        cfg.DataDir,
		"running":         locked,
		"pid":             pid,
		"disk_used_bytes": diskUsed,
		"disk_cap_bytes":  cfg.MaxDiskBytes,
		"free_disk_bytes": freeDisk,
		"retention_days":  cfg.RetentionDays,
	}

	if raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "recorder-status.json")); err == nil {
		var snap recorder.StatusSnapshot
		if json.Unmarshal(raw, &snap) == nil {
			snap.Running = locked
			out["snapshot"] = snap
		}
	}
	if _, err := os.Stat(cfg.DBPath()); err == nil {
		if db, err := index.Open(context.Background(), cfg.DBPath()); err == nil {
			defer db.Close()
			if st, err := index.GetStats(context.Background(), db); err == nil {
				out["index"] = st
			}
			if lp, err := index.LatestPauseEvent(context.Background(), db); err == nil && lp != nil {
				out["latest_pause_event"] = lp
			}
		}
	}
	if st, err := capture.CheckScreenPermission(context.Background(), cfg.HelperPath); err == nil {
		out["permission"] = st
	}
	printJSON(out)
}

func runPrune(args []string) {
	fs := flag.NewFlagSet("prune", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	maxDiskMB := fs.Int64("max-disk-mb", 0, "override disk cap in MiB")
	retDays := fs.Int("retention-days", 0, "override retention days")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *maxDiskMB > 0 {
		cfg.MaxDiskBytes = *maxDiskMB * 1024 * 1024
	}
	if *retDays > 0 {
		cfg.RetentionDays = *retDays
	}
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure dirs: %v", err)
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	rep, err := retention.Prune(context.Background(), db, retention.Policy{
		DataDir:      cfg.DataDir,
		SegmentsDir:  cfg.SegmentsDir(),
		MaxAge:       time.Duration(cfg.RetentionDays) * 24 * time.Hour,
		MaxDiskBytes: cfg.MaxDiskBytes,
	})
	if err != nil {
		log.Fatalf("prune failed: %v", err)
	}
	printJSON(rep)
}

func runRecover(args []string) {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure dirs: %v", err)
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	rep, err := recorder.RecoverStaging(context.Background(), db, cfg.StagingDir(), cfg.SegmentsDir())
	if err != nil {
		log.Fatalf("recover failed: %v", err)
	}
	printJSON(rep)
}

func runOCR(args []string) {
	fs := flag.NewFlagSet("ocr", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	ocrMode := fs.String("ocr-mode", "", "override OCR mode (local_vision|cloud_relay)")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatalf("usage: screenlog-client ocr [flags] <image-path>")
	}
	imgPath := fs.Arg(0)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *ocrMode != "" {
		cfg.OCRMode = config.OCRMode(*ocrMode)
	}
	eng, err := ocr.NewEngine(cfg)
	if err != nil {
		log.Fatalf("init ocr engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	var res ocr.Result
	if fEng, ok := eng.(interface {
		RecognizeFile(context.Context, string, []string) (ocr.Result, error)
	}); ok {
		res, err = fEng.RecognizeFile(ctx, imgPath, cfg.OCRLanguages)
	} else {
		f, openErr := os.Open(imgPath)
		if openErr != nil {
			log.Fatalf("open image: %v", openErr)
		}
		defer f.Close()
		img, _, decErr := image.Decode(f)
		if decErr != nil {
			log.Fatalf("decode image: %v", decErr)
		}
		res, err = eng.Recognize(ctx, img, cfg.OCRLanguages)
	}
	if err != nil {
		log.Fatalf("ocr failed: %v", err)
	}
	printJSON(res)
}

func runSearch(args []string) {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	query := fs.String("q", "", "keyword or phrase (supports mixed CJK/English & multilingual)")
	appName := fs.String("app", "", "filter by app name")
	startStr := fs.String("start", "", "optional RFC3339 start time")
	endStr := fs.String("end", "", "optional RFC3339 end time")
	limit := fs.Int("limit", 20, "max results (1..100)")
	noDedupe := fs.Bool("no-dedupe", false, "disable duplicate-text result merging")
	_ = fs.Parse(args)
	q := *query
	if q == "" && fs.NArg() > 0 {
		q = fs.Arg(0)
	}

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	var startMs, endMs int64
	if *startStr != "" {
		t, err := time.Parse(time.RFC3339, *startStr)
		if err != nil {
			log.Fatalf("invalid --start: %v", err)
		}
		startMs = t.UnixMilli()
	}
	if *endStr != "" {
		t, err := time.Parse(time.RFC3339, *endStr)
		if err != nil {
			log.Fatalf("invalid --end: %v", err)
		}
		endMs = t.UnixMilli()
	}
	hits, err := index.SearchFrames(context.Background(), db, index.SearchOptions{
		Query:       q,
		StartTimeMs: startMs,
		EndTimeMs:   endMs,
		AppName:     *appName,
		Limit:       *limit,
		NoDedupe:    *noDedupe,
	})
	if err != nil {
		log.Fatalf("search failed: %v", err)
	}
	printJSON(hits)
}

func runTimeline(args []string) {
	fs := flag.NewFlagSet("timeline", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	date := fs.String("date", time.Now().Format("2006-01-02"), "local date (YYYY-MM-DD)")
	tz := fs.String("tz", "", "optional IANA timezone name")
	minBlockSec := fs.Int("min-block-sec", 30, "merge flicker blocks shorter than N seconds")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	blocks, err := index.GetDailyTimeline(context.Background(), db, *date, *tz, *minBlockSec)
	if err != nil {
		log.Fatalf("timeline failed: %v", err)
	}
	printJSON(blocks)
}

func openOptionalQueryService(cfgPath, dataDir string) (clmcp.QueryService, func()) {
	cfg, err := loadConfigWithFlags(cfgPath, dataDir)
	if err != nil {
		return nil, func() {}
	}
	if _, err := os.Stat(cfg.DBPath()); err != nil {
		return nil, func() {}
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		return nil, func() {}
	}
	return index.NewQueryService(db, cfg), func() { _ = db.Close() }
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func printUsage() {
	fmt.Println("Usage: screenlog-client <version|config|check-permission|record|status|ocr|search|timeline|prune|recover|mcp-stdio|serve-stub>")
}
