// Command edge provides a read-only, node-local OCI pull cache.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fanyang89/mini-harbor/internal/edgeauth"
	"golang.org/x/time/rate"
)

var blob = regexp.MustCompile(`^/v2/[a-z0-9_][a-z0-9_./-]*/blobs/sha256:([0-9a-f]{64})$`)

type edge struct {
	namespace                        string
	origin, dir                      string
	client                           *http.Client
	limit                            *rate.Limiter
	mu                               sync.Mutex
	fills                            map[string]chan struct{}
	since                            time.Time
	bps                              int
	hits, misses, saved, originBytes atomic.Uint64
}

func newEdge(origin, dir string, bytesPerSecond int) *edge {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = 45 * time.Second
	var limit *rate.Limiter
	if bytesPerSecond > 0 {
		limit = rate.NewLimiter(rate.Limit(bytesPerSecond), 32<<10)
	}
	u, err := edgeauth.Origin(origin)
	if err != nil {
		log.Fatal(err)
	}
	return &edge{
		namespace: "ns=" + u.Host,
		since:     time.Now().UTC(), bps: bytesPerSecond,
		origin: u.String(), dir: dir, fills: make(map[string]chan struct{}),
		client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		limit:  limit,
	}
}

func (e *edge) request(r *http.Request, method string) (*http.Response, error) {
	out, err := http.NewRequestWithContext(r.Context(), method, e.origin+r.URL.RequestURI(), nil)
	if err != nil {
		return nil, err
	}
	// Explicitly bypass geographic dispatch when filling a layer.
	if blob.MatchString(r.URL.Path) && out.URL.RawQuery == "" {
		out.URL.RawQuery = "edge_origin=1"
	}
	for _, key := range []string{"Authorization", "Accept", "User-Agent", "Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
		if method == http.MethodHead && r.Method == http.MethodGet && (key == "Range" || strings.HasPrefix(key, "If-")) {
			continue
		}
		for _, v := range r.Header.Values(key) {
			out.Header.Add(key, v)
		}
	}
	return e.client.Do(out)
}

func (e *edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "read-only mirror", http.StatusMethodNotAllowed)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v2/") || strings.Contains(r.URL.Path, "..") || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	match := blob.FindStringSubmatch(r.URL.Path)
	if match == nil || r.Method != http.MethodGet || (r.URL.RawQuery != "" && r.URL.RawQuery != e.namespace) {
		e.forward(w, r, "")
		return
	}
	key := match[1]
	w = &blobWriter{ResponseWriter: w, edge: e}
	for {
		e.mu.Lock()
		done := e.fills[key]
		if done == nil {
			f, err := os.Open(filepath.Join(e.dir, key))
			if err == nil {
				e.mu.Unlock()
				defer f.Close()
				e.hit(w, r, f, key)
				return
			}
			done = make(chan struct{})
			e.fills[key] = done
			e.mu.Unlock()
			defer func() {
				e.mu.Lock()
				delete(e.fills, key)
				close(done)
				e.mu.Unlock()
			}()
			e.forward(w, r, key)
			return
		}
		e.mu.Unlock()
		select {
		case <-done:
		case <-r.Context().Done():
			return
		}
	}
}

type blobWriter struct {
	http.ResponseWriter
	edge *edge
	hit  bool
}

