package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/fanyang89/mini-harbor/internal/edgeauth"
)

type report struct {
	Host  string          `json:"host"`
	Stats *edgeauth.Stats `json:"stats"`
}

func (s site) readStats(ctx context.Context, client *http.Client) *edgeauth.Stats {
	target := edgeauth.Location(s.key, s.Host, "/edge-stats", time.Now())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var data edgeauth.Stats
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&data) != nil || data.Since.IsZero() || data.DiskTotal == 0 {
		return nil
	}
	return &data
}

// Share a snapshot across viewers without putting probes on the blob path.
func (cfg config) statsHandler(client *http.Client) http.Handler {
	var mu sync.Mutex
	var snapshot []byte
	var expires time.Time
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(405)
			return
		}
		mu.Lock()
		if time.Now().After(expires) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			reports := make([]report, len(cfg.Sites))
			var wg sync.WaitGroup
			for i, s := range cfg.Sites {
				wg.Go(func() { reports[i] = report{s.Host, s.readStats(ctx, client)} })
			}
			wg.Wait()
			snapshot, _ = json.Marshal(reports)
			expires = time.Now().Add(10 * time.Second)
		}
		body := snapshot
		mu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	})
}
