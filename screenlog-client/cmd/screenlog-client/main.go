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
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"screenlog-client/internal/autostart"
	"screenlog-client/internal/capture"
	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
	"screenlog-client/internal/index"
	clmcp "screenlog-client/internal/mcp"
	"screenlog-client/internal/ocr"
	"screenlog-client/internal/recorder"
	"screenlog-client/internal/retention"
	"screenlog-client/internal/storage"
	"screenlog-client/internal/tray"
	"screenlog-client/internal/update"
	"screenlog-client/internal/webui"
)

func main() {
	args := os.Args[1:]
	// Older macOS releases pass a process serial number to bundle launches.
	if len(args) > 0 && strings.HasPrefix(args[0], "-psn_") {
		args = args[1:]
	}
	if len(args) == 0 {
		runApp(nil, true)
		return
	}
	cmd := args[0]
	switch cmd {
	case "version":
		fmt.Println("screenlog-client", update.Version)
	case update.WatchdogCommand:
		if len(args) != 2 {
			os.Exit(2)
		}
		if err := update.RunWatchdog(args[1]); err != nil {
			log.Fatal(err)
		}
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
	case "storage-status":
		runStorageStatus(os.Args[2:])
	case "upload-now":
		runUploadNow(os.Args[2:])
	case "sync-now":
		runSyncNow(os.Args[2:])
	case "gdrive-auth":
		runGDriveAuth(os.Args[2:])
	case "verify-segment":
		runVerifySegment(os.Args[2:])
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
		runApp(args[1:], false)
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
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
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

// startFileLog keeps diagnostics of packaged builds, which have no terminal.
func startFileLog(dir string) {
	path := filepath.Join(dir, "app.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 5<<20 {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	// File first: stderr is invalid in a Windows GUI process.
	log.SetOutput(io.MultiWriter(f, os.Stderr))
}

// runningInstance reports whether ScreenLog already serves baseURL.
func runningInstance(baseURL string) bool {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(baseURL + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var body struct {
		Service string `json:"service"`
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) == nil && body.Service == "screenlog-client"
}

// firstLaunch is true exactly once per data directory.
func firstLaunch(dataDir string) bool {
	f, err := os.OpenFile(filepath.Join(dataDir, ".welcomed"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// runApp runs tray, recorder and web UI. bare marks a launch without
// arguments, i.e. the user opened the installed app.
func runApp(args []string, bare bool) {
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
	if bare || update.IsRelease() {
		startFileLog(cfg.LogsDir())
	}
	baseURL := "http://" + listenAddr

	startup := update.BeginStartup(cfg.DataDir)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		if bare && runningInstance(baseURL) {
			openBrowserURL(baseURL + "/")
			return
		}
		log.Fatalf("listen %s: %v", listenAddr, err)
	}
	defer ln.Close()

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
		bgWG     sync.WaitGroup
		rec      *recorder.Recorder
		recAlive bool
		trayCtrl tray.Controller
		updater  *update.Manager
		autoUpd  atomic.Bool
		uploader *storage.Uploader
		syncer   *storage.IndexSyncer
	)
	// Wait for background workers (recorder, uploader, syncer) to exit before
	// closing the shared SQLite handle (LIFO defer order: bgWG.Wait runs first).
	defer bgWG.Wait()

	if shouldStartUploader(cfg) {
		up, err := startUploaderWG(ctx, cfg, db, masterKey, &bgWG)
		if err != nil {
			log.Printf("WARNING: storage uploader disabled (%v)", err)
		} else {
			uploader = up
			log.Printf("storage uploader started: mode=%s", cfg.StorageMode)
		}
	}
	if cfg.ServerSyncIndex && strings.TrimSpace(cfg.ServerURL) != "" {
		sy, err := startIndexSyncerWG(ctx, cfg, db, &bgWG)
		if err != nil {
			log.Printf("WARNING: server index sync disabled (%v)", err)
		} else {
			syncer = sy
			log.Printf("server index sync started: url=%s (plaintext OCR sync ENABLED)", cfg.ServerURL)
		}
	}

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
			var onSealed func(context.Context, index.SegmentRow)
			if uploader != nil || syncer != nil {
				backendName := string(cfg.StorageMode)
				if backendName == "" {
					backendName = string(config.StorageLocal)
				}
				onSealed = func(sctx context.Context, seg index.SegmentRow) {
					if uploader != nil {
						if err := storage.EnqueueSegment(sctx, db, backendName, seg.SegmentID); err != nil {
							log.Printf("enqueue segment %s failed: %v", seg.SegmentID, err)
						} else {
							uploader.Wake()
						}
					}
					if syncer != nil {
						syncer.Wake()
					}
				}
			}
			r, err := recorder.New(recorder.Options{
				Config:          cfg,
				Engine:          eng,
				MasterKey:       masterKey,
				OnSegmentSealed: onSealed,
			})
			if err != nil {
				log.Printf("WARNING: recorder init failed (%v); running UI-only mode", err)
			} else {
				recRef = r
				rec = r
				if startup.UserPaused {
					// Applied before Run so no frame is kept after a restart.
					r.RestoreUserPause()
				}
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
				bgWG.Add(1)
				go func() {
					defer bgWG.Done()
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
		st := tray.State{Running: running, Autostart: autoEn, AutostartSupported: autoMgr.Supported(), Version: update.Version}
		if updater != nil {
			st.UpdateText = updater.Status()
		}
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

	autoUpd.Store(cfg.AutoUpdate)
	updater = &update.Manager{
		Client:  update.NewClient(),
		DataDir: cfg.DataDir,
		Args:    os.Args[1:],
		Enabled: autoUpd.Load,
		UserPaused: func() bool {
			mu.Lock()
			r := rec
			mu.Unlock()
			return r != nil && slices.Contains(r.Snapshot().ActiveReasons, contracts.PauseUser)
		},
		Restart: stop,
	}
	checkUpdate := func() {
		go func() {
			if err := updater.Check(ctx, true); err != nil {
				log.Printf("update: %v", err)
			}
			pushTrayState()
		}()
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
		GetUpdateState: func() webui.UpdateState {
			return webui.UpdateState{Version: update.Version, Status: updater.Status()}
		},
		CheckUpdate: checkUpdate,
		Quit:        stop,
		OnSettingsSaved: func(next config.Config) {
			autoUpd.Store(next.AutoUpdate)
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

	go func() {
		log.Printf("screenlog-client %s UI listening on %s (MCP at /mcp)", update.Version, baseURL)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http server error: %v", err)
			stop()
		}
	}()

	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	// An updated version is "ready" once it has stayed up for a few seconds,
	// or when it shuts down normally before that.
	ready := sync.OnceFunc(startup.Ready)
	time.AfterFunc(5*time.Second, ready)

	updateDelay, updateEvery := update.Schedule()
	go updater.Run(ctx, updateDelay, updateEvery)

	// Opening the installed app shows the UI: always on Windows, and on the
	// first run elsewhere (macOS has the menu bar icon afterwards).
	if bare && !startup.Updating && (firstLaunch(cfg.DataDir) || runtime.GOOS == "windows") {
		openBrowserURL(baseURL + "/")
	}

	if *headless {
		<-ctx.Done()
		ready()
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
		OnCheckUpdate: checkUpdate,
		OnQuit: func() {
			stop()
		},
	}

	if err := trayCtrl.Run(ctx, actions); err != nil && ctx.Err() == nil {
		log.Printf("tray exited (%v); continuing headless until Ctrl-C", err)
		<-ctx.Done()
	}
	ready()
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
	keyHex := strings.TrimSpace(os.Getenv("SCREENLOG_MASTER_KEY"))
	if keyHex != "" {
		masterKey, err = recorder.ParseMasterKeyHex(keyHex)
		if err != nil {
			log.Fatalf("invalid SCREENLOG_MASTER_KEY: %v", err)
		}
	} else if cfg.EncryptLocal {
		log.Fatalf("encrypt_local is enabled but SCREENLOG_MASTER_KEY is unset")
	}

	if st, err := capture.CheckScreenPermission(context.Background(), cfg.HelperPath); err == nil && !st.ScreenRecordingGranted {
		log.Printf("WARNING: macOS Screen Recording permission is NOT granted. Grant it in System Settings -> Privacy & Security -> Screen Recording. Recorder will wait for permission while tracking pause/lock/sleep events.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	var onSealed func(context.Context, index.SegmentRow)
	var recSyncer *storage.IndexSyncer
	if shouldStartUploader(cfg) || (cfg.ServerSyncIndex && strings.TrimSpace(cfg.ServerURL) != "") {
		upDB, dbErr := index.Open(ctx, cfg.DBPath())
		if dbErr != nil {
			log.Printf("WARNING: cannot open DB for uploader/index-sync: %v", dbErr)
		} else {
			defer upDB.Close()
			var up *storage.Uploader
			if shouldStartUploader(cfg) {
				u, upErr := startUploader(ctx, cfg, upDB, masterKey)
				if upErr != nil {
					log.Printf("WARNING: storage uploader disabled (%v)", upErr)
				} else {
					up = u
					log.Printf("storage uploader enabled: mode=%s", cfg.StorageMode)
				}
			}
			if cfg.ServerSyncIndex && strings.TrimSpace(cfg.ServerURL) != "" {
				sy, syErr := startIndexSyncer(ctx, cfg, upDB)
				if syErr != nil {
					log.Printf("WARNING: server index sync disabled (%v)", syErr)
				} else {
					recSyncer = sy
					log.Printf("server index sync enabled: url=%s (plaintext OCR sync ENABLED)", cfg.ServerURL)
				}
			}
			if up != nil || recSyncer != nil {
				backendName := string(cfg.StorageMode)
				if backendName == "" {
					backendName = string(config.StorageLocal)
				}
				onSealed = func(sctx context.Context, seg index.SegmentRow) {
					if up != nil {
						if err := storage.EnqueueSegment(sctx, upDB, backendName, seg.SegmentID); err != nil {
							log.Printf("enqueue segment %s failed: %v", seg.SegmentID, err)
						} else {
							up.Wake()
						}
					}
					if recSyncer != nil {
						recSyncer.Wake()
					}
				}
			}
		}
	}

	var recRef *recorder.Recorder
	eng, err := buildCaptureEngine(cfg, &recRef)
	if err != nil {
		log.Fatalf("init capture engine: %v", err)
	}
	rec, err := recorder.New(recorder.Options{
		Config:          cfg,
		Engine:          eng,
		MasterKey:       masterKey,
		OnSegmentSealed: onSealed,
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

func shouldStartUploader(cfg config.Config) bool {
	switch cfg.StorageMode {
	case config.StorageS3, config.StorageGDrive, config.StorageRelay:
		return true
	case "", config.StorageLocal:
		return strings.TrimSpace(cfg.LocalBackupDir) != ""
	default:
		return false
	}
}

func startIndexSyncer(ctx context.Context, cfg config.Config, db *sql.DB) (*storage.IndexSyncer, error) {
	return startIndexSyncerWG(ctx, cfg, db, nil)
}

func startIndexSyncerWG(ctx context.Context, cfg config.Config, db *sql.DB, wg *sync.WaitGroup) (*storage.IndexSyncer, error) {
	tokenEnv := strings.TrimSpace(cfg.ServerTokenEnv)
	if tokenEnv == "" {
		tokenEnv = "SCREENLOG_SERVER_TOKEN"
	}
	sy, err := storage.NewIndexSyncer(storage.IndexSyncerOptions{
		DB:        db,
		ServerURL: cfg.ServerURL,
		Token:     os.Getenv(tokenEnv),
		DeviceID:  cfg.DeviceID,
		MaxDelay:  cfg.UploadRetryMax,
		OnAuthPaused: func(authErr error) {
			log.Printf("WARNING: server index sync paused until token is fixed: %v", authErr)
		},
	})
	if err != nil {
		return nil, err
	}
	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		if err := sy.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("server index sync stopped: %v", err)
		}
	}()
	return sy, nil
}

func runSyncNow(args []string) {
	fs := flag.NewFlagSet("sync-now", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	retryAuth := fs.Bool("retry-auth", false, "clear auth_paused state before syncing")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if !cfg.ServerSyncIndex {
		log.Fatalf("server_sync_index is false in config; enable it explicitly to upload plaintext OCR metadata to %s", cfg.ServerURL)
	}
	tokenEnv := strings.TrimSpace(cfg.ServerTokenEnv)
	if tokenEnv == "" {
		tokenEnv = "SCREENLOG_SERVER_TOKEN"
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	sy, err := storage.NewIndexSyncer(storage.IndexSyncerOptions{
		DB:        db,
		ServerURL: cfg.ServerURL,
		Token:     os.Getenv(tokenEnv),
		DeviceID:  cfg.DeviceID,
		MaxDelay:  cfg.UploadRetryMax,
	})
	if err != nil {
		log.Fatalf("init index syncer: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *retryAuth {
		_ = sy.ResetAuthPaused(ctx)
	}
	_ = sy.NotifyNetworkRecovered(ctx)
	nf, np, syncErr := sy.SyncPending(ctx)
	st, _ := storage.GetIndexSyncStatus(ctx, db, true)
	out := map[string]any{
		"synced_frames": nf,
		"synced_pauses": np,
		"status":        st,
	}
	if syncErr != nil {
		out["error"] = syncErr.Error()
		printJSON(out)
		os.Exit(1)
	}
	printJSON(out)
}

func startUploader(ctx context.Context, cfg config.Config, db *sql.DB, masterKey []byte) (*storage.Uploader, error) {
	return startUploaderWG(ctx, cfg, db, masterKey, nil)
}

func startUploaderWG(ctx context.Context, cfg config.Config, db *sql.DB, masterKey []byte, wg *sync.WaitGroup) (*storage.Uploader, error) {
	backend, err := storage.BuildBackendFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	if len(masterKey) != crypto.KeySize && !cfg.EncryptLocal {
		log.Printf("WARNING: SCREENLOG_MASTER_KEY is unset; plaintext segments will NOT be uploaded (encryption is fail-closed)")
	}
	up, err := storage.NewUploader(storage.UploaderOptions{
		DB:             db,
		Backend:        backend,
		MasterKey:      masterKey,
		KeyID:          cfg.KeyID,
		EncryptionMode: cfg.EncryptionMode,
		StagingDir:     filepath.Join(cfg.StagingDir(), "upload"),
		MaxDelay:       cfg.UploadRetryMax,
		OnAuthPaused: func(authErr error) {
			log.Printf("WARNING: storage uploads paused until credentials/auth are fixed: %v", authErr)
		},
	})
	if err != nil {
		return nil, err
	}
	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		if err := up.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("storage uploader stopped: %v", err)
		}
	}()
	return up, nil
}

func runStorageStatus(args []string) {
	fs := flag.NewFlagSet("storage-status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	check := fs.Bool("check", false, "run backend HealthCheck")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	keyReady := false
	if mk, err := optionalMasterKey(cfg); err == nil && len(mk) == crypto.KeySize {
		keyReady = true
	}

	out := map[string]any{
		"storage_mode":      cfg.StorageMode,
		"local_backup_dir":  cfg.LocalBackupDir,
		"encryption_mode":   cfg.EncryptionMode,
		"encrypt_local":     cfg.EncryptLocal,
		"master_key_ready":  keyReady,
		"s3_bucket":         cfg.S3.Bucket,
		"s3_endpoint":       cfg.S3.Endpoint,
		"gdrive_client_id":  cfg.GDrive.ClientID != "",
		"server_url":        cfg.ServerURL,
		"server_token_env":  cfg.ServerTokenEnv,
		"server_sync_index": cfg.ServerSyncIndex,
	}
	if _, err := os.Stat(cfg.DBPath()); err == nil {
		if db, err := index.OpenReadOnly(context.Background(), cfg.DBPath()); err == nil {
			defer db.Close()
			if qs, err := storage.GetQueueStats(context.Background(), db, ""); err == nil {
				out["queue"] = qs
			}
			if items, err := storage.ListQueueItems(context.Background(), db, 10); err == nil {
				out["recent_items"] = items
			}
			if sySt, err := storage.GetIndexSyncStatus(context.Background(), db, cfg.ServerSyncIndex); err == nil {
				out["index_sync"] = sySt
			}
		}
	}
	if *check {
		backend, err := storage.BuildBackendFromConfig(cfg)
		if err != nil {
			out["health_error"] = err.Error()
		} else {
			hctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := backend.HealthCheck(hctx); err != nil {
				out["health_ok"] = false
				out["health_error"] = err.Error()
			} else {
				out["health_ok"] = true
			}
		}
	}
	printJSON(out)
}

func runUploadNow(args []string) {
	fs := flag.NewFlagSet("upload-now", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	retryFailed := fs.Bool("retry-failed", false, "reset failed items back to pending before uploading")
	retryAuth := fs.Bool("retry-auth", false, "reset auth_paused items back to pending before uploading")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("ensure dirs: %v", err)
	}
	masterKey, err := optionalMasterKey(cfg)
	if err != nil {
		log.Fatalf("master key error: %v", err)
	}
	backend, err := storage.BuildBackendFromConfig(cfg)
	if err != nil {
		log.Fatalf("init storage backend: %v", err)
	}
	db, err := index.Open(context.Background(), cfg.DBPath())
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	up, err := storage.NewUploader(storage.UploaderOptions{
		DB:             db,
		Backend:        backend,
		MasterKey:      masterKey,
		KeyID:          cfg.KeyID,
		EncryptionMode: cfg.EncryptionMode,
		StagingDir:     filepath.Join(cfg.StagingDir(), "upload"),
		MaxDelay:       cfg.UploadRetryMax,
	})
	if err != nil {
		log.Fatalf("init uploader: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	enqueued, err := up.EnqueueLocalSegments(ctx)
	if err != nil {
		log.Fatalf("enqueue local segments: %v", err)
	}
	if *retryFailed || *retryAuth {
		_, _ = up.ResetForRetry(ctx, *retryAuth)
	}
	_ = up.NotifyNetworkRecovered(ctx)
	uploaded := up.ProcessReady(ctx)
	stats, _ := storage.GetQueueStats(ctx, db, backend.Name())
	printJSON(map[string]any{
		"backend":  backend.Name(),
		"enqueued": enqueued,
		"uploaded": uploaded,
		"queue":    stats,
	})
}

func runGDriveAuth(args []string) {
	fs := flag.NewFlagSet("gdrive-auth", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	timeout := fs.Duration("timeout", 3*time.Minute, "wait timeout for OAuth browser callback")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if strings.TrimSpace(cfg.GDrive.ClientID) == "" {
		log.Fatalf("gdrive.client_id is empty in %s. Create an OAuth 2.0 Desktop App client ID in Google Cloud Console and set gdrive.client_id first.", resolveConfigPath(*cfgPath, *dataDir))
	}
	tokenFile := strings.TrimSpace(cfg.GDrive.TokenFile)
	if tokenFile == "" {
		tokenFile = filepath.Join(cfg.DataDir, "gdrive-token.json")
	}
	secret := ""
	if env := strings.TrimSpace(cfg.GDrive.ClientSecretEnv); env != "" {
		secret = os.Getenv(env)
	}
	gd, err := storage.NewGDriveBackend(storage.GDriveConfig{
		ClientID:     cfg.GDrive.ClientID,
		ClientSecret: secret,
		FolderID:     cfg.GDrive.FolderID,
		TokenFile:    tokenFile,
	})
	if err != nil {
		log.Fatalf("init gdrive backend: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	_, err = gd.AuthorizeInteractive(ctx, func(authURL string) {
		fmt.Println("Open this URL in your browser to authorize ScreenLog Google Drive access:")
		fmt.Println(authURL)
		openBrowserURL(authURL)
	})
	if err != nil {
		log.Fatalf("gdrive authorization failed: %v", err)
	}
	fmt.Printf("Authorization succeeded. Token saved (0600) to %s\n", tokenFile)
}

func runVerifySegment(args []string) {
	fs := flag.NewFlagSet("verify-segment", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.json")
	dataDir := fs.String("data-dir", "", "override data directory")
	segID := fs.String("id", "", "segment ID in index.db")
	filePath := fs.String("path", "", "direct path to an .mp4 or .mp4.slg file")
	remote := fs.Bool("remote", false, "also verify remote object via backend Head/Metadata")
	_ = fs.Parse(args)

	cfg, err := loadConfigWithFlags(*cfgPath, *dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	masterKey, err := optionalMasterKey(cfg)
	if err != nil {
		log.Fatalf("master key error: %v", err)
	}

	if *segID != "" {
		db, err := index.OpenReadOnly(context.Background(), cfg.DBPath())
		if err != nil {
			log.Fatalf("open db: %v", err)
		}
		defer db.Close()
		seg, err := index.GetSegment(context.Background(), db, *segID)
		if err != nil || seg == nil {
			log.Fatalf("segment %q not found", *segID)
		}
		res := map[string]any{
			"segment_id": seg.SegmentID,
			"local_path": seg.LocalPath,
		}
		if seg.CipherBytes > 0 || crypto.VerifySLGHeader(seg.LocalPath) == nil {
			if len(masterKey) != crypto.KeySize {
				log.Fatalf("SLG1 verification requires SCREENLOG_MASTER_KEY")
			}
			dek, err := crypto.DeriveDEK(masterKey, seg.SegmentID)
			if err != nil {
				log.Fatalf("derive DEK: %v", err)
			}
			vr, err := crypto.VerifySLGFile(dek, seg.SegmentID, seg.LocalPath, seg.SHA256Plain, seg.SHA256Cipher)
			if err != nil {
				log.Fatalf("SLG1 verification failed: %v", err)
			}
			res["local_ok"] = true
			res["plain_bytes"] = vr.PlainBytes
			res["cipher_bytes"] = vr.CipherBytes
			res["sha256_plain"] = vr.SHA256Plain
			res["sha256_cipher"] = vr.SHA256Cipher
		} else {
			sz, sum, err := crypto.FileSizeAndSHA256(seg.LocalPath)
			if err != nil {
				log.Fatalf("hash local segment: %v", err)
			}
			if seg.SHA256Plain != "" && !strings.EqualFold(sum, seg.SHA256Plain) {
				log.Fatalf("plain sha256 mismatch: got %s, want %s", sum, seg.SHA256Plain)
			}
			res["local_ok"] = true
			res["plain_bytes"] = sz
			res["sha256_plain"] = sum
		}
		if *remote && seg.RemoteKey != "" {
			backend, err := storage.BuildBackendFromConfig(cfg)
			if err != nil {
				log.Fatalf("init backend: %v", err)
			}
			vf, ok := backend.(storage.Verifier)
			if !ok {
				res["remote_verified"] = "unsupported"
			} else {
				m := contracts.SegmentManifest{
					SegmentID:    seg.SegmentID,
					DeviceID:     seg.DeviceID,
					CipherBytes:  seg.CipherBytes,
					SHA256Cipher: seg.SHA256Cipher,
					SHA256Plain:  seg.SHA256Plain,
				}
				if err := vf.VerifySegment(context.Background(), seg.RemoteKey, m); err != nil {
					log.Fatalf("remote verification failed: %v", err)
				}
				res["remote_ok"] = true
				res["remote_key"] = seg.RemoteKey
			}
		}
		printJSON(res)
		return
	}

	if *filePath != "" {
		sz, sum, err := crypto.FileSizeAndSHA256(*filePath)
		if err != nil {
			log.Fatalf("hash file: %v", err)
		}
		printJSON(map[string]any{
			"path":   *filePath,
			"bytes":  sz,
			"sha256": sum,
			"slg1":   crypto.VerifySLGHeader(*filePath) == nil,
		})
		return
	}

	log.Fatalf("usage: screenlog-client verify-segment (--id <segment_id> [--remote] | --path <file>)")
}

func printUsage() {
	fmt.Println("Usage: screenlog-client <run|serve|version|config|check-permission|record|status|storage-status|upload-now|sync-now|gdrive-auth|verify-segment|ocr|search|timeline|prune|recover|mcp-stdio|mcp-http|serve-stub>")
}
