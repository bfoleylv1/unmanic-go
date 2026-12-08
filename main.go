package main

import (
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
)

//go:embed web/*
var webFS embed.FS

type Config struct {
	Directories  []string `json:"directories"`
	Workers      int      `json:"workers"`
	RamDiskPath  string   `json:"ramdisk_path"`
	VolumeBoost  float64  `json:"volume_boost"`
	VideoCRF     int      `json:"video_crf"`
	VideoPreset  string   `json:"video_preset"`
	VideoHeight  int      `json:"video_height"`
	AudioBitrate string   `json:"audio_bitrate"`
	SonarrURL    string   `json:"sonarr_url"`
	SonarrAPIKey string   `json:"sonarr_api_key"`
	RadarrURL    string   `json:"radarr_url"`
	RadarrAPIKey string   `json:"radarr_api_key"`
	JellyfinURL    string   `json:"jellyfin_url"`
	JellyfinAPIKey string   `json:"jellyfin_api_key"`
}

var config = Config{
	Directories:  []string{},
	Workers:      2,
	RamDiskPath:  "/dev/shm/unmanic-go-ramdisk",
	VolumeBoost:  1.5,
	VideoCRF:     23,
	VideoPreset:  "fast",
	VideoHeight:  720,
	AudioBitrate: "192k",
	SonarrURL:    "http://localhost:8989",
	SonarrAPIKey: "",
	RadarrURL:    "http://localhost:7878",
	RadarrAPIKey: "",
	JellyfinURL:    "http://localhost:8096",
	JellyfinAPIKey: "",
}

func ffmpegPath() string {
	return "./ffmpeg"
}

func ffprobePath() string {
	return "./ffprobe"
}

func cleanRamdisk() {
	entries, err := os.ReadDir(config.RamDiskPath)
	if err != nil {
		return
	}
	for _, e := range entries {
		os.Remove(filepath.Join(config.RamDiskPath, e.Name()))
	}
}

type FileRecord struct {
	ID           string    `json:"id"`
	Path         string    `json:"path"`
	Size         int64     `json:"size"`
	Status       string    `json:"status"`
	OriginalSize int64     `json:"original_size"`
	OutputSize   int64     `json:"output_size"`
	Error        string    `json:"error"`
	UpdatedAt    time.Time `json:"updated_at"`
}

var db *sql.DB
var mu sync.Mutex
var workersRunning int
var cancelCh chan struct{}
var cancelClosed bool

func main() {
	var err error
	db, err = sql.Open(sqlite.DriverName, "./unmanic.db")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	initDB()
	loadConfig()
	cleanRamdisk()

	http.HandleFunc("/api/dirs", cors(corsMethod(corsAuth(handleDirs))))
	http.HandleFunc("/api/files", cors(corsMethod(corsAuth(handleFiles))))
	http.HandleFunc("/api/config", cors(corsMethod(corsAuth(handleConfig))))
	http.HandleFunc("/api/start", cors(corsMethod(corsAuth(handleStart))))
	http.HandleFunc("/api/stop", cors(corsMethod(corsAuth(handleStop))))
	http.HandleFunc("/api/status", cors(corsMethod(corsAuth(handleStatus))))
	http.HandleFunc("/api/logs", cors(corsMethod(corsAuth(handleLogs))))
	http.HandleFunc("/api/reset-errors", cors(corsMethod(corsAuth(handleResetErrors))))
	http.HandleFunc("/", serveWeb)

	log.Println("Starting unmanic-go on 0.0.0.0:8080")
	log.Fatal(http.ListenAndServe("0.0.0.0:8080", nil))
}

func initDB() {
	db.Exec(`CREATE TABLE IF NOT EXISTS files (
		id TEXT PRIMARY KEY,
		path TEXT UNIQUE,
		size INTEGER,
		status TEXT,
		original_size INTEGER,
		output_size INTEGER,
		error TEXT,
		updated_at DATETIME
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT
	)`)
}

func loadConfig() {
	var raw string
	db.QueryRow("SELECT value FROM settings WHERE key='config'").Scan(&raw)
	if raw != "" {
		json.Unmarshal([]byte(raw), &config)
	}
}

func saveConfig() {
	raw, _ := json.Marshal(config)
	db.Exec("INSERT OR REPLACE INTO settings (key, value) VALUES ('config', ?)", raw)
}

func cors(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func corsMethod(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		next(w, r)
	}
}

func corsAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		next(w, r)
	}
}

