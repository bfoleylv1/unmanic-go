package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---------- Seerr client ----------

type seerrClient struct {
	base string
	key  string
	http *http.Client
}

func newSeerr() *seerrClient {
	return &seerrClient{
		base: strings.TrimRight(cfg().SeerrURL, "/"),
		key:  cfg().SeerrAPIKey,
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

func (s *seerrClient) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, s.base+path, rdr)
		if err != nil {
			return err
		}
		req.Header.Set("X-Api-Key", s.key)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := s.http.Do(req)
		if err != nil {
			return err
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			lastErr = fmt.Errorf("seerr: rate limited")
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			if body != nil {
				b, _ := json.Marshal(body)
				rdr = bytes.NewReader(b)
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("seerr %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("seerr decode %s: %w", path, err)
			}
		}
		return nil
	}
	return lastErr
}

type seerrRequest struct {
	ID      int64            `json:"id"`
	Status  int              `json:"status"`
	Media   seerrMedia       `json:"media"`
	Seasons []seerrReqSeason `json:"seasons"`
}

type seerrMedia struct {
	ID        int64  `json:"id"`
	MediaType string `json:"mediaType"`
	TmdbID    int64  `json:"tmdbId"`
	TvdbID    int64  `json:"tvdbId"`
	ImdbID    string `json:"imdbId"`
	Status    int    `json:"status"`
}

type seerrReqSeason struct {
	SeasonNumber int `json:"seasonNumber"`
	Status       int `json:"status"`
}

type seerrMovie struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	ReleaseDate string `json:"releaseDate"`
	TmdbID      int64  `json:"tmdbId"`
}

type seerrTV struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	FirstAirDate string `json:"firstAirDate"`
	TvdbID       int64  `json:"tvdbId"`
	Seasons      []struct {
		SeasonNumber int `json:"seasonNumber"`
		EpisodeCount int `json:"episodeCount"`
	} `json:"seasons"`
}

type seerrSeason struct {
	Episodes []struct {
		EpisodeNumber int    `json:"episodeNumber"`
		Name          string `json:"name"`
		AirDate       string `json:"airDate"`
	} `json:"episodes"`
}

func (s *seerrClient) Status(ctx context.Context) error {
	var out map[string]any
	return s.do(ctx, http.MethodGet, "/api/v1/status", nil, &out)
}

func (s *seerrClient) Requests(ctx context.Context) ([]seerrRequest, error) {
	var all []seerrRequest
	for skip := 0; skip < 2000; skip += 100 {
		var page []seerrRequest
		err := s.do(ctx, http.MethodGet,
			fmt.Sprintf("/api/v1/request?filter=approved&take=100&skip=%d", skip), nil, &page)
		if err != nil {
			if skip == 0 {
				return nil, err
			}
			break
		}
		all = append(all, page...)
		if len(page) < 100 {
			break
		}
	}
	return all, nil
}

func (s *seerrClient) Movie(ctx context.Context, id int64) (*seerrMovie, error) {
	var out seerrMovie
	err := s.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/movie/%d", id), nil, &out)
	return &out, err
}

func (s *seerrClient) TV(ctx context.Context, id int64) (*seerrTV, error) {
	var out seerrTV
	err := s.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/tv/%d", id), nil, &out)
	return &out, err
}

func (s *seerrClient) Season(ctx context.Context, id int64, season int) (*seerrSeason, error) {
	var out seerrSeason
	err := s.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/tv/%d/season/%d", id, season), nil, &out)
	return &out, err
}

func (s *seerrClient) RunJellyfinScan(ctx context.Context) error {
	job := cfg().SeerrJellyfinJob
	if job == "" {
		return nil
	}
	return s.do(ctx, http.MethodPost, "/api/v1/settings/jobs/"+job+"/run", nil, nil)
}

// ---------- ingestion ----------

func yearFromDate(date string) int {
	if len(date) >= 4 {
		if y, err := strconv.Atoi(date[:4]); err == nil {
			return y
		}
	}
	return 0
}

func airDateAllowed(date string) bool {
	if date == "" {
		return true
	}
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		return true
	}
	return !d.After(time.Now())
}

