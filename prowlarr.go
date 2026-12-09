package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	ptn "github.com/razsteinmetz/go-ptn"
	"golift.io/starr"
	"golift.io/starr/prowlarr"
)

var errNoRelease = errors.New("no acceptable release found")

func prowlarrClient() *prowlarr.Prowlarr {
	return prowlarr.New(starr.New(cfg().ProwlarrAPIKey, cfg().ProwlarrURL, 30*time.Second))
}

func searchCategories(mediaType string) []int64 {
	if isTV(mediaType) {
		return []int64{5000}
	}
	return []int64{2000}
}

func buildQueries(w *WantedItem) []string {
	title := strings.TrimSpace(w.Title)
	if isTV(w.MediaType) {
		return []string{
			fmt.Sprintf("%s S%02dE%02d", title, w.Season, w.Episode),
			fmt.Sprintf("%s %dx%02d", title, w.Season, w.Episode),
		}
	}
	if w.Year > 0 {
		return []string{fmt.Sprintf("%s %d", title, w.Year), title}
	}
	return []string{title}
}

// releaseCandidate is one Prowlarr result plus our evaluation of it.
type releaseCandidate struct {
	GUID        string           `json:"guid"`
	Title       string           `json:"title"`
	Indexer     string           `json:"indexer"`
	IndexerID   int64            `json:"indexer_id"`
	Size        int64            `json:"size"`
	AgeMinutes  float64          `json:"age_minutes"`
	Protocol    string           `json:"protocol"`
	DownloadURL string           `json:"download_url"`
	InfoHash    string           `json:"info_hash"`
	Score       int              `json:"score"`
	Reject      string           `json:"reject"`
	Parsed      *ptn.TorrentInfo `json:"parsed,omitempty"`
}

// searchCandidates queries Prowlarr (ID-friendly text queries first) and
// evaluates every result. Accepted candidates are sorted best-first.
func searchCandidates(ctx context.Context, w *WantedItem) ([]*releaseCandidate, error) {
	client := prowlarrClient()
	categories := searchCategories(w.MediaType)
	seen := map[string]bool{}
	var raw []*prowlarr.Search
	for _, q := range buildQueries(w) {
		res, err := client.SearchContext(ctx, prowlarr.SearchInput{
			Query:      q,
			Categories: categories,
			Limit:      100,
		})
		if err != nil {
			log.Printf("prowlarr: search %q failed: %v", q, err)
		} else {
			for _, r := range res {
				if r.GUID == "" || seen[r.GUID] {
					continue
				}
				seen[r.GUID] = true
				raw = append(raw, r)
			}
		}
		if cfg().RateLimitSec > 0 {
			time.Sleep(time.Duration(cfg().RateLimitSec) * time.Second)
		}
	}

	grabbed := grabbedGUIDs()
	out := make([]*releaseCandidate, 0, len(raw))
	for _, r := range raw {
		c := &releaseCandidate{
			GUID:        r.GUID,
			Title:       r.Title,
			Indexer:     r.Indexer,
			IndexerID:   r.IndexerID,
			Size:        r.Size,
			AgeMinutes:  r.AgeMinutes,
			Protocol:    string(r.Protocol),
			DownloadURL: r.DownloadURL,
			InfoHash:    r.InfoHash,
		}
		c.Score, c.Reject, c.Parsed = evaluateRelease(w, r, grabbed)
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		// accepted first, then by score, then smaller size
		if (a.Reject == "") != (b.Reject == "") {
			return a.Reject == ""
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.Size < b.Size
	})
	return out, nil
}

func pickBest(cands []*releaseCandidate) *releaseCandidate {
	for _, c := range cands {
		if c.Reject == "" {
			return c
		}
	}
	return nil
}

