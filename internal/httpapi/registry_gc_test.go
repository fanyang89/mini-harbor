package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fanyang89/mini-harbor/internal/organization"
	"github.com/fanyang89/mini-harbor/internal/testutil"
)

type gcStub struct{ calls int }

func (*gcStub) GCJobs(context.Context) ([]organization.GCJob, error) {
	return []organization.GCJob{}, nil
}

// Exercise the actual patched binary against a disposable shared filesystem.
func TestRegistryGCWithDistribution(t *testing.T) {
	binary := os.Getenv("REGISTRY_GC_TEST_BINARY")
	if binary == "" {
		t.Skip("run RQLITE_TESTS=1 scripts/test-registry.sh")
	}
	cluster := testutil.StartRqlite(t, 1)
	ctx := t.Context()
	db, err := organization.Open(ctx, cluster.URLs...)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	root := t.TempDir()
	put := func(path, body string) string {
		name := filepath.Join(root, "docker/registry/v2", path)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	blob := func(body string) (string, string) {
		d := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		return d, put("blobs/sha256/"+d[:2]+"/"+d+"/data", body)
	}
	_, orphan := blob("orphan")
	config, live := blob("{}")
	manifest, revision := blob(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","size":2,"digest":"sha256:%s"},"layers":[]}`, config))
	put("repositories/test/_manifests/revisions/sha256/"+manifest+"/link", "sha256:"+manifest)
	put("repositories/test/_layers/sha256/"+config+"/link", "sha256:"+config)
	var addresses []string
	for i := range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		addresses = append(addresses, address)
		listener.Close()
		path := filepath.Join(root, fmt.Sprintf("%d.yml", i))
		cfg := fmt.Sprintf("version: 0.1\nstorage:\n  filesystem:\n    rootdirectory: %s\nhttp:\n  addr: %s\n", root, address)
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, binary, "serve", path)
		cmd.Env = []string{"OTEL_TRACES_EXPORTER=none", "MINI_HARBOR_GC_RQLITE_URLS=" + cluster.URLs[0]}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	s := &server{gcStore: db, gcReplicas: 2}
	testutil.Wait(t, "GC tables", func() bool { _, err := db.GCJobs(ctx); return err == nil })
	run := func(action, body string) organization.GCJob {
		t.Helper()
		testutil.Wait(t, "registry workers", func() bool {
			r := httptest.NewRequest("POST", "/", strings.NewReader(body))
			r.SetPathValue("action", action)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.registryGC(w, r)
			if w.Code == 409 && action == "preview" {
				return false
			}
			if w.Code != 202 {
				t.Fatalf("queue: %d %s", w.Code, w.Body.String())
			}
			return true
		})
		var job organization.GCJob
		testutil.Wait(t, "GC completion", func() bool {
			h, err := db.GCJobs(ctx)
			if err != nil || len(h) == 0 {
				return false
			}
			job = h[0]
			return !job.Finished.IsZero()
		})
		if job.Phase != "done" || job.Blobs != 1 || job.Bytes != 6 {
			t.Fatalf("unexpected job: %+v", job)
		}
		return job
	}
	p := run("preview", "{}")
	if _, err := os.Stat(orphan); err != nil {
		t.Fatal(err)
	}
	j := run("execute", fmt.Sprintf(`{"previewId":%q,"confirmation":"GC","backup":true}`, p.ID))
	if _, err := os.Stat(orphan); !os.IsNotExist(err) || j.Deleted != 1 {
		t.Fatalf("orphan: %v job: %+v", err, j)
	}
	for _, file := range []string{live, revision} {
		if _, err := os.Stat(file); err != nil {
			t.Fatal(err)
		}
	}
	for _, address := range addresses {
		resp, err := http.Post("http://"+address+"/v2/test/blobs/uploads/", "application/octet-stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("writes not restored: %s", resp.Status)
		}
	}
}

func (g *gcStub) QueueGC(_ context.Context, id string, replicas int) (organization.GCJob, error) {
	g.calls++
	if id == "expired" || replicas != 2 {
		return organization.GCJob{}, organization.ErrGCConflict
	}
	return organization.GCJob{Preview: id == ""}, nil
}

func TestRegistryGCRequiresExplicitConfirmation(t *testing.T) {
	g := new(gcStub)
	s := &server{gcStore: g, gcReplicas: 2}
	for _, test := range []struct {
		action, body string
		status       int
	}{
		{"history", `{}`, 200},
		{"preview", `{"deleteUntagged":true}`, 400},
		{"preview", `{"previewId":"id"}`, 400},
		{"execute", `{"previewId":"id","confirmation":"GC"}`, 400},
		{"execute", `{"previewId":"id","confirmation":"DELETE","backup":true}`, 400},
		{"execute", `{"confirmation":"GC","backup":true}`, 400},
		{"execute", `{"previewId":"expired","confirmation":"GC","backup":true}`, 409},
		{"execute", `{"previewId":"id","confirmation":"GC","backup":true}`, 202},
		{"preview", `{}`, 202},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("action", test.action)
		w := httptest.NewRecorder()
		s.registryGC(w, r)
		if w.Code != test.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%+v: %d %s", test, w.Code, w.Body.String())
		}
	}
	if g.calls != 3 {
		t.Fatalf("queue called %d times", g.calls)
	}
}

func TestRegistryGCDisabledWithoutOIDC(t *testing.T) {
	h := New(&fakeRegistry{}, nil, nil, "registry", t.TempDir(), nil)
	defer h.Close()
	h.EnableRegistryGC(new(gcStub), 2)
	for _, method := range []string{"GET", "POST"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/api/registry-gc/history", strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatalf("%s: %d", method, w.Code)
		}
	}
}
