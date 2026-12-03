package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := expandPath("~/Projects/App"); got != filepath.Join(home, "Projects/App") {
		t.Fatalf("got %q", got)
	}
}

func TestShowFileSelectsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(path, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	res := showWith(path, func(args ...string) error {
		got = append([]string{}, args...)
		return nil
	})
	if res.Status != "ok" || res.Kind != "file" || res.Path != path {
		t.Fatalf("%+v", res)
	}
	if strings.Join(got, " ") != "open -R "+path {
		t.Fatalf("args %q", strings.Join(got, " "))
	}
}

func TestShowDirectoryOpensIt(t *testing.T) {
	dir := t.TempDir()
	var got []string
	res := showWith(dir, func(args ...string) error {
		got = append([]string{}, args...)
		return nil
	})
	if res.Status != "ok" || res.Kind != "dir" {
		t.Fatalf("%+v", res)
	}
	if strings.Join(got, " ") != "open "+dir {
		t.Fatalf("args %q", strings.Join(got, " "))
	}
}

func TestShowMissingPathDoesNotOpen(t *testing.T) {
	res := showWith(filepath.Join(t.TempDir(), "nope"), func(args ...string) error {
		t.Fatal("finder was opened")
		return nil
	})
	if res.Status != "error" || res.Error == "" {
		t.Fatalf("%+v", res)
	}
}

func TestShowEmptyPath(t *testing.T) {
	res := showWith("  ", func(args ...string) error {
		t.Fatal("finder was opened")
		return nil
	})
	if res.Status != "error" || res.Error != "path is required" {
		t.Fatalf("%+v", res)
	}
}