func serveWeb(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/" {
		path = "/index.html"
	}
	data, err := webFS.ReadFile("web" + path)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if strings.HasSuffix(path, ".js") {
		w.Header().Set("Content-Type", "application/javascript")
	} else if strings.HasSuffix(path, ".css") {
		w.Header().Set("Content-Type", "text/css")
	}
	w.Write(data)
}

func handleDirs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		json.NewEncoder(w).Encode(config.Directories)
	case "POST":
		var dirs []string
		json.NewDecoder(r.Body).Decode(&dirs)
		config.Directories = dirs
		saveConfig()
		w.WriteHeader(http.StatusOK)
	case "DELETE":
		var dirs []string
		json.NewDecoder(r.Body).Decode(&dirs)
		// Remove dirs not in request
		var newDirs []string
		for _, d := range config.Directories {
			found := false
			for _, nd := range dirs {
				if d == nd {
					found = true
					break
				}
			}
			if !found {
				newDirs = append(newDirs, d)
			}
		}
		config.Directories = newDirs
		saveConfig()
		w.WriteHeader(http.StatusOK)
	}
}

func handleFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	scanNow := r.URL.Query().Get("scan") == "1"
	if scanNow {
		go scanAll()
	}
	var files []FileRecord
	rows, _ := db.Query("SELECT id, path, size, status, original_size, output_size, error, updated_at FROM files ORDER BY updated_at DESC")
	for rows.Next() {
		var f FileRecord
		rows.Scan(&f.ID, &f.Path, &f.Size, &f.Status, &f.OriginalSize, &f.OutputSize, &f.Error, &f.UpdatedAt)
		files = append(files, f)
	}
	rows.Close()
	json.NewEncoder(w).Encode(files)
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"workers":       config.Workers,
			"ramdisk":       config.RamDiskPath,
			"volume_boost":  config.VolumeBoost,
			"video_crf":     config.VideoCRF,
			"video_preset":  config.VideoPreset,
			"video_height":  config.VideoHeight,
			"audio_bitrate": config.AudioBitrate,
			"sonarr_url":    config.SonarrURL,
			"sonarr_key":    config.SonarrAPIKey,
			"radarr_url":    config.RadarrURL,
			"radarr_key":    config.RadarrAPIKey,
			"jellyfin_url":  config.JellyfinURL,
			"jellyfin_key":  config.JellyfinAPIKey,
		})
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	if v, ok := body["workers"].(float64); ok {
		config.Workers = int(v)
	}
	if v, ok := body["volume_boost"].(float64); ok {
		config.VolumeBoost = v
	}
	if v, ok := body["video_crf"].(float64); ok {
		config.VideoCRF = int(v)
	}
	if v, ok := body["video_preset"].(string); ok {
		config.VideoPreset = v
	}
	if v, ok := body["video_height"].(float64); ok {
		config.VideoHeight = int(v)
	}
	if v, ok := body["audio_bitrate"].(string); ok {
		config.AudioBitrate = v
	}
	if v, ok := body["sonarr_url"].(string); ok {
		config.SonarrURL = v
	}
	if v, ok := body["sonarr_key"].(string); ok {
		config.SonarrAPIKey = v
	}
	if v, ok := body["radarr_url"].(string); ok {
		config.RadarrURL = v
	}
	if v, ok := body["radarr_key"].(string); ok {
		config.RadarrAPIKey = v
	}
	if v, ok := body["jellyfin_url"].(string); ok {
		config.JellyfinURL = v
	}
	if v, ok := body["jellyfin_key"].(string); ok {
		config.JellyfinAPIKey = v
	}
	saveConfig()
	w.WriteHeader(http.StatusOK)
}

func handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if workersRunning > 0 {
		w.WriteHeader(http.StatusConflict)
		return
	}
	var req struct {
		Workers int `json:"workers"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.Workers < 1 || req.Workers > 4 {
		req.Workers = 2
	}
	config.Workers = req.Workers
	saveConfig()
	workersRunning = config.Workers
	cancelCh = make(chan struct{})
	cancelClosed = false
	go runWorkers(cancelCh)
	w.WriteHeader(http.StatusOK)
}

func handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if workersRunning == 0 {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if !cancelClosed {
		close(cancelCh)
		cancelClosed = true
	}
	workersRunning = 0
	w.WriteHeader(http.StatusOK)
	}

func handleResetErrors(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	result, err := db.Exec("UPDATE files SET status='pending', error='' WHERE status='error'")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	count, _ := result.RowsAffected()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"reset": count})
	w.WriteHeader(http.StatusOK)
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	var total, pending, done, errs, skipped int64
	db.QueryRow("SELECT COUNT(*) FROM files").Scan(&total)
	db.QueryRow("SELECT COUNT(*) FROM files WHERE status='pending'").Scan(&pending)
	db.QueryRow("SELECT COUNT(*) FROM files WHERE status='done'").Scan(&done)
	db.QueryRow("SELECT COUNT(*) FROM files WHERE status='error'").Scan(&errs)
	db.QueryRow("SELECT COUNT(*) FROM files WHERE status='skipped'").Scan(&skipped)
	var originalSize, outputSize int64
	db.QueryRow("SELECT COALESCE(SUM(original_size),0) FROM files WHERE status='done'").Scan(&originalSize)
	db.QueryRow("SELECT COALESCE(SUM(output_size),0) FROM files WHERE status='done'").Scan(&outputSize)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"total": total,
		"pending": pending,
		"done": done,
		"errors": errs,
		"skipped": skipped,
		"running": workersRunning,
		"original_size": originalSize,
		"output_size": outputSize,
	})
}

func handleLogs(w http.ResponseWriter, r *http.Request) {
	// Simple log fetch - in production use proper log rotation
	// For now return empty array placeholder
	json.NewEncoder(w).Encode([]string{})
}

func scanAll() {
	for _, dir := range config.Directories {
		filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				if info.Name() == "jelly-ready" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if !isVideo(ext) {
				return nil
			}
			mu.Lock()
			var existing int
			db.QueryRow("SELECT COUNT(*) FROM files WHERE path=?", path).Scan(&existing)
			if existing == 0 {
				db.Exec("INSERT OR IGNORE INTO files (id, path, size, status, original_size, output_size, error, updated_at) VALUES (?, ?, ?, 'pending', ?, 0, '', ?)",
					uuid.New().String(), path, info.Size(), info.Size(), time.Now())
			}
			mu.Unlock()
			return nil
		})
	}
}

func isVideo(ext string) bool {
	switch ext {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".m4v", ".mpg", ".mpeg", ".ts", ".vob":
		return true
	}
	return false
}

func runWorkers(cancel chan struct{}) {
	for i := 0; i < config.Workers; i++ {
		go worker(i, cancel)
	}
}

func worker(id int, cancel chan struct{}) {
	for {
		select {
		case <-cancel:
			return
		default:
		}
		var fileID, path string
		var size int64
		err := db.QueryRow("SELECT id, path, size FROM files WHERE status='pending' ORDER BY size DESC LIMIT 1").Scan(&fileID, &path, &size)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		processFile(fileID, path, size)
	}
}

func processFile(fileID, path string, originalSize int64) {
	updateStatus(fileID, "processing", 0, "")
	// Fast-fail on invalid/corrupt input (e.g. zero-filled) - repair cannot help
	if _, err := probeDuration(path); err != nil {
		updateStatus(fileID, "error", originalSize, "invalid input: "+err.Error())
		triggerSonarrMissingSearch(path)
		return
	}
	// Delete and re-grab if no English audio track
	if !hasEnglishAudio(path) {
		os.Remove(path)
		if strings.Contains(path, "/mnt/tvshows/") {
			triggerSonarrMissingSearch(path)
		} else {
			triggerRadarrMissingSearch(path)
		}
		updateStatus(fileID, "error", originalSize, "no English audio - deleted for re-download")
		return
	}
	ramFile, err := copyToRamdisk(path)
	if err != nil {
		updateStatus(fileID, "error", originalSize, err.Error())
		triggerSonarrMissingSearch(path)
		return
	}
	defer os.Remove(ramFile)

	outputFile := ramFile + ".mp4"
	defer os.Remove(outputFile) // ensure ramdisk is freed promptly

	// First attempt: transcode directly
	inputFile := ramFile
	transcode := func(inp string) error {
		args := []string{"-y", "-err_detect", "ignore_err", "-i", inp,
			"-map", "0:v", "-c:v", "libx264", "-preset", config.VideoPreset, "-crf", fmt.Sprintf("%d", config.VideoCRF),
			"-vf", fmt.Sprintf("scale=-2:%d", config.VideoHeight),
			"-map", "0:a:m:language:eng?", "-c:a", "aac", "-b:a", config.AudioBitrate,
			"-af", fmt.Sprintf("volume=%.2f", config.VolumeBoost),
			"-ac", "2",
			"-sn",
			"-f", "mp4", outputFile}
		c := exec.Command(ffmpegPath(), args...)
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		return c.Run()
	}

	if err := transcode(inputFile); err != nil {
		// On error: repair (remux) then retry conversion
		repairedFile := ramFile + ".repaired.mkv"
		repairCmd := exec.Command(ffmpegPath(), "-y", "-err_detect", "ignore_err", "-i", ramFile, "-c", "copy", "-f", "matroska", repairedFile)
		repairCmd.Stdout = os.Stdout
		repairCmd.Stderr = os.Stderr
		if rerr := repairCmd.Run(); rerr == nil {
			if st, serr := os.Stat(repairedFile); serr == nil && st.Size() > 0 {
				inputFile = repairedFile
			}
		}
		defer os.Remove(repairedFile)
				if rerr2 := transcode(inputFile); rerr2 != nil {
					// Fallback: try H.265 (libx265) if H.264 failed
					h265Cmd := exec.Command(ffmpegPath(), "-y", "-err_detect", "ignore_err", "-i", inputFile,
						"-map", "0:v", "-c:v", "libx265", "-preset", config.VideoPreset, "-crf", fmt.Sprintf("%d", config.VideoCRF+4),
						"-vf", fmt.Sprintf("scale=-2:%d", config.VideoHeight),
						"-map", "0:a:m:language:eng?", "-c:a", "aac", "-b:a", config.AudioBitrate,
						"-af", fmt.Sprintf("volume=%.2f", config.VolumeBoost),
						"-ac", "2", "-sn", "-f", "mp4", outputFile)
					h265Cmd.Stdout = os.Stdout
					h265Cmd.Stderr = os.Stderr
					if h265err := h265Cmd.Run(); h265err == nil {
						if st, serr := os.Stat(outputFile); serr == nil && st.Size() > 0 {
							goto copied
						}
					}
					os.Remove(outputFile)
					// Final fallback: stream copy (no re-encode) for incompatible codecs
					copyCmd := exec.Command(ffmpegPath(), "-y", "-err_detect", "ignore_err", "-i", inputFile,
						"-c", "copy", "-f", "mp4", outputFile)
					copyCmd.Stdout = os.Stdout
					copyCmd.Stderr = os.Stderr
					if cerr := copyCmd.Run(); cerr == nil {
						if st, serr := os.Stat(outputFile); serr == nil && st.Size() > 0 {
							goto copied
						}
					}
					os.Remove(outputFile)
					updateStatus(fileID, "error", originalSize, "ffmpeg: "+rerr2.Error())
					triggerSonarrMissingSearch(path)
					return
				}
		}
		copied:

	if !verifyOutput(outputFile, inputFile) {
		updateStatus(fileID, "error", originalSize, "verification failed")
		os.Remove(outputFile)
		triggerSonarrMissingSearch(path)
		return
	}

	stat, _ := os.Stat(outputFile)
	outputSize := stat.Size()

	// Atomic replace
	tmpReplace := path + ".unmanic.tmp"
	if err := copyFile(outputFile, tmpReplace); err != nil {
		os.Remove(outputFile)
		os.Remove(tmpReplace)
		updateStatus(fileID, "error", originalSize, "copy: "+err.Error())
		triggerSonarrMissingSearch(path)
		return
	}
	os.Remove(path)
	if err := os.Rename(tmpReplace, path); err != nil {
		os.Remove(outputFile)
		os.Remove(tmpReplace)
		updateStatus(fileID, "error", originalSize, "rename: "+err.Error())
		triggerSonarrMissingSearch(path)
		return
	}
	os.Remove(outputFile)

	finalPath := path
	if strings.Contains(path, "/mnt/movies/") {
		finalPath = categorizeAndMoveMovie(path)
		if finalPath != path {
			mu.Lock()
			db.Exec("UPDATE files SET path=? WHERE id=?", finalPath, fileID)
			mu.Unlock()
		}
	} else if strings.Contains(path, "/mnt/tvshows/") {
		finalPath = moveTVEpisode(path)
		if finalPath != path {
			mu.Lock()
			db.Exec("UPDATE files SET path=? WHERE id=?", finalPath, fileID)
			mu.Unlock()
		}
	}

	updateStatus(fileID, "done", outputSize, "")
	notifyLibrary(finalPath)
}

func categorizeAndMoveMovie(path string) string {
	if config.RadarrURL == "" || config.RadarrAPIKey == "" {
		return path
	}
	client := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest("GET", config.RadarrURL+"/api/v3/movie", nil)
	req.Header.Set("X-Api-Key", config.RadarrAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		return path
	}
	defer resp.Body.Close()
	var movies []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&movies); err != nil {
		return path
	}
	// normalize container paths (/movies) <-> host paths (/mnt/movies) for matching
	norm := func(p string) string {
		if strings.HasPrefix(p, "/movies/") {
			return "/mnt/movies/" + strings.TrimPrefix(p, "/movies/")
		}
		if p == "/movies" {
			return "/mnt/movies"
		}
		return p
	}
	normPath := norm(path)
	var movie map[string]interface{}
	for _, m := range movies {
		mf, _ := m["movieFile"].(map[string]interface{})
		if mf != nil {
			fp, _ := mf["path"].(string)
			nfp := norm(fp)
			if nfp == normPath || strings.HasPrefix(normPath, strings.TrimSuffix(nfp, filepath.Base(nfp))) {
				// match by file path or folder
				if movie == nil {
					movie = m
				}
			}
		}
		if movie == nil {
			mp, _ := m["path"].(string)
			nmp := norm(mp)
			if nmp != "" && (normPath == nmp || strings.HasPrefix(normPath, nmp+"/") || strings.HasPrefix(nmp, filepath.Dir(normPath))) {
				movie = m
			}
		}
	}
	// Prefer exact movieFile path match
	for _, m := range movies {
		mf, _ := m["movieFile"].(map[string]interface{})
		if mf != nil {
			fp, _ := mf["path"].(string)
			if norm(fp) == normPath {
				movie = m
				break
			}
		}
	}
	if movie == nil {
		return path
	}
	movieID := 0
	if v, ok := movie["id"].(float64); ok {
		movieID = int(v)
	}
	title, _ := movie["title"].(string)
	collectionTitle := ""
	if c, ok := movie["collection"].(map[string]interface{}); ok {
		collectionTitle, _ = c["title"].(string)
	}
	genres := []string{}
	if g, ok := movie["genres"].([]interface{}); ok {
		for _, gg := range g {
			genres = append(genres, fmt.Sprintf("%v", gg))
		}
	}
	genresStr := strings.Join(genres, ",")
	lowerTitle := strings.ToLower(title)
	lowerColl := strings.ToLower(collectionTitle)
	category := "general"
	if strings.Contains(lowerColl, "star wars") {
		category = "starwars"
	} else if strings.Contains(lowerColl, "harry potter") || strings.Contains(lowerColl, "fantastic beasts") {
		category = "harry-potter"
	} else if strings.Contains(lowerColl, "marvel") {
		category = "marvel"
	} else if strings.Contains(lowerColl, "fast") && strings.Contains(lowerColl, "furious") {
		category = "fast-and-furious"
	} else if strings.Contains(lowerColl, "james bond") || strings.Contains(lowerColl, "007") {
		category = "007"
	}
	if category == "general" {
		marvelTerms := []string{"avengers", "iron man", "thor", "captain america", "spider-man", "spiderman", "black panther", "doctor strange", "guardians of the galaxy", "guardians", "ant-man", "ant man", "captain marvel", "black widow", "eternals", "shang-chi", "shang chi", "deadpool", "x-men", "x men", "fantastic four", "blade", "hulk", "loki", "wanda", "falcon", "winter soldier", "hawkeye", "moon knight", "ms marvel", "ms. marvel", "she-hulk", "she hulk", "daredevil", "punisher", "jessica jones", "luke cage", "iron fist", "defenders", "incredible hulk", "the marvels", "morbius", "venom", "madame web", "kraven", "nova", "secret invasion", "agatha", "wonder man", "vision quest", "logan", "wolverine", "new mutants", "dark phoenix", "thunderbolts", "secret wars", "young avengers", "armor wars", "echo", "what if"}
		for _, t := range marvelTerms {
			if strings.Contains(lowerTitle, t) {
				category = "marvel"
				break
			}
		}
	}
	if category == "general" {
		dcTerms := []string{"batman", "superman", "justice league", "aquaman", "shazam", "suicide squad", "wonder woman", "joker"}
		for _, t := range dcTerms {
			if strings.Contains(lowerColl, t) || strings.Contains(lowerTitle, t) {
				category = "dc"
				break
			}
		}
	}
	if category == "general" {
		if strings.Contains(genresStr, "Documentary") {
			category = "documentaries"
		} else if strings.Contains(genresStr, "Horror") {
			category = "horror"
		} else if strings.Contains(genresStr, "Animation") {
			category = "kids-cartoon"
		} else if strings.Contains(genresStr, "Family") {
			category = "kids-movies"
		}
	}
	if category == "general" {
		if strings.Contains(lowerTitle, "star wars") {
			category = "starwars"
		} else if strings.Contains(lowerTitle, "harry potter") || strings.Contains(lowerTitle, "fantastic beasts") {
			category = "harry-potter"
		}
	}

	movieDir := filepath.Dir(path)
	folderName := filepath.Base(movieDir)
	newDir := filepath.Join("/mnt/movies", "jelly-ready", category, folderName)
	if _, err := os.Stat(movieDir); err != nil {
		return path
	}
	if _, err := os.Stat(newDir); err == nil {
		return path
	}
	os.MkdirAll(filepath.Dir(newDir), 0755)
	if err := os.Rename(movieDir, newDir); err != nil {
		log.Printf("categorizeAndMoveMovie: move failed: %v", err)
		return path
	}
	newPath := filepath.Join(newDir, filepath.Base(path))
	// update Radarr movie path (container paths)
	containerNewPath := strings.Replace(newDir, "/mnt/movies", "/movies", 1)
	movie["path"] = containerNewPath
	body, _ := json.Marshal(movie)
	ureq, _ := http.NewRequest("PUT", fmt.Sprintf("%s/movie/%d", config.RadarrURL, movieID), strings.NewReader(string(body)))
	ureq.Header.Set("X-Api-Key", config.RadarrAPIKey)
	ureq.Header.Set("Content-Type", "application/json")
	client.Do(ureq)
	// trigger rescan
	rescanBody := fmt.Sprintf(`{"name":"RescanMovie","movieId":%d}`, movieID)
	rreq, _ := http.NewRequest("POST", config.RadarrURL+"/api/v3/command", strings.NewReader(rescanBody))
	rreq.Header.Set("X-Api-Key", config.RadarrAPIKey)
	rreq.Header.Set("Content-Type", "application/json")
	client.Do(rreq)
	// jellyfin refresh
	if config.JellyfinURL != "" && config.JellyfinAPIKey != "" {
		jreq, _ := http.NewRequest("POST", config.JellyfinURL+"/Library/Refresh?ApiKey="+config.JellyfinAPIKey, nil)
		client.Do(jreq)
	}
	return newPath
}

func moveTVEpisode(path string) string {
	if config.SonarrURL == "" || config.SonarrAPIKey == "" {
		return path
	}
	if !strings.Contains(path, "/mnt/tvshows/") {
		return path
	}
	if strings.Contains(path, "/jelly-ready/") {
		return path
	}
	parts := strings.Split(path, "/")
	// /mnt/tvshows/Show/Season/Episode
	if len(parts) < 6 {
		return path
	}
	show := parts[3]
	season := parts[4]
	ep := parts[5]
	newEp := ep
	if strings.HasSuffix(newEp, ".mkv") {
		newEp = strings.TrimSuffix(newEp, ".mkv") + ".mp4"
	}
	src := path
	dstDir := filepath.Join("/mnt/tvshows", "jelly-ready", show, season)
	dst := filepath.Join(dstDir, newEp)
	if _, err := os.Stat(src); err != nil {
		return path
	}
	if _, err := os.Stat(dst); err == nil {
		return path
	}
	os.MkdirAll(dstDir, 0755)
	if err := os.Rename(src, dst); err != nil {
		log.Printf("moveTVEpisode: move failed: %v", err)
		return path
	}
	newPath := dst
	// update Sonarr episode file path
	client := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest("GET", config.SonarrURL+"/api/v3/series", nil)
	req.Header.Set("X-Api-Key", config.SonarrAPIKey)
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		var series []map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&series)
		containerShow := "/tvshows/" + show
		for _, ser := range series {
			sp, _ := ser["path"].(string)
			if sp == containerShow {
				seriesID := 0
				if v, ok := ser["id"].(float64); ok {
					seriesID = int(v)
				}
				// find episodefile by old path
				ereq, _ := http.NewRequest("GET", fmt.Sprintf("%s/episodefile?seriesId=%d", config.SonarrURL, seriesID), nil)
				ereq.Header.Set("X-Api-Key", config.SonarrAPIKey)
				eresp, eerr := client.Do(ereq)
				if eerr == nil {
					defer eresp.Body.Close()
					var efiles []map[string]interface{}
					json.NewDecoder(eresp.Body).Decode(&efiles)
					oldContainer := "/tvshows/" + show + "/" + season + "/" + ep
					newContainer := "/tvshows/jelly-ready/" + show + "/" + season + "/" + newEp
					for _, ef := range efiles {
						if ef["path"] == oldContainer {
							ef["path"] = newContainer
							body, _ := json.Marshal(ef)
							ureq, _ := http.NewRequest("PUT", fmt.Sprintf("%s/episodefile/%v", config.SonarrURL, ef["id"]), strings.NewReader(string(body)))
							ureq.Header.Set("X-Api-Key", config.SonarrAPIKey)
							ureq.Header.Set("Content-Type", "application/json")
							client.Do(ureq)
						}
					}
				}
				// trigger rescan
				rbody := fmt.Sprintf(`{"name":"RescanSeries","seriesId":%d}`, seriesID)
				rreq, _ := http.NewRequest("POST", config.SonarrURL+"/api/v3/command", strings.NewReader(rbody))
				rreq.Header.Set("X-Api-Key", config.SonarrAPIKey)
				rreq.Header.Set("Content-Type", "application/json")
				client.Do(rreq)
				break
			}
		}
	}
	// jellyfin refresh
	if config.JellyfinURL != "" && config.JellyfinAPIKey != "" {
		jreq, _ := http.NewRequest("POST", config.JellyfinURL+"/Library/Refresh?ApiKey="+config.JellyfinAPIKey, nil)
		client.Do(jreq)
	}
	return newPath
}

func notifyLibrary(path string) {
	if strings.Contains(path, "/mnt/tvshows/") {
		triggerSonarrRescan(path)
	} else if strings.Contains(path, "/mnt/movies/") {
		triggerRadarrRescan(path)
	}
	triggerJellyfinRefresh()
}

func triggerSonarrRescan(path string) {
	if config.SonarrURL == "" || config.SonarrAPIKey == "" {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("GET", config.SonarrURL+"/api/v3/series", nil)
	req.Header.Set("X-Api-Key", config.SonarrAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var series []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&series); err != nil {
		return
	}
	for _, ser := range series {
		seriesPath, _ := ser["path"].(string)
		if seriesPath != "" && strings.HasPrefix(path, seriesPath) {
			seriesID := int(ser["id"].(float64))
			cmdReq, _ := http.NewRequest("POST", config.SonarrURL+"/api/v3/command",
				strings.NewReader(fmt.Sprintf(`{"name":"RescanSeries","seriesId":%d}`, seriesID)))
			cmdReq.Header.Set("Content-Type", "application/json")
			cmdReq.Header.Set("X-Api-Key", config.SonarrAPIKey)
			client.Do(cmdReq)
			break
		}
	}
}

func triggerRadarrRescan(path string) {
	if config.RadarrURL == "" || config.RadarrAPIKey == "" {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("GET", config.RadarrURL+"/api/v3/movie", nil)
	req.Header.Set("X-Api-Key", config.RadarrAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var movies []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&movies); err != nil {
		return
	}
	for _, m := range movies {
		movieFile, _ := m["movieFile"].(map[string]interface{})
		if movieFile != nil {
			fullPath, _ := movieFile["path"].(string)
			if fullPath != "" && path == fullPath {
				movieID := int(m["id"].(float64))
				cmdReq, _ := http.NewRequest("POST", config.RadarrURL+"/api/v3/command",
					strings.NewReader(fmt.Sprintf(`{"name":"RescanMovie","movieId":%d}`, movieID)))
				cmdReq.Header.Set("Content-Type", "application/json")
				cmdReq.Header.Set("X-Api-Key", config.RadarrAPIKey)
				client.Do(cmdReq)
				break
			}
		}
	}
}

func triggerJellyfinRefresh() {
	if config.JellyfinURL == "" || config.JellyfinAPIKey == "" {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("POST", config.JellyfinURL+"/Library/Refresh?ApiKey="+config.JellyfinAPIKey, nil)
	client.Do(req)
}


func triggerSonarrMissingSearch(path string) {
	if config.SonarrURL == "" || config.SonarrAPIKey == "" {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("GET", config.SonarrURL+"/api/v3/series", nil)
	req.Header.Set("X-Api-Key", config.SonarrAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var series []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&series); err != nil {
		return
	}
	for _, ser := range series {
		seriesPath, _ := ser["path"].(string)
		if seriesPath != "" && strings.HasPrefix(path, seriesPath) {
			seriesID := int(ser["id"].(float64))
			cmdReq, _ := http.NewRequest("POST", config.SonarrURL+"/api/v3/command",
				strings.NewReader(fmt.Sprintf(`{"name":"MissingEpisodeSearch","seriesId":%d}`, seriesID)))
			cmdReq.Header.Set("Content-Type", "application/json")
			cmdReq.Header.Set("X-Api-Key", config.SonarrAPIKey)
			client.Do(cmdReq)
			break
		}
	}
}


func triggerRadarrMissingSearch(path string) {
	if config.RadarrURL == "" || config.RadarrAPIKey == "" {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("GET", config.RadarrURL+"/api/v3/movie", nil)
	req.Header.Set("X-Api-Key", config.RadarrAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var movies []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&movies); err != nil {
		return
	}
	for _, m := range movies {
		movieFile, _ := m["movieFile"].(map[string]interface{})
		if movieFile != nil {
			fp, _ := movieFile["path"].(string)
			if fp != "" && strings.HasPrefix(path, filepath.Dir(fp)) {
				movieID := int(m["id"].(float64))
				cmdReq, _ := http.NewRequest("POST", config.RadarrURL+"/api/v3/command",
					strings.NewReader(fmt.Sprintf(`{"name":"MoviesSearch","movieIds":[%d]}`, movieID)))
				cmdReq.Header.Set("Content-Type", "application/json")
				cmdReq.Header.Set("X-Api-Key", config.RadarrAPIKey)
				client.Do(cmdReq)
				break
			}
		}
		// also match by movie path prefix
		mp, _ := m["path"].(string)
		if mp != "" && strings.HasPrefix(path, mp) {
			movieID := int(m["id"].(float64))
			cmdReq, _ := http.NewRequest("POST", config.RadarrURL+"/api/v3/command",
				strings.NewReader(fmt.Sprintf(`{"name":"MoviesSearch","movieIds":[%d]}`, movieID)))
			cmdReq.Header.Set("Content-Type", "application/json")
			cmdReq.Header.Set("X-Api-Key", config.RadarrAPIKey)
			client.Do(cmdReq)
			break
		}
	}
}

func copyToRamdisk(src string) (string, error) {
	if err := os.MkdirAll(config.RamDiskPath, 0755); err != nil {
		return "", err
	}
	dst := filepath.Join(config.RamDiskPath, filepath.Base(src)+"."+uuid.New().String())
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	out, err := os.Create(dst)
	if err != nil {
		in.Close()
		return "", err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	in.Close()
	if copyErr != nil {
		os.Remove(dst)
		return "", copyErr
	}
	if closeErr != nil {
		os.Remove(dst)
		return "", closeErr
	}
	return dst, nil
}

func verifyOutput(output, input string) bool {
	// Check duration within 1%
	inDur, err1 := probeDuration(input)
	outDur, err2 := probeDuration(output)
	if err1 != nil || err2 != nil || inDur == 0 {
		return false
	}
	diff := (outDur - inDur) / inDur
	if diff < 0 {
		diff = -diff
	}
	if diff > 0.01 {
		return false
	}

	// Check video codec
	vCodec, err := probeVideoCodec(output)
	if err != nil || !strings.EqualFold(vCodec, "h264") {
		return false
	}

	// Check audio codec
	aCodec, err := probeAudioCodec(output)
	if err != nil || !strings.EqualFold(aCodec, "aac") {
		return false
	}

	return true
}

func probeDuration(path string) (float64, error) {
	// Prefer video stream duration (container duration can be wrong/truncated)
	cmd := exec.Command(ffprobePath(), "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	if err == nil {
		var d float64
		fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &d)
		if d > 0 {
			return d, nil
		}
	}
	cmd = exec.Command(ffprobePath(), "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err = cmd.Output()
	if err != nil {
		return 0, err
	}
	var d float64
	fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &d)
	return d, nil
}

func probeVideoCodec(path string) (string, error) {
	cmd := exec.Command(ffprobePath(), "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func probeAudioCodec(path string) (string, error) {
	cmd := exec.Command(ffprobePath(), "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func hasEnglishAudio(path string) bool {
	cmd := exec.Command(ffprobePath(), "-v", "error", "-select_streams", "a:m:language:eng", "-show_entries", "stream=index", "-of", "csv=p=0", path)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		in.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	in.Close()
	if copyErr != nil {
		os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		os.Remove(dst)
		return closeErr
	}
	return nil
}

func updateStatus(fileID, status string, outputSize int64, errStr string) {
	mu.Lock()
	defer mu.Unlock()
	if status == "done" {
		db.Exec("UPDATE files SET status=?, output_size=?, error='', updated_at=? WHERE id=?", status, outputSize, time.Now(), fileID)
	} else {
		db.Exec("UPDATE files SET status=?, output_size=?, error=?, updated_at=? WHERE id=?", status, outputSize, errStr, time.Now(), fileID)
	}
}
