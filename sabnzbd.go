package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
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
		base: strings.TrimRight(config.SabnzbdURL, "/"),
		key:  config.SabnzbdAPIKey,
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
