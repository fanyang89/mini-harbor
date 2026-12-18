package handlers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/distribution/distribution/v3/internal/organization"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/opencontainers/go-digest"
)

func (app *App) enableRegistryGC(ctx context.Context) {
	urls := os.Getenv("MINI_HARBOR_GC_RQLITE_URLS")
	if urls == "" {
		return
	}
	if app.isCache || app.readOnly {
		panic("Registry GC requires a writable, non-proxy registry")
	}
	db, err := organization.OpenGC(ctx, strings.Split(urls, ",")...)
	if err != nil {
		panic(fmt.Errorf("open registry GC store: %w", err))
	}
	app.router.Use(db.GuardWrites)
	go db.RunGC(ctx, app.collect)
}

func (app *App) collect(ctx context.Context, job *organization.GCJob, progress func(string) error) error {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	// As in the CLI, use a fresh namespace without descriptor caches.
	namespace, err := storage.NewRegistry(ctx, app.driver)
	if err != nil {
		return err
	}
	last := time.Now()
	return storage.MarkAndSweep(ctx, app.driver, namespace, storage.GCOpts{
		DryRun: job.Preview, Quiet: true,
		BeforeSweep: func(blobs map[digest.Digest]struct{}) error {
			job.Blobs = len(blobs)
			if err := progress("measuring"); err != nil {
				return err
			}
			hash := sha256.New()
			for _, d := range slices.Sorted(maps.Keys(blobs)) {
				info, err := namespace.BlobStatter().Stat(ctx, d)
				if err != nil {
					return err
				}
				if info.Size < 0 {
					return fmt.Errorf("invalid blob metadata: %s", d)
				}
				fmt.Fprintf(hash, "%s:%d\n", d, info.Size)
				job.Bytes += info.Size
				if time.Since(last) >= 3*time.Second {
					if err := progress("measuring"); err != nil {
						return err
					}
					last = time.Now()
				}
			}
			fingerprint := fmt.Sprintf("%x", hash.Sum(nil))
			if job.Preview {
				job.Fingerprint = fingerprint
				return nil
			}
			if fingerprint != job.Fingerprint {
				return organization.ErrGCConflict
			}
			return progress("deleting")
		},
		AfterBlob: func() error {
			job.Deleted++
			if time.Since(last) < 3*time.Second {
				return nil
			}
			last = time.Now()
			return progress("deleting")
		},
	})
}
