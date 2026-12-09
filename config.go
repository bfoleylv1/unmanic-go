package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
)

// WorkerNode describes a transcode node the orchestrator can dispatch to.
type WorkerNode struct {
	Name       string   `json:"name"`
	URL        string   `json:"url"`         // empty, or matching node_name, means "run locally"
	Token      string   `json:"token"`       // sent as X-Worker-Token
	MediaTypes []string `json:"media_types"` // "movie", "tv"
	Workers    int      `json:"workers"`     // max concurrent transcodes on this node
}

// Library is a root folder the app writes finished media into. The first
// default library of each media type is used for new imports.
type Library struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"` // "movie" or "tv"
	Path      string `json:"path"`
	Default   bool   `json:"default"`
}

// Config is the single source of runtime configuration. It lives as JSON in
// the settings table and is patched over HTTP through /api/config.
type Config struct {
	ListenAddr string `json:"listen_addr"`

	// Seerr (request/discovery)
	SeerrURL         string `json:"seerr_url"`
	SeerrAPIKey      string `json:"seerr_api_key"`
	SeerrPollMinutes int    `json:"seerr_poll_minutes"`

	// Prowlarr (indexer search)
	ProwlarrURL    string `json:"prowlarr_url"`
	ProwlarrAPIKey string `json:"prowlarr_api_key"`

	// SABnzbd (downloader)
	SabnzbdURL            string `json:"sabnzbd_url"`
	SabnzbdAPIKey         string `json:"sabnzbd_api_key"`
	SabnzbdMoviesCategory string `json:"sabnzbd_movies_category"`
	SabnzbdTVCategory     string `json:"sabnzbd_tv_category"`

	// Paths
	StagingDir       string    `json:"staging_dir"`
	TranscodeTempDir string    `json:"transcode_temp_dir"` // RAM disk scratch, e.g. /dev/shm/unmanic
	MoviesDir        string    `json:"movies_dir"`
	TVDir            string    `json:"tv_dir"`
	Libraries        []Library `json:"libraries"`

	// Canonical naming (tokens: {title} {year} {season} {season02} {episode}
	// {episode02} {episode_title}); the extension is appended automatically.
	MoviePathTemplate string `json:"movie_path_template"`
	TVPathTemplate    string `json:"tv_path_template"`

	// Library refresh
	JellyfinURL      string `json:"jellyfin_url"`
	JellyfinToken    string `json:"jellyfin_token"`
	SeerrJellyfinJob string `json:"seerr_jellyfin_job"`

	// Transcoding
	VideoCodec         string  `json:"video_codec"` // "h264" or "h265"
	VideoCRF           int     `json:"video_crf"`
	VideoPreset        string  `json:"video_preset"`
	VideoHeight        int     `json:"video_height"`
	AudioBitrate       string  `json:"audio_bitrate"`
	AudioChannels      int     `json:"audio_channels"`
	VolumeBoost        float64 `json:"volume_boost"`
	FFmpegPath         string  `json:"ffmpeg_path"`
	FFprobePath        string  `json:"ffprobe_path"`
	PreferEnglishAudio bool    `json:"prefer_english_audio"`
	Workers            int     `json:"workers"` // max concurrent local transcodes

	// Release filtering
	BlockedTags    []string `json:"blocked_tags"`
	PreferSources  []string `json:"prefer_sources"`
	PreferCodecs   []string `json:"prefer_codecs"`
	MaxReleaseGB   float64  `json:"max_release_gb"`  // movie cap
	MaxEpisodeGB   float64  `json:"max_episode_gb"`  // TV episode cap
	RateLimitSec   int      `json:"rate_limit_sec"`  // pacing between indexer calls
	RequireEnglish bool     `json:"require_english"` // only grab releases with English audio tags

	// Pipeline behaviour
	SearchIntervalSec  int `json:"search_interval_sec"`
	MonitorIntervalSec int `json:"monitor_interval_sec"`
	LibraryScanMinutes int `json:"library_scan_minutes"` // 0 disables missing-file checks
	MaxRetry           int `json:"max_retry"`
	WorkerTimeoutMin   int `json:"worker_timeout_min"` // remote job watchdog

	// Node topology
	Mode            string       `json:"mode"` // "orchestrator" or "worker"
	NodeName        string       `json:"node_name"`
	OrchestratorURL string       `json:"orchestrator_url"`
	WorkerToken     string       `json:"worker_token"`
	Nodes           []WorkerNode `json:"nodes"`

	// Runtime controls
	Paused        bool   `json:"paused"`
	WebhookToken  string `json:"webhook_token"`
	SetupComplete bool   `json:"setup_complete"`
}

