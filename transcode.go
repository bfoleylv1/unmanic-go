package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TranscodeProgress is streamed to the live-job dashboard while ffmpeg runs.
type TranscodeProgress struct {
	Stage   string
	Percent float64
	FPS     float64
	Speed   float64
	Bitrate string
	ETA     string
	Logs    []string
}

func ffmpegBin() string {
	return resolveBin(cfg().FFmpegPath, "ffmpeg")
}

func ffprobeBin() string {
	return resolveBin(cfg().FFprobePath, "ffprobe")
}

// resolveBin honours a configured binary path but falls back to PATH when it
// is missing, so moving the service or installing ffmpeg system-wide does not
// break every transcode with "no such file or directory".
func resolveBin(configured, fallback string) string {
	if configured == "" {
		return fallback
	}
	if _, err := os.Stat(configured); err == nil {
		return configured
	}
	if p, err := exec.LookPath(fallback); err == nil {
		return p
	}
	return configured
}

func probeDuration(path string) (float64, error) {
	cmd := exec.Command(ffprobeBin(), "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	if err == nil {
		var d float64
		fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &d)
		if d > 0 {
			return d, nil
		}
	}
	cmd = exec.Command(ffprobeBin(), "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err = cmd.Output()
	if err != nil {
		return 0, err
	}
	var d float64
	fmt.Sscanf(strings.TrimSpace(string(out)), "%f", &d)
	return d, nil
}

