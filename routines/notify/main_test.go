package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestNotifyKeepsFinderWidgetAndCapsAt150(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOAGENT_WORKDIR", dir)
	file := filepath.Join(dir, "list.txt")
	if err := os.WriteFile(file, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxNotes+1; i++ {
		res := addNote(Args{Text: fmtNum(i), Level: "ok"})
		if res.Status != "ok" {
			t.Fatalf("%d %+v", i, res)
		}
	}
	last := addNote(Args{Text: "список скачан", Title: "Документы", Level: "ok", Path: file})
	if last.Status != "ok" || last.Count != maxNotes {
		t.Fatalf("%+v", last)
	}
	notes := readFile(t, filepath.Join(dir, "state", "notifications.json"))
	if len(notes) != maxNotes {
		t.Fatalf("len %d", len(notes))
	}
	if notes[0].Text != "список скачан" || notes[0].Widget != "finder" || notes[0].Path != file || notes[0].Level != "ok" {
		t.Fatalf("newest %+v", notes[0])
	}
	if notes[len(notes)-1].Text == "0" {
		t.Fatal("oldest note was kept past the cap")
	}
}

func TestNotifyRejectsMissingFileAndUnknownWidget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOAGENT_WORKDIR", dir)
	missing := addNote(Args{Text: "готово", Path: filepath.Join(dir, "nope")})
	if missing.Status != "error" {
		t.Fatalf("%+v", missing)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "notifications.json")); !os.IsNotExist(err) {
		t.Fatal("note was stored for a missing file")
	}
	unknown := addNote(Args{Text: "x", Widget: "play", Path: dir})
	if unknown.Status != "error" || unknown.Error != "unknown widget play" {
		t.Fatalf("%+v", unknown)
	}
}

func TestNotifyPicksUpRootFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOAGENT_WORKDIR", dir)
	old := []byte("[\n  {\"id\":\"old\",\"text\":\"было в корне\",\"level\":\"info\"}\n]\n")
	if err := os.WriteFile(filepath.Join(dir, "notifications.json"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	res := addNote(Args{Text: "новое"})
	if res.Status != "ok" || res.Count != 2 {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "notifications.json")); !os.IsNotExist(err) {
		t.Fatal("root list remains")
	}
	notes := readFile(t, filepath.Join(dir, "state", "notifications.json"))
	if notes[0].Text != "новое" || notes[1].Text != "было в корне" {
		t.Fatalf("%+v", notes)
	}
}

func TestNotifyEmptyText(t *testing.T) {
	t.Setenv("GOAGENT_WORKDIR", t.TempDir())
	res := addNote(Args{Text: "  "})
	if res.Status != "error" || res.Error != "text is required" {
		t.Fatalf("%+v", res)
	}
}

func readFile(t *testing.T, path string) []Note {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var notes []Note
	if err := json.Unmarshal(b, &notes); err != nil {
		t.Fatal(err)
	}
	return notes
}

func fmtNum(n int) string {
	return fmtInt(n)
}

func fmtInt(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
