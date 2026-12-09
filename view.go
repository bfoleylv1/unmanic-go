package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	webui "unmanic-go/web"
)

var tmpl = template.Must(template.New("").Funcs(templateFuncs()).ParseFS(webui.FS, "templates/*.html"))

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"bytes": fmtBytes,
		"ts": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("Jan 2 15:04")
		},
		"ago":   fmtAgo,
		"dur":   fmtDuration,
		"pct":   func(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) },
		"join":  strings.Join,
		"slice": func(vals ...string) []string { return vals },
		"typelabel": func(m string) string {
			if isTV(m) {
				return "TV"
			}
			return "MOVIE"
		},
		"statuslabel": func(s string) string {
			if s == "" {
				return "—"
			}
			return strings.ToUpper(s[:1]) + s[1:]
		},
		"ep": func(w *WantedItem) string {
			if w == nil || !isTV(w.MediaType) {
				return "—"
			}
			return fmt.Sprintf("S%02dE%02d", w.Season, w.Episode)
		},
		"add":     func(a, b int) int { return a + b },
		"sub":     func(a, b int64) int64 { return a - b },
		"lower":   strings.ToLower,
		"isTVPtr": func(m string) bool { return isTV(m) },
		"pillClass": func(status string) string {
			switch strings.ToLower(status) {
			case "fulfilled", "done", "available", "completed", "ok":
				return "green"
			case "transcoding", "downloading", "running", "encoding", "dispatched":
				return "sky"
			case "wanted", "queued", "sent", "grabbed", "pending":
				return "amber"
			case "failed", "error", "missing", "cancelled":
				return "red"
			}
			return "gray"
		},
		"slotTitle": slotTitle,
		"slotPct":   slotPercent,
		"json": func(v any) string {
			b, _ := json.MarshalIndent(v, "", "  ")
			return string(b)
		},
		"age": func(minutes float64) string {
			d := time.Duration(minutes * float64(time.Minute))
			switch {
			case d < time.Hour:
				return fmt.Sprintf("%dm", int(d.Minutes()))
			case d < 24*time.Hour:
				return fmt.Sprintf("%dh", int(d.Hours()))
			default:
				return fmt.Sprintf("%dd", int(d.Hours()/24))
			}
		},
		"savedPct": func(j *TranscodeJob) float64 {
			if j == nil || j.SourceBytes <= 0 {
				return 0
			}
			return float64(j.SourceBytes-j.OutputBytes) / float64(j.SourceBytes) * 100
		},
		"unreleased": func(date string) bool {
			if date == "" {
				return false
			}
			d, err := time.Parse("2006-01-02", date)
			if err != nil {
				return false
			}
			return d.After(time.Now())
		},
	}
}

func fmtBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func fmtAgo(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func fmtDuration(sec float64) string {
	if sec <= 0 {
		return "—"
	}
	d := time.Duration(sec * float64(time.Second))
	if d > time.Hour {
		return d.Round(time.Minute).String()
	}
	return d.Round(time.Second).String()
}

// ---------- view models ----------

type statsView struct {
	Wanted      int
	Grabbed     int
	Transcoding int
	Fulfilled   int
	Failed      int
	Backlog     int
	Active      int
	Max         int
	SavedBytes  int64
	TotalSource int64
	TotalOutput int64
	SavedPct    float64
	Done24h     int
	SabQueued   int
	SabSpeed    string
}

type nodeGroup struct {
	Name    string
	Max     int
	Online  bool
	Workers []*workerView
}

type workerView struct {
	*LiveJob
	Max int
}

type sabView struct {
	Queue   *sabQueue
	History *sabHistory
	Err     string
}

type pageData struct {
	Tab      string
	Filter   string
	Mode     string
	NodeName string
	Config   Config
	Stats    statsView
	Groups   []nodeGroup
	Activity []*Activity
	Wanted   []*WantedItem
	Grabs    []*Grab
	Jobs     []*TranscodeJob
	Sab      sabView
	Nodes    []map[string]any
	Paused   bool

	WantedItem  *WantedItem
	Releases    []*releaseCandidate
	DrawerJob   *TranscodeJob
	DrawerLogs  []string
	DrawerGrabs []*Grab
}

func buildStats() statsView {
	counts := countWantedByStatus()
	saved, src, out, done24h := storageStatsFull()
	var queued, running int
	db.QueryRow(`SELECT COUNT(*) FROM transcode_jobs WHERE status='queued'`).Scan(&queued)
	db.QueryRow(`SELECT COUNT(*) FROM transcode_jobs WHERE status='running'`).Scan(&running)

	s := statsView{
		Wanted: counts["wanted"], Grabbed: counts["grabbed"], Transcoding: counts["transcoding"],
		Fulfilled: counts["fulfilled"], Failed: counts["failed"],
		SavedBytes: saved, TotalSource: src, TotalOutput: out, Done24h: done24h,
		Active: liveCount(),
	}
	s.Backlog = s.Wanted + s.Grabbed + queued
	if src > 0 {
		s.SavedPct = float64(saved) / float64(src) * 100
	}
	for _, n := range cfg().Nodes {
		s.Max += maxInt(n.Workers, 0)
	}
	if s.Max == 0 {
		s.Max = cfg().Workers
	}
	if s.Active > s.Max {
		s.Max = s.Active
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if q, err := cachedSabQueue(ctx); err == nil {
		s.SabQueued = len(q.Slots)
		s.SabSpeed = q.Speed
	}
	return s
}

func buildGroups(live []*LiveJob) []nodeGroup {
	byNode := map[string][]*workerView{}
	add := func(lj *LiveJob, max int) {
		byNode[lj.Node] = append(byNode[lj.Node], &workerView{LiveJob: lj, Max: max})
	}
	for _, lj := range live {
		add(lj, 0)
	}
	var groups []nodeGroup
	seen := map[string]bool{}
	for _, n := range cfg().Nodes {
		seen[n.Name] = true
		workers := byNode[n.Name]
		sort.Slice(workers, func(i, j int) bool { return workers[i].ID < workers[j].ID })
		max := maxInt(n.Workers, 1)
		for _, w := range workers {
			w.Max = max
		}
		groups = append(groups, nodeGroup{Name: n.Name, Max: max, Online: true, Workers: workers})
	}
	for name, workers := range byNode {
		if seen[name] {
			continue
		}
		sort.Slice(workers, func(i, j int) bool { return workers[i].ID < workers[j].ID })
		max := maxInt(cfg().Workers, 1)
		for _, w := range workers {
			w.Max = max
		}
		groups = append(groups, nodeGroup{Name: name, Max: max, Online: true, Workers: workers})
	}
	return groups
}

func buildSabView() sabView {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	q, err := cachedSabQueue(ctx)
	if err != nil {
		return sabView{Err: err.Error()}
	}
	h, _ := cachedSabHistory(ctx)
	return sabView{Queue: q, History: h}
}

func buildPageData(tab, filter string) *pageData {
	live := liveSnapshot()
	d := &pageData{
		Tab: tab, Filter: filter, Mode: cfg().Mode, NodeName: cfg().NodeName,
		Config: *cfg(), Paused: cfg().Paused,
		Stats:  buildStats(),
		Groups: buildGroups(live),
	}
	if act, err := listActivity("", 60); err == nil {
		d.Activity = act
	}
	if items, err := listWanted(filter, 200); err == nil {
		d.Wanted = items
	}
	if grabs, err := listGrabs(100); err == nil {
		d.Grabs = grabs
	}
	if jobs, err := listJobs(100, ""); err == nil {
		d.Jobs = jobs
	}
	d.Sab = buildSabView()
	if tab == "settings" {
		d.Nodes = nodeHealth()
	}
	return d
}

// ---------- rendering ----------

func render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("template %s: %v", name, err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func tmplExecute(w http.ResponseWriter, name string, data any) {
	render(w, name, data)
}

func renderString(name string, data any) string {
	var b bytes.Buffer
	if err := tmpl.ExecuteTemplate(&b, name, data); err != nil {
		log.Printf("template %s: %v", name, err)
		return ""
	}
	return b.String()
}

func publishActivity(a *Activity) {
	if hub == nil || a == nil {
		return
	}
	hub.Publish("activity-item", renderString("activity-item", a))
}

// ---------- SSE broadcaster ----------

func startSSEBroadcaster(ctx context.Context) {
	go func() {
		workerT := time.NewTicker(1 * time.Second)
		statsT := time.NewTicker(3 * time.Second)
		queueT := time.NewTicker(5 * time.Second)
		defer workerT.Stop()
		defer statsT.Stop()
		defer queueT.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-workerT.C:
				if hub.ClientCount() > 0 {
					publishWorkers()
				}
			case <-statsT.C:
				if hub.ClientCount() > 0 {
					go func() {
						hub.Publish("stats-bar", renderString("stats-bar", &pageData{Stats: buildStats()}))
					}()
				}
			case <-queueT.C:
				if hub.ClientCount() > 0 {
					go func() {
						hub.Publish("queue-update", renderString("sab-queue-body", &pageData{Sab: buildSabView()}))
					}()
				}
			}
		}
	}()
}

func publishWorkers() {
	groups := buildGroups(liveSnapshot())
	hub.Publish("workers", renderString("workers-grid", &pageData{Groups: groups}))
	for _, g := range groups {
		for _, w := range g.Workers {
			hub.Publish(fmt.Sprintf("worker-%d", w.ID), renderString("worker-card", w))
		}
	}
}

// ---------- UI handlers ----------

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		serveStaticOr404(w, r)
		return
	}
	if !cfg().SetupComplete {
		http.Redirect(w, r, "/setup", http.StatusFound)
		return
	}
	render(w, "layout", buildPageData("dashboard", ""))
}