// config is stored behind an atomic pointer so pipeline goroutines read a
// stable snapshot while the settings UI replaces it wholesale. Never mutate
// the struct returned by cfg(); use updateConfig instead.
var config atomic.Pointer[Config]

// cfg returns the current immutable config snapshot.
func cfg() *Config {
	if p := config.Load(); p != nil {
		return p
	}
	c := defaultConfig()
	config.Store(&c)
	return &c
}

// updateConfig applies fn to a copy and atomically publishes the result.
func updateConfig(fn func(*Config)) {
	cp := *cfg()
	fn(&cp)
	config.Store(&cp)
}

func defaultConfig() Config {
	return Config{
		ListenAddr:            ":8080",
		SeerrURL:              "http://localhost:5055",
		SeerrPollMinutes:      10,
		ProwlarrURL:           "http://localhost:9696",
		SabnzbdURL:            "http://localhost:8082",
		SabnzbdMoviesCategory: "unmanic-movies",
		SabnzbdTVCategory:     "unmanic-tv",
		StagingDir:            "/mnt/backup/staging",
		TranscodeTempDir:      "/dev/shm/unmanic",
		MoviesDir:             "/mnt/movies",
		TVDir:                 "/mnt/tv",
		Libraries: []Library{
			{Name: "Movies", MediaType: "movie", Path: "/mnt/movies", Default: true},
			{Name: "TV Shows", MediaType: "tv", Path: "/mnt/tv", Default: true},
		},
		MoviePathTemplate:  "{title} ({year})/{title} ({year})",
		TVPathTemplate:     "{title} ({year})/Season {season02}/{title} - S{season02}E{episode02} - {episode_title}",
		JellyfinURL:        "http://192.168.10.171:8096",
		SeerrJellyfinJob:   "jellyfin-recent-scan",
		VideoCodec:         "h264",
		VideoCRF:           23,
		VideoPreset:        "fast",
		VideoHeight:        720,
		AudioBitrate:       "192k",
		AudioChannels:      2,
		VolumeBoost:        1.5,
		FFmpegPath:         "./ffmpeg",
		FFprobePath:        "./ffprobe",
		PreferEnglishAudio: true,
		Workers:            2,
		BlockedTags:        []string{"CAM", "HDCAM", "TS", "HDTS", "TC", "TELESYNC", "SCR", "SCREENER", "DVDSCR", "HC", "HARDCODED", "KORSUB", "PASSWORDED", "NUKED"},
		PreferSources:      []string{"WEB-DL", "BluRay", "WEBRip", "HDTV"},
		PreferCodecs:       []string{"x264", "x265", "HEVC"},
		MaxReleaseGB:       15,
		MaxEpisodeGB:       5,
		RateLimitSec:       1,
		RequireEnglish:     true,
		SearchIntervalSec:  60,
		MonitorIntervalSec: 15,
		LibraryScanMinutes: 60,
		MaxRetry:           24,
		WorkerTimeoutMin:   90,
		Mode:               "orchestrator",
		NodeName:           "plex",
		OrchestratorURL:    "http://10.10.10.1:8080",
		Nodes: []WorkerNode{
			{Name: "plex", MediaTypes: []string{"tv"}, Workers: 2},
			{Name: "home-one", URL: "http://10.10.10.2:8080", MediaTypes: []string{"movie"}, Workers: 2},
			{Name: "inspiron-qsv", MediaTypes: []string{"movie"}, Workers: 1},
		},
	}
}

func loadConfig() {
	c := defaultConfig()
	var raw string
	if err := db.QueryRow("SELECT value FROM settings WHERE key='config'").Scan(&raw); err == nil && raw != "" {
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			log.Printf("config: load failed, using defaults: %v", err)
		}
		// Configs written before libraries existed have no "libraries" key;
		// clear the seeded defaults so validateConfig seeds them from the
		// user's saved movies_dir/tv_dir instead of clobbering those paths.
		var probe map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &probe) == nil {
			if _, ok := probe["libraries"]; !ok {
				c.Libraries = nil
			}
		}
	}
	// Existing installs that already have all three integration keys were set
	// up before the wizard existed; do not nag them every restart.
	if !c.SetupComplete && c.SeerrAPIKey != "" && c.ProwlarrAPIKey != "" && c.SabnzbdAPIKey != "" {
		c.SetupComplete = true
	}
	config.Store(&c)
}

func saveConfig() error {
	raw, err := json.Marshal(cfg())
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT OR REPLACE INTO settings (key, value) VALUES ('config', ?)", string(raw))
	return err
}

