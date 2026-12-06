package repo

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/accur8/locus-go/internal/cpath"
	"github.com/accur8/locus-go/internal/model"
)

// npmDocumentGenerator answers an npm package's document on demand, the way
// mavenMetadataGenerator answers maven-metadata.xml: from what is in the
// repository at the time of asking. Nothing is stored, so the document is right
// after every upload without anything being written a second time.
//
// A repository's npm packages are under npm/, laid out as the npm registry
// lays out its own:
//
//	npm/<name>/-/<file>.tgz            a version's tarball, as `npm pack` makes it
//	npm/@<scope>/<name>/-/<file>.tgz   the same for a scoped package
//	npm/<name>, npm/@<scope>/<name>    the package's document, generated here
//
// So a project names the registry for a scope in its .npmrc,
//
//	@accur8:registry=https://<host>/repos/all/npm/
//
// and `npm install @accur8/mesh` asks for npm/@accur8%2fmesh, which the server
// reads as npm/@accur8/mesh.
//
// A version is what the tarball's own package/package.json says, not what the
// file is called: the document's entry for a version is that package.json, so
// npm sees the version's dependencies, with dist added (the tarball's address,
// its SHA-1 as shasum and its SHA-512 as integrity). The latest is the tarball
// last uploaded. A tarball whose package.json names another package, or cannot
// be read, is left out.
type npmDocumentGenerator struct{}

// npmPackageName returns the package a document path is for, "" for a path
// that is not a package's document.
func npmPackageName(p cpath.ContentPath) string {
	if p.IsDir || len(p.Parts) < 2 || p.Parts[0] != "npm" {
		return ""
	}
	switch {
	case len(p.Parts) == 2 && !strings.HasPrefix(p.Parts[1], "@") && p.Parts[1] != "-":
		return p.Parts[1]
	case len(p.Parts) == 3 && strings.HasPrefix(p.Parts[1], "@") && p.Parts[2] != "-":
		return p.Parts[1] + "/" + p.Parts[2]
	}
	return ""
}

func (npmDocumentGenerator) CanGenerateFor(p cpath.ContentPath) bool {
	return npmPackageName(p) != ""
}

func (npmDocumentGenerator) ExtraEntries(_ []model.DirectoryEntry, _ model.ResolvedRepo) []model.DirectoryEntry {
	return nil
}

// npmTarball is what a tarball says of itself. A repository writes a path once,
// so what was read of a tarball stays true and is kept for the life of the
// process.
type npmTarball struct {
	manifest  map[string]any // the tarball's package/package.json
	shasum    string         // SHA-1, hex
	integrity string         // "sha512-" and the SHA-512 in base64
}

var npmTarballs sync.Map // "<repo name>/<path>" -> *npmTarball, or nil for a tarball that cannot be read

var errNoPackageJSON = errors.New("the tarball has no package.json one directory down")

// readNpmTarball reads the checksums and the package.json of the tarball at file.
func readNpmTarball(file string) (*npmTarball, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// The checksums are of the whole file; then the file is read again as a tarball.
	h1, h512 := sha1.New(), sha512.New()
	if _, err := io.Copy(io.MultiWriter(h1, h512), f); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	var manifest map[string]any
	tr := tar.NewReader(gz)
	for manifest == nil {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, errNoPackageJSON
		}
		if err != nil {
			return nil, err
		}
		// npm pack puts the package under one directory, "package/".
		parts := strings.Split(strings.TrimPrefix(hdr.Name, "./"), "/")
		if hdr.Typeflag != tar.TypeReg || len(parts) != 2 || parts[1] != "package.json" {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(tr, 4<<20))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return nil, err
		}
	}
	return &npmTarball{
		manifest:  manifest,
		shasum:    hex.EncodeToString(h1.Sum(nil)),
		integrity: "sha512-" + base64.StdEncoding.EncodeToString(h512.Sum(nil)),
	}, nil
}

func (npmDocumentGenerator) Generate(ctx context.Context, context0 string, p cpath.ContentPath, repo model.ResolvedRepo) (model.RepoContent, error) {
	name := npmPackageName(p)
	dir := cpath.New(append(append([]string{}, p.Parts...), "-"), true)
	entries, found, err := repo.Entries(ctx, dir)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	type version struct {
		version  string
		modified string
		epoch    int64
		entry    map[string]any
	}
	var versions []version
	for _, e := range entries {
		if e.IsDirectory || e.Generated || !strings.HasSuffix(strings.ToLower(e.Name), ".tgz") {
			continue
		}
		path := cpath.New(append(append([]string{}, dir.Parts...), e.Name), false)
		key := context0 + "/" + path.FullPath()
		var tb *npmTarball
		if v, ok := npmTarballs.Load(key); ok {
			tb, _ = v.(*npmTarball)
		} else {
			file, err := resolveContentAsFile(ctx, repo, path)
			if err != nil {
				return nil, err
			}
			if file == "" {
				continue // listed and gone: not remembered, the next request looks again
			}
			if tb, err = readNpmTarball(file); err != nil {
				model.LogFrom(ctx).Warn("npm: "+path.FullPath()+" is left out of the document of "+name, err)
				tb = nil
			}
			npmTarballs.Store(key, tb)
		}
		if tb == nil {
			continue
		}
		v, _ := tb.manifest["version"].(string)
		if n, _ := tb.manifest["name"].(string); n != name || v == "" {
			continue
		}
		entry := make(map[string]any, len(tb.manifest)+1)
		for k, val := range tb.manifest {
			entry[k] = val
		}
		entry["dist"] = map[string]any{
			"tarball":   model.BaseURLFrom(ctx) + context0 + "/" + path.FullPath(),
			"shasum":    tb.shasum,
			"integrity": tb.integrity,
		}
		ver := version{version: v, entry: entry}
		if e.LastModified != nil {
			ver.epoch = e.LastModified.Epoch()
			ver.modified = e.LastModified.UTC()
		}
		versions = append(versions, ver)
	}
	if len(versions) == 0 {
		return nil, nil
	}
	// The latest is the tarball last uploaded; the version breaks a tie.
	sort.SliceStable(versions, func(i, j int) bool {
		if versions[i].epoch != versions[j].epoch {
			return versions[i].epoch < versions[j].epoch
		}
		return versions[i].version < versions[j].version
	})
	byVersion := map[string]any{}
	times := map[string]any{}
	for _, v := range versions {
		byVersion[v.version] = v.entry // a version in two tarballs: the later upload
		if v.modified != "" {
			times[v.version] = v.modified
		}
	}
	latest := versions[len(versions)-1]
	if latest.modified != "" {
		times["modified"] = latest.modified
	}
	doc, err := json.Marshal(map[string]any{
		"name":      name,
		"dist-tags": map[string]any{"latest": latest.version},
		"versions":  byVersion,
		"time":      times,
	})
	if err != nil {
		return nil, err
	}
	return model.GeneratedContent{R: repo, ContentType: model.CTJson, Content: string(doc)}, nil
}
