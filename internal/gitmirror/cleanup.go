package gitmirror

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// CleanLegacyCache removes legacy mirrors/ and worktrees/ directories left under
// dataDir before the git cache was split onto its own volume (qits-6000).
// It never touches transcripts/ or any other entry in dataDir, and does nothing
// when dataDir and cacheDir refer to the same directory. Errors are logged and
// ignored so startup is never blocked by cleanup.
func CleanLegacyCache(dataDir, cacheDir string, log *slog.Logger) {
	if strings.TrimSpace(dataDir) == "" {
		return
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return
	}
	if strings.TrimSpace(cacheDir) != "" {
		absCache, err := filepath.Abs(cacheDir)
		if err != nil {
			return
		}
		if sameDirectory(absData, absCache) {
			return
		}
	}
	for _, sub := range []string{"mirrors", "worktrees"} {
		target := filepath.Join(absData, sub)
		if _, err := os.Lstat(target); err != nil {
			if !errors.Is(err, os.ErrNotExist) && log != nil {
				log.Warn("could not inspect legacy git cache directory", "path", target, "error", err)
			}
			continue
		}
		if err := os.RemoveAll(target); err != nil {
			if log != nil {
				log.Warn("could not remove legacy git cache directory", "path", target, "error", err)
			}
			continue
		}
		if log != nil {
			log.Info("removed legacy git cache directory", "path", target)
		}
	}
}

func sameDirectory(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		if rb, err := filepath.EvalSymlinks(b); err == nil && ra == rb {
			return true
		}
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}
