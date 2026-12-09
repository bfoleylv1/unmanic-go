package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func filepathFromSlash(p string) string {
	return filepath.FromSlash(p)
}

// sanitizeName makes a title safe for use as a filesystem path component.
func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\n', '\r', '\t':
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	out = strings.TrimRight(out, ". ")
	if out == "" {
		out = "Unknown"
	}
	return out
}

// libraryRoot returns the active destination root for a media type.
func libraryRoot(mediaType string) string {
	if p := defaultLibraryPath(cfg().Libraries, normalizeMediaType(mediaType)); p != "" {
		return p
	}
	if isTV(mediaType) {
		return cfg().TVDir
	}
	return cfg().MoviesDir
}

// computeDest renders the canonical library path for a wanted item.
func computeDest(w *WantedItem) string {
	tmpl := cfg().MoviePathTemplate
	root := libraryRoot(w.MediaType)
	if isTV(w.MediaType) {
		tmpl = cfg().TVPathTemplate
	}
	rel := renderPathTemplate(tmpl, w)
	rel = strings.TrimSuffix(rel, ".mp4")
	if rel == "" || rel == "Unknown" {
		name := sanitizeName(w.Title)
		if w.Year > 0 {
			name = fmt.Sprintf("%s (%d)", name, w.Year)
		}
		rel = name
	}
	return filepath.Join(root, rel+".mp4")
}

var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".wmv": true,
	".flv": true, ".webm": true, ".m4v": true, ".mpg": true, ".mpeg": true,
	".ts": true, ".vob": true, ".m2ts": true, ".divx": true, ".ogm": true,
}

func isVideoExt(ext string) bool {
	return videoExts[strings.ToLower(ext)]
}

// findVideoFile accepts either a file or a directory (SABnzbd stores completed
// downloads as a folder) and returns the largest video file inside.
func findVideoFile(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		if !isVideoExt(filepath.Ext(path)) {
			return "", errors.New("not a video file: " + filepath.Base(path))
		}
		return path, nil
	}

	var best string
	var bestSize int64
	err = filepath.Walk(path, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !isVideoExt(filepath.Ext(p)) {
			return nil
		}
		if info.Size() > bestSize {
			best = p
			bestSize = info.Size()
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if best == "" {
		return "", errors.New("no video file found under " + path)
	}
	return best, nil
}

// pruneEmptyDirs removes empty staging folders after a successful move. It is
// deliberately bounded and never touches anything outside the staging root.
func pruneEmptyDirs(dir string) {
	stop := filepath.Clean(cfg().StagingDir)
	if stop == "" {
		return
	}
	dir = filepath.Clean(dir)
	for i := 0; i < 8; i++ {
		if dir == stop || dir == "/" || dir == "." || dir == "" {
			return
		}
		if !strings.HasPrefix(dir+string(os.PathSeparator), stop+string(os.PathSeparator)) {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
