package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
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
	"screenlog-client/internal/recorder"
	"screenlog-client/internal/retention"
	"screenlog-client/internal/webui"
)

const version = "0.2.0"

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
	case "mcp-stdio":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := clmcp.RunStdio(ctx, nil); err != nil {
			log.Fatalf("mcp-stdio failed: %v", err)
		}
	case "serve-stub":
		fs := flag.NewFlagSet("serve-stub", flag.ExitOnError)
		cfg := config.DefaultConfig()
		addr := fs.String("addr", cfg.WebUIAddr, "loopback listen address")
		_ = fs.Parse(os.Args[2:])
		mux := http.NewServeMux()
		mux.Handle("/mcp", clmcp.NewLoopbackHTTPHandler(nil))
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

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func printUsage() {
	fmt.Println("Usage: screenlog-client <version|config|check-permission|record|status|prune|recover|mcp-stdio|serve-stub>")
}
