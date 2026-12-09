package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golift.io/starr"
	"golift.io/starr/prowlarr"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
}

func pathParts(path, prefix string) []string {
	rest := strings.TrimPrefix(path, prefix)
	rest = strings.Trim(rest, "/")
	if rest == "" {
		return nil
	}
	return strings.Split(rest, "/")
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// ---------- status / lists ----------

func handleStatus(w http.ResponseWriter, r *http.Request) {
	counts := countWantedByStatus()
	saved, totalSrc, totalOut, done24h := storageStatsFull()
	active := liveCount()
	max := 0
	for _, n := range cfg().Nodes {
		if n.Workers > 0 {
			max += n.Workers
		}
	}
	if max == 0 {
		max = cfg().Workers
	}
	summary := map[string]any{
		"mode": cfg().Mode, "node": cfg().NodeName, "paused": cfg().Paused,
		"wanted": counts["wanted"], "grabbed": counts["grabbed"], "transcoding": counts["transcoding"],
		"fulfilled": counts["fulfilled"], "failed": counts["failed"],
		"active_transcodes": active, "max_transcodes": max,
		"saved_bytes": saved, "source_bytes": totalSrc, "output_bytes": totalOut,
		"completed_24h": done24h, "live_jobs": active,
	}
	if q, err := cachedSabQueue(r.Context()); err == nil {
		summary["sab_queued"] = len(q.Slots)
		summary["sab_speed"] = q.Speed
	}
	writeJSON(w, http.StatusOK, summary)
}

func handleWantedList(w http.ResponseWriter, r *http.Request) {
	items, err := listWanted(r.URL.Query().Get("filter"), 500)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func handleGrabs(w http.ResponseWriter, r *http.Request) {
	grabs, err := listGrabs(500)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, http.StatusOK, grabs)
}

func handleJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := listJobs(500, r.URL.Query().Get("status"))
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, http.StatusOK, jobs)
}

func handleActivity(w http.ResponseWriter, r *http.Request) {
	items, err := listActivity(r.URL.Query().Get("kind"), 200)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func handleLogs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, logBuf.Snapshot())
}

// ---------- wanted actions ----------

// handleWantedAction serves /api/wanted/{id}/{action}.
func handleWantedAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := pathParts(r.URL.Path, "/api/wanted/")
	if len(parts) != 2 {
		writeErr(w, 400, fmt.Errorf("bad path"))
		return
	}
	id := atoi64(parts[0])
	wanted, err := getWanted(id)
	if err != nil || wanted == nil {
		writeErr(w, 404, fmt.Errorf("wanted item not found"))
		return
	}
	switch parts[1] {
	case "search":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if err := grabWanted(ctx, wanted); err != nil {
				log.Printf("manual search %s: %v", wantedLabel(wanted), err)
			}
		}()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})

	case "grab":
		var body struct {
			GUID string `json:"guid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.GUID == "" {
			writeErr(w, 400, fmt.Errorf("guid required"))
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if err := grabByGUID(ctx, wanted, body.GUID); err != nil {
				log.Printf("manual grab %s: %v", wantedLabel(wanted), err)
				addActivity("error", "error", fmt.Sprintf("Manual grab failed: %s — %v", wantedLabel(wanted), err), wanted.ID)
			}
		}()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})

	case "fulfill":
		if err := updateWantedStatus(id, "fulfilled"); err != nil {
			writeErr(w, 500, err)
			return
		}
		addActivity("wanted", "info", fmt.Sprintf("Manually marked fulfilled: %s", wantedLabel(wanted)), id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "retry":
		if err := updateWantedStatus(id, "wanted"); err != nil {
			writeErr(w, 500, err)
			return
		}
		db.Exec(`UPDATE wanted_items SET retry_count=0, next_search_at=? WHERE id=?`, time.Now(), id)
		if r.URL.Query().Get("force") == "1" {
			// Retire grabs instead of deleting history so the same release can
			// be grabbed again (used by Re-download / missing-file recovery).
			db.Exec(`UPDATE grab_history SET status='missing', updated_at=? WHERE wanted_id=?`, time.Now(), id)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "redownload":
		// Force a fresh download for this item: retire every previous grab so
		// a previously blacklisted release becomes eligible again.
		if err := updateWantedStatus(id, "wanted"); err != nil {
			writeErr(w, 500, err)
			return
		}
		db.Exec(`UPDATE wanted_items SET retry_count=0, next_search_at=? WHERE id=?`, time.Now(), id)
		db.Exec(`UPDATE grab_history SET status='missing', updated_at=? WHERE wanted_id=?`, time.Now(), id)
		addActivity("wanted", "info", fmt.Sprintf("Re-download requested: %s", wantedLabel(wanted)), id)
		select {
		case searchTrigger <- struct{}{}:
		default:
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		writeErr(w, 404, fmt.Errorf("unknown action %q", parts[1]))
	}
}

func handleWantedBulk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		IDs    []int64 `json:"ids"`
		Action string  `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	done := 0
	for _, id := range body.IDs {
		wanted, err := getWanted(id)
		if err != nil || wanted == nil {
			continue
		}
		switch body.Action {
		case "search":
			go func(w *WantedItem) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				if err := grabWanted(ctx, w); err != nil {
					bumpRetry(w)
				}
			}(wanted)
			done++
		case "fulfill":
			if updateWantedStatus(id, "fulfilled") == nil {
				done++
			}
		case "reset":
			if updateWantedStatus(id, "wanted") == nil {
				db.Exec(`UPDATE wanted_items SET retry_count=0, next_search_at=? WHERE id=?`, time.Now(), id)
				done++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "affected": done})
}

