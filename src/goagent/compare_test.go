package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareReportsNameAndSize(t *testing.T) {
	dir := t.TempDir()
	writeCompareFile(t, dir, "only-local.mp4", "aa")
	writeCompareFile(t, dir, "same.mp4", "bbb")
	writeCompareFile(t, dir, "changed.mp4", "cccc")
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeCompareFile(t, dir, filepath.Join("nested", "skip.mp4"), "nope")
	if err := os.Symlink(filepath.Join(dir, "same.mp4"), filepath.Join(dir, "link.mp4")); err != nil {
		t.Fatal(err)
	}

	f := newFakeDisk()
	f.files["disk:/agent/out/same.mp4"] = []byte("bbb")
	f.files["disk:/agent/out/changed.mp4"] = []byte("c")
	f.files["disk:/agent/out/only-disk.mp4"] = []byte("dddd")
	f.files["disk:/agent/out/nested/skip.mp4"] = []byte("nope")
	c, dc := newTestClient(t, f)
	dc.Token = "secret-token-value"
	raw := fmt.Sprintf(`{"local":%q,"remote":"disk:/agent/out"}`, dir)
	res, callErr := runMCPTool(c, dc, "compare", []byte(raw), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, meta := compareBody(t, res)
	if strings.Contains(text, "secret-token-value") || strings.Contains(text, "skip.mp4") || strings.Contains(text, "link.mp4") || strings.Contains(text, "same.mp4") {
		t.Fatalf("%q", text)
	}
	want := "нет на Диске\tonly-local.mp4\t2\nтолько на Диске\tonly-disk.mp4\t4\nразмер не совпал\tchanged.mp4\t4\t1"
	if text != want || meta["found"] != 3 || meta["count"] != 3 || meta["truncated"] != false {
		t.Fatalf("%q %#v", text, meta)
	}
}

func TestCompareEmptyMatchIsNotAnError(t *testing.T) {
	dir := t.TempDir()
	writeCompareFile(t, dir, "same.txt", "hi")
	f := newFakeDisk()
	f.files["disk:/agent/out/same.txt"] = []byte("hi")
	text, meta := compareCall(t, f, dir, "disk:/agent/out", 0)
	if text != "различий нет" || meta["found"] != 0 || meta["count"] != 0 || meta["truncated"] != false {
		t.Fatalf("%q %#v", text, meta)
	}
}

func TestCompareLimitCapsTheList(t *testing.T) {
	dir := t.TempDir()
	f := newFakeDisk()
	for i := 0; i < 31; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		writeCompareFile(t, dir, name, "x")
	}
	text, meta := compareCall(t, f, dir, "disk:/agent/out", 100)
	if meta["count"] != 30 || meta["found"] != 31 || meta["truncated"] != true || strings.Contains(text, "f30.txt") {
		t.Fatalf("%q %#v", text, meta)
	}
	if !strings.HasPrefix(text, "нет на Диске\tf00.txt\t1") {
		t.Fatalf("%q", text)
	}
}

func TestCompareTrimNoteNamesTheFolder(t *testing.T) {
	dir := t.TempDir()
	f := newFakeDisk()
	text, _ := compareCall(t, f, dir, "disk:/agent/out ", 0)
	if !strings.HasPrefix(text, "пробел по краям снят: искал disk:/agent/out\nразличий нет") {
		t.Fatalf("%q", text)
	}
}

func TestCompareRejectsFileAndBadPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "one.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFakeDisk()
	f.files["disk:/agent/out/clip.mp4"] = []byte("x")
	c, dc := newTestClient(t, f)
	if _, callErr := runMCPTool(c, dc, "compare", []byte(fmt.Sprintf(`{"local":%q,"remote":"disk:/agent/out"}`, file)), t.TempDir()); callErr == nil || !strings.Contains(callErr.Message, "path is not a directory") {
		t.Fatalf("%v", callErr)
	}
	if _, callErr := runMCPTool(c, dc, "compare", []byte(fmt.Sprintf(`{"local":%q,"remote":"disk:/agent/out/clip.mp4"}`, dir)), t.TempDir()); callErr == nil || !strings.Contains(callErr.Message, "path is a file") {
		t.Fatalf("%v", callErr)
	}
	if _, callErr := runMCPTool(c, dc, "compare", []byte(`{"local":"/tmp","remote":"disk:/../x"}`), t.TempDir()); callErr == nil || !strings.Contains(callErr.Message, "remote path is invalid") {
		t.Fatalf("%v", callErr)
	}
}

func TestFileReportShowsTrimmedDiskName(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"op":"upload","local":%q,"remote":"disk:/agent/notes/note.txt "}`, src)
	res, callErr := runMCPTool(c, dc, "file", []byte(raw), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(text, "пробел по краям снят: искал disk:/agent/notes/note.txt\n") {
		t.Fatalf("%q", text)
	}
	if string(f.files["disk:/agent/notes/note.txt"]) != "hello" {
		t.Fatal("trimmed path was not used")
	}
	plain := fmt.Sprintf(`{"op":"upload","local":%q,"remote":"disk:/agent/notes/note.txt"}`, src)
	again, callErr := runMCPTool(c, dc, "file", []byte(plain), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	if strings.Contains(again["content"].([]any)[0].(map[string]any)["text"].(string), "пробел по краям") {
		t.Fatal("note without a trimmed edge")
	}

	task := executeTaskCtx(nil, c, dc, &Task{
		ID: "trim", Action: "file", Op: "upload", Local: src, Remote: "disk:/agent/notes/other.txt ",
	}, t.TempDir())
	if task.Status != "ok" || !strings.HasPrefix(task.StdoutTail, "пробел по краям снят: искал disk:/agent/notes/other.txt\n") {
		t.Fatalf("%+v", task)
	}
}

func TestDiskListShowsTrimmedFolder(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{
		"disk:/agent/out/a.mp4": {Name: "a.mp4", Path: "disk:/agent/out/a.mp4", Type: "file", Size: 2, Created: "2026-12-01T00:00:00+03:00", MediaType: "video"},
	}
	c, dc := newTestClient(t, f)
	res, callErr := runMCPTool(c, dc, "disk", []byte(`{"path":"disk:/agent/out ","sort":"modified"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(text, "пробел по краям снят: искал disk:/agent/out\n") || !strings.Contains(text, "disk:/agent/out/a.mp4") {
		t.Fatalf("%q", text)
	}
}

func compareCall(t *testing.T, f *fakeDisk, local, remote string, limit int) (string, map[string]any) {
	t.Helper()
	c, dc := newTestClient(t, f)
	args := fmt.Sprintf(`{"local":%q,"remote":%q`, local, remote)
	if limit > 0 {
		args += fmt.Sprintf(`,"limit":%d`, limit)
	}
	args += "}"
	res, callErr := runMCPTool(c, dc, "compare", []byte(args), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	return compareBody(t, res)
}

func compareBody(t *testing.T, res map[string]any) (string, map[string]any) {
	t.Helper()
	if res["isError"] == true {
		t.Fatalf("%v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, res["structuredContent"].(map[string]any)
}

func writeCompareFile(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
