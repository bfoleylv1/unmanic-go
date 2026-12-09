package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	searchTrigger  = make(chan struct{}, 1)
	syncTrigger    = make(chan struct{}, 1)
	refreshTrigger = make(chan struct{}, 1)
	searchMu       sync.Mutex
)

func startOrchestrator(ctx context.Context) {
	requeueLocalStuckJobs()
	addActivity("system", "info", fmt.Sprintf("Orchestrator started on node %s", cfg().NodeName), 0)
	go seerrLoop(ctx)
	go searchLoop(ctx)
	go monitorLoop(ctx)
	go dispatchLoop(ctx)
	go watchdogLoop(ctx)
	go refreshLoop(ctx)
	go libraryLoop(ctx)
	startSSEBroadcaster(ctx)
}

// ---------- loops ----------

// These loops re-read their interval from the live config on every pass, so
// schedule changes from the Settings UI take effect without a restart.

func seerrLoop(ctx context.Context) {
	syncSeerr(ctx)
	for {
		minutes := cfg().SeerrPollMinutes
		if minutes < 1 {
			minutes = 10
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(minutes) * time.Minute):
			syncSeerr(ctx)
		case <-syncTrigger:
			syncSeerr(ctx)
		}
	}
}

func syncSeerr(ctx context.Context) {
	if cfg().SeerrURL == "" || cfg().SeerrAPIKey == "" {
		return
	}
	reqs, err := newSeerr().Requests(ctx)
	if err != nil {
		log.Printf("seerr: request poll failed: %v", err)
		return
	}
	total := 0
	for _, r := range reqs {
		if r.Media.MediaType == "" {
			continue
		}
		n, err := newSeerr().ingestRequest(ctx, r)
		if err != nil {
			log.Printf("seerr: ingest request %d: %v", r.ID, err)
			continue
		}
		total += n
	}
	if total > 0 {
		log.Printf("seerr: ingested %d new wanted item(s)", total)
	}
}

func searchLoop(ctx context.Context) {
	for {
		interval := cfg().SearchIntervalSec
		if interval < 10 {
			interval = 60
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(interval) * time.Second):
			searchOnce(ctx)
		case <-searchTrigger:
			searchOnce(ctx)
		}
	}
}

func searchOnce(ctx context.Context) {
	if cfg().Paused || cfg().ProwlarrURL == "" {
		return
	}
	if !searchMu.TryLock() {
		return
	}
	defer searchMu.Unlock()

	items, err := dueWanted(15)
	if err != nil {
		log.Printf("search: query failed: %v", err)
		return
	}
	for _, w := range items {
		if ctx.Err() != nil {
			return
		}
		err := grabWanted(ctx, w)
		if err == nil {
			continue
		}
		if err == errNoRelease {
			log.Printf("search: no acceptable release yet for %s", wantedLabel(w))
			bumpRetry(w)
			continue
		}
		// Anything else is an infrastructure problem (indexer/database/network),
		// not evidence the release does not exist. Snooze briefly without
		// consuming the retry budget, and stop this pass so a down Prowlarr is
		// not hit once per wanted item.
		log.Printf("search: %s: %v", wantedLabel(w), err)
		snoozeWanted(w.ID, 5*time.Minute)
		break
	}
}

// snoozeWanted pushes the next search out without touching retry_count, used
// for transient errors so the retry budget is only spent on real misses.
func snoozeWanted(id int64, d time.Duration) {
	db.Exec(`UPDATE wanted_items SET next_search_at=?, updated_at=? WHERE id=?`,
		time.Now().Add(d), time.Now(), id)
}

func monitorLoop(ctx context.Context) {
	for {
		interval := cfg().MonitorIntervalSec
		if interval < 5 {
			interval = 15
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(interval) * time.Second):
			monitorOnce(ctx)
		}
	}
}

