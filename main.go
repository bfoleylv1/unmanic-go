package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	sseweb "unmanic-go/internal/web"
)

var (
	hub    = sseweb.NewHub()
	logBuf = newLogRing(500)
)

func main() {
	dbPath := flag.String("db", envOr("UNMANIC_DB", "media_orchestrator.db"), "path to the SQLite database")
	addr := flag.String("addr", "", "listen address (overrides config/env)")
	flag.Parse()

	log.SetFlags(log.LstdFlags)
	log.SetOutput(io.MultiWriter(os.Stderr, logBuf))
	log.Printf("unmanic-go starting (pid %d)", os.Getpid())

	if err := openDB(*dbPath); err != nil {
		log.Fatalf("open db %s: %v", *dbPath, err)
	}
	if err := initDB(); err != nil {
		log.Fatalf("init schema: %v", err)
	}
	loadConfig()
	applyEnvOverrides()
	if *addr != "" {
		updateConfig(func(c *Config) { c.ListenAddr = *addr })
	}
	updateConfig(validateConfig)
	if _, err := db.Exec("INSERT OR IGNORE INTO settings (key, value) VALUES ('config','{}')"); err == nil {
		_ = saveConfig()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch cfg().Mode {
	case "worker":
		startWorker(ctx)
	default:
		startOrchestrator(ctx)
	}

	srv := &http.Server{
		Addr:              cfg().ListenAddr,
		Handler:           routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("mode=%s node=%s listening on %s", cfg().Mode, cfg().NodeName, cfg().ListenAddr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("unmanic-go stopped")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func routes() http.Handler {
	mux := http.NewServeMux()

	// Live UI + SSE
	mux.Handle("/events", hub)
	mux.HandleFunc("/setup", handleSetup)
	mux.HandleFunc("/ui/tab/", handleTab)
	mux.HandleFunc("/ui/modal/releases/", handleReleasesModal)
	mux.HandleFunc("/ui/drawer/", handleDrawer)
	mux.HandleFunc("/ui/search", handleQuickSearch)

	// Integrations
	mux.HandleFunc("/webhook/seerr", handleWebhook)

	// Read APIs
	mux.HandleFunc("/api/status", handleStatus)
	mux.HandleFunc("/api/wanted", handleWantedList)
	mux.HandleFunc("/api/wanted/bulk", handleWantedBulk)
	mux.HandleFunc("/api/wanted/", handleWantedAction)
	mux.HandleFunc("/api/grabs", handleGrabs)
	mux.HandleFunc("/api/jobs", handleJobs)
	mux.HandleFunc("/api/activity", handleActivity)
	mux.HandleFunc("/api/logs", handleLogs)
	mux.HandleFunc("/api/nodes", handleNodes)
	mux.HandleFunc("/api/config", handleConfig)
	mux.HandleFunc("/api/test/", handleTest)

	// Setup wizard + diagnostics
	mux.HandleFunc("/api/setup/status", handleSetupStatus)
	mux.HandleFunc("/api/setup/finish", handleSetupFinish)
	mux.HandleFunc("/api/setup/ffmpeg", handleFfmpegInfo)
	mux.HandleFunc("/api/setup/path-test", handlePathTest)
	mux.HandleFunc("/api/naming/preview", handleNamingPreview)
	mux.HandleFunc("/api/tools/info", handleToolsInfo)
	mux.HandleFunc("/api/library/scan", handleLibraryScan)

	// Queue
	mux.HandleFunc("/api/queue/sab", handleSabQueueJSON)
	mux.HandleFunc("/api/queue/sab/", handleSabBlacklist)

	// Pipeline controls
	mux.HandleFunc("/api/workers/pause", handleWorkersPause)
	mux.HandleFunc("/api/workers/resume", handleWorkersResume)
	mux.HandleFunc("/api/workers/", handleWorkerCancel)
	mux.HandleFunc("/api/sync", handleSyncNow)
	mux.HandleFunc("/api/search", handleSearchNow)

	// Worker mode endpoints
	mux.HandleFunc("/api/worker/job", handleWorkerJob)
	mux.HandleFunc("/api/worker/jobs/cancel", handleWorkerCancelJob)
	mux.HandleFunc("/api/worker/health", handleWorkerHealth)

	// Orchestrator callbacks
	mux.HandleFunc("/api/internal/jobs/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case len(r.URL.Path) > len("/api/internal/jobs/") && hasSuffix(r.URL.Path, "/progress"):
			handleInternalProgress(w, r)
		case hasSuffix(r.URL.Path, "/complete"):
			handleInternalComplete(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	// App shell + embedded static assets
	mux.HandleFunc("/", handleIndex)
	return mux
}

func hasSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}
