package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"screenlog-client/internal/autostart"
	"screenlog-client/internal/capture"
	"screenlog-client/internal/config"
	"screenlog-client/internal/index"
	clmcp "screenlog-client/internal/mcp"
	"screenlog-client/internal/ocr"
	"screenlog-client/internal/recorder"
	"screenlog-client/internal/retention"
	"screenlog-client/internal/tray"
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
	case "mcp-http":
		runMCPHTTP(os.Args[2:])
	case "run":
		runApp(os.Args[2:])
	case "serve", "serve-stub":
		runServe(os.Args[2:])
	default:
		printUsage()
		os.Exit(2)
	}
}

func resolveConfigPath(cfgPath, dataDir string) string {
	if cfgPath != "" {
		return cfgPath
	}
	if dataDir != "" {
		return filepath.Join(dataDir, "config.json")
	}
	return config.DefaultConfig().ConfigPath()
}

func loadConfigWithFlags(cfgPath, dataDir string) (config.Config, error) {
	resolved := resolveConfigPath(cfgPath, dataDir)
	cfg, err := config.Load(resolved)
	if err != nil {
		return cfg, err
	}
	if dataDir != "" {
		cfg.DataDir = dataDir
	}
	return cfg, nil
}

func optionalMasterKey(cfg config.Config) ([]byte, error) {
	keyHex := strings.TrimSpace(os.Getenv("SCREENLOG_MASTER_KEY"))
	if keyHex == "" {
		if cfg.EncryptLocal {
			return nil, errors.New("encrypt_local is enabled but SCREENLOG_MASTER_KEY is unset")
		}
		return nil, nil
	}
	return recorder.ParseMasterKeyHex(keyHex)
}

