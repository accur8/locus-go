package repo

import (
	"bytes"
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/accur8/locus-go/internal/config"
	"github.com/accur8/locus-go/internal/cpath"
	"github.com/accur8/locus-go/internal/model"
	"github.com/accur8/locus-go/internal/upstream"
	"github.com/accur8/locus-go/internal/uri"
)

// filesUnder lists the regular files under dir.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTempScopeRemovesItsFiles(t *testing.T) {
	m, err := NewModel(&config.LocusConfig{DataDirectory: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cleanup := WithTempScope(context.Background())
	written, err := m.newTempFile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(written, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// One that is never written, as for a 404 upstream: cleanup must not mind.
	if _, err := m.newTempFile(ctx); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if got := filesUnder(t, m.tempRoot()); len(got) != 0 {
		t.Fatalf("temp files left after cleanup: %v", got)
	}
}

// A cache miss on a url repo downloads into data/temp and copies into
// data/cache; once the request's scope is cleaned up, only the cache copy is left.
func TestUpstreamFetchLeavesNoTempFile(t *testing.T) {
	payload := bytes.Repeat([]byte("jar bytes\n"), 1000)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/io/accur8/lib/1.0/lib-1.0.jar" {
			w.Write(payload)
			return
		}
		http.NotFound(w, r) // the .md5 and .sha1 the checksum validation asks for
	}))
	defer upstreamSrv.Close()
	u, ok := uri.Parse(upstreamSrv.URL)
	if !ok {
		t.Fatal("bad upstream url")
	}
	cfg := &config.LocusConfig{
		DataDirectory: t.TempDir(),
		Repos:         []config.RepoConfig{{Type: "url", Name: "central", URL: u, HasURL: true}},
	}
	m, err := NewModel(cfg, upstream.NewHTTPClient(), nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cleanup := WithTempScope(context.Background())
	rc, err := m.RepoByName("central").ResolveContent(ctx, cpath.Parse("io/accur8/lib/1.0/lib-1.0.jar"), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rc.(model.TempFile); !ok {
		t.Fatalf("got %T, want a TempFile on a miss", rc)
	}
	if len(filesUnder(t, m.tempRoot())) == 0 {
		t.Fatal("expected the download in data/temp before cleanup")
	}
	cleanup()
	if got := filesUnder(t, m.tempRoot()); len(got) != 0 {
		t.Fatalf("temp files left after the request: %v", got)
	}
	cached := filesUnder(t, m.cacheRoot())
	if len(cached) == 0 {
		t.Fatal("expected the jar in data/cache")
	}
}

func TestSweepTempRemovesOnlyStale(t *testing.T) {
	m, err := NewModel(&config.LocusConfig{DataDirectory: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := m.tempRoot()
	old := time.Now().Add(-48 * time.Hour)

	oldDir := filepath.Join(root, "2026", "03", "01")
	oldFile := filepath.Join(oldDir, "stale")
	emptyOldDir := filepath.Join(root, "2026", "03", "02")
	newDir := filepath.Join(root, "2026", "12", "06")
	newFile := filepath.Join(newDir, "fresh")
	emptyNewDir := filepath.Join(root, "2026", "12", "07")
	for _, d := range []string{oldDir, emptyOldDir, newDir, emptyNewDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{oldFile, newFile} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{oldFile, oldDir, emptyOldDir, filepath.Join(root, "2026", "03")} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	n, err := m.SweepTemp(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("removed %d files, want 1", n)
	}
	for _, gone := range []string{oldFile, oldDir, emptyOldDir, filepath.Join(root, "2026", "03")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s should be gone", gone)
		}
	}
	for _, kept := range []string{newFile, emptyNewDir} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s should be kept: %v", kept, err)
		}
	}
}

// A cache hit marks its file used, so the cache sweep keeps a file that is
// still asked for however long ago it was written, and removes one that is not.
func TestCacheSweepKeepsWhatIsUsed(t *testing.T) {
	m, err := NewModel(&config.LocusConfig{
		DataDirectory: t.TempDir(),
		Repos:         []config.RepoConfig{{Type: "url", Name: "snapshots", URL: mustURI(t, "https://example.invalid/"), HasURL: true}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := m.RepoByName("snapshots")
	old := time.Now().Add(-60 * 24 * time.Hour)
	used := cpath.Parse("io/accur8/a8/1.0/a8-1.0.jar")
	unused := cpath.Parse("io/accur8/a8/0.9/a8-0.9.jar")
	for _, p := range []cpath.ContentPath{used, unused} {
		f := r.cacheLocation(p).file
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("jar"), 0o644); err != nil {
			t.Fatal(err)
		}
		for d := f; d != m.cacheRoot(); d = filepath.Dir(d) {
			if err := os.Chtimes(d, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}

	rc, err := r.defaultCachedContent(context.Background(), used)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rc.(model.CacheFile); !ok {
		t.Fatalf("got %T, want a cache hit", rc)
	}

	n, err := m.SweepCache(30 * 24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("removed %d files, want 1", n)
	}
	if _, err := os.Stat(r.cacheLocation(used).file); err != nil {
		t.Fatalf("the used file should be kept: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(r.cacheLocation(unused).file)); !os.IsNotExist(err) {
		t.Fatal("the unused file's version directory should be gone")
	}
	if _, err := os.Stat(m.cacheRoot()); err != nil {
		t.Fatalf("data/cache itself should be kept: %v", err)
	}
}

func mustURI(t *testing.T, s string) uri.Uri {
	t.Helper()
	u, ok := uri.Parse(s)
	if !ok {
		t.Fatalf("bad uri %q", s)
	}
	return u
}
