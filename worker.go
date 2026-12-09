package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// workerState tracks in-flight jobs handled by this node when running in
// worker mode, so cancel requests and health checks have something to talk to.
type workerState struct {
	mu      sync.Mutex
	cancels map[int64]context.CancelFunc
	started map[int64]time.Time
}

var wk = &workerState{
	cancels: make(map[int64]context.CancelFunc),
	started: make(map[int64]time.Time),
}

func (s *workerState) add(id int64, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels[id] = cancel
	s.started[id] = time.Now()
}

func (s *workerState) done(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cancels, id)
	delete(s.started, id)
}

func (s *workerState) cancel(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.cancels[id]; ok {
		c()
		return true
	}
	return false
}

func (s *workerState) running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cancels)
}

// workerAuthorized validates the shared worker token on inbound requests.
func workerAuthorized(r *http.Request) bool {
	if cfg().WorkerToken == "" {
		return true
	}
	return r.Header.Get("X-Worker-Token") == cfg().WorkerToken ||
		r.Header.Get("X-Api-Key") == cfg().WorkerToken
}

// ---------- inbound job execution (worker mode) ----------

// handleWorkerJob accepts a dispatched JobPayload, runs it locally and streams
// progress + completion back to the orchestrator.
func handleWorkerJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !workerAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("bad worker token"))
		return
	}
	var p JobPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, err)
		return
	}
	if p.ID == 0 || p.SourcePath == "" || p.DestPath == "" {
		writeErr(w, 400, fmt.Errorf("incomplete job payload"))
		return
	}
	base, cancel := context.WithCancel(context.Background())
	wk.add(p.ID, cancel)
	go runWorkerJob(base, p)

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "id": p.ID})
}

func runWorkerJob(ctx context.Context, p JobPayload) {
	defer wk.done(p.ID)

	start := time.Now()
	var lastReport time.Time
	var lastStage string

	srcBytes := fileSize(p.SourcePath)
	if v, err := findVideoFile(p.SourcePath); err == nil {
		p.SourcePath = v
		srcBytes = fileSize(v)
	}

	err := executeTranscode(ctx, &p, func(pr TranscodeProgress) {
		if pr.Stage != "" && pr.Stage != lastStage {
			lastStage = pr.Stage
		}
		if time.Since(lastReport) < 800*time.Millisecond && pr.Stage == lastStage {
			return
		}
		lastReport = time.Now()
		reportProgress(&progressPayload{
			ID: p.ID, Stage: pr.Stage, Percent: pr.Percent, FPS: pr.FPS,
			Speed: pr.Speed, Bitrate: pr.Bitrate, ETA: pr.ETA, Logs: pr.Logs,
		})
	})

	res := jobResult{SourceBytes: srcBytes, DurationSec: time.Since(start).Seconds()}
	if err != nil {
		if ctx.Err() != nil {
			res.Error = "cancelled"
		} else {
			res.Error = err.Error()
		}
	} else {
		res.OutputBytes = fileSize(p.DestPath)
	}
	reportComplete(p.ID, res)
}

func reportProgress(p *progressPayload) {
	if cfg().OrchestratorURL == "" {
		return
	}
	body, _ := json.Marshal(p)
	url := strings.TrimRight(cfg().OrchestratorURL, "/") + fmt.Sprintf("/api/internal/jobs/%d/progress", p.ID)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Worker-Token", cfg().WorkerToken)
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

func reportComplete(id int64, res jobResult) {
	if cfg().OrchestratorURL == "" {
		// Local worker without an orchestrator still updates its own DB.
		applyJobResult(id, res)
		return
	}
	body, _ := json.Marshal(res)
	url := strings.TrimRight(cfg().OrchestratorURL, "/") + fmt.Sprintf("/api/internal/jobs/%d/complete", id)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Worker-Token", cfg().WorkerToken)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		log.Printf("worker: completion report for job %d failed: %v", id, err)
		return
	}
	resp.Body.Close()
}

func handleWorkerCancelJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !workerAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("bad worker token"))
		return
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	ok := wk.cancel(body.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": ok})
}

func handleWorkerHealth(w http.ResponseWriter, r *http.Request) {
	if !workerAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("bad worker token"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "node": cfg().NodeName, "mode": cfg().Mode,
		"running": wk.running(), "max": maxInt(cfg().Workers, 1),
	})
}

// ---------- orchestrator callbacks from workers ----------

func handleInternalProgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !workerAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("bad worker token"))
		return
	}
	parts := pathParts(r.URL.Path, "/api/internal/jobs/")
	if len(parts) != 2 || parts[1] != "progress" {
		writeErr(w, 400, fmt.Errorf("bad path"))
		return
	}
	var p progressPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, err)
		return
	}
	p.ID = atoi64(parts[0])
	applyRemoteProgress(p)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleInternalComplete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !workerAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("bad worker token"))
		return
	}
	parts := pathParts(r.URL.Path, "/api/internal/jobs/")
	if len(parts) != 2 || parts[1] != "complete" {
		writeErr(w, 400, fmt.Errorf("bad path"))
		return
	}
	var res jobResult
	if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
		writeErr(w, 400, err)
		return
	}
	applyJobResult(atoi64(parts[0]), res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// startWorker wires up the worker-mode loops. This node receives jobs over
// HTTP (see handleWorkerJob) and reports back to the orchestrator.
func startWorker(ctx context.Context) {
	addActivity("system", "info", fmt.Sprintf("Worker node %s online (max %d)", cfg().NodeName, maxInt(cfg().Workers, 1)), 0)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// Periodic self health log keeps the activity feed alive.
				_ = wk.running()
			}
		}
	}()
}
