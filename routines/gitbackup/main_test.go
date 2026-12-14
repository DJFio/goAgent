package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitInit(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
}

func headCount(t *testing.T, repo string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-list", "--count", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("rev-list: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := expandPath("~/Projects/App"); got != filepath.Join(home, "Projects/App") {
		t.Fatalf("got %q", got)
	}
}

func TestRunSnapshotMissingAndEmpty(t *testing.T) {
	missing := runSnapshot(filepath.Join(t.TempDir(), "nope"), t.TempDir())
	if missing.Status != "error" {
		t.Fatalf("missing: %+v", missing)
	}

	repo := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, repo)
	empty := runSnapshot(repo, t.TempDir())
	if empty.Status != "error" || empty.Error != "nothing to snapshot" {
		t.Fatalf("empty: %+v", empty)
	}
}

func TestRunSnapshotCommitsOnlyWhenDirty(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	art := t.TempDir()

	first := runSnapshot(repo, art)
	if first.Status != "ok" || first.Mode != "git-bundle" || first.Commit == "" {
		t.Fatalf("first: %+v", first)
	}
	if st, err := os.Stat(first.Artifact); err != nil || st.Size() == 0 {
		t.Fatalf("artifact: %v %+v", err, st)
	}

	second := runSnapshot(repo, art)
	if second.Status != "ok" || second.Commit != "" {
		t.Fatalf("clean tree must snapshot without a new commit: %+v", second)
	}
	if got := headCount(t, repo); got != "1" {
		t.Fatalf("commit count %s, want 1", got)
	}
}
