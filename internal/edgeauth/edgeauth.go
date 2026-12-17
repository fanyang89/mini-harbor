// Package edgeauth issues short-lived, site-bound capabilities for public OCI layers.
package edgeauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var blob = regexp.MustCompile(`^/v2/[a-z0-9_][a-z0-9_./-]*/blobs/sha256:([0-9a-f]{64})$`)

// Origin accepts only a bare HTTP(S) endpoint, never a URL with credentials.
func Origin(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("expected -origin http[s]://host[:port]")
	}
	return u, nil
}

func Blob(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.RawPath == "" &&
		!strings.Contains(r.URL.Path, "..") && blob.MatchString(r.URL.Path)
}

func Key(file string) ([]byte, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	k, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != 32 {
		return nil, errors.New("expected a 32-byte hex edge key")
	}
	return k, nil
}

func sign(key []byte, host, path, expires string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("GET\n" + host + "\n" + path + "\n" + expires))
	return m.Sum(nil)
}

func Location(key []byte, host, path string, now time.Time) string {
	exp := strconv.FormatInt(now.Add(5*time.Minute).Unix(), 10)
	u := url.URL{Scheme: "https", Host: host, Path: path}
	u.RawQuery = "expires=" + exp + "&sig=" + hex.EncodeToString(sign(key, host, path, exp))
	return u.String()
}

// Only expose this handler behind the site's HTTPS listener. Do not pass
// client credentials or the capability query string to the origin.
func Verify(key []byte, host string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		exp := q.Get("expires")
		deadline, err := strconv.ParseInt(exp, 10, 64)
		sig, decodeErr := hex.DecodeString(q.Get("sig"))
		stats := r.Method == http.MethodGet && r.URL.Path == "/edge-stats"
		if (!Blob(r) && !stats) || r.Host != host || err != nil || decodeErr != nil || deadline <= time.Now().Unix() ||
			!hmac.Equal(sig, sign(key, host, r.URL.Path, exp)) {
			http.Error(w, "invalid or expired edge URL", http.StatusForbidden)
			return
		}
		r = r.Clone(r.Context())
		r.URL.RawQuery = ""
		r.RequestURI = r.URL.RequestURI()
		r.Header.Del("Authorization")
		r.Header.Del("Cookie")
		next.ServeHTTP(w, r)
	})
}
