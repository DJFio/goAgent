package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadWindowSkipsTheRest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runReadTool(nil, []byte(`{"path":"`+path+`","offset":2,"limit":2}`))
	if err != nil {
		t.Fatal(err)
	}
	text := got["content"].([]any)[0].(map[string]any)["text"].(string)
	meta := got["structuredContent"].(map[string]any)
	if text != "two\nthree" || meta["total_lines"] != 4 || meta["truncated"] != true {
		t.Fatalf("%q %#v", text, meta)
	}
	all, err := runReadTool(nil, []byte(`{"path":"`+path+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	whole := all["content"].([]any)[0].(map[string]any)["text"].(string)
	if whole != "one\ntwo\nthree\nfour" || all["structuredContent"].(map[string]any)["truncated"] != false {
		t.Fatalf("%q %#v", whole, all["structuredContent"])
	}
}

func TestReadTailFromEnd(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.txt")
	var body strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&body, "L%d\n", i)
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runReadTool(nil, []byte(`{"path":"`+path+`","offset":-80,"limit":80}`))
	if err != nil {
		t.Fatal(err)
	}
	text := got["content"].([]any)[0].(map[string]any)["text"].(string)
	meta := got["structuredContent"].(map[string]any)
	if text != strings.TrimRight(body.String(), "\n") || meta["offset"] != 1 || meta["total_lines"] != 10 || meta["truncated"] != false {
		t.Fatalf("whole tail %q %#v", text, meta)
	}
	tail, err := runReadTool(nil, []byte(`{"path":"`+path+`","offset":-2,"limit":80}`))
	if err != nil {
		t.Fatal(err)
	}
	text = tail["content"].([]any)[0].(map[string]any)["text"].(string)
	meta = tail["structuredContent"].(map[string]any)
	if text != "L9\nL10" || meta["offset"] != 9 || meta["total_lines"] != 10 || meta["truncated"] != true {
		t.Fatalf("last two %q %#v", text, meta)
	}
	short, err := runReadTool(nil, []byte(`{"path":"`+path+`","offset":-80,"limit":3}`))
	if err != nil {
		t.Fatal(err)
	}
	text = short["content"].([]any)[0].(map[string]any)["text"].(string)
	meta = short["structuredContent"].(map[string]any)
	if text != "L8\nL9\nL10" || meta["offset"] != 8 || meta["limit"] != 3 {
		t.Fatalf("limit wins %q %#v", text, meta)
	}
	if _, err := runReadTool(nil, []byte(`{"path":"`+path+`","limit":-1}`)); err == nil || !strings.Contains(err.Message, "limit") {
		t.Fatalf("negative limit %v", err)
	}
}

func TestReadRejectsDirectoryAndBinary(t *testing.T) {
	dir := t.TempDir()
	if _, err := runReadTool(nil, []byte(`{"path":"`+dir+`"}`)); err == nil {
		t.Fatal("directory accepted")
	}
	bin := filepath.Join(dir, "bin.dat")
	if err := os.WriteFile(bin, []byte{'a', 0, 'b'}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runReadTool(nil, []byte(`{"path":"`+bin+`"}`)); err == nil || !strings.Contains(err.Message, "not a text file") {
		t.Fatalf("%v", err)
	}
}

func TestSearchReturnsMatchingLinesOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\nbeta phrase\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("nope\nphrase two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, ".git")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "hidden.txt"), []byte("phrase hidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runSearchTool(nil, []byte(`{"pattern":"phrase","onlyin":"`+dir+`","limit":1}`))
	if err != nil {
		t.Fatal(err)
	}
	text := got["content"].([]any)[0].(map[string]any)["text"].(string)
	meta := got["structuredContent"].(map[string]any)
	if strings.Count(text, "\n") != 0 || !strings.Contains(text, "phrase") || strings.Contains(text, "hidden") {
		t.Fatalf("%q", text)
	}
	if meta["found"] != 2 || meta["count"] != 1 || meta["truncated"] != true {
		t.Fatalf("%#v", meta)
	}
}

func TestSearchEmptyIsNotAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runSearchTool(nil, []byte(`{"pattern":"missing","onlyin":"`+dir+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	text := got["content"].([]any)[0].(map[string]any)["text"].(string)
	meta := got["structuredContent"].(map[string]any)
	if text != "совпадений нет" || meta["found"] != 0 || meta["truncated"] != false {
		t.Fatalf("%q %#v", text, meta)
	}
}
