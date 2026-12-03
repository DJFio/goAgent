package main

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestDiskRecentVideoIsNewestUpload(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{
		"disk:/new.mp4":  {Name: "new.mp4", Path: "disk:/new.mp4", Type: "file", Size: 10, Created: "2026-12-01T10:00:00+03:00", MediaType: "video"},
		"disk:/old.mp4":  {Name: "old.mp4", Path: "disk:/old.mp4", Type: "file", Size: 8, Created: "2026-11-01T10:00:00+03:00", MediaType: "video"},
		"disk:/note.txt": {Name: "note.txt", Path: "disk:/note.txt", Type: "file", Size: 3, Created: "2026-12-01T12:00:00+03:00", MediaType: "document"},
	}
	c, dc := newTestClient(t, f)
	dc.Token = "secret-token-value"
	res, callErr := runMCPTool(c, dc, "disk", []byte(`{"media":"video","limit":1}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, meta := diskBody(t, res)
	if strings.Contains(text, "secret-token-value") || strings.Contains(text, "note.txt") || !strings.HasPrefix(text, "disk:/new.mp4\t10\t2026-12-01T10:00:00+03:00") {
		t.Fatalf("%q", text)
	}
	if meta["found"] != 2 || meta["count"] != 1 || meta["truncated"] != true || meta["sort"] != "uploaded" {
		t.Fatalf("%#v", meta)
	}
	raw := diskHits(t, f)
	if !strings.Contains(raw, "/v1/disk/resources/last-uploaded") || !strings.Contains(raw, "media_type=video") || !strings.Contains(raw, "limit=2") || strings.Contains(raw, "/v1/disk/resources/files") {
		t.Fatalf("hits %s", raw)
	}
}

func TestDiskDefaultLimitKeepsTwentyNewest(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{}
	for i := 0; i < 21; i++ {
		path := fmt.Sprintf("disk:/v%02d.mp4", i)
		created := fmt.Sprintf("2026-12-01T00:%02d:00+03:00", i)
		f.metas[path] = diskItem{Name: fmt.Sprintf("v%02d.mp4", i), Path: path, Type: "file", Size: int64(i), Created: created, MediaType: "video"}
	}
	text, meta := diskCall(t, f, `{}`)
	if !strings.HasPrefix(text, "disk:/v20.mp4\t20\t2026-12-01T00:20:00+03:00") || strings.Contains(text, "v00.mp4") {
		t.Fatalf("%q", text)
	}
	if meta["count"] != 20 || meta["found"] != 21 || meta["truncated"] != true {
		t.Fatalf("%#v", meta)
	}
}

func TestDiskSizeUsesFlatList(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{
		"disk:/big.mp4":   {Name: "big.mp4", Path: "disk:/big.mp4", Type: "file", Size: 5000, Modified: "2026-01-01T00:00:00+03:00", Created: "2026-01-01T00:00:00+03:00", MediaType: "video"},
		"disk:/small.mp4": {Name: "small.mp4", Path: "disk:/small.mp4", Type: "file", Size: 5, Modified: "2026-06-01T00:00:00+03:00", Created: "2026-06-01T00:00:00+03:00", MediaType: "video"},
	}
	text, meta := diskCall(t, f, `{"sort":"size"}`)
	if text != "disk:/big.mp4\t5000\t2026-01-01T00:00:00+03:00\ndisk:/small.mp4\t5\t2026-06-01T00:00:00+03:00" {
		t.Fatalf("%q", text)
	}
	if meta["truncated"] != false || meta["found"] != 2 {
		t.Fatalf("%#v", meta)
	}
	raw := diskHits(t, f)
	if !strings.Contains(raw, "/v1/disk/resources/files") || !strings.Contains(raw, "sort=-size") || strings.Contains(raw, "last-uploaded") {
		t.Fatalf("hits %s", raw)
	}
}

func TestDiskFolderKeepsDirectVideos(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{
		"disk:/agent/out/skip-me":      {Name: "skip-me", Path: "disk:/agent/out/skip-me", Type: "dir", Modified: "2026-12-03T00:00:00+03:00"},
		"disk:/agent/out/note.txt":     {Name: "note.txt", Path: "disk:/agent/out/note.txt", Type: "file", Size: 3, Modified: "2026-12-02T00:00:00+03:00", Created: "2026-01-01T00:00:00+03:00", MediaType: "document"},
		"disk:/agent/out/new.mp4":      {Name: "new.mp4", Path: "disk:/agent/out/new.mp4", Type: "file", Size: 10, Modified: "2026-11-02T00:00:00+03:00", Created: "2026-10-01T00:00:00+03:00", MediaType: "video"},
		"disk:/agent/out/old.mp4":      {Name: "old.mp4", Path: "disk:/agent/out/old.mp4", Type: "file", Size: 99, Modified: "2026-11-01T00:00:00+03:00", Created: "2026-12-01T00:00:00+03:00", MediaType: "video"},
		"disk:/agent/out/sub/nope.mp4": {Name: "nope.mp4", Path: "disk:/agent/out/sub/nope.mp4", Type: "file", Size: 4, Modified: "2026-12-04T00:00:00+03:00", MediaType: "video"},
	}
	text, _ := diskCall(t, f, `{"sort":"modified","media":"video","path":"/agent/out"}`)
	if text != "disk:/agent/out/new.mp4\t10\t2026-11-02T00:00:00+03:00\ndisk:/agent/out/old.mp4\t99\t2026-11-01T00:00:00+03:00" {
		t.Fatalf("%q", text)
	}
	raw := diskHits(t, f)
	if !strings.Contains(raw, "sort=-modified") || !strings.Contains(raw, "path=disk:/agent/out") || strings.Contains(raw, "last-uploaded") {
		t.Fatalf("hits %s", raw)
	}
	f.mu.Lock()
	f.hits = nil
	f.mu.Unlock()
	uploaded, _ := diskCall(t, f, `{"sort":"uploaded","media":"video","path":"disk:/agent/out"}`)
	if !strings.HasPrefix(uploaded, "disk:/agent/out/old.mp4\t99\t2026-12-01T00:00:00+03:00") || strings.Contains(uploaded, "note.txt") {
		t.Fatalf("%q", uploaded)
	}
	raw = diskHits(t, f)
	if !strings.Contains(raw, "sort=-created") {
		t.Fatalf("hits %s", raw)
	}
}

func TestDiskLimitCapsAtThirty(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{}
	for i := 0; i < 31; i++ {
		path := fmt.Sprintf("disk:/v%02d.mp4", i)
		created := fmt.Sprintf("2026-12-01T00:%02d:00+03:00", i)
		f.metas[path] = diskItem{Name: fmt.Sprintf("v%02d.mp4", i), Path: path, Type: "file", Size: int64(i), Created: created, MediaType: "video"}
	}
	text, meta := diskCall(t, f, `{"limit":100}`)
	if !strings.HasPrefix(text, "disk:/v30.mp4\t30\t2026-12-01T00:30:00+03:00") || strings.Contains(text, "v00.mp4") {
		t.Fatalf("%q", text)
	}
	if meta["count"] != 30 || meta["found"] != 31 || meta["truncated"] != true {
		t.Fatalf("%#v", meta)
	}
}

func TestDiskEmptyIsNotAnError(t *testing.T) {
	f := newFakeDisk()
	text, meta := diskCall(t, f, `{"sort":"modified"}`)
	if text != "файлов нет" || meta["found"] != 0 || meta["count"] != 0 || meta["truncated"] != false {
		t.Fatalf("%q %#v", text, meta)
	}
}

func TestDiskRejectsBadQuery(t *testing.T) {
	f := newFakeDisk()
	f.metas = map[string]diskItem{
		"disk:/a.mp4": {Name: "a.mp4", Path: "disk:/a.mp4", Type: "file", Size: 1, MediaType: "video"},
	}
	c, dc := newTestClient(t, f)
	cases := []struct {
		args, want string
		httpErr    bool
	}{
		{`{"sort":"name"}`, "unknown sort", false},
		{`{"media":"book"}`, "unknown media", false},
		{`{"limit":-1}`, "limit must be >= 0", false},
		{`{"path":"disk:/../x"}`, "remote path is invalid", false},
		{`{"extra":1}`, "arguments must match the tool schema", false},
		{`{"path":"disk:/a.mp4"}`, "path is a file", false},
		{`{"path":"disk:/missing"}`, "disk http 404", true},
	}
	for _, tc := range cases {
		res, callErr := runMCPTool(c, dc, "disk", []byte(tc.args), t.TempDir())
		got := ""
		if callErr != nil {
			got = callErr.Message
		} else if res["isError"] == true {
			got = res["content"].([]any)[0].(map[string]any)["text"].(string)
		}
		if tc.httpErr {
			if callErr != nil || !strings.Contains(got, tc.want) {
				t.Fatalf("%s: call %v text %q", tc.args, callErr, got)
			}
			continue
		}
		if callErr == nil || !strings.Contains(got, tc.want) {
			t.Fatalf("%s: %q", tc.args, got)
		}
	}
}

func diskCall(t *testing.T, f *fakeDisk, args string) (string, map[string]any) {
	t.Helper()
	c, dc := newTestClient(t, f)
	res, callErr := runMCPTool(c, dc, "disk", []byte(args), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	return diskBody(t, res)
}

func diskBody(t *testing.T, res map[string]any) (string, map[string]any) {
	t.Helper()
	if res["isError"] == true {
		t.Fatalf("%v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, res["structuredContent"].(map[string]any)
}

func diskHits(t *testing.T, f *fakeDisk) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := url.QueryUnescape(strings.Join(f.hits, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
