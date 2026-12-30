package gitmirror

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestCleanLegacyCacheRemovesMirrorsAndWorktreesKeepingTranscripts(t *testing.T) {
	dataDir := t.TempDir()
	cacheDir := t.TempDir()

	// Populate legacy mirrors/ and worktrees/ alongside transcripts/ and an extra file.
	legacyFiles := []string{
		filepath.Join(dataDir, "mirrors", "repo-1.git", "HEAD"),
		filepath.Join(dataDir, "worktrees", "repo-1", "wt-1", "file.txt"),
	}
	keepFiles := []string{
		filepath.Join(dataDir, "transcripts", "agent-1", "session-1.jsonl"),
		filepath.Join(dataDir, "keep.txt"),
	}
	for _, p := range append(legacyFiles, keepFiles...) {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("content\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	CleanLegacyCache(dataDir, cacheDir, quietLogger())

	for _, sub := range []string{"mirrors", "worktrees"} {
		if _, err := os.Stat(filepath.Join(dataDir, sub)); !os.IsNotExist(err) {
			t.Fatalf("expected legacy %s to be removed, stat err = %v", sub, err)
		}
	}
	for _, p := range keepFiles {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected %s to remain intact: %v", p, err)
		}
		if string(got) != "content\n" {
			t.Fatalf("unexpected content in %s: %q", p, got)
		}
	}

	// Second run when legacy directories are already gone is a safe no-op.
	CleanLegacyCache(dataDir, cacheDir, quietLogger())
	for _, p := range keepFiles {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s to remain after second run: %v", p, err)
		}
	}
}

func TestCleanLegacyCacheSkipsWhenCacheDirMatchesDataDir(t *testing.T) {
	dataDir := t.TempDir()
	mirrorFile := filepath.Join(dataDir, "mirrors", "repo-1.git", "HEAD")
	worktreeFile := filepath.Join(dataDir, "worktrees", "repo-1", "wt-1", "file.txt")
	for _, p := range []string{mirrorFile, worktreeFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("active\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	// Direct match and uncleaned path match.
	CleanLegacyCache(dataDir, dataDir, quietLogger())
	CleanLegacyCache(dataDir, filepath.Join(dataDir, "."), quietLogger())

	// Symlink pointing to dataDir.
	link := filepath.Join(t.TempDir(), "cache-link")
	if err := os.Symlink(dataDir, link); err != nil {
		t.Fatal(err)
	}
	CleanLegacyCache(dataDir, link, quietLogger())

	for _, p := range []string{mirrorFile, worktreeFile} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected active cache %s to remain when cacheDir == dataDir: %v", p, err)
		}
	}
}

func TestCleanLegacyCacheEmptyDataDirNoOp(t *testing.T) {
	CleanLegacyCache("", t.TempDir(), quietLogger())
}
