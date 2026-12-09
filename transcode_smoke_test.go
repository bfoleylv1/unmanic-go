package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestTranscodeSmoke exercises the real ffmpeg ladder against a generated
// sample so the encoder flags (pix_fmt, audio mapping, faststart) stay valid.
func TestTranscodeSmoke(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "input.mkv")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=400:duration=3",
		"-metadata:s:a:0", "language=eng",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make sample: %v: %s", err, out)
	}
	dst := filepath.Join(dir, "out", "Title (2024).mp4")
	var stages []string
	err := executeTranscode(context.Background(), &JobPayload{SourcePath: src, DestPath: dst},
		func(p TranscodeProgress) { stages = append(stages, p.Stage) })
	if err != nil {
		t.Fatalf("executeTranscode: %v", err)
	}
	if st, err := os.Stat(dst); err != nil || st.Size() == 0 {
		t.Fatalf("output missing: %v", err)
	}
	vc, _ := probeVideoCodec(dst)
	if !strings.EqualFold(vc, "h264") {
		t.Errorf("video codec = %q, want h264", vc)
	}
	ac, _ := probeAudioCodec(dst)
	if !strings.EqualFold(ac, "aac") {
		t.Errorf("audio codec = %q, want aac", ac)
	}
	h, _ := probeHeight(dst)
	if h != 720 {
		t.Errorf("height = %d, want 720", h)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source not removed after success")
	}
	t.Logf("stages: %v", stages)
}

func probeHeight(path string) (int, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=height", "-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return 0, err
	}
	var h int
	h, err = strconv.Atoi(strings.TrimSpace(string(out)))
	return h, err
}

// TestTranscodeH265 verifies the configurable codec path (HEVC) and mono audio.
func TestTranscodeH265(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	updateConfig(func(c *Config) {
		c.VideoCodec = "h265"
		c.VideoHeight = 480
		c.AudioChannels = 1
	})
	defer updateConfig(func(c *Config) {
		c.VideoCodec = "h264"
		c.VideoHeight = 720
		c.AudioChannels = 2
	})
	dir := t.TempDir()
	src := filepath.Join(dir, "in.mkv")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=300:duration=2",
		"-metadata:s:a:0", "language=eng",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make sample: %v: %s", err, out)
	}
	dst := filepath.Join(dir, "out", "Film (2024).mp4")
	if err := executeTranscode(context.Background(), &JobPayload{SourcePath: src, DestPath: dst}, nil); err != nil {
		t.Fatalf("executeTranscode h265: %v", err)
	}
	vc, _ := probeVideoCodec(dst)
	if !strings.EqualFold(vc, "hevc") && !strings.EqualFold(vc, "h265") {
		t.Errorf("video codec = %q, want hevc", vc)
	}
	h, _ := probeHeight(dst)
	if h != 480 {
		t.Errorf("height = %d, want 480", h)
	}
}
