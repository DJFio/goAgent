package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkJSONLeavesTheRoot(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"mcp.json", "plugins.state.json", "allowlist.pending.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{\"processed\":{\"old\":true}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	kept := []byte("{\"processed\":{\"keep\":true}}\n")
	if err := os.WriteFile(filepath.Join(dir, "state", "state.json"), kept, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notifications.json"), []byte(`[{"id":"a","text":"old"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state", "notifications.json"), []byte(`[{"id":"b","text":"new"}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	migrateWorkJSON(dir)

	for _, name := range []string{"mcp.json", "plugins.state.json", "allowlist.pending.json", "notifications.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s stayed in the root", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "mcp.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "plugins.state.json")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "state", "state.json"))
	if err != nil || !bytes.Equal(got, kept) {
		t.Fatalf("state overwritten: %s %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatal("root state was removed even though state/state.json already existed")
	}
	notes, err := os.ReadFile(filepath.Join(dir, "state", "notifications.json"))
	if err != nil || !bytes.Contains(notes, []byte(`"a"`)) || !bytes.Contains(notes, []byte(`"b"`)) {
		t.Fatalf("notes %s %v", notes, err)
	}
}

func TestAdoptConfigMovesLegacyFile(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "config.json")
	if err := os.WriteFile(old, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "config", "config.json")
	if got := adoptConfig(next); got != next {
		t.Fatal(got)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("legacy config remains")
	}
	if _, err := os.Stat(next); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "custom.json")
	if adoptConfig(other) != other {
		t.Fatal("custom path changed")
	}
	if got := adoptConfig(old); got != next {
		t.Fatalf("old flag %s", got)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("custom path was created")
	}
}

func TestAdoptConfigRelocatesExplicitLegacyPath(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "config.json")
	if err := os.WriteFile(old, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "config", "config.json")
	if got := adoptConfig(old); got != next {
		t.Fatalf("%s", got)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("legacy config remains")
	}
	if _, err := os.Stat(next); err != nil {
		t.Fatal(err)
	}
}
