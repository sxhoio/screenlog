package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"screenlog-server/internal/api"
	"screenlog-server/internal/config"
	"screenlog-server/internal/ocr"
	"screenlog-server/internal/relay"
	"screenlog-server/internal/store"
	"screenlog-server/internal/upload"
)

const version = "0.2.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("screenlog-server", version)
	case "config":
		printJSON(config.DefaultConfig())
	case "serve":
		runServe(os.Args[2:])
	case "status":
		runStatus(os.Args[2:])
	case "prune":
		runPrune(os.Args[2:])
	case "gdrive-auth":
		runGDriveAuth(os.Args[2:])
	default:
		printUsage()
		os.Exit(2)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "", "optional path to server config.json")
	addr := fs.String("addr", "", "override listen address (default 127.0.0.1:48080)")
	dataDir := fs.String("data-dir", "", "override data directory")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *addr != "" {
		cfg.ListenAddr = *addr
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid config: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure dirs: %v", err)
	}
	if cfg.AuthToken == "" {
		log.Printf("WARNING: %s is unset; /v1/* and /mcp will return 503 until configured", cfg.AuthTokenEnv)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		log.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	fwd, err := relay.BuildForwarder(cfg)
	if err != nil {
		log.Printf("WARNING: relay %q unavailable (%v); falling back to staged-only (none)", cfg.RelayMode, err)
		fwd = relay.NoneForwarder{}
	}
	dispatcher := relay.NewDispatcher(db, fwd)
	go dispatcher.Run(ctx)

	upMgr, err := upload.NewManager(upload.Options{
		DB:           db,
		UploadsDir:   cfg.UploadsDir(),
		SegmentsDir:  cfg.SegmentsDir(),
		MaxPartBytes: cfg.MaxBodyBytes,
		SessionTTL:   time.Duration(cfg.UploadSessionTTLHours) * time.Hour,
		OnCommitted: func(c context.Context, seg store.SegmentRow) (string, string) {
			if dispatcher.Name() == "none" {
				return "staged", ""
			}
			return dispatcher.ForwardOne(c, seg)
		},
	})
	if err != nil {
		log.Fatalf("init upload manager: %v", err)
	}

	worker := ocr.BuildWorker(cfg.OCREngine, cfg.OCRExternalURL, cfg.OCRExternalTokenEnv, cfg.OCRCmd)
	ocrMgr, err := ocr.NewManager(ocr.ManagerOptions{
		DB:                    db,
		Worker:                worker,
		StagingDir:            cfg.OCRStagingDir(),
		DefaultRetentionHours: cfg.OCRRetentionHours,
		Workers:               cfg.OCRWorkers,
		QueueSize:             cfg.OCRQueueSize,
	})
	if err != nil {
		log.Fatalf("init ocr manager: %v", err)
	}
	defer ocrMgr.Close()

	// Background retention cleanup loop.
	go func() {
		ticker := time.NewTicker(time.Duration(cfg.PruneIntervalMinutes) * time.Minute)
		defer ticker.Stop()
		runOnePrune := func() {
			rep, pErr := store.Prune(ctx, db, store.RetentionPolicy{
				DataDir:      cfg.DataDir,
				UploadsDir:   cfg.UploadsDir(),
				MaxAge:       time.Duration(cfg.RetentionDays) * 24 * time.Hour,
				MaxDiskBytes: cfg.MaxDiskBytes,
			})
			if pErr != nil {
				log.Printf("retention prune error: %v", pErr)
			} else if rep.DeletedByAge+rep.DeletedByCap+rep.ExpiredUploads+rep.PurgedOCRImages > 0 {
				log.Printf("retention prune: expired_uploads=%d ocr_purged=%d deleted_age=%d deleted_cap=%d freed=%dB",
					rep.ExpiredUploads, rep.PurgedOCRImages, rep.DeletedByAge, rep.DeletedByCap, rep.FreedBytes)
			}
		}
		runOnePrune()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOnePrune()
			}
		}
	}()

	qs := store.NewQueryService(db, cfg.DataDir, cfg.RetentionDays, cfg.MaxDiskBytes, cfg.OCREngine, dispatcher.Name())
	handler := api.NewHandler(api.Options{
		Config:      cfg,
		AuthToken:   cfg.AuthToken,
		DB:          db,
		Query:       qs,
		Uploads:     upMgr,
		OCR:         ocrMgr,
		Relay:       dispatcher,
		EnableWebUI: cfg.EnableWebUI,
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("screenlog-server %s listening on http://%s (data_dir=%s, ocr=%s, relay=%s, web_ui=%v)",
		version, cfg.ListenAddr, cfg.DataDir, cfg.OCREngine, dispatcher.Name(), cfg.EnableWebUI)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "optional path to server config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	db, err := store.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	st, err := store.GetStats(context.Background(), db)
	if err != nil {
		log.Fatalf("stats: %v", err)
	}
	used, _ := store.DirSize(cfg.DataDir)
	printJSON(map[string]any{
		"data_dir":        cfg.DataDir,
		"disk_used_bytes": used,
		"disk_cap_bytes":  cfg.MaxDiskBytes,
		"retention_days":  cfg.RetentionDays,
		"ocr_engine":      cfg.OCREngine,
		"relay_mode":      cfg.RelayMode,
		"stats":           st,
	})
}

func runPrune(args []string) {
	fs := flag.NewFlagSet("prune", flag.ExitOnError)
	cfgPath := fs.String("config", "", "optional path to server config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	db, err := store.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	rep, err := store.Prune(context.Background(), db, store.RetentionPolicy{
		DataDir:      cfg.DataDir,
		UploadsDir:   cfg.UploadsDir(),
		MaxAge:       time.Duration(cfg.RetentionDays) * 24 * time.Hour,
		MaxDiskBytes: cfg.MaxDiskBytes,
	})
	if err != nil {
		log.Fatalf("prune: %v", err)
	}
	printJSON(rep)
}

func runGDriveAuth(args []string) {
	fs := flag.NewFlagSet("gdrive-auth", flag.ExitOnError)
	cfgPath := fs.String("config", "", "optional path to server config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	timeout := fs.Duration("timeout", 3*time.Minute, "OAuth callback timeout")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	tokFile := cfg.GDrive.TokenFile
	if tokFile == "" {
		tokFile = cfg.DataDir + "/gdrive-token.json"
	}
	secret := ""
	if cfg.GDrive.ClientSecretEnv != "" {
		secret = os.Getenv(cfg.GDrive.ClientSecretEnv)
	}
	fwd, err := relay.NewGDriveForwarder(relay.GDriveConfig{
		ClientID:     cfg.GDrive.ClientID,
		ClientSecret: secret,
		FolderID:     cfg.GDrive.FolderID,
		TokenFile:    tokFile,
	})
	if err != nil {
		log.Fatalf("init gdrive forwarder: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	_, err = fwd.AuthorizeInteractive(ctx, func(u string) {
		fmt.Println("Open this URL in your browser to authorize Google Drive relay:")
		fmt.Println(u)
	})
	if err != nil {
		log.Fatalf("gdrive auth failed: %v", err)
	}
	fmt.Printf("Authorization succeeded. Token saved (0600) to %s\n", tokFile)
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func printUsage() {
	fmt.Println("Usage: screenlog-server <version|config|serve|status|prune|gdrive-auth>")
}