type pendingGrab struct {
	WantedID     int64
	MediaType    string
	Title        string
	Year         int
	Season       int
	Episode      int
	EpisodeTitle string
	Status       string
	RetryCount   int
	GUID         string
	NzoID        string
}

func monitorOnce(ctx context.Context) {
	sab := newSab()
	queue, err := sab.Queue(ctx)
	if err != nil {
		log.Printf("sabnzbd: queue poll failed: %v", err)
		return
	}
	history, err := sab.History(ctx, 150)
	if err != nil {
		log.Printf("sabnzbd: history poll failed: %v", err)
		return
	}
	queueSet := map[string]sabSlot{}
	for _, s := range queue.Slots {
		queueSet[s.NzoID] = s
	}
	histSet := map[string]sabSlot{}
	for _, s := range history.Slots {
		histSet[s.NzoID] = s
	}

	rows, err := db.Query(`SELECT w.id, w.media_type, w.title, w.year, w.season, w.episode,
			w.episode_title, w.status, w.retry_count, g.guid, g.sab_nzo_id
		FROM wanted_items w
		JOIN grab_history g ON g.wanted_id = w.id
		WHERE w.status='grabbed' AND g.status='sent'
		ORDER BY g.updated_at DESC, g.rowid DESC`)
	if err != nil {
		log.Printf("monitor: query failed: %v", err)
		return
	}
	var pending []*pendingGrab
	seen := map[int64]bool{}
	for rows.Next() {
		p := &pendingGrab{}
		if err := rows.Scan(&p.WantedID, &p.MediaType, &p.Title, &p.Year, &p.Season, &p.Episode,
			&p.EpisodeTitle, &p.Status, &p.RetryCount, &p.GUID, &p.NzoID); err != nil {
			continue
		}
		if seen[p.WantedID] {
			continue
		}
		seen[p.WantedID] = true
		pending = append(pending, p)
	}
	rows.Close()

	for _, p := range pending {
		if p.NzoID == "" {
			continue
		}
		if _, inQueue := queueSet[p.NzoID]; inQueue {
			continue
		}
		slot, ok := histSet[p.NzoID]
		if !ok {
			continue
		}
		if sabCompleteStatus(slot.Status) {
			handleDownloadComplete(ctx, p, slot)
		} else if sabFailedStatus(slot.Status) {
			handleDownloadFailed(p, slot)
		}
	}
}

func handleDownloadComplete(ctx context.Context, p *pendingGrab, slot sabSlot) {
	if slot.Storage == "" {
		log.Printf("monitor: %s completed without a storage path", p.Title)
		return
	}
	updateGrab(p.GUID, "completed", slot.Storage)
	if _, err := findVideoFile(slot.Storage); err != nil {
		log.Printf("monitor: completed download has no video: %s: %v", slot.Storage, err)
		updateGrab(p.GUID, "failed", slot.Storage)
		markWantedRetry(p.WantedID)
		return
	}
	w, err := getWanted(p.WantedID)
	if err != nil || w == nil {
		return
	}
	dest := computeDest(w)
	node := nodeFor(w.MediaType)
	jobID, err := insertJob(&TranscodeJob{
		WantedID:   w.ID,
		MediaType:  w.MediaType,
		SourcePath: slot.Storage,
		DestPath:   dest,
		WorkerNode: node.Name,
	})
	if err != nil {
		log.Printf("monitor: insert job failed: %v", err)
		return
	}
	updateWantedStatus(w.ID, "transcoding")
	addActivity("download", "info", fmt.Sprintf("SABnzbd completed %s — transcode job #%d queued on %s", wantedLabel(w), jobID, node.Name), w.ID)
}

func handleDownloadFailed(p *pendingGrab, slot sabSlot) {
	msg := slot.FailMessage
	if msg == "" {
		msg = slot.Status
	}
	updateGrab(p.GUID, "failed", "")
	markWantedRetry(p.WantedID)
	addActivity("error", "error", fmt.Sprintf("Download failed: %s — %s", p.Title, msg), p.WantedID)
	log.Printf("monitor: download failed %s: %s", p.NzoID, msg)
}

