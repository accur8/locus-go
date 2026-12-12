package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/accur8/locus-go/internal/config"
	"github.com/accur8/locus-go/internal/cpath"
	"github.com/accur8/locus-go/internal/model"
)

// A local repo holding tool.zst, with or without the .sha256 a publish uploads beside it, behind a
// multiplexer the way "all" fronts every real repo.
func checksumFixture(t *testing.T, payload []byte, stored string) *Model {
	t.Helper()
	repoDir := t.TempDir()
	dir := filepath.Join(repoDir, "io", "accur8", "tool", "1.0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tool-1.0-linux-amd64.zst"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if stored != "" {
		if err := os.WriteFile(filepath.Join(dir, "tool-1.0-linux-amd64.zst.sha256"), []byte(stored), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewModel(&config.LocusConfig{
		DataDirectory: t.TempDir(),
		Repos: []config.RepoConfig{
			{Type: "local", Name: "releases", Directory: repoDir, GeneratedChecksums: []string{"all"}},
			{Type: "multiplexer", Name: "all", Repos: []string{"releases"}, GeneratedChecksums: []string{"all"}},
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func contentOf(t *testing.T, rc model.RepoContent) string {
	t.Helper()
	if g, ok := rc.(model.GeneratedContent); ok {
		return g.Content
	}
	b, err := os.ReadFile(fileOf(t, rc))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A checksum is the digest of the content served, never a stored checksum file, which may name
// other bytes; the digest of cached content is kept beside it in the cache, and the next ask reads
// that. BUG-20261212-locus-head-uncached-file-slow
func TestAChecksumAlwaysMatchesTheContentAndIsKept(t *testing.T) {
	payload := []byte(strings.Repeat("a8 binary bytes\n", 4096))
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	p := cpath.Parse("io/accur8/tool/1.0/tool-1.0-linux-amd64.zst.sha256")
	ctx := context.Background()

	for _, stored := range []string{"", "0000-a-stored-checksum-of-other-bytes  tool-1.0-linux-amd64.zst\n"} {
		m := checksumFixture(t, payload, stored)
		for _, name := range []string{"releases", "all"} {
			for i := 0; i < 2; i++ { // the second ask reads the kept checksum
				rc, err := m.RepoByName(name).ResolveContent(ctx, p, true)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got := strings.TrimSpace(contentOf(t, rc)); got != want {
					t.Fatalf("%s (stored %q), ask %d: served %q, want the content's %s", name, stored, i+1, got, want)
				}
			}
		}
		kept, err := os.ReadFile(m.RepoByName("releases").cacheLocation(p.AppendExtension(keptChecksumExt)).file)
		if err != nil || string(kept) != want {
			t.Fatalf("kept checksum %q (%v), want %s", kept, err, want)
		}
	}
}

// A resolve whose client has gone (its context cancelled) still runs to its end, so what it
// fetched is there for the next client. BUG-20261212-locus-head-uncached-file-slow
func TestAResolveOutlivesItsClient(t *testing.T) {
	m := checksumFixture(t, []byte("payload"), "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rc, err := m.RepoByName("all").ResolveContent(ctx, cpath.Parse("io/accur8/tool/1.0/tool-1.0-linux-amd64.zst"), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := contentOf(t, rc); got != "payload" {
		t.Fatalf("served %q, want the artifact", got)
	}
}