func openBrowserURL(target string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	_ = cmd.Start()
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	defCfg := config.DefaultConfig()
	addr := fs.String("addr", "", "override loopback listen address (default from config)")
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	openBrowser := fs.Bool("open", false, "open timeline UI in default browser")
	_ = fs.Parse(args)

	resolvedCfgPath := resolveConfigPath(*cfgPath, *dataDir)
	cfg, err := loadConfigWithFlags(resolvedCfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	listenAddr := cfg.WebUIAddr
	if *addr != "" {
		listenAddr = *addr
	}
	if listenAddr == "" {
		listenAddr = defCfg.WebUIAddr
	}
	if !isLoopbackAddr(listenAddr) {
		log.Fatalf("refusing to listen on non-loopback address %q", listenAddr)
	}

	masterKey, err := optionalMasterKey(cfg)
	if err != nil {
		log.Printf("WARNING: %v (encrypted segment previews disabled)", err)
	}

	var db *sql.DB
	var qs clmcp.QueryService
	if _, err := os.Stat(cfg.DBPath()); err == nil {
		opened, err := index.Open(context.Background(), cfg.DBPath())
		if err != nil {
			log.Printf("WARNING: failed to open index DB %s: %v", cfg.DBPath(), err)
		} else {
			db = opened
			defer db.Close()
			qs = index.NewQueryService(db, cfg)
		}
	}

	exePath, _ := os.Executable()
	var execArgs []string
	if *dataDir != "" {
		execArgs = []string{"run", "--data-dir", *dataDir}
	} else {
		execArgs = []string{"run"}
	}

	uiSrv := webui.NewServer(webui.Options{
		DB:         db,
		Config:     cfg,
		ConfigPath: resolvedCfgPath,
		Autostart:  autostart.New(),
		MasterKey:  masterKey,
		ExecPath:   exePath,
		ExecArgs:   execArgs,
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", clmcp.NewLoopbackHTTPHandler(qs))
	mux.Handle("/", uiSrv)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	url := "http://" + listenAddr
	log.Printf("screenlog-client UI listening on %s (MCP at /mcp, data_dir=%s)", url, cfg.DataDir)
	if *openBrowser {
		openBrowserURL(url + "/")
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func runApp(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	addr := fs.String("addr", "", "override loopback listen address")
	noRecord := fs.Bool("no-record", false, "run tray + timeline UI without starting capture")
	headless := fs.Bool("headless", false, "disable native menu bar tray icon")
	noOCR := fs.Bool("no-ocr", false, "disable async OCR during recording")
	_ = fs.Parse(args)

	resolvedCfgPath := resolveConfigPath(*cfgPath, *dataDir)
	cfg, err := loadConfigWithFlags(resolvedCfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure dirs: %v", err)
	}
	if *noOCR {
		cfg.OCREnabled = false
	}
	listenAddr := cfg.WebUIAddr
	if *addr != "" {
		listenAddr = *addr
	}
	if !isLoopbackAddr(listenAddr) {
		log.Fatalf("refusing to listen on non-loopback address %q", listenAddr)
	}

	masterKey, err := optionalMasterKey(cfg)
	if err != nil {
		log.Printf("WARNING: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := index.Open(ctx, cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	var (
		mu       sync.Mutex
		rec      *recorder.Recorder
		recAlive bool
		trayCtrl tray.Controller
	)

	autoMgr := autostart.New()
	exePath, _ := os.Executable()
	execArgs := []string{"run"}
	if *dataDir != "" {
		execArgs = append(execArgs, "--data-dir", *dataDir)
	}

	if !*noRecord {
		var recRef *recorder.Recorder
		eng, err := buildCaptureEngine(cfg, &recRef)
		if err != nil {
			log.Printf("WARNING: capture engine unavailable (%v); running UI-only mode", err)
		} else {
			r, err := recorder.New(recorder.Options{
				Config:    cfg,
				Engine:    eng,
				MasterKey: masterKey,
			})
			if err != nil {
				log.Printf("WARNING: recorder init failed (%v); running UI-only mode", err)
			} else {
				recRef = r
				rec = r
				if cfg.OCREnabled {
					if ocrEng, ocrErr := ocr.NewEngine(cfg); ocrErr == nil {
						q := ocr.NewQueue(ocr.QueueOptions{
							Engine:    ocrEng,
							Workers:   cfg.OCRWorkers,
							QueueSize: cfg.OCRQueueSize,
							Languages: cfg.OCRLanguages,
							OnResult: func(ctx context.Context, completed ocr.CompletedJob) {
								r.ApplyOCRResult(ctx, completed)
							},
						})
						r.SetOCRQueue(q)
					} else {
						log.Printf("WARNING: OCR disabled (%v)", ocrErr)
					}
				}
				recAlive = true
				go func() {
					if err := r.Run(ctx); err != nil && ctx.Err() == nil {
						log.Printf("recorder exited: %v", err)
					}
					mu.Lock()
					recAlive = false
					mu.Unlock()
				}()
			}
		}
	}

	buildTrayState := func() tray.State {
		autoEn, _ := autoMgr.Enabled()
		mu.Lock()
		running := recAlive && rec != nil
		r := rec
		mu.Unlock()
		st := tray.State{Running: running, Autostart: autoEn}
		if running {
			snap := r.Snapshot()
			st.Paused = snap.Paused
			st.PauseReason = string(snap.PauseReason)
		}
		return st
	}

	pushTrayState := func() {
		if trayCtrl == nil {
			return
		}
		st := buildTrayState()
		if sc, ok := trayCtrl.(tray.StatefulController); ok {
			sc.SetState(st)
		} else {
			trayCtrl.SetPaused(st.Paused, st.PauseReason)
		}
	}

	getRuntime := func() webui.RuntimeState {
		mu.Lock()
		running := recAlive && rec != nil
		r := rec
		mu.Unlock()
		if !running {
			return webui.RuntimeState{Running: false}
		}
		snap := r.Snapshot()
		return webui.RuntimeState{
			Running:           true,
			Paused:            snap.Paused,
			PauseReason:       string(snap.PauseReason),
			PermissionMissing: snap.PermissionMissing,
		}
	}

	setUserPaused := func(paused bool) error {
		mu.Lock()
		r := rec
		running := recAlive && rec != nil
		mu.Unlock()
		if !running || r == nil {
			return errors.New("recorder is not running")
		}
		r.SetUserPaused(paused)
		pushTrayState()
		return nil
	}

	uiSrv := webui.NewServer(webui.Options{
		DB:              db,
		Config:          cfg,
		ConfigPath:      resolvedCfgPath,
		Autostart:       autoMgr,
		MasterKey:       masterKey,
		ExecPath:        exePath,
		ExecArgs:        execArgs,
		GetRuntimeState: getRuntime,
		SetUserPaused:   setUserPaused,
		OnSettingsSaved: func(next config.Config) {
			mu.Lock()
			r := rec
			mu.Unlock()
			if r != nil {
				r.UpdateExcludedApps(next.ExcludedApps, next.ExcludedBundleIDs)
			}
		},
		OnAutostartSaved: func(bool) {
			pushTrayState()
		},
	})

	qs := index.NewQueryService(db, cfg)
	mux := http.NewServeMux()
	mux.Handle("/mcp", clmcp.NewLoopbackHTTPHandler(qs))
	mux.Handle("/", uiSrv)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	baseURL := "http://" + listenAddr
	go func() {
		log.Printf("screenlog-client UI listening on %s (MCP at /mcp)", baseURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http server error: %v", err)
			stop()
		}
	}()

	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if *headless {
		<-ctx.Done()
		return
	}

	trayCtrl = tray.NewController(cfg.HelperPath)
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pushTrayState()
			}
		}
	}()

	actions := tray.Actions{
		OnTogglePause: func() {
			st := getRuntime()
			if !st.Running {
				openBrowserURL(baseURL + "/#settings")
				return
			}
			_ = setUserPaused(!st.Paused)
		},
		OnOpenUI: func() {
			openBrowserURL(baseURL + "/")
		},
		OnOpenSettings: func() {
			openBrowserURL(baseURL + "/#settings")
		},
		OnToggleAutostart: func() {
			if !autoMgr.Supported() {
				return
			}
			cur, _ := autoMgr.Enabled()
			if err := autoMgr.SetEnabled(!cur, exePath, execArgs); err != nil {
				log.Printf("toggle autostart failed: %v", err)
				return
			}
			pushTrayState()
		},
		OnQuit: func() {
			stop()
		},
	}

	if err := trayCtrl.Run(ctx, actions); err != nil && ctx.Err() == nil {
		log.Printf("tray exited (%v); continuing headless until Ctrl-C", err)
		<-ctx.Done()
	}
}

func isLoopbackAddr(addr string) bool {
	return clmcp.IsLoopbackListenAddr(addr)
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

func runMCPHTTP(args []string) {
	fs := flag.NewFlagSet("mcp-http", flag.ExitOnError)
	defCfg := config.DefaultConfig()
	addr := fs.String("addr", "", "loopback listen address (default from config: 127.0.0.1:47890)")
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	stateless := fs.Bool("stateless", false, "run Streamable HTTP MCP in stateless mode (no Mcp-Session-Id)")
	jsonResp := fs.Bool("json-response", false, "return application/json instead of text/event-stream")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	listenAddr := cfg.MCPHTTPAddr
	if *addr != "" {
		listenAddr = *addr
	}
	if listenAddr == "" {
		listenAddr = defCfg.MCPHTTPAddr
	}
	if !isLoopbackAddr(listenAddr) {
		log.Fatalf("refusing to listen on non-loopback address %q (only 127.0.0.1 / [::1] / localhost allowed)", listenAddr)
	}

	qs, cleanup := openOptionalQueryService(*cfgPath, *dataDir)
	defer cleanup()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"service":  "screenlog-client-mcp",
			"status":   "ok",
			"endpoint": "/mcp",
		})
	})
	mux.Handle("/mcp", clmcp.NewLoopbackHTTPHandlerWithOptions(qs, clmcp.HTTPOptions{
		Stateless:    *stateless,
		JSONResponse: *jsonResp,
	}))

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", listenAddr, err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("screenlog-client MCP HTTP listening on http://%s/mcp (data_dir=%s, stateless=%v, json_response=%v)",
		ln.Addr().String(), cfg.DataDir, *stateless, *jsonResp)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func openOptionalQueryService(cfgPath, dataDir string) (clmcp.QueryService, func()) {
	cfg, err := loadConfigWithFlags(cfgPath, dataDir)
	if err != nil {
		log.Printf("WARNING: failed to load config: %v", err)
		return nil, func() {}
	}
	if _, err := os.Stat(cfg.DBPath()); err != nil {
		return nil, func() {}
	}
	db, err := index.OpenReadOnly(context.Background(), cfg.DBPath())
	if err != nil {
		log.Printf("WARNING: index DB unavailable at %s: %v", cfg.DBPath(), err)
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
	fmt.Println("Usage: screenlog-client <run|serve|version|config|check-permission|record|status|ocr|search|timeline|prune|recover|mcp-stdio|mcp-http|serve-stub>")
}