func markWantedRetry(wantedID int64) {
	w, err := getWanted(wantedID)
	if err != nil || w == nil {
		return
	}
	updateWantedStatus(w.ID, "wanted")
	bumpRetry(w)
}

func dispatchLoop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			dispatchOnce(ctx)
		}
	}
}

func dispatchOnce(ctx context.Context) {
	if cfg().Paused {
		return
	}
	jobs, err := queuedJobs(20)
	if err != nil {
		return
	}
	maxLocal := maxInt(cfg().Workers, 1)
	localLaunched := 0
	for _, j := range jobs {
		node := findNode(j.WorkerNode)
		if nodeIsLocal(node) {
			if liveCount()+localLaunched >= maxLocal {
				continue
			}
			localLaunched++
			go runLocalJob(ctx, j)
			continue
		}
		if err := dispatchRemote(ctx, j, node); err != nil {
			// Fall back to a local node for this media type (e.g. inspiron-qsv)
			// rather than leaving the job stuck retrying an unreachable host.
			if fb := localFallbackNode(j.MediaType, node.Name); fb != "" {
				db.Exec(`UPDATE transcode_jobs SET worker_node=?, error_msg=? WHERE id=? AND status='queued'`,
					fb, "failed over from "+node.Name+": "+err.Error(), j.ID)
				addActivity("system", "warn", "Node "+node.Name+" unreachable — failing job #"+
					fmt.Sprint(j.ID)+" over to "+fb, j.WantedID)
				log.Printf("dispatch: job %d -> %s failed (%v); failover to %s", j.ID, node.Name, err, fb)
				continue
			}
			db.Exec(`UPDATE transcode_jobs SET error_msg=? WHERE id=? AND status='queued'`, "dispatch: "+err.Error(), j.ID)
			log.Printf("dispatch: job %d -> %s: %v", j.ID, node.Name, err)
		}
	}
}

// localFallbackNode returns the name of a node that can run the given media
// type locally (empty URL) and is not the node that just failed.
func localFallbackNode(mediaType, failedName string) string {
	for _, n := range cfg().Nodes {
		if n.Name == failedName || n.URL != "" {
			continue
		}
		for _, t := range n.MediaTypes {
			if strings.EqualFold(t, mediaType) {
				return n.Name
			}
		}
	}
	if !strings.EqualFold(cfg().NodeName, failedName) {
		return cfg().NodeName
	}
	return ""
}

func watchdogLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			watchdogStuckRemoteJobs()
			pruneActivity(2000)
		}
	}
}

// ---------- local execution ----------

func runLocalJob(ctx context.Context, j *TranscodeJob) {
	markJobRunning(j.ID)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ep := ""
	if j.Season > 0 || j.Episode > 0 {
		ep = fmt.Sprintf("S%02dE%02d", j.Season, j.Episode)
	}
	liveSet(&LiveJob{
		ID: j.ID, WantedID: j.WantedID, MediaType: j.MediaType, Node: cfg().NodeName,
		Title: j.Title, Episode: ep, Source: j.SourcePath, Dest: j.DestPath,
		Stage: "encoding", StartedAt: time.Now(), cancel: cancel,
	})

	srcBytes := fileSize(j.SourcePath)
	// SABnzbd stores completed downloads as a folder; resolve the actual video
	// file first so source_bytes is accurate (the folder reports size 0).
	srcForJob := j.SourcePath
	if v, err := findVideoFile(j.SourcePath); err == nil {
		srcForJob = v
		srcBytes = fileSize(v)
	}
	start := time.Now()
	lastStage := "encoding"
	err := executeTranscode(runCtx, &JobPayload{
		ID: j.ID, WantedID: j.WantedID, MediaType: j.MediaType,
		SourcePath: srcForJob, DestPath: j.DestPath, WorkerNode: cfg().NodeName,
	}, func(pr TranscodeProgress) {
		if pr.Stage != "" && pr.Stage != lastStage {
			lastStage = pr.Stage
			setJobStage(j.ID, pr.Stage)
		}
		liveUpdate(j.ID, func(lj *LiveJob) {
			if pr.Stage != "" {
				lj.Stage = pr.Stage
			}
			lj.Percent = pr.Percent
			lj.FPS = pr.FPS
			lj.Speed = pr.Speed
			lj.Bitrate = pr.Bitrate
			lj.ETA = pr.ETA
			if len(pr.Logs) > 0 {
				lj.Logs = pr.Logs
			}
		})
	})

	res := jobResult{
		SourceBytes: srcBytes,
		DurationSec: time.Since(start).Seconds(),
	}
	if err != nil {
		if runCtx.Err() != nil {
			res.Error = "cancelled"
		} else {
			res.Error = err.Error()
		}
	} else {
		res.OutputBytes = fileSize(j.DestPath)
	}
	applyJobResult(j.ID, res)
}

