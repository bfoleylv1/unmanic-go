package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ---------- setup wizard ----------

// setupMissing reports which required integrations are not configured yet.
func setupMissing(c *Config) []string {
	var missing []string
	if c.SeerrURL == "" || c.SeerrAPIKey == "" {
		missing = append(missing, "seerr")
	}
	if c.ProwlarrURL == "" || c.ProwlarrAPIKey == "" {
		missing = append(missing, "prowlarr")
	}
	if c.SabnzbdURL == "" || c.SabnzbdAPIKey == "" {
		missing = append(missing, "sabnzbd")
	}
	if len(c.Libraries) == 0 {
		missing = append(missing, "libraries")
	}
	return missing
}

func handleSetup(w http.ResponseWriter, r *http.Request) {
	render(w, "setup", &pageData{Config: *cfg(), Mode: cfg().Mode, NodeName: cfg().NodeName})
}

func handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	c := cfg()
	writeJSON(w, http.StatusOK, map[string]any{
		"complete":  c.SetupComplete,
		"missing":   setupMissing(c),
		"libraries": c.Libraries,
		"system":    systemStatus(c.FFmpegPath, c.FFprobePath, c.TranscodeTempDir),
	})
}

func handleSetupFinish(w http.ResponseWriter, r *http.Request) {
	// Accept an optional last-second patch, then lock the wizard.
	if r.Body != nil {
		var patch map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&patch); err == nil && len(patch) > 0 {
			if err := applyConfigPatch(patch); err != nil {
				writeErr(w, 400, err)
				return
			}
		}
	}
	updateConfig(func(c *Config) { c.SetupComplete = true })
	updateConfig(validateConfig)
	if err := saveConfig(); err != nil {
		writeErr(w, 500, err)
		return
	}
	addActivity("system", "info", "Setup wizard completed", 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg()})
}

// ---------- naming preview ----------

func handleNamingPreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	media := normalizeMediaType(q.Get("media"))
	if media == "" {
		media = "movie"
	}
	tmpl := q.Get("template")
	if tmpl == "" {
		if media == "tv" {
			tmpl = cfg().TVPathTemplate
		} else {
			tmpl = cfg().MoviePathTemplate
		}
	}
	wanted := &WantedItem{
		MediaType:    media,
		Title:        firstNonEmpty(q.Get("title"), "The Example Show"),
		Year:         atoiDefault(q.Get("year"), 2024),
		Season:       atoiDefault(q.Get("season"), 1),
		Episode:      atoiDefault(q.Get("episode"), 2),
		EpisodeTitle: firstNonEmpty(q.Get("episode_title"), "Pilot"),
	}
	if media != "tv" {
		wanted.Title = firstNonEmpty(q.Get("title"), "Example Movie")
	}
	rel := renderPathTemplate(tmpl, wanted)
	rel = strings.TrimSuffix(rel, ".mp4")
	root := libraryRoot(media)
	full := filepath.Join(root, rel+".mp4")

	var warnings []string
	if strings.ContainsAny(rel, "{}") {
		warnings = append(warnings, "Unknown token left in template — check your braces.")
	}
	if media == "tv" {
		if !strings.Contains(tmpl, "{season") && !strings.Contains(tmpl, "{episode") {
			warnings = append(warnings, "TV template has no season/episode token; episodes will collide.")
		}
	} else if !strings.Contains(tmpl, "{title}") {
		warnings = append(warnings, "Movie template has no {title} token.")
	}
	if strings.Contains(rel, "  ") {
		warnings = append(warnings, "Double spaces will be collapsed on disk.")
	}
	if rel == "" || rel == "Unknown" {
		warnings = append(warnings, "Template renders empty; a fallback folder name will be used.")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"relative": rel,
		"full":     full,
		"root":     root,
		"warnings": warnings,
	})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func atoiDefault(s string, def int) int {
	n := 0
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &n)
	if err != nil {
		return def
	}
	return n
}

// ---------- system checks ----------

