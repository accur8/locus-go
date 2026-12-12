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

// A checksum the repo has is served as it is, not generated from the whole artifact; a checksum
// the repo lacks is generated. BUG-20261212-locus-head-uncached-file-slow
func TestAStoredChecksumIsServedNotGenerated(t *testing.T) {
	payload := []byte(strings.Repeat("a8 binary bytes\n", 4096))
	sum := sha256.Sum256(payload)
	generated := hex.EncodeToString(sum[:])
	p := cpath.Parse("io/accur8/tool/1.0/tool-1.0-linux-amd64.zst.sha256")
	ctx := context.Background()

	// The stored file differs from what generating would give, so which one was served shows.
	m := checksumFixture(t, payload, "stored-checksum  tool-1.0-linux-amd64.zst\n")
	for _, name := range []string{"releases", "all"} {
		rc, err := m.RepoByName(name).ResolveContent(ctx, p, true)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := contentOf(t, rc); !strings.HasPrefix(got, "stored-checksum") {
			t.Fatalf("%s: served %q, want the stored checksum", name, got)
		}
	}

	m = checksumFixture(t, payload, "")
	for _, name := range []string{"releases", "all"} {
		rc, err := m.RepoByName(name).ResolveContent(ctx, p, true)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.TrimSpace(contentOf(t, rc)); got != generated {
			t.Fatalf("%s: served %q, want the generated %s", name, got, generated)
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