func (w *blobWriter) WriteHeader(code int) {
	if code == http.StatusOK || code == http.StatusPartialContent {
		w.hit = w.Header().Get("X-Edge-Cache") == "HIT"
		if w.hit {
			w.edge.hits.Add(1)
		} else {
			w.edge.misses.Add(1)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *blobWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if w.hit {
		w.edge.saved.Add(uint64(n))
	}
	return n, err
}

func (e *edge) stats(w http.ResponseWriter, r *http.Request) {
	var fs syscall.Statfs_t
	if syscall.Statfs(e.dir, &fs) != nil {
		http.Error(w, "cache unavailable", 503)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(edgeauth.Stats{
		Since: e.since, Hits: e.hits.Load(), Misses: e.misses.Load(),
		OriginBytes: e.originBytes.Load(), SavedBytes: e.saved.Load(),
		DiskTotal: fs.Blocks * uint64(fs.Bsize), DiskUsed: (fs.Blocks - fs.Bfree) * uint64(fs.Bsize),
		BytesPerSecond: e.bps,
	})
}

func (e *edge) hit(w http.ResponseWriter, r *http.Request, f *os.File, key string) {
	// A digest may be shared across repositories. Authorize this exact
	// repository and caller, even after waiting for someone else's fill.
	resp, err := e.request(r, http.MethodHead)
	if err != nil {
		http.Error(w, "origin unavailable", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode >= 400 {
			copyHeaders(w, resp)
			w.Header().Del("Content-Length")
			w.WriteHeader(resp.StatusCode)
		} else {
			http.Error(w, "unexpected origin response", 502)
		}
		return
	}
	info, err := f.Stat()
	if err != nil || resp.Header.Get("Docker-Content-Digest") != "sha256:"+key || resp.ContentLength != info.Size() {
		e.forward(w, r, "")
		return
	}
	copyHeaders(w, resp)
	w.Header().Del("Content-Length")
	w.Header().Set("X-Edge-Cache", "HIT")
	http.ServeContent(w, r, key, time.Time{}, f)
}

func copyHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Range", "Content-Encoding", "Docker-Content-Digest", "Docker-Distribution-Api-Version", "ETag", "Accept-Ranges", "Last-Modified", "Cache-Control", "WWW-Authenticate", "Link", "Location", "Retry-After"} {
		for _, v := range resp.Header.Values(key) {
			w.Header().Add(key, v)
		}
	}
}

func (e *edge) forward(w http.ResponseWriter, r *http.Request, key string) {
	resp, err := e.request(r, r.Method)
	if err != nil {
		http.Error(w, "origin unavailable", 502)
		return
	}
	defer resp.Body.Close()
	copyHeaders(w, resp)
	w.Header().Set("X-Edge-Cache", "BYPASS")
	var tmp *os.File
	if key != "" && resp.StatusCode == 200 && resp.ContentLength > 0 &&
		resp.Header.Get("Docker-Content-Digest") == "sha256:"+key &&
		resp.Header.Get("Content-Encoding") == "" &&
		!strings.Contains(strings.ToLower(resp.Header.Get("Cache-Control")), "no-store") &&
		e.space(resp.ContentLength) {
		tmp, err = os.CreateTemp(e.dir, ".fill-")
		if err == nil {
			defer os.Remove(tmp.Name())
			defer tmp.Close()
			w.Header().Set("X-Edge-Cache", "MISS")
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	h := sha256.New()
	countOrigin := edgeauth.Blob(r) && (resp.StatusCode == 200 || resp.StatusCode == 206)
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if countOrigin {
				e.originBytes.Add(uint64(n))
			}
			if e.limit != nil && e.limit.WaitN(r.Context(), n) != nil {
				return
			}
			if _, err = w.Write(buf[:n]); err != nil {
				return
			}
			if tmp != nil {
				if _, err = tmp.Write(buf[:n]); err != nil {
					tmp = nil
				} else {
					h.Write(buf[:n])
				}
			}
			total += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && tmp != nil && total == resp.ContentLength && hex.EncodeToString(h.Sum(nil)) == key && tmp.Close() == nil {
				if err := os.Rename(tmp.Name(), filepath.Join(e.dir, key)); err != nil {
					log.Print(err)
				}
			}
			return
		}
	}
}

func (e *edge) space(size int64) bool {
	var fs syscall.Statfs_t
	if syscall.Statfs(e.dir, &fs) != nil {
		return false
	}
	return int64(fs.Bavail)*fs.Bsize-size > int64(fs.Blocks/100)*fs.Bsize
}

func main() {
	origin := flag.String("origin", "", "authoritative registry URL (required)")
	dir := flag.String("cache", "/var/lib/mini-harbor/edge", "blob directory")
	bps := flag.Int("bytes-per-second", 0, "aggregate upstream payload budget (0 disables throttling)")
	host := flag.String("signed-host", "", "public hostname for the signed HTTPS endpoint")
	keyPath := flag.String("key-file", "", "site signing key")
	tlsCert := flag.String("tls-cert", "", "signed endpoint certificate chain")
	tlsKey := flag.String("tls-key", "", "signed endpoint private key")
	flag.Parse()
	if *bps < 0 {
		log.Fatal("negative bandwidth")
	}
	if err := os.MkdirAll(*dir, 0700); err != nil {
		log.Fatal(err)
	}
	cache := newEdge(*origin, *dir, *bps)
	server := http.Server{Addr: "127.0.0.1:5443", Handler: cache, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if *host != "" {
		key, err := edgeauth.Key(*keyPath)
		if err != nil {
			log.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("HEAD /healthz", func(w http.ResponseWriter, r *http.Request) {
			if _, err := os.Stat(*dir); err != nil {
				http.Error(w, "cache unavailable", 503)
				return
			}
			w.WriteHeader(200)
		})
		protected := http.NewServeMux()
		protected.HandleFunc("GET /edge-stats", cache.stats)
		protected.Handle("/", cache)
		mux.Handle("/", edgeauth.Verify(key, *host, protected))
		signed := http.Server{Addr: "127.0.0.1:5444", Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
		if *tlsCert != "" || *tlsKey != "" {
			signed.Addr = ":443"
			signed.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		go func() {
			var err error
			if signed.TLSConfig != nil {
				err = signed.ListenAndServeTLS(*tlsCert, *tlsKey)
			} else {
				err = signed.ListenAndServe()
			}
			if !errors.Is(err, http.ErrServerClosed) {
				log.Fatal(err)
			}
		}()
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := signed.Shutdown(ctx); err != nil {
				log.Print(err)
			}
		}()
	}
	go func() {
		if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(drain); err != nil {
		log.Print(err)
	}
}