// evaluateRelease scores a release for the wanted item. A non-empty reject
// string means the release must not be grabbed.
func evaluateRelease(w *WantedItem, r *prowlarr.Search, grabbed map[string]bool) (score int, reject string, parsed *ptn.TorrentInfo) {
	if grabbed[r.GUID] {
		return 0, "already grabbed", nil
	}
	if r.Protocol != "" && r.Protocol != starr.ProtocolUsenet {
		return 0, "not usenet", nil
	}
	if r.DownloadURL == "" {
		return 0, "no download URL", nil
	}

	maxGB := cfg().MaxReleaseGB
	if isTV(w.MediaType) {
		maxGB = cfg().MaxEpisodeGB
	}
	if maxGB > 0 && float64(r.Size) > maxGB*1e9 {
		return 0, fmt.Sprintf("too large (%.1f GB)", float64(r.Size)/1e9), nil
	}
	if r.Size > 0 && r.Size < 50<<20 {
		return 0, "suspiciously small", nil
	}

	lower := " " + normalizeReleaseText(r.Title) + " "
	for _, bad := range blockedTags() {
		if bad == "" {
			continue
		}
		if strings.Contains(lower, " "+strings.ToLower(bad)+" ") {
			return 0, "blocked tag: " + bad, nil
		}
	}
	if strings.Contains(lower, " sample ") || strings.HasPrefix(strings.TrimSpace(lower), " sample") {
		return 0, "sample", nil
	}

	info, err := ptn.Parse(r.Title)
	if err != nil {
		info = nil
	}

	if isTV(w.MediaType) {
		if w.Season > 0 && w.Episode > 0 {
			matches := false
			if info != nil {
				if info.Season > 0 || info.Episode > 0 {
					matches = info.Season == w.Season && info.Episode == w.Episode
				}
			}
			if info == nil || (info.Season == 0 && info.Episode == 0) {
				matches = matchesEpisode(r.Title, w.Season, w.Episode)
			}
			if !matches {
				return 0, "wrong season/episode", info
			}
		}
	} else {
		if !titleMatches(w.Title, r.Title) {
			return 0, "title mismatch", info
		}
		if w.Year > 0 && info != nil && info.Year > 0 {
			if diff := info.Year - w.Year; diff > 1 || diff < -1 {
				return 0, fmt.Sprintf("year mismatch (%d)", info.Year), info
			}
		}
	}

	score = 10
	score += resolutionScore(lower)
	score += sourceScore(lower)
	score += codecScore(lower)
	if strings.Contains(lower, " proper ") || strings.Contains(lower, " repack ") {
		score += 3
	}
	if strings.Contains(lower, " extended ") || strings.Contains(lower, " directors cut ") {
		score++
	}
	if r.Size > 10<<30 {
		score -= 5
	}
	if cfg().RequireEnglish && !hasEnglishTag(lower) {
		// Not fatal: many releases rely on the "English" scene default. Keep
		// the release but rank it below tagged English releases.
		score -= 4
	}
	return score, "", info
}

func blockedTags() []string {
	if len(cfg().BlockedTags) > 0 {
		return cfg().BlockedTags
	}
	return []string{"CAM", "HDCAM", "TS", "HDTS", "TC", "TELESYNC", "SCR", "SCREENER", "DVDSCR", "HC", "HARDCODED", "KORSUB", "PASSWORDED", "NUKED"}
}

func normalizeReleaseText(s string) string {
	r := strings.NewReplacer(".", " ", "_", " ", "-", " ", "[", " ", "]", " ", "(", " ", ")", " ", "{", " ", "}", " ")
	return strings.Join(strings.Fields(r.Replace(strings.ToLower(s))), " ")
}

func resolutionScore(lower string) int {
	switch {
	case strings.Contains(lower, " 2160p ") || strings.Contains(lower, " 4k "):
		return 12
	case strings.Contains(lower, " 1080p "):
		return 30
	case strings.Contains(lower, " 720p "):
		return 22
	case strings.Contains(lower, " 576p ") || strings.Contains(lower, " 480p "):
		return 6
	}
	return 0
}

func sourceScore(lower string) int {
	switch {
	case strings.Contains(lower, " web dl ") || strings.Contains(lower, " webdl "):
		return 18
	case strings.Contains(lower, " bluray ") || strings.Contains(lower, " blu ray ") || strings.Contains(lower, " bdrip ") || strings.Contains(lower, " brrip "):
		return 16
	case strings.Contains(lower, " webrip ") || strings.Contains(lower, " web rip "):
		return 12
	case strings.Contains(lower, " hdtv "):
		return 8
	case strings.Contains(lower, " dvdrip ") || strings.Contains(lower, " dvd "):
		return 5
	}
	return 0
}

