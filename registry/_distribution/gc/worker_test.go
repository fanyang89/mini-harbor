package handlers

import (
	"errors"
	"testing"

	"github.com/distribution/distribution/v3/internal/organization"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/opencontainers/go-digest"
)

func TestRegistryGCPreviewAndSweep(t *testing.T) {
	app := &App{driver: inmemory.New()}
	ctx := t.Context()
	put := func(body string) string {
		d := digest.FromString(body).Encoded()
		path := "/docker/registry/v2/blobs/sha256/" + d[:2] + "/" + d + "/data"
		if err := app.driver.PutContent(ctx, path, []byte(body)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if err := app.driver.PutContent(ctx, "/docker/registry/v2/repositories/test/_uploads/temp/data", []byte("upload")); err != nil {
		t.Fatal(err)
	}
	first := put("test")
	preview := organization.GCJob{Preview: true}
	progress := func(string) error { return nil }
	if err := app.collect(ctx, &preview, progress); err != nil || preview.Blobs != 1 || preview.Bytes != 4 || preview.Fingerprint == "" {
		t.Fatalf("%+v %v", preview, err)
	}
	second := put("another")
	job := organization.GCJob{Fingerprint: preview.Fingerprint}
	if err := app.collect(ctx, &job, progress); !errors.Is(err, organization.ErrGCConflict) {
		t.Fatal("changed set not rejected", err)
	}
	if _, err := app.driver.Stat(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := app.driver.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	job = organization.GCJob{Fingerprint: preview.Fingerprint}
	if err := app.collect(ctx, &job, progress); err != nil || job.Deleted != 1 {
		t.Fatalf("%+v %v", job, err)
	}
	if _, err := app.driver.Stat(ctx, first); err == nil {
		t.Fatal("orphan retained")
	}
}