// ---------- queue / workers ----------

func handleSabQueueJSON(w http.ResponseWriter, r *http.Request) {
	q, err := cachedSabQueue(r.Context())
	if err != nil {
		writeErr(w, 502, err)
		return
	}
	h, _ := cachedSabHistory(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"queue": q, "history": h})
}

func handleSabBlacklist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := pathParts(r.URL.Path, "/api/queue/sab/")
	if len(parts) < 2 || parts[1] != "blacklist" {
		writeErr(w, 400, fmt.Errorf("bad path"))
		return
	}
	nzo := parts[0]
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sab := newSab()
	_ = sab.DeleteQueue(ctx, nzo)
	_ = sab.DeleteHistory(ctx, nzo)
	if g, _ := grabByNzo(nzo); g != nil {
		updateGrab(g.GUID, "failed", "")
		markWantedRetry(g.WantedID)
		addActivity("error", "error", fmt.Sprintf("Blacklisted download %s", g.ReleaseTitle), g.WantedID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleWorkerCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := pathParts(r.URL.Path, "/api/workers/")
	if len(parts) < 2 || parts[1] != "cancel" {
		writeErr(w, 400, fmt.Errorf("bad path"))
		return
	}
	id := atoi64(parts[0])
	job, _ := getJob(id)
	if job == nil {
		writeErr(w, 404, fmt.Errorf("job not found"))
		return
	}
	if lj := liveGet(id); lj != nil {
		if lj.Remote {
			if err := requestRemoteCancel(job); err != nil {
				writeErr(w, 502, err)
				return
			}
		} else if lj.cancel != nil {
			lj.cancel()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleWorkersPause(w http.ResponseWriter, r *http.Request) {
	updateConfig(func(c *Config) { c.Paused = true })
	saveConfig()
	addActivity("system", "warn", "Pipeline paused", 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": true})
}

func handleWorkersResume(w http.ResponseWriter, r *http.Request) {
	updateConfig(func(c *Config) { c.Paused = false })
	saveConfig()
	addActivity("system", "info", "Pipeline resumed", 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": false})
}

func handleSyncNow(w http.ResponseWriter, r *http.Request) {
	select {
	case syncTrigger <- struct{}{}:
	default:
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		syncSeerr(ctx)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func handleSearchNow(w http.ResponseWriter, r *http.Request) {
	select {
	case searchTrigger <- struct{}{}:
	default:
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		searchOnce(ctx)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// ---------- config / tests / nodes ----------

func handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, cfg())
	case http.MethodPost:
		var patch map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeErr(w, 400, err)
			return
		}
		if err := applyConfigPatch(patch); err != nil {
			writeErr(w, 400, err)
			return
		}
		updateConfig(validateConfig)
		if err := saveConfig(); err != nil {
			writeErr(w, 500, err)
			return
		}
		addActivity("system", "info", "Configuration updated", 0)
		writeJSON(w, http.StatusOK, cfg())
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func handleTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := pathParts(r.URL.Path, "/api/test/")
	if len(parts) != 1 {
		writeErr(w, 400, fmt.Errorf("bad path"))
		return
	}
	// Optional unsaved values from the setup wizard's Test buttons.
	var ov struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
		Token  string `json:"token"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&ov)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	svc := parts[0]
	var err error
	switch svc {
	case "seerr":
		c := newSeerr()
		if u := strings.TrimRight(ov.URL, "/"); u != "" {
			c.base = u
		}
		if ov.APIKey != "" {
			c.key = ov.APIKey
		}
		err = c.Status(ctx)
	case "prowlarr":
		url := cfg().ProwlarrURL
		key := cfg().ProwlarrAPIKey
		if u := strings.TrimRight(ov.URL, "/"); u != "" {
			url = u
		}
		if ov.APIKey != "" {
			key = ov.APIKey
		}
		err = prowlarr.New(starr.New(key, url, 20*time.Second)).PingContext(ctx)
	case "sabnzbd":
		c := newSab()
		if u := strings.TrimRight(ov.URL, "/"); u != "" {
			c.base = u
		}
		if ov.APIKey != "" {
			c.key = ov.APIKey
		}
		err = c.Ping(ctx)
	case "jellyfin":
		url := cfg().JellyfinURL
		token := cfg().JellyfinToken
		if u := strings.TrimRight(ov.URL, "/"); u != "" {
			url = u
		}
		if ov.Token != "" {
			token = ov.Token
		}
		err = jellyfinPingURL(ctx, url, token)
	default:
		writeErr(w, 404, fmt.Errorf("unknown service %q", svc))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func jellyfinPing(ctx context.Context) error {
	return jellyfinPingURL(ctx, cfg().JellyfinURL, cfg().JellyfinToken)
}

func jellyfinPingURL(ctx context.Context, base, token string) error {
	if base == "" {
		return fmt.Errorf("jellyfin URL not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/System/Info", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", token)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("jellyfin: %s", resp.Status)
	}
	return nil
}

// handleLibraryScan triggers a missing-file sweep now.
func handleLibraryScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		checked, requeued := libraryScanOnce(ctx)
		addActivity("system", "info", fmt.Sprintf("Library scan complete: %d checked, %d re-queued", checked, requeued), 0)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func handleNodes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, nodeHealth())
}

// ---------- webhook ----------

func handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if cfg().WebhookToken != "" {
		tok := r.URL.Query().Get("token")
		if tok == "" {
			tok = r.Header.Get("X-Webhook-Token")
		}
		if tok != cfg().WebhookToken {
			writeErr(w, http.StatusUnauthorized, fmt.Errorf("bad webhook token"))
			return
		}
	}
	var raw json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&raw); err != nil {
		writeErr(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	n, err := ingestWebhook(ctx, raw)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "inserted": n})
}

// ---------- search helpers ----------

func handleQuickSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("query"))
	if q == "" || cfg().ProwlarrURL == "" {
		fmt.Fprint(w, "")
		return
	}
	results := quickSearchResults(r.Context(), q, r.URL.Query().Get("cat"))
	tmplExecute(w, "quick-results", results)
}

type quickResult struct {
	Title   string `json:"title"`
	Indexer string `json:"indexer"`
	Size    int64  `json:"size"`
	Age     string `json:"age"`
}

func quickSearchResults(ctx context.Context, query, cat string) []*quickResult {
	input := prowlarr.SearchInput{Query: query, Limit: 20}
	if cat == "movie" {
		input.Categories = []int64{2000}
	} else if cat == "tv" {
		input.Categories = []int64{5000}
	}
	res, err := prowlarrClient().SearchContext(ctx, input)
	if err != nil {
		log.Printf("quick search: %v", err)
		return nil
	}
	out := make([]*quickResult, 0, len(res))
	for _, r := range res {
		out = append(out, &quickResult{
			Title:   r.Title,
			Indexer: r.Indexer,
			Size:    r.Size,
			Age:     time.Duration(r.AgeMinutes * float64(time.Minute)).Round(time.Hour).String(),
		})
	}
	return out
}

func nodeHealth() []map[string]any {
	out := make([]map[string]any, 0, len(cfg().Nodes))
	for _, n := range cfg().Nodes {
		item := map[string]any{
			"name": n.Name, "url": n.URL, "media_types": n.MediaTypes,
			"workers": n.Workers, "online": true,
		}
		if nodeIsLocal(n) {
			item["running"] = liveCount()
			out = append(out, item)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(n.URL, "/")+"/api/worker/health", nil)
		req.Header.Set("X-Worker-Token", nodeToken(n))
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		cancel()
		if err != nil {
			item["online"] = false
			item["error"] = err.Error()
			out = append(out, item)
			continue
		}
		var health map[string]any
		json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		item["running"] = health["running"]
		out = append(out, item)
	}
	return out
}