func systemStatus(ffmpegPath, ffprobePath, tempDir string) map[string]any {
	ff := resolveBin(ffmpegPath, "ffmpeg")
	fp := resolveBin(ffprobePath, "ffprobe")
	out := map[string]any{
		"ffmpeg_path":  ff,
		"ffprobe_path": fp,
	}
	out["ffmpeg_ok"] = false
	out["ffprobe_ok"] = false

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	if v, err := binVersion(ctx, ff); err == nil {
		out["ffmpeg_ok"] = true
		out["ffmpeg_version"] = v
	} else {
		out["ffmpeg_error"] = err.Error()
	}
	if v, err := binVersion(ctx, fp); err == nil {
		out["ffprobe_ok"] = true
		out["ffprobe_version"] = v
	} else {
		out["ffprobe_error"] = err.Error()
	}

	if out["ffmpeg_ok"] == true {
		enc, err := binEncoders(ctx, ff)
		if err == nil {
			out["libx264"] = strings.Contains(enc, "libx264")
			out["libx265"] = strings.Contains(enc, "libx265")
			out["aac"] = strings.Contains(enc, " aac ")
		}
	}

	tmp := transcodeTempDirFor(tempDir)
	out["transcode_temp_dir"] = tmp
	out["transcode_temp_is_ramdisk"] = isRamDisk(tmp)
	if tmp != "" {
		out["transcode_temp_free_gb"] = float64(freeBytes(tmp)) / (1 << 30)
	}
	return out
}

// isRamDisk reports whether path lives on tmpfs/ramfs, using the kernel mount
// table so it works regardless of how the temp dir was configured.
func isRamDisk(path string) bool {
	if path == "" {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return strings.HasPrefix(abs, "/dev/shm")
	}
	bestMount, bestType := "", ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		mount := strings.ReplaceAll(strings.ReplaceAll(fields[1], `\040`, " "), `\011`, "\t")
		if abs == mount || strings.HasPrefix(abs, strings.TrimRight(mount, "/")+"/") {
			if len(mount) >= len(bestMount) {
				bestMount, bestType = mount, fields[2]
			}
		}
	}
	return bestType == "tmpfs" || bestType == "ramfs"
}

func binVersion(ctx context.Context, bin string) (string, error) {
	out, err := exec.CommandContext(ctx, bin, "-hide_banner", "-version").Output()
	if err != nil {
		return "", err
	}
	line := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	return strings.TrimSpace(line), nil
}

func binEncoders(ctx context.Context, bin string) (string, error) {
	out, err := exec.CommandContext(ctx, bin, "-hide_banner", "-encoders").Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func handleFfmpegInfo(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ff := q.Get("ffmpeg_path")
	fp := q.Get("ffprobe_path")
	td := q.Get("transcode_temp_dir")
	if ff == "" {
		ff = cfg().FFmpegPath
	}
	if fp == "" {
		fp = cfg().FFprobePath
	}
	writeJSON(w, http.StatusOK, systemStatus(ff, fp, td))
}

// handlePathTest checks whether a configured path exists / is writable without
// creating anything permanent. It is used by the wizard's library step.
func handlePathTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, pathStatus(body.Path))
}

func pathStatus(p string) map[string]any {
	p = strings.TrimSpace(p)
	out := map[string]any{"path": p, "exists": false, "is_dir": false, "writable": false}
	if p == "" {
		out["message"] = "empty path"
		return out
	}
	st, err := os.Stat(p)
	if err == nil {
		out["exists"] = true
		out["is_dir"] = st.IsDir()
	} else if !os.IsNotExist(err) {
		out["message"] = err.Error()
		return out
	}

	// Find the nearest existing ancestor to test writability.
	probe := p
	if !out["exists"].(bool) {
		for i := 0; i < 12; i++ {
			probe = filepath.Dir(probe)
			if st, err := os.Stat(probe); err == nil && st.IsDir() {
				break
			}
			if probe == "/" || probe == "." {
				break
			}
		}
	}
	st, err = os.Stat(probe)
	if err != nil || !st.IsDir() {
		out["message"] = "no existing parent directory"
		return out
	}
	tmp := filepath.Join(probe, ".unmanic-write-test")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		out["message"] = "not writable: " + err.Error()
		return out
	}
	f.Close()
	os.Remove(tmp)
	out["writable"] = true
	if !out["exists"].(bool) {
		out["message"] = "will be created on first import"
	}
	return out
}

// ---------- tools / diagnostics ----------

// handleToolsInfo returns the detected binaries plus a short encoder report
// for the Settings > Transcode panel.
func handleToolsInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, systemStatus(cfg().FFmpegPath, cfg().FFprobePath, cfg().TranscodeTempDir))
}
