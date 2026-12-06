package repo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/accur8/locus-go/internal/config"
	"github.com/accur8/locus-go/internal/cpath"
	"github.com/accur8/locus-go/internal/model"
)

// npmTarballBytes is a tarball as `npm pack` makes one: package/package.json and a file.
func npmTarballBytes(t *testing.T, manifest string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{"package/index.js": "export const x = 1;\n", "package/package.json": manifest} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Two local repos, releases and snapshots, behind a multiplexer, as "all"
// fronts the real ones.
func npmFixture(t *testing.T) (m *Model, releases, snapshots string) {
	t.Helper()
	releases, snapshots = t.TempDir(), t.TempDir()
	cfg := &config.LocusConfig{
		DataDirectory: t.TempDir(),
		Repos: []config.RepoConfig{
			{Type: "local", Name: "releases", Directory: releases, GeneratedChecksums: []string{"all"}},
			{Type: "local", Name: "snapshots", Directory: snapshots, GeneratedChecksums: []string{"all"}},
			{Type: "multiplexer", Name: "all", Repos: []string{"releases", "snapshots"}, RepoForWrites: "snapshots", GeneratedChecksums: []string{"all"}},
		},
	}
	m, err := NewModel(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return m, releases, snapshots
}

func putNpmTarball(t *testing.T, repoDir, pkgPath, file string, body []byte, modified time.Time) {
	t.Helper()
	dir := filepath.Join(repoDir, "npm", filepath.FromSlash(pkgPath), "-")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

type npmDoc struct {
	Name     string            `json:"name"`
	DistTags map[string]string `json:"dist-tags"`
	Time     map[string]string `json:"time"`
	Versions map[string]struct {
		Name         string            `json:"name"`
		Version      string            `json:"version"`
		Dependencies map[string]string `json:"dependencies"`
		Dist         struct {
			Tarball   string `json:"tarball"`
			Shasum    string `json:"shasum"`
			Integrity string `json:"integrity"`
		} `json:"dist"`
	} `json:"versions"`
}

// document asks repo for a package's document, as GET /repos/<repo>/<path> does.
func document(t *testing.T, m *Model, repoName, path string) (*npmDoc, bool) {
	t.Helper()
	ctx := model.WithBaseURL(context.Background(), "https://locus.example")
	rc, err := m.RepoByName(repoName).ResolveContent(ctx, cpath.Parse(path), true)
	if err != nil {
		t.Fatal(err)
	}
	if rc == nil {
		return nil, false
	}
	gc, ok := rc.(model.GeneratedContent)
	if !ok || gc.ContentType != model.CTJson {
		t.Fatalf("%s answered %T with type %q, want generated JSON", path, rc, gc.ContentType)
	}
	var doc npmDoc
	if err := json.Unmarshal([]byte(gc.Content), &doc); err != nil {
		t.Fatalf("%s is not JSON: %v\n%s", path, err, gc.Content)
	}
	return &doc, true
}

// A package's document is made from the tarballs that are there, at the time of asking.
func TestNpmDocumentIsGeneratedFromTheTarballs(t *testing.T) {
	m, releases, snapshots := npmFixture(t)
	if _, found := document(t, m, "all", "npm/@accur8/mesh"); found {
		t.Fatal("a document for a package with no tarball")
	}
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	one := npmTarballBytes(t, `{"name":"@accur8/mesh","version":"0.1.0","type":"module","main":"dist/src/index.js","dependencies":{"left-pad":"^1.3.0"}}`)
	putNpmTarball(t, releases, "@accur8/mesh", "accur8-mesh-0.1.0.tgz", one, t0)

	doc, found := document(t, m, "all", "npm/@accur8/mesh")
	if !found {
		t.Fatal("no document")
	}
	v := doc.Versions["0.1.0"]
	sum1, sum512 := sha1.Sum(one), sha512.Sum512(one)
	if doc.Name != "@accur8/mesh" || doc.DistTags["latest"] != "0.1.0" || len(doc.Versions) != 1 ||
		v.Name != "@accur8/mesh" || v.Version != "0.1.0" || v.Dependencies["left-pad"] != "^1.3.0" ||
		v.Dist.Tarball != "https://locus.example/repos/all/npm/@accur8/mesh/-/accur8-mesh-0.1.0.tgz" ||
		v.Dist.Shasum != hex.EncodeToString(sum1[:]) ||
		v.Dist.Integrity != "sha512-"+base64.StdEncoding.EncodeToString(sum512[:]) ||
		doc.Time["0.1.0"] != "2026-12-05T10:00:00Z" || doc.Time["modified"] != "2026-12-05T10:00:00Z" {
		t.Fatalf("the document of one version: %+v", doc)
	}

	// A second version, uploaded later to the other repository: nothing was written again, and
	// the document has both and names the later upload as the latest, whatever its number.
	two := npmTarballBytes(t, `{"name":"@accur8/mesh","version":"0.0.9-hotfix"}`)
	putNpmTarball(t, snapshots, "@accur8/mesh", "accur8-mesh-0.0.9-hotfix.tgz", two, t0.Add(time.Hour))
	// Left out: a tarball of another package, a file that is not a tarball, a tarball with no package.json.
	putNpmTarball(t, releases, "@accur8/mesh", "other-1.0.0.tgz", npmTarballBytes(t, `{"name":"other","version":"1.0.0"}`), t0.Add(2*time.Hour))
	putNpmTarball(t, releases, "@accur8/mesh", "notes.txt", []byte("not a tarball"), t0.Add(2*time.Hour))
	putNpmTarball(t, releases, "@accur8/mesh", "broken.tgz", []byte("not gzip"), t0.Add(2*time.Hour))

	doc, _ = document(t, m, "all", "npm/@accur8/mesh")
	if len(doc.Versions) != 2 || doc.DistTags["latest"] != "0.0.9-hotfix" ||
		doc.Versions["0.0.9-hotfix"].Dist.Tarball != "https://locus.example/repos/all/npm/@accur8/mesh/-/accur8-mesh-0.0.9-hotfix.tgz" {
		t.Fatalf("the document of two versions: %+v", doc)
	}
	// Through one repository the document has that repository's versions.
	doc, _ = document(t, m, "releases", "npm/@accur8/mesh")
	if len(doc.Versions) != 1 || doc.DistTags["latest"] != "0.1.0" ||
		doc.Versions["0.1.0"].Dist.Tarball != "https://locus.example/repos/releases/npm/@accur8/mesh/-/accur8-mesh-0.1.0.tgz" {
		t.Fatalf("the document through releases: %+v", doc)
	}
	// The tarball the document names is served.
	rc, err := m.RepoByName("all").ResolveContent(context.Background(), cpath.Parse("npm/@accur8/mesh/-/accur8-mesh-0.1.0.tgz"), true)
	if err != nil || rc == nil {
		t.Fatalf("the tarball: %v, %v", rc, err)
	}
	if got, _ := os.ReadFile(fileOf(t, rc)); !bytes.Equal(got, one) {
		t.Fatal("the tarball served is not the tarball put")
	}
}

// A package without a scope, and the paths that are not a package's document.
func TestNpmDocumentPaths(t *testing.T) {
	m, releases, _ := npmFixture(t)
	putNpmTarball(t, releases, "left-pad", "left-pad-1.3.0.tgz", npmTarballBytes(t, `{"name":"left-pad","version":"1.3.0"}`), time.Now())
	if doc, found := document(t, m, "all", "npm/left-pad"); !found || doc.Name != "left-pad" || doc.DistTags["latest"] != "1.3.0" {
		t.Fatalf("the document of a package without a scope: %+v", doc)
	}
	g := npmDocumentGenerator{}
	for path, want := range map[string]bool{
		"npm/left-pad":                        true,
		"npm/@accur8/mesh":                    true,
		"npm/@accur8":                         false, // a scope, not a package
		"npm/left-pad/":                       false, // a directory: its listing
		"npm/@accur8/mesh/-":                  false,
		"npm/@accur8/mesh/-/mesh-0.1.0.tgz":   false,
		"npm/left-pad/-":                      false,
		"io/accur8/npm/left-pad":              false,
		"npm":                                 false,
		"io/accur8/mesh_3/maven-metadata.xml": false,
	} {
		if got := g.CanGenerateFor(cpath.Parse(path)); got != want {
			t.Errorf("CanGenerateFor(%q) = %v, want %v", path, got, want)
		}
	}
}