func handleTab(w http.ResponseWriter, r *http.Request) {
	if !cfg().SetupComplete {
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Redirect", "/setup")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Redirect(w, r, "/setup", http.StatusFound)
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/ui/tab/"), "/")
	switch name {
	case "dashboard", "wanted", "queue", "history", "settings":
	default:
		http.NotFound(w, r)
		return
	}
	data := buildPageData(name, r.URL.Query().Get("filter"))
	// Full page navigation (address bar / refresh) gets the shell; htmx
	// swaps only the tab body into #main-viewport.
	if r.Header.Get("HX-Request") == "" {
		render(w, "layout", data)
		return
	}
	render(w, name, data)
}

func handleReleasesModal(w http.ResponseWriter, r *http.Request) {
	parts := pathParts(r.URL.Path, "/ui/modal/releases/")
	if len(parts) != 1 {
		http.NotFound(w, r)
		return
	}
	wanted, err := getWanted(atoi64(parts[0]))
	if err != nil || wanted == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	cands, err := searchCandidates(ctx, wanted)
	if err != nil {
		log.Printf("releases modal: %v", err)
	}
	render(w, "releases-modal", &pageData{WantedItem: wanted, Releases: cands})
}

func handleDrawer(w http.ResponseWriter, r *http.Request) {
	parts := pathParts(r.URL.Path, "/ui/drawer/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	id := atoi64(parts[1])
	switch parts[0] {
	case "wanted":
		wanted, _ := getWanted(id)
		if wanted == nil {
			http.NotFound(w, r)
			return
		}
		render(w, "drawer-wanted", &pageData{
			WantedItem:  wanted,
			DrawerGrabs: grabsForWanted(id),
			Jobs:        jobsForWanted(id),
		})
	case "job":
		job, _ := getJob(id)
		if job == nil {
			http.NotFound(w, r)
			return
		}
		var logs []string
		if lj := liveGet(id); lj != nil {
			logs = lj.Logs
		}
		wanted, _ := getWanted(job.WantedID)
		render(w, "drawer-job", &pageData{DrawerJob: job, WantedItem: wanted, DrawerLogs: logs})
	default:
		http.NotFound(w, r)
	}
}

// serveStaticOr404 serves embedded static assets (vendored JS/CSS) and the
// favicon; anything else is a 404.
func serveStaticOr404(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case strings.HasPrefix(path, "static/"):
		data, err := webui.FS.ReadFile(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		switch {
		case strings.HasSuffix(path, ".js"):
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		case strings.HasSuffix(path, ".css"):
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write(data)
	case path == "favicon.ico":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}