func probeVideoCodec(path string) (string, error) {
	cmd := exec.Command(ffprobeBin(), "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func probeAudioCodec(path string) (string, error) {
	cmd := exec.Command(ffprobeBin(), "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1", path)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func hasEnglishAudio(path string) bool {
	cmd := exec.Command(ffprobeBin(), "-v", "error", "-select_streams", "a:m:language:eng",
		"-show_entries", "stream=index", "-of", "csv=p=0", path)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// executeTranscode runs the full encode -> repair -> h265 -> copy fallback
// ladder, verifies the result, atomically renames it into place and removes
// the staging source only after verification passes.
func executeTranscode(ctx context.Context, p *JobPayload, onProgress func(TranscodeProgress)) error {
	report := func(pr TranscodeProgress) {
		if onProgress != nil {
			onProgress(pr)
		}
	}

	src, err := findVideoFile(p.SourcePath)
	if err != nil {
		return err
	}
	if src != p.SourcePath {
		p.SourcePath = src
	}

	duration, err := probeDuration(src)
	if err != nil || duration <= 0 {
		return fmt.Errorf("invalid input (ffprobe): %v", err)
	}
	report(TranscodeProgress{Stage: "probing"})

	if cfg().PreferEnglishAudio && !hasEnglishAudio(src) {
		return errors.New("no English audio track")
	}

	if err := os.MkdirAll(filepath.Dir(p.DestPath), 0755); err != nil {
		return err
	}
	tmp := p.DestPath + ".tmp.mp4"
	os.Remove(tmp)
	defer os.Remove(tmp)

	// Prefer the English audio track when the config asks for it and one
	// exists; otherwise take the first track. Using a language selector with
	// no matching stream would silently produce an audio-less file.
	audioMap := "0:a:0?"
	if cfg().PreferEnglishAudio && hasEnglishAudio(src) {
		audioMap = "0:a:m:language:eng?"
	}
	height := cfg().VideoHeight
	if height <= 0 {
		height = 720
	}
	crf := cfg().VideoCRF
	if crf < 0 || crf > 51 {
		crf = 23
	}
	preset := cfg().VideoPreset
	if preset == "" {
		preset = "fast"
	}
	bitrate := cfg().AudioBitrate
	if bitrate == "" {
		bitrate = "192k"
	}
	boost := cfg().VolumeBoost
	if boost <= 0 {
		boost = 1.0
	}
	audioFilter := fmt.Sprintf("volume=%.2f,alimiter=limit=0.95", boost)

	run := func(in, out, codec, encPreset string, encCRF int, extra ...string) error {
		args := []string{
			"-hide_banner", "-y", "-err_detect", "ignore_err",
			"-i", in,
			"-map", "0:v:0",
			"-c:v", codec,
			"-preset", encPreset,
			"-crf", strconv.Itoa(encCRF),
			"-vf", fmt.Sprintf("scale=-2:%d:flags=lanczos", height),
			"-pix_fmt", "yuv420p",
			"-map", audioMap,
			"-c:a", "aac", "-b:a", bitrate,
			"-af", audioFilter,
			"-ac", "2", "-sn", "-dn",
			"-movflags", "+faststart",
			"-progress", "pipe:1", "-nostats",
			"-f", "mp4", out,
		}
		args = append(args, extra...)
		return runFFmpegProgress(ctx, report, duration, args...)
	}

	err = run(src, tmp, "libx264", preset, crf)
	if err != nil {
		report(TranscodeProgress{Stage: "repairing"})
		repaired := src + ".unmanic.repair.mkv"
		defer os.Remove(repaired)
		if rerr := runRemux(ctx, src, repaired); rerr == nil {
			err = run(repaired, tmp, "libx264", preset, crf)
		}
	}
	if err != nil {
		// Retry H.264 with the fastest preset and a higher CRF instead of
		// switching codecs: the library contract is H.264/AAC MP4.
		report(TranscodeProgress{Stage: "encoding (retry)"})
		os.Remove(tmp)
		retryCRF := crf + 6
		if retryCRF > 51 {
			retryCRF = 51
		}
		err = run(src, tmp, "libx264", "ultrafast", retryCRF)
	}
	if err != nil {
		report(TranscodeProgress{Stage: "copy fallback"})
		os.Remove(tmp)
		err = runFFmpegProgress(ctx, report, duration, "-hide_banner", "-y", "-err_detect", "ignore_err",
			"-i", src, "-map", "0:v:0", "-map", audioMap,
			"-c", "copy", "-movflags", "+faststart", "-f", "mp4", tmp)
	}
	if err != nil {
		return err
	}

	report(TranscodeProgress{Stage: "verifying"})
	if verr := verifyOutput(tmp, src); verr != nil {
		os.Remove(tmp)
		return verr
	}
	if st, err := os.Stat(tmp); err != nil || st.Size() == 0 {
		os.Remove(tmp)
		return errors.New("empty transcode output")
	}

	if err := os.Rename(tmp, p.DestPath); err != nil {
		return fmt.Errorf("atomic move: %w", err)
	}
	if err := os.Remove(src); err != nil && !os.IsNotExist(err) {
		log.Printf("transcode: could not remove source %s: %v", src, err)
	}
	pruneEmptyDirs(filepath.Dir(src))
	report(TranscodeProgress{Stage: "done", Percent: 100})
	return nil
}

// runFFmpegProgress executes ffmpeg with -progress pipe:1 and parses the
// key=value stream so the UI can show percent/fps/speed/bitrate live.
func runFFmpegProgress(ctx context.Context, report func(TranscodeProgress), duration float64, args ...string) error {
	cmd := exec.CommandContext(ctx, ffmpegBin(), args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	tail := newTailWriter(30)
	cmd.Stderr = tail

	if err := cmd.Start(); err != nil {
		return err
	}

	var speed float64
	var fps float64
	var bitrate string
	var outSec float64
	var pct float64

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch key {
		case "fps":
			fps, _ = strconv.ParseFloat(val, 64)
		case "speed":
			v := strings.TrimSuffix(strings.TrimSpace(val), "x")
			speed, _ = strconv.ParseFloat(v, 64)
		case "bitrate":
			bitrate = val
		case "out_time_ms":
			ms, _ := strconv.ParseFloat(val, 64)
			if ms > 0 {
				outSec = ms / 1e6
			}
		case "out_time_us":
			us, _ := strconv.ParseFloat(val, 64)
			if us > 0 {
				outSec = us / 1e6
			}
		case "progress":
			if duration > 0 {
				pct = outSec / duration * 100
				if pct > 100 {
					pct = 100
				}
			}
			eta := ""
			if speed > 0 && duration > 0 {
				remain := duration - outSec
				if remain > 0 {
					eta = (time.Duration(remain/speed) * time.Second).Round(time.Second).String()
				}
			}
			report(TranscodeProgress{
				Stage:   "encoding",
				Percent: pct,
				FPS:     fps,
				Speed:   speed,
				Bitrate: bitrate,
				ETA:     eta,
				Logs:    tail.Snapshot(),
			})
		}
	}

	if err := cmd.Wait(); err != nil {
		logs := tail.Snapshot()
		tailLog := ""
		if len(logs) > 0 {
			start := 0
			if len(logs) > 5 {
				start = len(logs) - 5
			}
			tailLog = strings.Join(logs[start:], " | ")
		}
		return fmt.Errorf("ffmpeg: %w: %s", err, tailLog)
	}
	return nil
}

func runRemux(ctx context.Context, in, out string) error {
	cmd := exec.CommandContext(ctx, ffmpegBin(), "-hide_banner", "-y", "-err_detect", "ignore_err",
		"-i", in, "-c", "copy", "-f", "matroska", out)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return err
	}
	st, err := os.Stat(out)
	if err != nil || st.Size() == 0 {
		return errors.New("empty remux")
	}
	return nil
}

func verifyOutput(output, input string) error {
	inDur, err := probeDuration(input)
	if err != nil || inDur == 0 {
		return fmt.Errorf("verify: input duration: %v", err)
	}
	outDur, err := probeDuration(output)
	if err != nil || outDur == 0 {
		return fmt.Errorf("verify: output duration: %v", err)
	}
	diff := (outDur - inDur) / inDur
	if diff < 0 {
		diff = -diff
	}
	if diff > 0.02 {
		return fmt.Errorf("verify: duration mismatch (%.1fs vs %.1fs)", outDur, inDur)
	}
	vCodec, err := probeVideoCodec(output)
	if err != nil || !(strings.EqualFold(vCodec, "h264") || strings.EqualFold(vCodec, "hevc") || strings.EqualFold(vCodec, "h265")) {
		return fmt.Errorf("verify: unexpected video codec %q", vCodec)
	}
	aCodec, err := probeAudioCodec(output)
	if err != nil || !strings.EqualFold(aCodec, "aac") {
		return fmt.Errorf("verify: unexpected audio codec %q", aCodec)
	}
	return nil
}

// ---------- live job tracking ----------

type LiveJob struct {
	ID        int64
	WantedID  int64
	MediaType string
	Node      string
	Title     string
	Episode   string
	Source    string
	Dest      string
	Stage     string
	Percent   float64
	FPS       float64
	Speed     float64
	Bitrate   string
	ETA       string
	StartedAt time.Time
	Logs      []string
	Remote    bool

	cancel context.CancelFunc
}

var (
	liveMu   sync.Mutex
	liveJobs = map[int64]*LiveJob{}
)

func liveSet(j *LiveJob) {
	liveMu.Lock()
	defer liveMu.Unlock()
	if old, ok := liveJobs[j.ID]; ok && j.StartedAt.IsZero() {
		j.StartedAt = old.StartedAt
	}
	if j.StartedAt.IsZero() {
		j.StartedAt = time.Now()
	}
	liveJobs[j.ID] = j
}

func liveUpdate(id int64, fn func(*LiveJob)) *LiveJob {
	liveMu.Lock()
	defer liveMu.Unlock()
	j, ok := liveJobs[id]
	if !ok {
		return nil
	}
	fn(j)
	return j
}

func liveGet(id int64) *LiveJob {
	liveMu.Lock()
	defer liveMu.Unlock()
	j, ok := liveJobs[id]
	if !ok {
		return nil
	}
	return copyLiveJob(j)
}

func liveRemove(id int64) {
	liveMu.Lock()
	defer liveMu.Unlock()
	delete(liveJobs, id)
}

// copyLiveJob returns a snapshot so renderers never read fields that a
// running transcode goroutine is mutating.
func copyLiveJob(j *LiveJob) *LiveJob {
	cp := *j
	if j.Logs != nil {
		cp.Logs = append([]string(nil), j.Logs...)
	}
	return &cp
}

func liveSnapshot() []*LiveJob {
	liveMu.Lock()
	defer liveMu.Unlock()
	out := make([]*LiveJob, 0, len(liveJobs))
	for _, j := range liveJobs {
		out = append(out, copyLiveJob(j))
	}
	return out
}

func liveCount() int {
	liveMu.Lock()
	defer liveMu.Unlock()
	return len(liveJobs)
}

// JobPayload is the unit of work exchanged with worker nodes.
type JobPayload struct {
	ID         int64  `json:"id"`
	WantedID   int64  `json:"wanted_id"`
	MediaType  string `json:"media_type"`
	Title      string `json:"title"`
	Episode    string `json:"episode"`
	SourcePath string `json:"source_path"`
	DestPath   string `json:"dest_path"`
	WorkerNode string `json:"worker_node"`
}
