package organization

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"
)

// This file and rqlite.go are also compiled into the bundled Distribution.
// Registry owns write admission and execution. Web can only queue jobs.
type GCJob struct {
	ID          string    `json:"id"`
	Preview     bool      `json:"preview"`
	Phase       string    `json:"phase"`
	Started     time.Time `json:"started"`
	Finished    time.Time `json:"finished,omitzero"`
	Blobs       int       `json:"blobs"`
	Bytes       int64     `json:"bytes"`
	Deleted     int       `json:"deleted"`
	Fingerprint string    `json:"fingerprint"`
	Events      []string  `json:"events"`
	Replicas    int       `json:"replicas"`
	Worker      string    `json:"worker,omitempty"`
}

var ErrGCConflict = errors.New("another job is active or the preview is stale")

func OpenGC(ctx context.Context, endpoints ...string) (*Store, error) {
	s, err := newStore(endpoints)
	if err != nil {
		return nil, err
	}
	_, err = s.write(ctx, [][]any{
		{`CREATE TABLE IF NOT EXISTS registry_gc_jobs (
			id TEXT PRIMARY KEY, state TEXT NOT NULL, preview INTEGER NOT NULL,
			expires INTEGER NOT NULL, payload TEXT NOT NULL)`},
		{`CREATE TABLE IF NOT EXISTS registry_gc_writers (id TEXT PRIMARY KEY, started INTEGER NOT NULL)`},
		{`CREATE TABLE IF NOT EXISTS registry_gc_workers (id TEXT PRIMARY KEY, seen INTEGER NOT NULL)`},
	})
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) GCJobs(ctx context.Context) ([]GCJob, error) {
	return s.readGCJobs(ctx, `SELECT payload FROM registry_gc_jobs ORDER BY rowid DESC LIMIT 20`)
}

