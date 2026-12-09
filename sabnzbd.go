package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ---------- SABnzbd client (legacy JSON API v2) ----------

type sabClient struct {
	base string
	key  string
	http *http.Client
}

func newSab() *sabClient {
	return &sabClient{
		base: strings.TrimRight(cfg().SabnzbdURL, "/"),
		key:  cfg().SabnzbdAPIKey,
		http: &http.Client{Timeout: 20 * time.Second},
	}
}

func (s *sabClient) call(ctx context.Context, params url.Values, out any) error {
	params.Set("apikey", s.key)
	params.Set("output", "json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sabnzbd: %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("sabnzbd decode: %w", err)
		}
	}
	return nil
}

type sabSlot struct {
	NzoID       string  `json:"nzo_id"`
	Name        string  `json:"name"`
	Filename    string  `json:"filename"`
	Status      string  `json:"status"`
	Category    string  `json:"category"`
	Storage     string  `json:"storage"`
	FailMessage string  `json:"fail_message"`
	Percentage  string  `json:"percentage"`
	MB          float64 `json:"mb"`
	MBLeft      float64 `json:"mbleft"`
	Size        string  `json:"size"`
	Bytes       int64   `json:"bytes"`
	TimeLeft    string  `json:"timeleft"`
	Speed       string  `json:"speed"`
}

type sabQueue struct {
	Speed    string    `json:"speed"`
	KBPerSec string    `json:"kbpersec"`
	Slots    []sabSlot `json:"slots"`
}

type sabHistory struct {
	Slots []sabSlot `json:"slots"`
}

func (s *sabClient) Queue(ctx context.Context) (*sabQueue, error) {
	var resp struct {
		Queue sabQueue `json:"queue"`
	}
	if err := s.call(ctx, url.Values{"mode": {"queue"}}, &resp); err != nil {
		return nil, err
	}
	return &resp.Queue, nil
}

func (s *sabClient) History(ctx context.Context, limit int) (*sabHistory, error) {
	if limit < 1 {
		limit = 100
	}
	var resp struct {
		History sabHistory `json:"history"`
	}
	if err := s.call(ctx, url.Values{
		"mode":  {"history"},
		"limit": {fmt.Sprint(limit)},
	}, &resp); err != nil {
		return nil, err
	}
	return &resp.History, nil
}

func (s *sabClient) AddURL(ctx context.Context, nzbURL, category, name string) (string, error) {
	params := url.Values{
		"mode": {"addurl"},
		"name": {nzbURL},
	}
	if category != "" {
		params.Set("cat", category)
	}
	if name != "" {
		params.Set("nzbname", name)
	}
	var resp struct {
		Status bool     `json:"status"`
		NZOIDs []string `json:"nzo_ids"`
		Error  string   `json:"error"`
	}
	if err := s.call(ctx, params, &resp); err != nil {
		return "", err
	}
	if !resp.Status || len(resp.NZOIDs) == 0 {
		if resp.Error == "" {
			resp.Error = "SABnzbd rejected the NZB"
		}
		return "", fmt.Errorf("sabnzbd addurl: %s", resp.Error)
	}
	return resp.NZOIDs[0], nil
}

func (s *sabClient) DeleteQueue(ctx context.Context, nzoID string) error {
	var resp struct {
		Status bool `json:"status"`
	}
	return s.call(ctx, url.Values{"mode": {"queue"}, "name": {"delete"}, "value": {nzoID}}, &resp)
}

func (s *sabClient) DeleteHistory(ctx context.Context, nzoID string) error {
	var resp struct {
		Status bool `json:"status"`
	}
	return s.call(ctx, url.Values{"mode": {"history"}, "name": {"delete"}, "value": {nzoID}}, &resp)
}

func (s *sabClient) Ping(ctx context.Context) error {
	var resp map[string]any
	return s.call(ctx, url.Values{"mode": {"version"}}, &resp)
}

func slotTitle(s sabSlot) string {
	if s.Name != "" {
		return s.Name
	}
	if s.Filename != "" {
		return s.Filename
	}
	return s.NzoID
}

func slotPercent(s sabSlot) float64 {
	p := strings.TrimSpace(strings.TrimSuffix(s.Percentage, "%"))
	if p == "" {
		return 0
	}
	var f float64
	fmt.Sscanf(p, "%f", &f)
	if f > 100 {
		f = 100
	}
	return f
}

func sabFailedStatus(status string) bool {
	ls := strings.ToLower(status)
	return strings.Contains(ls, "fail") || strings.Contains(ls, "error")
}

func sabCompleteStatus(status string) bool {
	ls := strings.ToLower(strings.TrimSpace(status))
	return ls == "completed" || strings.HasPrefix(ls, "completed")
}

// ---------- short-lived cache for UI / SSE polling ----------

// The dashboard, stats bar and queue tab poll SABnzbd on different timers.
// A tiny shared cache collapses those calls so a slow or offline SABnzbd
// cannot be hammered (or stall every subscriber) several times per second.
type sabCacheEntry[T any] struct {
	key string
	at  time.Time
	val T
	err error
}

var (
	sabQueueMu    sync.Mutex
	sabQueueEntry sabCacheEntry[*sabQueue]
	sabHistMu     sync.Mutex
	sabHistEntry  sabCacheEntry[*sabHistory]
)

func sabCacheKey() string { return cfg().SabnzbdURL + "|" + cfg().SabnzbdAPIKey }

// cachedSabQueue returns a queue snapshot at most ~3s old. Errors are cached
// for 2s so a down server does not incur a timeout on every caller.
func cachedSabQueue(ctx context.Context) (*sabQueue, error) {
	key := sabCacheKey()
	sabQueueMu.Lock()
	defer sabQueueMu.Unlock()
	ttl := 3 * time.Second
	if sabQueueEntry.err != nil {
		ttl = 2 * time.Second
	}
	if sabQueueEntry.key == key && time.Since(sabQueueEntry.at) < ttl {
		return sabQueueEntry.val, sabQueueEntry.err
	}
	q, err := newSab().Queue(ctx)
	sabQueueEntry = sabCacheEntry[*sabQueue]{key: key, at: time.Now(), val: q, err: err}
	return q, err
}

func cachedSabHistory(ctx context.Context) (*sabHistory, error) {
	key := sabCacheKey()
	sabHistMu.Lock()
	defer sabHistMu.Unlock()
	ttl := 5 * time.Second
	if sabHistEntry.err != nil {
		ttl = 3 * time.Second
	}
	if sabHistEntry.key == key && time.Since(sabHistEntry.at) < ttl {
		return sabHistEntry.val, sabHistEntry.err
	}
	h, err := newSab().History(ctx, 150)
	sabHistEntry = sabCacheEntry[*sabHistory]{key: key, at: time.Now(), val: h, err: err}
	return h, err
}
