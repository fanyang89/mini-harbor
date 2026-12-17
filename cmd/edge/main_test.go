package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSharedLayer(t *testing.T) {
	const body = "image layer"
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))
	path := "/v2/team/image/blobs/" + digest
	var gets atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer allowed" {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == "GET" {
			gets.Add(1)
			fmt.Fprint(w, body)
		}
	}))
	defer origin.Close()
	e := newEdge(origin.URL, t.TempDir(), 0)
	if e.limit != nil {
		t.Fatal("unlimited mode installed a limiter")
	}
	pull := func(url, auth, span string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), "GET", url, nil)
		r.Header.Set("Authorization", auth)
		if span != "" {
			r.Header.Set("Range", span)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if w := pull(path, "Bearer allowed", ""); w.Code != 200 || w.Body.String() != body {
				t.Errorf("pull: %d %q", w.Code, w.Body)
			}
		})
	}
	wg.Wait()
	if w := pull(path, "Bearer allowed", "bytes=2-5"); w.Code != 206 || w.Body.String() != body[2:6] {
		t.Fatalf("range: %d %q", w.Code, w.Body)
	}
	if gets.Load() != 1 {
		t.Fatalf("origin downloads: %d", gets.Load())
	}
	if e.hits.Load() != 8 || e.misses.Load() != 1 || e.saved.Load() != uint64(7*len(body)+4) || e.originBytes.Load() != uint64(len(body)) {
		t.Fatalf("hits=%d misses=%d saved=%d upstream=%d", e.hits.Load(), e.misses.Load(), e.saved.Load(), e.originBytes.Load())
	}
	for _, w := range []*httptest.ResponseRecorder{pull(path, "", ""), pull("/v2/private/blobs/"+digest, "Bearer allowed", "")} {
		if w.Code != 403 || w.Body.Len() != 0 {
			t.Fatal("served unauthorized content")
		}
	}
}

func TestInvalidDigestIsNotPublished(t *testing.T) {
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("valid")))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", digest)
		fmt.Fprint(w, "wrong")
	}))
	defer origin.Close()
	e := newEdge(origin.URL, t.TempDir(), 100000)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/v2/test/blobs/"+digest, nil))
	files, err := os.ReadDir(e.dir)
	if err != nil || len(files) != 0 || w.Header().Get("X-Edge-Cache") != "MISS" {
		t.Fatalf("unexpected fill: %v %v", files, err)
	}
}