// applyConfigPatch merges a JSON object into the live config using the struct's
// json tags, so partial updates (and the settings UI) never clobber other keys.
func applyConfigPatch(patch map[string]json.RawMessage) error {
	cp := *cfg()
	v := reflect.ValueOf(&cp).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag := strings.Split(field.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		raw, ok := patch[tag]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, v.Field(i).Addr().Interface()); err != nil {
			return fmt.Errorf("%s: %w", tag, err)
		}
	}
	config.Store(&cp)
	return nil
}

func applyEnvOverrides() {
	updateConfig(func(c *Config) {
		if v := os.Getenv("UNMANIC_ADDR"); v != "" {
			c.ListenAddr = v
		}
		if v := os.Getenv("UNMANIC_MODE"); v != "" {
			c.Mode = v
		}
		if v := os.Getenv("UNMANIC_NODE"); v != "" {
			c.NodeName = v
		}
		if v := os.Getenv("UNMANIC_ORCHESTRATOR"); v != "" {
			c.OrchestratorURL = v
		}
	})
}

// validateConfig clamps out-of-range values and normalises URLs so a typo in
// the settings UI cannot silently break the pipeline (e.g. a 0-second poll
// interval spinning the CPU, or a CRF of 900 failing every transcode).
func validateConfig(c *Config) {
	trimURL := func(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }
	c.SeerrURL = trimURL(c.SeerrURL)
	c.ProwlarrURL = trimURL(c.ProwlarrURL)
	c.SabnzbdURL = trimURL(c.SabnzbdURL)
	c.JellyfinURL = trimURL(c.JellyfinURL)
	c.OrchestratorURL = trimURL(c.OrchestratorURL)

	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case "worker":
		c.Mode = "worker"
	default:
		c.Mode = "orchestrator"
	}
	if c.SeerrPollMinutes < 1 {
		c.SeerrPollMinutes = 10
	}
	if c.SearchIntervalSec < 10 {
		c.SearchIntervalSec = 60
	}
	if c.MonitorIntervalSec < 5 {
		c.MonitorIntervalSec = 15
	}
	if c.LibraryScanMinutes < 0 {
		c.LibraryScanMinutes = 0
	}
	if c.Workers < 1 {
		c.Workers = 1
	}
	if c.Workers > 16 {
		c.Workers = 16
	}
	if c.VideoHeight < 240 {
		c.VideoHeight = 720
	}
	if c.VideoHeight > 2160 {
		c.VideoHeight = 2160
	}
	if c.VideoCRF < 0 || c.VideoCRF > 51 {
		c.VideoCRF = 23
	}
	if c.VideoPreset == "" {
		c.VideoPreset = "fast"
	}
	switch strings.ToLower(strings.TrimSpace(c.VideoCodec)) {
	case "h265", "hevc", "x265":
		c.VideoCodec = "h265"
	default:
		c.VideoCodec = "h264"
	}
	if c.AudioBitrate == "" {
		c.AudioBitrate = "192k"
	}
	if c.AudioChannels != 1 {
		c.AudioChannels = 2
	}
	if c.VolumeBoost <= 0 || c.VolumeBoost > 4 {
		c.VolumeBoost = 1.5
	}
	if c.MaxRetry < 1 {
		c.MaxRetry = 24
	}
	if c.WorkerTimeoutMin < 5 {
		c.WorkerTimeoutMin = 90
	}
	if c.RateLimitSec < 0 {
		c.RateLimitSec = 0
	}
	if c.MaxReleaseGB < 0 {
		c.MaxReleaseGB = 0
	}
	if c.MaxEpisodeGB < 0 {
		c.MaxEpisodeGB = 0
	}
	if c.NodeName == "" {
		c.NodeName = "orchestrator"
	}
	if c.MoviesDir == "" {
		c.MoviesDir = "/mnt/movies"
	}
	if c.TVDir == "" {
		c.TVDir = "/mnt/tv"
	}
	if c.StagingDir == "" {
		c.StagingDir = "/mnt/backup/staging"
	}
	c.TranscodeTempDir = trimURL(c.TranscodeTempDir)
	if c.MoviePathTemplate == "" {
		c.MoviePathTemplate = "{title} ({year})/{title} ({year})"
	}
	if c.TVPathTemplate == "" {
		c.TVPathTemplate = "{title} ({year})/Season {season02}/{title} - S{season02}E{episode02} - {episode_title}"
	}
	for i := range c.Nodes {
		c.Nodes[i].URL = trimURL(c.Nodes[i].URL)
		if c.Nodes[i].Workers < 1 {
			c.Nodes[i].Workers = 1
		}
	}
	normalizeLibraries(c)
	if c.Mode == "worker" && c.OrchestratorURL == "" {
		log.Printf("config: warning: mode=worker but orchestrator_url is empty")
	}
}