// ingestSeerrRequest expands one Seerr request into episode rows (TV) or a
// single row (movies). Duplicates are ignored by the unique index.
func (s *seerrClient) ingestRequest(ctx context.Context, req seerrRequest) (int, error) {
	switch normalizeMediaType(req.Media.MediaType) {
	case "movie":
		if wantedExists("movie", req.Media.TmdbID, 0, 0) {
			return 0, nil
		}
		m, err := s.Movie(ctx, req.Media.TmdbID)
		if err != nil {
			return 0, err
		}
		ok, err := insertWanted(&WantedItem{
			SeerrRequestID: req.ID,
			MediaType:      "movie",
			TmdbID:         req.Media.TmdbID,
			TvdbID:         req.Media.TvdbID,
			ImdbID:         req.Media.ImdbID,
			Title:          m.Title,
			Year:           yearFromDate(m.ReleaseDate),
		})
		if err != nil {
			return 0, err
		}
		if ok {
			addActivity("request", "info", fmt.Sprintf("Seerr request: movie %q (%d)", m.Title, yearFromDate(m.ReleaseDate)), 0)
			return 1, nil
		}
		return 0, nil

	case "tv":
		tv, err := s.TV(ctx, req.Media.TmdbID)
		if err != nil {
			return 0, err
		}
		seasonNums := make([]int, 0)
		for _, rs := range req.Seasons {
			if rs.SeasonNumber > 0 {
				seasonNums = append(seasonNums, rs.SeasonNumber)
			}
		}
		expected := map[int]int{}
		for _, sd := range tv.Seasons {
			if sd.SeasonNumber > 0 && sd.EpisodeCount > 0 {
				expected[sd.SeasonNumber] = sd.EpisodeCount
			}
		}
		if len(seasonNums) == 0 {
			for sn := range expected {
				seasonNums = append(seasonNums, sn)
			}
		}
		inserted := 0
		for _, sn := range seasonNums {
			// Skip seasons we have already fully stored: avoids one TMDB call
			// per season on every 10-minute poll for a completed series.
			if n := expected[sn]; n > 0 && countWantedSeason(req.Media.TmdbID, sn) >= n {
				continue
			}
			season, err := s.Season(ctx, req.Media.TmdbID, sn)
			if err != nil {
				log.Printf("seerr: season %d of %q: %v", sn, tv.Name, err)
				continue
			}
			for _, ep := range season.Episodes {
				if !airDateAllowed(ep.AirDate) {
					continue
				}
				ok, err := insertWanted(&WantedItem{
					SeerrRequestID: req.ID,
					MediaType:      "tv",
					TmdbID:         req.Media.TmdbID,
					TvdbID:         req.Media.TvdbID,
					ImdbID:         req.Media.ImdbID,
					Title:          tv.Name,
					Year:           yearFromDate(tv.FirstAirDate),
					Season:         sn,
					Episode:        ep.EpisodeNumber,
					EpisodeTitle:   ep.Name,
					AirDate:        ep.AirDate,
				})
				if err != nil {
					return inserted, err
				}
				if ok {
					inserted++
				}
			}
		}
		if inserted > 0 {
			addActivity("request", "info", fmt.Sprintf("Seerr request: %s — %d episode(s) queued", tv.Name, inserted), 0)
		}
		return inserted, nil
	}
	return 0, fmt.Errorf("unsupported media type %q", req.Media.MediaType)
}

// ingestWebhook parses a Seerr webhook payload tolerantly across Overseerr /
// Jellyseerr field-casing variants, then reuses ingestRequest.
func ingestWebhook(ctx context.Context, body []byte) (int, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return 0, err
	}
	nt := strings.ToLower(rawStr(m, "notification_type", "notificationType", "event"))
	if nt != "" && !strings.Contains(nt, "approved") && !strings.Contains(nt, "available") {
		return 0, nil // ignore pending/declined etc.
	}
	media := rawMap(m, "media")
	request := rawMap(m, "request")
	mediaType := normalizeMediaType(rawStr(media, "media_type", "mediaType", "type"))
	if mediaType == "" {
		mediaType = normalizeMediaType(rawStr(m, "media_type", "mediaType"))
	}
	req := seerrRequest{
		ID: rawInt(request, "request_id", "requestId", "id"),
		Media: seerrMedia{
			MediaType: mediaType,
			TmdbID:    rawInt(media, "tmdbId", "tmdbid", "tmdb_id", "tmdb"),
			TvdbID:    rawInt(media, "tvdbId", "tvdbid", "tvdb_id", "tvdb"),
			ImdbID:    rawStr(media, "imdbId", "imdbid", "imdb_id", "imdb"),
		},
	}
	if req.Media.TmdbID == 0 {
		req.Media.TmdbID = rawInt(m, "tmdbId", "tmdbid", "tmdb_id")
	}
	for _, sn := range webhookSeasons(request, m) {
		req.Seasons = append(req.Seasons, seerrReqSeason{SeasonNumber: sn})
	}
	if mediaType == "" {
		return 0, fmt.Errorf("webhook: missing media type")
	}
	return newSeerr().ingestRequest(ctx, req)
}

var digitRe = regexp.MustCompile(`\d+`)

// webhookSeasons extracts requested season numbers from request.seasons
// (numbers or objects) or from the webhook `extra` season list.
func webhookSeasons(request, root map[string]json.RawMessage) []int {
	seen := map[int]bool{}
	var out []int
	add := func(n int) {
		if n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, raw := range rawSlice(request, "seasons", "season") {
		var n int
		if json.Unmarshal(raw, &n) == nil {
			add(n)
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil {
			add(int(rawInt(obj, "seasonNumber", "season_number", "season")))
		}
	}
	for _, raw := range rawSlice(root, "extra") {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			continue
		}
		name := strings.ToLower(rawStr(obj, "name", "key"))
		if strings.Contains(name, "season") {
			for _, d := range digitRe.FindAllString(rawStr(obj, "value"), -1) {
				if n, err := strconv.Atoi(d); err == nil {
					add(n)
				}
			}
		}
	}
	return out
}

// ---------- tolerant JSON helpers ----------

func rawGet(m map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, want := range keys {
		for k, v := range m {
			if strings.EqualFold(k, want) {
				return v, true
			}
		}
	}
	return nil, false
}

func rawStr(m map[string]json.RawMessage, keys ...string) string {
	raw, ok := rawGet(m, keys...)
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func rawInt(m map[string]json.RawMessage, keys ...string) int64 {
	raw, ok := rawGet(m, keys...)
	if !ok {
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return int64(f)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		v, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return v
	}
	return 0
}

func rawMap(m map[string]json.RawMessage, keys ...string) map[string]json.RawMessage {
	raw, ok := rawGet(m, keys...)
	if !ok {
		return map[string]json.RawMessage{}
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return map[string]json.RawMessage{}
	}
	return out
}

func rawSlice(m map[string]json.RawMessage, keys ...string) []json.RawMessage {
	raw, ok := rawGet(m, keys...)
	if !ok {
		return nil
	}
	var out []json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}
