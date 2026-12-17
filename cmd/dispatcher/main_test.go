package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fanyang89/mini-harbor/internal/edgeauth"
)

func TestDispatch(t *testing.T) {
	const host = "edge-dc2.example.com"
	key := []byte("test-key")
	digest := "sha256:" + strings.Repeat("a", 64)
	path := "/v2/team/app/blobs/" + digest
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "private") {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(200)
	}))
	defer origin.Close()
	u, _ := url.Parse(origin.URL)
	cfg := config{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}, Sites: []site{{Network: netip.MustParsePrefix("198.51.100.1/32"), Host: host, key: key}}}
	client := &http.Client{Transport: probe(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == host {
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	h := cfg.handler(u, client)
	request := func(method, p, peer, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, p, nil)
		r.RemoteAddr = peer + ":12345"
		r.Header.Set("X-Forwarded-For", "198.51.100.1")
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const proxy = "192.0.2.1"
	w := request("GET", path, proxy, "")
	if w.Code != 307 {
		t.Fatalf("status %d", w.Code)
	}
	location := w.Header().Get("Location")
	edge := edgeauth.Verify(key, host, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
			t.Fatal("credential forwarded")
		}
		w.WriteHeader(206)
	}))
	for target, want := range map[string]int{
		location: 206,
		strings.Replace(location, "team", "other", 1):                  403,
		strings.Replace(location, "dc2", "dc3", 1):                     403,
		edgeauth.Location(key, host, path, time.Now().Add(-time.Hour)): 403,
	} {
		r := httptest.NewRequestWithContext(t.Context(), "GET", target, nil)
		r.Header.Set("Authorization", "Bearer ignored")
		out := httptest.NewRecorder()
		edge.ServeHTTP(out, r)
		if out.Code != want {
			t.Fatalf("got %d want %d", out.Code, want)
		}
	}
	for _, result := range []*httptest.ResponseRecorder{
		request("GET", path+"?edge_origin=1", proxy, ""),
		request("GET", path, "203.0.113.1", ""),
		request("GET", path, proxy, "Bearer user"),
		request("HEAD", path, proxy, ""),
		request("GET", "/v2/team/app/manifests/latest", proxy, ""),
	} {
		if result.Code != 200 {
			t.Fatalf("unexpected redirect %d", result.Code)
		}
	}
	if request("GET", strings.Replace(path, "team", "private", 1), proxy, "").Code != 403 {
		t.Fatal("authorization not enforced")
	}
	client.Transport = probe(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	})
	if request("GET", path, proxy, "").Code != 200 {
		t.Fatal("missing origin fallback")
	}
}

type probe func(*http.Request) (*http.Response, error)

func TestPartialStats(t *testing.T) {
	key := []byte("test")
	const host = "edge-dc2.example.com"
	signed := edgeauth.Verify(key, host, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/edge-stats" {
			t.Error("wrong path")
		}
		w.Write([]byte(`{"since":"2026-12-17T01:00:00Z","hits":5,"diskTotal":2048}`))
	}))
	client := &http.Client{Transport: probe(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		signed.ServeHTTP(w, r)
		return w.Result(), nil
	})}
	cfg := config{Sites: []site{{Host: host, key: key}, {Host: "other.example.com", key: key}}}
	out := httptest.NewRecorder()
	cfg.statsHandler(client).ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), "GET", "/api/edges", nil))
	if !strings.Contains(out.Body.String(), `"hits":5`) || !strings.Contains(out.Body.String(), `"stats":null`) {
		t.Fatal(out.Body.String())
	}
}

func (p probe) RoundTrip(r *http.Request) (*http.Response, error) { return p(r) }