func applyJobResult(jobID int64, res jobResult) {
	job, err := getJob(jobID)
	if err != nil || job == nil {
		liveRemove(jobID)
		return
	}
	// Guard against duplicate worker callbacks: only a job that is still
	// active may transition to a terminal state.
	if job.Status == "done" || job.Status == "error" {
		liveRemove(jobID)
		return
	}
	label := mediaLabel(job)
	if res.Error == "" {
		finishJob(jobID, "done", "done", "", res.SourceBytes, res.OutputBytes, res.DurationSec)
		updateWantedStatus(job.WantedID, "fulfilled")
		addActivity("move", "info", fmt.Sprintf("Transcode complete: %s → %s", label, job.DestPath), job.WantedID)
		triggerRefreshes()
	} else {
		finishJob(jobID, "error", "error", res.Error, res.SourceBytes, 0, res.DurationSec)
		if g, _ := latestGrab(job.WantedID, "completed"); g != nil {
			updateGrab(g.GUID, "failed", "")
		}
		if w, _ := getWanted(job.WantedID); w != nil {
			updateWantedStatus(w.ID, "wanted")
			bumpRetry(w)
		}
		addActivity("error", "error", fmt.Sprintf("Transcode failed: %s — %s", label, res.Error), job.WantedID)
		log.Printf("transcode: job %d failed: %s", jobID, res.Error)
	}
	liveRemove(jobID)
}

// ---------- remote dispatch ----------

type jobResult struct {
	Error       string  `json:"error"`
	SourceBytes int64   `json:"source_bytes"`
	OutputBytes int64   `json:"output_bytes"`
	DurationSec float64 `json:"duration_sec"`
}

type progressPayload struct {
	ID      int64    `json:"id"`
	Stage   string   `json:"stage"`
	Percent float64  `json:"percent"`
	FPS     float64  `json:"fps"`
	Speed   float64  `json:"speed"`
	Bitrate string   `json:"bitrate"`
	ETA     string   `json:"eta"`
	Logs    []string `json:"logs"`
}

func dispatchRemote(ctx context.Context, j *TranscodeJob, node WorkerNode) error {
	ep := ""
	if j.Season > 0 || j.Episode > 0 {
		ep = fmt.Sprintf("S%02dE%02d", j.Season, j.Episode)
	}
	payload := JobPayload{
		ID: j.ID, WantedID: j.WantedID, MediaType: j.MediaType, Title: j.Title, Episode: ep,
		SourcePath: j.SourcePath, DestPath: j.DestPath, WorkerNode: node.Name,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(node.URL, "/")+"/api/worker/job", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Worker-Token", nodeToken(node))
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("worker %s: %s", node.Name, resp.Status)
	}

	liveSet(&LiveJob{
		ID: j.ID, WantedID: j.WantedID, MediaType: j.MediaType, Node: node.Name,
		Title: j.Title, Episode: ep, Source: j.SourcePath, Dest: j.DestPath,
		Stage: "dispatched", StartedAt: time.Now(), Remote: true,
	})
	db.Exec(`UPDATE transcode_jobs SET status='running', stage='dispatched', started_at=?
		WHERE id=? AND status='queued'`, time.Now(), j.ID)
	return nil
}

