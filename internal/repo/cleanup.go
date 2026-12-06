package repo

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Every fetch from an upstream repository lands in a file under data/temp
// (newTempFile). A file that is cached is copied into data/cache, so the temp
// file is never needed once its request has answered. Before this, nothing
// removed them: locus2's data/temp on a8-apps grew to 33G in 50,320 files and
// filled the disk (BUG-20261206-a8-apps-disk-full-locus2).
//
// Two things remove them now: the request's temp scope, when the request is
// done, and SweepTemp, for whatever a crash or a request without a scope left.
//
// data/cache holds a copy of every file locus has served from an upstream or
// S3 repository, and nothing pruned it either: on a8-apps it held 14G, nearly
// all snapshots, whose only copy that matters is in S3. Every cached file can
// be fetched again, so SweepCache removes the ones nobody has asked for in a
// while. A cache hit marks its file's use (markCacheUse) by its mtime, which
// nothing serves, rather than its atime, which a relatime or noatime mount
// does not keep reliably.

type tempScopeKey struct{}

type tempScope struct {
	mu    sync.Mutex
	files []string
}

// WithTempScope returns a ctx in which every temp file newTempFile makes is
// recorded, and a cleanup that removes them. Call the cleanup once the
// response has been written: a TempFile answer is served from its temp file.
func WithTempScope(ctx context.Context) (context.Context, func()) {
	s := &tempScope{}
	return context.WithValue(ctx, tempScopeKey{}, s), s.cleanup
}

func recordTempFile(ctx context.Context, file string) {
	if s, ok := ctx.Value(tempScopeKey{}).(*tempScope); ok {
		s.mu.Lock()
		s.files = append(s.files, file)
		s.mu.Unlock()
	}
}

func (s *tempScope) cleanup() {
	s.mu.Lock()
	files := s.files
	s.files = nil
	s.mu.Unlock()
	for _, f := range files {
		// A temp file that was never written (a 404 upstream) does not exist.
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("unable to remove temp file", "file", f, "err", err)
		}
	}
}

// SweepTemp removes every file under data/temp last modified more than maxAge
// ago, and the empty directories as old.
func (m *Model) SweepTemp(maxAge time.Duration) (int, error) {
	return pruneOlder(m.tempRoot(), time.Now().Add(-maxAge))
}

// SweepCache removes every file under data/cache not used (markCacheUse) or
// written in maxAge, and the empty directories as old.
func (m *Model) SweepCache(maxAge time.Duration) (int, error) {
	return pruneOlder(m.cacheRoot(), time.Now().Add(-maxAge))
}

// cacheUseResolution is how stale a cache file's mark may get before a hit
// writes a new one, so a busy file costs one write an hour, not one a request.
const cacheUseResolution = time.Hour

// markCacheUse records that a cache file was just served, by its mtime.
func markCacheUse(file string, modTime time.Time) {
	now := time.Now()
	if now.Sub(modTime) < cacheUseResolution {
		return
	}
	if err := os.Chtimes(file, now, now); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("unable to mark cache file used", "file", file, "err", err)
	}
}

// pruneOlder removes every file under root last modified before cutoff, and
// every directory that was already that old, once empty. A directory newer
// than cutoff is kept even when empty, so a request that has just made it does
// not lose it before it writes its file. root itself is kept.
func pruneOlder(root string, cutoff time.Time) (removed int, err error) {
	// A directory's age is read when the walk reaches it, before its files
	// are removed: removing them would make it look new.
	var dirs []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if errors.Is(werr, fs.ErrNotExist) {
				return nil
			}
			return werr
		}
		if d.IsDir() {
			if path != root {
				if info, ierr := d.Info(); ierr == nil && info.ModTime().Before(cutoff) {
					dirs = append(dirs, path)
				}
			}
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil // removed meanwhile
		}
		if info.ModTime().Before(cutoff) {
			if rerr := os.Remove(path); rerr == nil {
				removed++
			} else if !errors.Is(rerr, fs.ErrNotExist) {
				slog.Warn("unable to remove stale file", "file", path, "err", rerr)
			}
		}
		return nil
	})
	// Deepest first, so a day's directory empties before its month's.
	for i := len(dirs) - 1; i >= 0; i-- {
		os.Remove(dirs[i]) // fails, harmlessly, when not empty
	}
	return removed, err
}

// SweepPolicy says how old a file in data/temp and in data/cache may get, and
// how often to sweep.
type SweepPolicy struct {
	TempMaxAge  time.Duration
	CacheMaxAge time.Duration
	Interval    time.Duration
}

// RunSweeper sweeps data/temp and data/cache now and then every
// policy.Interval until ctx ends.
func (m *Model) RunSweeper(ctx context.Context, policy SweepPolicy) {
	sweep := func() {
		for _, s := range []struct {
			name string
			dir  string
			fn   func(time.Duration) (int, error)
			age  time.Duration
		}{
			{"temp", m.tempRoot(), m.SweepTemp, policy.TempMaxAge},
			{"cache", m.cacheRoot(), m.SweepCache, policy.CacheMaxAge},
		} {
			n, err := s.fn(s.age)
			if err != nil {
				slog.Warn(s.name+" sweep failed", "dir", s.dir, "err", err)
			}
			if n > 0 {
				slog.Info(s.name+" sweep removed stale files", "dir", s.dir, "count", n, "maxAge", s.age.String())
			}
		}
	}
	sweep()
	t := time.NewTicker(policy.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}
