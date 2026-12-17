// Dispatcher is an optional front end for the existing Mini Harbor gateway.
// Route blob GETs and GET /api/edges to it; the origin is the internal gateway,
// never the public ingress.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/fanyang89/mini-harbor/internal/edgeauth"
)

type site struct {
	Network netip.Prefix
	Host    string
	KeyFile string
	key     []byte
}

type config struct {
	TrustedProxies []netip.Prefix
	Sites          []site
}

func (cfg config) client(r *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip := peer.Addr().Unmap()
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		trusted := false
		for _, p := range cfg.TrustedProxies {
			if p.Contains(ip) {
				trusted = true
				break
			}
		}
		if !trusted {
			break
		}
		ip, err = netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			return netip.Addr{}
		}
		ip = ip.Unmap()
	}
	return ip
}

func (cfg config) handler(origin *url.URL, client *http.Client) http.Handler {
	fallback := httputil.NewSingleHostReverseProxy(origin)
	stats := cfg.statsHandler(client)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/edges" {
			stats.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if edgeauth.Blob(r) && r.URL.RawQuery == "" && r.Header.Get("Authorization") == "" && r.Header.Get("Cookie") == "" {
			ip := cfg.client(r)
			for _, s := range cfg.Sites {
				if !s.Network.Contains(ip) {
					continue
				}
				if available(r, origin, s.Host, client) {
					w.Header().Set("Cache-Control", "private, no-store")
					w.Header().Set("Location", edgeauth.Location(s.key, s.Host, r.URL.Path, time.Now()))
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				break
			}
		}
		fallback.ServeHTTP(w, r)
	})
}

func available(r *http.Request, origin *url.URL, host string, client *http.Client) bool {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	for _, target := range []string{"https://" + host + "/healthz", origin.String() + r.URL.Path} {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		if target == origin.String()+r.URL.Path && resp.Header.Get("Docker-Content-Digest") != r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:] {
			return false
		}
	}
	return true
}

func main() {
	upstream := flag.String("origin", "", "internal registry URL (required)")
	file := flag.String("config", "/etc/edge/routes.json", "site configuration")
	listen := flag.String("listen", "127.0.0.1:5080", "internal listener")
	flag.Parse()
	var cfg config
	b, err := os.ReadFile(*file)
	if err != nil {
		log.Fatal(err)
	}
	if err = json.Unmarshal(b, &cfg); err != nil {
		log.Fatal(err)
	}
	hostname := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	for i := range cfg.Sites {
		s := &cfg.Sites[i]
		if !s.Network.IsValid() || len(s.Host) > 253 || !hostname.MatchString(s.Host) {
			log.Fatalf("invalid site %d", i)
		}
		s.key, err = edgeauth.Key(s.KeyFile)
		if err != nil {
			log.Fatal(err)
		}
	}
	origin, err := edgeauth.Origin(*upstream)
	if err != nil {
		log.Fatal(err)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	server := http.Server{Addr: *listen, Handler: cfg.handler(origin, client), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	log.Fatal(server.ListenAndServe())
}