func requestRemoteCancel(job *TranscodeJob) error {
	node := findNode(job.WorkerNode)
	body, _ := json.Marshal(map[string]int64{"id": job.ID})
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(node.URL, "/")+"/api/worker/jobs/cancel", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Worker-Token", nodeToken(node))
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("worker %s: %s", node.Name, resp.Status)
	}
	return nil
}

func nodeToken(n WorkerNode) string {
	if n.Token != "" {
		return n.Token
	}
	return cfg().WorkerToken
}

// triggerRefreshes asks the refresh loop to notify Jellyfin/Seerr. It is
// non-blocking; bursts (e.g. a season pack) are coalesced by refreshLoop.
func triggerRefreshes() {
	select {
	case refreshTrigger <- struct{}{}:
	default:
	}
}

// refreshLoop coalesces refresh requests for 20s so a batch of episodes only
// triggers one Jellyfin scan and one Seerr availability job.
func refreshLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-refreshTrigger:
		}
		timer := time.NewTimer(20 * time.Second)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-refreshTrigger:
				// keep coalescing
			case <-timer.C:
				break wait
			}
		}
		doRefreshes()
	}
}

func doRefreshes() {
	if cfg().JellyfinURL != "" && cfg().JellyfinToken != "" {
		req, err := http.NewRequest(http.MethodPost, strings.TrimRight(cfg().JellyfinURL, "/")+"/Library/Refresh", nil)
		if err == nil {
			req.Header.Set("X-Emby-Token", cfg().JellyfinToken)
			if resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req); err == nil {
				resp.Body.Close()
				addActivity("sync", "info", "Jellyfin library refresh triggered", 0)
			}
		}
	}
	if cfg().SeerrURL != "" && cfg().SeerrJellyfinJob != "" {
		rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := newSeerr().RunJellyfinScan(rctx); err == nil {
			addActivity("sync", "info", "Seerr availability scan triggered", 0)
		}
	}
}

// ---------- live progress (remote) ----------

func applyRemoteProgress(p progressPayload) {
	job, _ := getJob(p.ID)
	lj := liveGet(p.ID)
	if lj == nil {
		if job == nil {
			return
		}
		lj = &LiveJob{
			ID: p.ID, WantedID: job.WantedID, MediaType: job.MediaType,
			Node: job.WorkerNode, Title: job.Title, Source: job.SourcePath,
			Dest: job.DestPath, Remote: true, StartedAt: time.Now(),
		}
		liveSet(lj)
	}
	liveUpdate(p.ID, func(l *LiveJob) {
		if p.Stage != "" {
			l.Stage = p.Stage
		}
		l.Percent = p.Percent
		l.FPS = p.FPS
		l.Speed = p.Speed
		l.Bitrate = p.Bitrate
		l.ETA = p.ETA
		if len(p.Logs) > 0 {
			l.Logs = p.Logs
		}
	})
	if p.Stage != "" {
		db.Exec(`UPDATE transcode_jobs SET stage=? WHERE id=? AND stage<>?`, p.Stage, p.ID, p.Stage)
	}
}

func mediaLabel(j *TranscodeJob) string {
	if j == nil {
		return ""
	}
	label := j.Title
	if label == "" {
		label = j.SourcePath
	}
	if j.Season > 0 || j.Episode > 0 {
		label = fmt.Sprintf("%s S%02dE%02d", label, j.Season, j.Episode)
	}
	return label
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return 0
	}
	return st.Size()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