func codecScore(lower string) int {
	switch {
	case strings.Contains(lower, " x264 "):
		return 5
	case strings.Contains(lower, " x265 ") || strings.Contains(lower, " hevc ") || strings.Contains(lower, " h 265 "):
		return 4
	}
	return 0
}

func hasEnglishTag(lower string) bool {
	for _, tag := range []string{" english ", " eng ", " en ", " dual ", " multi "} {
		if strings.Contains(lower, tag) {
			return true
		}
	}
	return false
}

var stopWords = map[string]bool{
	"the": true, "and": true, "of": true, "a": true, "an": true,
	"to": true, "in": true, "on": true, "for": true, "part": true,
}

func titleMatches(want, release string) bool {
	r := " " + normalizeReleaseText(release) + " "
	for _, word := range strings.Fields(normalizeReleaseText(want)) {
		if len(word) < 3 || stopWords[word] {
			continue
		}
		if !strings.Contains(r, " "+word+" ") && !strings.Contains(r, word) {
			return false
		}
	}
	return true
}

func matchesEpisode(title string, season, episode int) bool {
	lower := normalizeReleaseText(title)
	needles := []string{
		fmt.Sprintf("s%02de%02d", season, episode),
		fmt.Sprintf("s%de%d", season, episode),
		fmt.Sprintf(" %dx%02d ", season, episode),
		fmt.Sprintf(" %d %02d ", season, episode),
	}
	padded := " " + lower + " "
	for _, n := range needles {
		if strings.Contains(padded, n) {
			return true
		}
	}
	return false
}

// grabWanted runs a search and sends the best release to SABnzbd.
func grabWanted(ctx context.Context, w *WantedItem) error {
	cands, err := searchCandidates(ctx, w)
	if err != nil {
		return err
	}
	best := pickBest(cands)
	if best == nil {
		return errNoRelease
	}
	return grabCandidate(ctx, w, best)
}

func grabCandidate(ctx context.Context, w *WantedItem, c *releaseCandidate) error {
	category := cfg().SabnzbdMoviesCategory
	if isTV(w.MediaType) {
		category = cfg().SabnzbdTVCategory
	}
	sab := newSab()
	nzo, err := sab.AddURL(ctx, c.DownloadURL, category, c.Title)
	if err != nil {
		return err
	}
	err = insertGrab(&Grab{
		GUID:         c.GUID,
		WantedID:     w.ID,
		IndexerID:    c.IndexerID,
		Indexer:      c.Indexer,
		ReleaseTitle: c.Title,
		SabNzoID:     nzo,
		SizeBytes:    c.Size,
		Status:       "sent",
	})
	if err != nil {
		return err
	}
	if err := updateWantedStatus(w.ID, "grabbed"); err != nil {
		return err
	}
	addActivity("grab", "info", fmt.Sprintf("Grabbed %s — %s (%s)", wantedLabel(w), c.Title, c.Indexer), w.ID)
	log.Printf("grab: %s -> %s [%s]", wantedLabel(w), c.Title, nzo)
	return nil
}

// grabByGUID re-searches and grabs a specific release chosen in the picker.
func grabByGUID(ctx context.Context, w *WantedItem, guid string) error {
	cands, err := searchCandidates(ctx, w)
	if err != nil {
		return err
	}
	for _, c := range cands {
		if c.GUID == guid {
			if c.Reject != "" && c.Reject != "already grabbed" {
				return fmt.Errorf("release rejected: %s", c.Reject)
			}
			return grabCandidate(ctx, w, c)
		}
	}
	return errors.New("release no longer available")
}

func wantedLabel(w *WantedItem) string {
	if isTV(w.MediaType) {
		return fmt.Sprintf("%s S%02dE%02d", w.Title, w.Season, w.Episode)
	}
	if w.Year > 0 {
		return fmt.Sprintf("%s (%d)", w.Title, w.Year)
	}
	return w.Title
}

func sizeLabel(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
