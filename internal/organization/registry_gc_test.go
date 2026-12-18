package organization

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanyang89/mini-harbor/internal/testutil"
)

func TestRegistryGCFencesReplicas(t *testing.T) {
	cluster := testutil.StartRqlite(t, 1)
	ctx := t.Context()
	open := func(id string) *Store {
		s, err := OpenGC(ctx, cluster.URLs...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.heartbeat(ctx, id); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := open("a"), open("b")
	if _, err := a.QueueGC(ctx, "", 3); !errors.Is(err, ErrGCConflict) {
		t.Fatal("missing replica accepted", err)
	}
	p, err := a.QueueGC(ctx, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.QueueGC(ctx, "", 2); !errors.Is(err, ErrGCConflict) {
		t.Fatal("parallel preview accepted", err)
	}
	if err := b.processGC(ctx, func(_ context.Context, j *GCJob, progress func(string) error) error {
		j.Blobs, j.Bytes, j.Fingerprint = 1, 4096, "example"
		return progress("measuring")
	}); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	writer := b.GuardWrites(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-release }))
	go writer.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/", nil))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("write not admitted")
	}
	if _, err := a.QueueGC(ctx, p.ID, 2); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	collect := func(_ context.Context, j *GCJob, progress func(string) error) error {
		calls.Add(1)
		if j.Preview || j.Fingerprint != "example" {
			t.Error("lost confirmation")
		}
		if err := progress("deleting"); err != nil {
			return err
		}
		return errors.New("simulated storage failure")
	}
	done := make(chan error, 1)
	go func() { done <- a.processGC(ctx, collect) }()
	testutil.Wait(t, "draining", func() bool {
		h, err := b.GCJobs(ctx)
		return err == nil && len(h) > 0 && h[0].Phase == "draining"
	})
	if err := b.processGC(ctx, collect); err != nil {
		t.Fatal(err)
	}
	check := func(method string, status int) {
		t.Helper()
		r := httptest.NewRecorder()
		b.GuardWrites(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })).ServeHTTP(r, httptest.NewRequest(method, "/", nil))
		if r.Code != status {
			t.Fatalf("%s got %d, want %d", method, r.Code, status)
		}
	}
	check("GET", 204)
	for _, method := range []string{"PUT", "POST", "DELETE", "PATCH"} {
		check(method, 503)
	}
	if calls.Load() != 0 {
		t.Fatal("collection started before drain")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	check("PUT", 204)
	h, err := b.GCJobs(ctx)
	if err != nil || len(h) != 2 || h[0].Phase != "failed" || h[1].Bytes != 4096 || calls.Load() != 1 {
		t.Fatalf("jobs: %+v %v", h, err)
	}
	if _, err := b.QueueGC(ctx, p.ID, 2); !errors.Is(err, ErrGCConflict) {
		t.Fatal("preview reused", err)
	}
}