// normalizeLibraries cleans the library list, guarantees one default root per
// media type and keeps the legacy MoviesDir/TVDir fields in sync.
func normalizeLibraries(c *Config) {
	seen := map[string]bool{}
	var out []Library
	hasMovie, hasTV := false, false
	for _, l := range c.Libraries {
		l.Path = strings.TrimSpace(l.Path)
		if l.Path == "" {
			continue
		}
		l.Name = strings.TrimSpace(l.Name)
		if l.Name == "" {
			l.Name = l.Path
		}
		if isTV(l.MediaType) {
			l.MediaType = "tv"
			hasTV = true
		} else {
			l.MediaType = "movie"
			hasMovie = true
		}
		key := l.MediaType + "|" + l.Path
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, l)
	}
	if !hasMovie {
		out = append(out, Library{Name: "Movies", MediaType: "movie", Path: c.MoviesDir, Default: true})
	}
	if !hasTV {
		out = append(out, Library{Name: "TV Shows", MediaType: "tv", Path: c.TVDir, Default: true})
	}
	// Ensure exactly one default per type (first wins).
	for _, mt := range []string{"movie", "tv"} {
		found := false
		for i := range out {
			if out[i].MediaType != mt {
				continue
			}
			if out[i].Default && !found {
				found = true
				continue
			}
			if out[i].Default && found {
				out[i].Default = false
			}
		}
		if !found {
			for i := range out {
				if out[i].MediaType == mt {
					out[i].Default = true
					break
				}
			}
		}
	}
	c.Libraries = out
	if p := defaultLibraryPath(out, "movie"); p != "" {
		c.MoviesDir = p
	}
	if p := defaultLibraryPath(out, "tv"); p != "" {
		c.TVDir = p
	}
}

func defaultLibraryPath(libs []Library, mediaType string) string {
	for _, l := range libs {
		if l.MediaType == mediaType && l.Default {
			return l.Path
		}
	}
	for _, l := range libs {
		if l.MediaType == mediaType {
			return l.Path
		}
	}
	return ""
}

// renderPathTemplate expands the naming tokens used for library paths.
func renderPathTemplate(tmpl string, w *WantedItem) string {
	year := ""
	if w.Year > 0 {
		year = strconv.Itoa(w.Year)
	}
	epTitle := sanitizeName(w.EpisodeTitle)
	if epTitle == "Unknown" {
		epTitle = ""
	}
	r := strings.NewReplacer(
		"{title}", sanitizeName(w.Title),
		"{year}", year,
		"{season}", strconv.Itoa(w.Season),
		"{season02}", fmt.Sprintf("%02d", w.Season),
		"{episode}", strconv.Itoa(w.Episode),
		"{episode02}", fmt.Sprintf("%02d", w.Episode),
		"{episode_title}", epTitle,
	)
	out := r.Replace(tmpl)
	out = strings.ReplaceAll(out, " ()", "")
	out = strings.ReplaceAll(out, " -  - ", " - ")
	out = strings.ReplaceAll(out, " -  - ", " - ")
	out = strings.TrimSuffix(out, " -")
	out = strings.TrimSuffix(out, " - ")
	out = strings.TrimSpace(out)
	if out == "" {
		out = "Unknown"
	}
	return filepathFromSlash(out)
}

func nodeFor(mediaType string) WorkerNode {
	c := cfg()
	for _, n := range c.Nodes {
		for _, t := range n.MediaTypes {
			if strings.EqualFold(t, mediaType) {
				return n
			}
		}
	}
	return WorkerNode{Name: c.NodeName, Workers: c.Workers}
}

func findNode(name string) WorkerNode {
	c := cfg()
	for _, n := range c.Nodes {
		if n.Name == name {
			return n
		}
	}
	return WorkerNode{Name: name, Workers: c.Workers}
}

func nodeIsLocal(n WorkerNode) bool {
	return n.URL == "" || strings.EqualFold(n.Name, cfg().NodeName)
}

func isTV(mediaType string) bool {
	return strings.EqualFold(mediaType, "tv") || strings.EqualFold(mediaType, "series")
}

func normalizeMediaType(s string) string {
	switch strings.ToLower(s) {
	case "movie", "movies", "film":
		return "movie"
	case "tv", "series", "show", "tvshow":
		return "tv"
	}
	return strings.ToLower(s)
}