func (s *Store) readGCJobs(ctx context.Context, query string) ([]GCJob, error) {
	rows, err := s.query(ctx, [][]any{{query}})
	if err != nil {
		return nil, err
	}
	jobs := make([]GCJob, len(rows[0].Values))
	for i, row := range rows[0].Values {
		var payload string
		if err := json.Unmarshal(row[0], &payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &jobs[i]); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

func (s *Store) QueueGC(ctx context.Context, previewID string, replicas int) (GCJob, error) {
	if replicas < 1 {
		return GCJob{}, ErrGCConflict
	}
	now := time.Now().UTC()
	job := GCJob{ID: rand.Text(), Preview: previewID == "", Started: now, Phase: "queued", Events: []string{"queued"}, Replicas: replicas}
	if !job.Preview {
		jobs, err := s.GCJobs(ctx)
		if err != nil {
			return GCJob{}, err
		}
		if len(jobs) == 0 || jobs[0].ID != previewID || !jobs[0].Preview || jobs[0].Phase != "done" || jobs[0].Blobs == 0 || jobs[0].Fingerprint == "" {
			return GCJob{}, ErrGCConflict
		}
		if jobs[0].Replicas != replicas {
			return GCJob{}, ErrGCConflict
		}
		job.Fingerprint = jobs[0].Fingerprint
	}
	payload, err := json.Marshal(job)
	if err != nil {
		return GCJob{}, err
	}
	r, err := s.write(ctx, [][]any{
		{`INSERT INTO registry_gc_jobs SELECT ?, 'queued', ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM registry_gc_jobs WHERE state IN ('queued','running'))
		AND (SELECT COUNT(*) FROM registry_gc_workers WHERE seen>?)=?
		AND (?='' OR ?=(SELECT id FROM registry_gc_jobs WHERE rowid=(SELECT MAX(rowid) FROM registry_gc_jobs)
			AND preview=1 AND state='done' AND expires>?))`,
			job.ID, job.Preview, now.Add(2 * time.Minute).Unix(), string(payload), now.Add(-30 * time.Second).Unix(), replicas, previewID, previewID, now.Unix()},
		{`DELETE FROM registry_gc_jobs WHERE rowid NOT IN (SELECT rowid FROM registry_gc_jobs ORDER BY rowid DESC LIMIT 20) AND state IN ('done','failed')`},
	})
	if err != nil {
		return GCJob{}, err
	}
	if r[0].RowsAffected != 1 {
		return GCJob{}, ErrGCConflict
	}
	return job, nil
}

// Admit each mutation before entering Distribution, and hold the permit until
// the actual handler returns, even if the caller disconnects. Never age out
// writers: an isolated node could still be committing to shared storage.
func (s *Store) GuardWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		id := rand.Text()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		rows, err := s.write(ctx, [][]any{{`INSERT INTO registry_gc_writers SELECT ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM registry_gc_jobs WHERE state='running' AND preview=0)`, id, time.Now().Unix()}})
		cancel()
		if err != nil || rows[0].RowsAffected != 1 {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "Registry writes temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
			defer cancel()
			if _, err := s.write(ctx, [][]any{{"DELETE FROM registry_gc_writers WHERE id=?", id}}); err != nil {
				slog.Error("release registry writer", "id", id, "error", err)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type Collector func(ctx context.Context, job *GCJob, progress func(string) error) error

func (s *Store) heartbeat(ctx context.Context, id string) error {
	now := time.Now().Unix()
	_, err := s.write(ctx, [][]any{
		{"DELETE FROM registry_gc_workers WHERE seen < ?", now - 60},
		{"INSERT OR REPLACE INTO registry_gc_workers VALUES (?,?)", id, now},
	})
	return err
}

func (s *Store) RunGC(ctx context.Context, collect Collector) {
	id := rand.Text()
	// Keep advertising the executing replica throughout long scans. Heartbeats
	// are only a readiness check, never a lease on a running collection.
	go func() {
		tick := time.Tick(10 * time.Second)
		for {
			if err := s.heartbeat(ctx, id); err != nil {
				slog.Error("registry GC heartbeat", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick:
			}
		}
	}()
	tick := time.Tick(3 * time.Second)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			if err := s.processGC(ctx, collect); err != nil {
				slog.Error("registry GC worker", "error", err)
			}
		}
	}
}

func (s *Store) processGC(ctx context.Context, collect Collector) error {
	jobs, err := s.readGCJobs(ctx, `SELECT payload FROM registry_gc_jobs WHERE state='queued' LIMIT 1`)
	if err != nil || len(jobs) == 0 {
		return err
	}
	job := jobs[0]
	job.Worker, _ = os.Hostname()
	// Only the winner of the conditional update can enter the collector.
	// A crashed owner leaves writes blocked until manual reconciliation.
	job.Phase = "scanning"
	if !job.Preview {
		job.Phase = "draining"
	}
	job.Events = append(job.Events, job.Phase)
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	rows, err := s.write(ctx, [][]any{{`UPDATE registry_gc_jobs SET state='running',payload=? WHERE id=? AND state='queued'`, string(data), job.ID}})
	if err != nil || rows[0].RowsAffected != 1 {
		return err
	}
	save := func(ctx context.Context, state string) error {
		data, err := json.Marshal(job)
		if err != nil {
			return err
		}
		rows, err := s.write(ctx, [][]any{{`UPDATE registry_gc_jobs SET state=?,payload=?,expires=? WHERE id=? AND state='running'`,
			state, string(data), time.Now().Add(15 * time.Minute).Unix(), job.ID}})
		if err != nil {
			return err
		}
		if rows[0].RowsAffected != 1 {
			return ErrGCConflict
		}
		return nil
	}
	progress := func(phase string) error {
		if phase != job.Phase {
			job.Events = append(job.Events, phase)
		}
		job.Phase = phase
		return save(ctx, "running")
	}
	active, err := s.query(ctx, [][]any{{"SELECT COUNT(*) FROM registry_gc_workers WHERE seen>?", time.Now().Unix() - 30}})
	var count int
	if err == nil {
		err = json.Unmarshal(active[0].Values[0][0], &count)
	}
	if err != nil || count != job.Replicas {
		err = errors.New("registry worker count unavailable or changed")
		job.Events = append(job.Events, "unavailable")
	} else if time.Since(job.Started) > 2*time.Minute {
		err = errors.New("job expired before claim")
		job.Events = append(job.Events, "expired")
	} else if !job.Preview {
		err = s.drain(ctx)
		if err == nil {
			err = progress("scanning")
		} else {
			job.Events = append(job.Events, "busy")
		}
	}
	if err == nil {
		err = collect(ctx, &job, progress)
	}
	job.Finished = time.Now().UTC()
	failedPhase := job.Phase
	job.Phase = "done"
	if err != nil {
		slog.Error("registry GC failed", "id", job.ID, "error", err)
		job.Phase = "failed"
		if errors.Is(err, ErrGCConflict) {
			job.Events = append(job.Events, "changed")
		} else if job.Events[len(job.Events)-1] == failedPhase {
			job.Events = append(job.Events, "error")
		}
	}
	job.Events = append(job.Events, job.Phase)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	// Retry only this conditional terminal update. Repeating a collection
	// after a lost response would be unsafe.
	for {
		err := save(finish, job.Phase)
		if err == nil || errors.Is(err, ErrGCConflict) {
			return err
		}
		select {
		case <-finish.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (s *Store) drain(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tick := time.Tick(time.Second)
	for {
		r, err := s.query(ctx, [][]any{{"SELECT 1 FROM registry_gc_writers LIMIT 1"}})
		if err != nil || len(r[0].Values) == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
		}
	}
}
