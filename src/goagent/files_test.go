package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFileUploadAndDownload(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.mov")
	body := []byte("frame-bytes")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	res := executeTask(c, dc, &Task{
		Action: "file", Op: "upload", Local: src, Remote: "disk:/agent/out/clip.mov",
	}, t.TempDir())
	if res.Status != "ok" {
		t.Fatalf("upload: %+v", res)
	}
	if string(f.files["disk:/agent/out/clip.mov"]) != string(body) {
		t.Fatalf("disk has %q", f.files["disk:/agent/out/clip.mov"])
	}
	dir := t.TempDir()
	res = executeTask(c, dc, &Task{
		Action: "file", Op: "download", Local: dir, Remote: "/agent/out/clip.mov",
	}, t.TempDir())
	if res.Status != "ok" {
		t.Fatalf("download: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dir, "clip.mov"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("saved %q err %v", got, err)
	}
	exact := filepath.Join(t.TempDir(), "renamed.mov")
	n, local, remote, err := transferFile(nil, dc, "download", exact, "disk:/agent/out/clip.mov", nil)
	if err != nil || n != int64(len(body)) || local != exact || remote != "disk:/agent/out/clip.mov" {
		t.Fatalf("exact %d %s %s %v", n, local, remote, err)
	}
	if string(mustRead(t, exact)) != string(body) {
		t.Fatal("exact contents")
	}
}

func TestFileRejectsBadPaths(t *testing.T) {
	f := newFakeDisk()
	_, dc := newTestClient(t, f)
	dir := t.TempDir()
	if _, _, _, err := transferFile(nil, dc, "upload", dir, "disk:/agent/out/x", nil); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(src, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{"../secret", "disk:/agent/../../etc/passwd", "http://example/a"} {
		if _, _, _, err := transferFile(nil, dc, "upload", src, remote, nil); err == nil {
			t.Fatalf("accepted %s", remote)
		}
	}
	long := "disk:/" + strings.Repeat("n", 256)
	if _, _, _, err := transferFile(nil, dc, "upload", src, long, nil); err == nil || !strings.Contains(err.Error(), "255") {
		t.Fatal(err)
	}
}

func TestFileToolReportsBytes(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{
		"op": "upload", "local": src, "remote": "disk:/agent/notes/note.txt",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, callErr := runMCPTool(c, dc, "file", raw, t.TempDir())
	if callErr != nil || res["isError"] == true {
		t.Fatalf("%v %+v", callErr, res)
	}
	sc := res["structuredContent"].(map[string]any)
	if sc["bytes"] != int64(5) {
		t.Fatalf("bytes %#v", sc["bytes"])
	}
	if string(f.files["disk:/agent/notes/note.txt"]) != "hello" {
		t.Fatal(string(f.files["disk:/agent/notes/note.txt"]))
	}
	if _, callErr = runMCPTool(c, dc, "file", []byte(`{"op":"sideways","local":"a","remote":"disk:/a"}`), t.TempDir()); callErr == nil || callErr.Code != rpcInvalidParams {
		t.Fatal(callErr)
	}
}

func TestFileStatusMessage(t *testing.T) {
	if fileStatusMessage(42, 100) != "42%" {
		t.Fatalf("percent %q", fileStatusMessage(42, 100))
	}
	if fileStatusMessage(5, 0) != "5 bytes" {
		t.Fatalf("bytes %q", fileStatusMessage(5, 0))
	}
	var pace bytePace
	t0 := time.Unix(1_700_000_000, 0)
	if got := fileProgressText(0, 1000, &pace, t0); got != "0%" {
		t.Fatalf("start %q", got)
	}
	got := fileProgressText(250, 1000, &pace, t0.Add(2*time.Second))
	if got != "25% · 125 Б/с · осталось ~6 с" {
		t.Fatalf("pace %q", got)
	}
	got = fileProgressText(250, 1000, &pace, t0.Add(8*time.Second))
	if got != "25%" {
		t.Fatalf("stale speed %q", got)
	}
	var unknown bytePace
	_ = fileProgressText(0, 0, &unknown, t0)
	got = fileProgressText(2048, 0, &unknown, t0.Add(2*time.Second))
	if got != "2048 bytes · 1 КБ/с" {
		t.Fatalf("unknown total %q", got)
	}
}

func TestUploadStallWaitsAndRetries(t *testing.T) {
	prevIdle, prevWait, prevStale := uploadIdleAfter, uploadRetryAfter, paceStaleAfter
	uploadIdleAfter = 200 * time.Millisecond
	uploadRetryAfter = 40 * time.Millisecond
	paceStaleAfter = 40 * time.Millisecond
	t.Cleanup(func() {
		uploadIdleAfter, uploadRetryAfter, paceStaleAfter = prevIdle, prevWait, prevStale
	})
	f := newFakeDisk()
	f.stallOnce = true
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, hint := withProgressHint(context.Background())
	var msgs []string
	n, _, remote, err := transferFile(ctx, dc, "upload", src, "disk:/agent/out/clip.bin", func(done, total int64) {
		msgs = append(msgs, fileMoveMessage(func(done, total int64) string {
			return fileStatusMessage(done, total)
		}, hint, done, total))
	})
	if err != nil || n != int64(len(body)) || string(f.files[remote]) != string(body) {
		t.Fatalf("%d %v disk %q", n, err, f.files[remote])
	}
	joined := strings.Join(msgs, "\n")
	if !strings.Contains(joined, "ждёт") || !strings.Contains(joined, "повтор через") {
		t.Fatalf("status %q", joined)
	}
	if strings.Contains(joined, "Б/с") || strings.Contains(joined, "КБ/с") || strings.Contains(joined, "МБ/с") {
		t.Fatalf("stale rate %q", joined)
	}
}

func TestUploadBodyOmitsHashPreconditions(t *testing.T) {
	f := newFakeDisk()
	f.rejectEtag = true
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, remote, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || string(f.files[remote]) != string(body) {
		t.Fatalf("%d %v disk %q", n, err, f.files[remote])
	}
}

func TestUpload412StartsOnNewLink(t *testing.T) {
	f := newFakeDisk()
	f.rejectPut = 1
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, remote, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || string(f.files[remote]) != string(body) {
		t.Fatalf("%d %v disk %q", n, err, f.files[remote])
	}
	if len(f.puts) != 1 || f.uploads < 1 {
		t.Fatalf("puts %v uploads %d", f.puts, f.uploads)
	}
}

func TestUpload412ResumesAtServerRange(t *testing.T) {
	f := newFakeDisk()
	f.rejectPut = 1
	f.rejectRange = "bytes 0-3/10"
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil); err != nil {
		t.Fatal(err)
	}
	if f.uploads < 1 || len(f.ranges) != 1 || f.ranges[0] != "bytes 4-9/10" {
		t.Fatalf("uploads %d ranges %v", f.uploads, f.ranges)
	}
}

func TestUploadSkipsBytesAlreadyOnDisk(t *testing.T) {
	f := newFakeDisk()
	f.dedupHead = true
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, _, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || len(f.puts) != 0 || f.uploads != 1 {
		t.Fatalf("n %d err %v puts %v uploads %d", n, err, f.puts, f.uploads)
	}
}

func TestUploadClaimForbiddenStillSendsFile(t *testing.T) {
	f := newFakeDisk()
	f.claimCode = http.StatusForbidden
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, remote, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || string(f.files[remote]) != string(body) || len(f.puts) != 1 || f.uploads != 1 {
		t.Fatalf("n %d err %v puts %v uploads %d disk %q", n, err, f.puts, f.uploads, f.files[remote])
	}
}

func TestUploadPutRecognizesStoredHash(t *testing.T) {
	f := newFakeDisk()
	f.dedupPut = true
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, _, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || f.dedupHits != 1 || len(f.puts) != 0 {
		t.Fatalf("n %d err %v hits %d puts %v", n, err, f.dedupHits, f.puts)
	}
	if !strings.Contains(f.claimUA, "Yandex.Disk") || !strings.Contains(f.claimUA, "ydisk3") {
		t.Fatalf("user agent %q", f.claimUA)
	}
}

func TestUpload412FollowsGrowingOffset(t *testing.T) {
	f := newFakeDisk()
	f.rejectPut = 2
	f.rejectKeep = 4
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, remote, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || string(f.files[remote]) != string(body) {
		t.Fatalf("%d %v disk %q", n, err, f.files[remote])
	}
	if f.uploads != 1 || len(f.ranges) != 2 || !strings.HasPrefix(f.ranges[0], "bytes 4-") || !strings.HasPrefix(f.ranges[1], "bytes 8-") {
		t.Fatalf("uploads %d ranges %v", f.uploads, f.ranges)
	}
}

func TestUpload412HeadsWithHash(t *testing.T) {
	f := newFakeDisk()
	f.rejectPut = 1
	f.headNeedsHash = true
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, remote, err := transferFile(context.Background(), dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || string(f.files[remote]) != string(body) {
		t.Fatalf("%d %v disk %q", n, err, f.files[remote])
	}
	if f.uploads < 1 || len(f.ranges) != 1 || !strings.HasPrefix(f.ranges[0], "bytes 4-") {
		t.Fatalf("uploads %d ranges %v head %q", f.uploads, f.ranges, f.headTag)
	}
}

func TestExpiredUploadLinkIsReplaced(t *testing.T) {
	f := newFakeDisk()
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	remote := "disk:/agent/out/old.bin"
	dc.saveUploadSession(remote, "http://127.0.0.1:1/dead", int64(len(body)), "", "")
	p := dc.sessionPath(remote)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var sess uploadSession
	if json.Unmarshal(raw, &sess) != nil {
		t.Fatal("session")
	}
	sess.At = time.Now().Add(-31 * time.Minute)
	rewritten, _ := json.Marshal(sess)
	if err := os.WriteFile(p, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	n, _, got, err := transferFile(context.Background(), dc, "upload", src, remote, nil)
	if err != nil || n != int64(len(body)) || string(f.files[got]) != string(body) || f.uploads != 1 {
		t.Fatalf("%d %v uploads %d disk %q", n, err, f.uploads, f.files[got])
	}
}

func TestRestartFailedUploadStartsOver(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	prevRoot := bundleRoot
	bundleRoot = filepath.Join(c.WorkDir, "downloads")
	transferMu.Lock()
	saved := transfers
	transfers = map[string]*transferView{}
	transferMu.Unlock()
	t.Cleanup(func() {
		bundleRoot = prevRoot
		fileCancels.Delete("again")
		transferMu.Lock()
		transfers = saved
		transferMu.Unlock()
	})
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	remote := "disk:/agent/out/again.bin"
	openBundle(c, "again", "upload", src, remote)
	markBundle(c, "again", "failed")
	dc.saveUploadSession(remote, "http://127.0.0.1:1/dead", int64(len(body)), "aa", "bb")
	if !restartTransfer(c, dc, "again") {
		t.Fatal("restart rejected")
	}
	deadline := time.Now().Add(3 * time.Second)
	status := ""
	for time.Now().Before(deadline) {
		transferMu.Lock()
		v := transfers["again"]
		transferMu.Unlock()
		if v != nil && (v.Status == "completed" || v.Status == "failed") {
			status = v.Status + " " + v.Message
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.HasPrefix(status, "completed") || string(f.files[remote]) != string(body) {
		t.Fatalf("%s disk %q", status, f.files[remote])
	}
}

func TestFailedCardAcceptsAnotherRun(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	prevRoot := bundleRoot
	bundleRoot = filepath.Join(c.WorkDir, "downloads")
	transferMu.Lock()
	saved := transfers
	transfers = map[string]*transferView{}
	transferMu.Unlock()
	t.Cleanup(func() {
		bundleRoot = prevRoot
		fileCancels.Delete("stuck")
		transferMu.Lock()
		transfers = saved
		transferMu.Unlock()
	})
	openBundle(c, "stuck", "upload", "/tmp/clip.mov", "disk:/agent/out/clip.mov")
	markBundle(c, "stuck", "failed")
	noteTransfer("stuck", "upload", "/tmp/clip.mov", "disk:/agent/out/clip.mov", "failed", "ошибка", 1, 10)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	fileCancels.Store("stuck", cancel)
	if !resumeBundle(c, dc, "stuck") || !restartTransfer(c, dc, "stuck") {
		t.Fatal("running transfer was unknown")
	}
	transferMu.Lock()
	got := transfers["stuck"]
	transferMu.Unlock()
	if got == nil || got.Status != "working" {
		t.Fatalf("%+v", got)
	}
}

func TestUploadResumesFromContentRange(t *testing.T) {
	f := newFakeDisk()
	f.cutPut = 4
	_, dc := newTestClient(t, f)
	if dc.Long == nil || dc.Long.Timeout != 0 {
		t.Fatal("file transfer client has a timeout")
	}
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	n, _, remote, err := transferFile(nil, dc, "upload", src, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) || remote != "disk:/agent/out/clip.bin" {
		t.Fatalf("%d %s %v", n, remote, err)
	}
	if string(f.files[remote]) != string(body) {
		t.Fatalf("disk has %q", f.files[remote])
	}
	if len(f.ranges) != 1 || !strings.HasPrefix(f.ranges[0], "bytes 4-") {
		t.Fatalf("ranges %v", f.ranges)
	}
	if f.headTag == "" || f.headSum == "" || f.headLen != "10" {
		t.Fatalf("head tag=%q sha=%q size=%q", f.headTag, f.headSum, f.headLen)
	}
}

func TestUploadContinuesSavedLink(t *testing.T) {
	f := newFakeDisk()
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	remote := "disk:/agent/out/clip.bin"
	href, err := dc.uploadHref(remote)
	if err != nil {
		t.Fatal(err)
	}
	md5hex, shahex, err := fileDigest(src)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.partial == nil {
		f.partial = map[string][]byte{}
	}
	f.partial[remote] = append([]byte(nil), body[:4]...)
	links := f.uploads
	f.mu.Unlock()
	dc.saveUploadSession(remote, href, int64(len(body)), md5hex, shahex)
	var first int64 = -1
	n, _, gotRemote, err := transferFile(nil, dc, "upload", src, remote, func(done, total int64) {
		if first < 0 {
			first = done
		}
	})
	if err != nil || n != int64(len(body)) || gotRemote != remote {
		t.Fatalf("%d %s %v", n, gotRemote, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads != links {
		t.Fatalf("asked for a new link: %d -> %d", links, f.uploads)
	}
	if first != 4 {
		t.Fatalf("progress started at %d", first)
	}
	if len(f.ranges) != 1 || !strings.HasPrefix(f.ranges[0], "bytes 4-") {
		t.Fatalf("ranges %v", f.ranges)
	}
	if string(f.files[remote]) != string(body) {
		t.Fatalf("disk has %q", f.files[remote])
	}
}

func TestUploadWithoutHashContinuesAcceptedBytes(t *testing.T) {
	f := newFakeDisk()
	_, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	body := []byte("abcdefghij")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	remote := "disk:/agent/out/clip.bin"
	href, err := dc.uploadHref(remote)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.partial == nil {
		f.partial = map[string][]byte{}
	}
	f.partial[remote] = append([]byte(nil), body[:4]...)
	links := f.uploads
	f.mu.Unlock()
	dc.saveUploadSession(remote, href, int64(len(body)), "", "")
	var first int64 = -1
	n, _, gotRemote, err := transferFile(nil, dc, "upload", src, remote, func(done, total int64) {
		if first < 0 {
			first = done
		}
	})
	if err != nil || n != int64(len(body)) || gotRemote != remote {
		t.Fatalf("%d %s %v", n, gotRemote, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads != links {
		t.Fatalf("asked for a new link: %d -> %d", links, f.uploads)
	}
	if first != 4 {
		t.Fatalf("progress started at %d", first)
	}
	if len(f.ranges) != 1 || !strings.HasPrefix(f.ranges[0], "bytes 4-") {
		t.Fatalf("ranges %v", f.ranges)
	}
}

func TestUploadPauseAndResume(t *testing.T) {
	f := newFakeDisk()
	hold := make(chan struct{})
	f.holdPut = hold
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(hold) }) })
	c, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	if err := os.WriteFile(src, []byte("abcdefghij"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() {
		done <- executeTask(c, dc, &Task{
			ID: "job", Action: "file", Op: "upload", Local: src,
			Remote: "disk:/agent/out/clip.bin",
		}, t.TempDir())
	}()
	s := newSupervisor(c, dc)
	post := func(action string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/transfers", strings.NewReader(`{"action":"`+action+`","id":"job"}`))
		rec := httptest.NewRecorder()
		s.apiTransfers(rec, req)
		return rec.Code
	}
	deadline := time.Now().Add(3 * time.Second)
	for post("pause") != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("pause was not accepted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("not paused: %#v", listTransfers())
		}
		paused := false
		for _, v := range listTransfers() {
			if v.ID == "job" && v.Status == "paused" && v.Message == "пауза" {
				paused = true
			}
		}
		if paused {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case res := <-done:
		t.Fatalf("pause finished the task: %+v", res)
	default:
	}
	if post("resume") != http.StatusOK {
		t.Fatal("resume was not accepted")
	}
	once.Do(func() { close(hold) })
	select {
	case res := <-done:
		if res.Status != "ok" {
			t.Fatalf("after resume: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resume did not finish the upload")
	}
}

func TestPauseShowsAcceptedBytes(t *testing.T) {
	f := newFakeDisk()
	_, dc := newTestClient(t, f)
	remote := "disk:/agent/out/clip.bin"
	href, err := dc.uploadHref(remote)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("abcdefghij")
	f.mu.Lock()
	if f.partial == nil {
		f.partial = map[string][]byte{}
	}
	f.partial[remote] = append([]byte(nil), body[:4]...)
	f.mu.Unlock()
	dc.saveUploadSession(remote, href, int64(len(body)), "", "")
	noteTransfer("held", "upload", "clip.bin", remote, "working", "60%", 6, int64(len(body)))
	alignPausedUpload(dc, "held")
	var saw bool
	for _, v := range listTransfers() {
		if v.ID == "held" && v.Status == "paused" && v.Done == 4 && v.Message == "пауза" {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("list %#v", listTransfers())
	}
}

func TestDownloadRejectsBadChecksum(t *testing.T) {
	f := newFakeDisk()
	body := []byte("abcdefghij")
	remote := "disk:/agent/out/clip.bin"
	f.files[remote] = body
	f.md5s[remote] = "00000000000000000000000000000000"
	_, dc := newTestClient(t, f)
	dir := t.TempDir()
	_, _, _, err := transferFile(nil, dc, "download", dir, remote, nil)
	if err == nil || !strings.Contains(err.Error(), "md5 mismatch") {
		t.Fatalf("err %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "clip.bin")); !os.IsNotExist(statErr) {
		t.Fatal("bad file was kept")
	}
}

func TestDownloadAcceptsChecksum(t *testing.T) {
	f := newFakeDisk()
	body := []byte("abcdefghij")
	remote := "disk:/agent/out/clip.bin"
	f.files[remote] = body
	src := filepath.Join(t.TempDir(), "src.bin")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum, sha, err := fileDigest(src)
	if err != nil {
		t.Fatal(err)
	}
	f.md5s[remote] = sum
	f.shas[remote] = sha
	_, dc := newTestClient(t, f)
	dir := t.TempDir()
	n, local, _, err := transferFile(nil, dc, "download", dir, remote, nil)
	if err != nil || n != int64(len(body)) {
		t.Fatalf("%d %s %v", n, local, err)
	}
}

func TestDownloadResumesFromRange(t *testing.T) {
	f := newFakeDisk()
	body := []byte("abcdefghij")
	f.files["disk:/agent/out/clip.bin"] = body
	f.cutGet = 4
	_, dc := newTestClient(t, f)
	dir := t.TempDir()
	n, local, _, err := transferFile(nil, dc, "download", dir, "disk:/agent/out/clip.bin", nil)
	if err != nil || n != int64(len(body)) {
		t.Fatalf("%d %s %v", n, local, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "clip.bin"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("saved %q err %v gets %v", got, err, f.gets)
	}
	if f.gets["disk:/agent/out/clip.bin"] < 2 {
		t.Fatalf("expected a resumed GET, gets %v", f.gets)
	}
}

func TestFileTimeoutAndWebStop(t *testing.T) {
	f := newFakeDisk()
	f.holdPut = make(chan struct{})
	defer close(f.holdPut)
	c, dc := newTestClient(t, f)
	src := filepath.Join(t.TempDir(), "clip.bin")
	if err := os.WriteFile(src, []byte("abcdefghij"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() {
		done <- executeTask(c, dc, &Task{
			ID: "job", Action: "file", Op: "upload", Local: src,
			Remote: "disk:/agent/out/clip.bin", TimeoutSec: 1,
		}, t.TempDir())
	}()
	select {
	case res := <-done:
		if res.Status != "error" {
			t.Fatalf("timeout: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout did not stop the upload")
	}

	ctx, cancel := context.WithCancel(context.Background())
	fileCancels.Store("live", cancel)
	noteTransfer("live", "upload", src, "disk:/agent/out/clip.bin", "working", "42%", 42, 100)
	s := newSupervisor(c, dc)
	reqCtx, reqCancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/transfers", nil).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		s.apiTransfers(rec, req)
		close(finished)
	}()
	time.Sleep(50 * time.Millisecond)
	reqCancel()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("sse did not stop")
	}
	if !strings.Contains(rec.Body.String(), `"id":"live"`) || !strings.Contains(rec.Body.String(), "42%") {
		t.Fatalf("sse %s", rec.Body.String())
	}
	stopReq := httptest.NewRequest(http.MethodPost, "/api/transfers", strings.NewReader(`{"action":"stop","id":"live"}`))
	stopRec := httptest.NewRecorder()
	s.apiTransfers(stopRec, stopReq)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("stop %d %s", stopRec.Code, stopRec.Body.String())
	}
	if ctx.Err() == nil {
		t.Fatal("stop did not cancel the transfer")
	}
	var saw bool
	for _, v := range listTransfers() {
		if v.ID == "live" && v.Status == "cancelled" {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("list %#v", listTransfers())
	}
}

func TestDownloadPauseResumesFromPart(t *testing.T) {
	f := newFakeDisk()
	hold := make(chan struct{})
	f.holdGet = hold
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(hold) }) })
	body := []byte("abcdefghij")
	remote := "disk:/agent/out/clip.bin"
	f.files[remote] = body
	c, dc := newTestClient(t, f)
	dest := filepath.Join(t.TempDir(), "clip.bin")
	done := make(chan Result, 1)
	go func() {
		done <- executeTask(c, dc, &Task{
			ID: "down", Action: "file", Op: "download", Local: dest, Remote: remote,
		}, t.TempDir())
	}()
	s := newSupervisor(c, dc)
	post := func(action string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/transfers", strings.NewReader(`{"action":"`+action+`","id":"down"}`))
		rec := httptest.NewRecorder()
		s.apiTransfers(rec, req)
		return rec.Code
	}
	deadline := time.Now().Add(3 * time.Second)
	for post("pause") != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("pause was not accepted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("not paused: %#v", listTransfers())
		}
		paused := false
		for _, v := range listTransfers() {
			if v.ID == "down" && v.Status == "paused" {
				paused = true
			}
		}
		if paused {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, err := os.Stat(dest + ".part")
	if err != nil || st.Size() != 4 {
		sz := int64(-1)
		if st != nil {
			sz = st.Size()
		}
		t.Fatalf("part size %d %v", sz, err)
	}
	if post("resume") != http.StatusOK {
		t.Fatal("resume was not accepted")
	}
	once.Do(func() { close(hold) })
	select {
	case res := <-done:
		if res.Status != "ok" {
			t.Fatalf("after resume: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resume did not finish the download")
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != string(body) {
		t.Fatalf("saved %q %v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.getRanges) != 1 || f.getRanges[0] != "bytes=4-" {
		t.Fatalf("ranges %v", f.getRanges)
	}
}

func TestCancelledDownloadKeepsPartialAndResumes(t *testing.T) {
	f := newFakeDisk()
	hold := make(chan struct{})
	f.holdGet = hold
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(hold) }) })
	body := []byte("abcdefghij")
	remote := "disk:/agent/out/clip.bin"
	f.files[remote] = body
	c, dc := newTestClient(t, f)
	dest := filepath.Join(t.TempDir(), "clip.bin")
	done := make(chan Result, 1)
	go func() {
		done <- executeTask(c, dc, &Task{
			ID: "out", Action: "file", Op: "download", Local: dest, Remote: remote,
		}, t.TempDir())
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st, err := os.Stat(dest + ".part")
		if err == nil && st.Size() == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("partial before stop %v %v", st, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !stopTransfer(c, "out") {
		t.Fatal("stop was not accepted")
	}
	select {
	case res := <-done:
		if res.Error != "cancelled" {
			t.Fatalf("stop: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not finish")
	}
	st, err := os.Stat(dest + ".part")
	if err != nil || st.Size() != 4 {
		t.Fatalf("partial %v %v", st, err)
	}
	meta, err := readBundle(c, "out")
	if err != nil || meta.Inside || meta.Status != "cancelled" || meta.Partial != dest+".part" {
		t.Fatalf("bundle %+v %v", meta, err)
	}
	entries, err := os.ReadDir(bundleDir(c, "out"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "meta.json" {
		t.Fatalf("bundle files %#v", entries)
	}
	if !resumeBundle(c, dc, "out") {
		t.Fatal("resume rejected")
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(dest); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("resume did not write the file")
		}
		time.Sleep(20 * time.Millisecond)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != string(body) {
		t.Fatalf("saved %q %v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.getRanges) != 1 || f.getRanges[0] != "bytes=4-" {
		t.Fatalf("ranges %v", f.getRanges)
	}
}

func TestDownloadIntoDownloadsStaysInsideBundle(t *testing.T) {
	f := newFakeDisk()
	hold := make(chan struct{})
	f.holdGet = hold
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(hold) }) })
	body := []byte("abcdefghij")
	remote := "disk:/agent/out/clip.bin"
	f.files[remote] = body
	c, dc := newTestClient(t, f)
	dest := filepath.Join(c.WorkDir, "downloads", "clip.bin")
	done := make(chan Result, 1)
	go func() {
		done <- executeTask(c, dc, &Task{
			ID: "in", Action: "file", Op: "download", Local: dest, Remote: remote,
		}, t.TempDir())
	}()
	part := filepath.Join(bundleDir(c, "in"), "clip.bin")
	deadline := time.Now().Add(3 * time.Second)
	for {
		st, err := os.Stat(part)
		if err == nil && st.Size() == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("inside partial %v %v", st, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatal("bytes leaked beside the downloads folder")
	}
	meta, err := readBundle(c, "in")
	if err != nil || !meta.Inside || meta.Partial != part {
		t.Fatalf("bundle %+v %v", meta, err)
	}
	once.Do(func() { close(hold) })
	select {
	case res := <-done:
		if res.Status != "ok" {
			t.Fatalf("%+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("download did not finish")
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != string(body) {
		t.Fatalf("saved %q %v", got, err)
	}
	if _, err := os.Stat(bundleDir(c, "in")); !os.IsNotExist(err) {
		t.Fatal("bundle stayed after completion")
	}
}

func TestKilledUploadBundleReturnsAsPause(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	prevRoot := bundleRoot
	bundleRoot = filepath.Join(c.WorkDir, "downloads")
	transferMu.Lock()
	saved := transfers
	transfers = map[string]*transferView{}
	transferMu.Unlock()
	t.Cleanup(func() {
		bundleRoot = prevRoot
		fileCancels.Delete("live-up")
		transferMu.Lock()
		transfers = saved
		transferMu.Unlock()
	})

	openBundle(c, "dead-up", "upload", "/tmp/clip.mov", "disk:/agent/out/clip.mov")
	uploadDir := filepath.Join(c.WorkDir, "downloads", "dead-up.upload")
	if _, err := os.Stat(filepath.Join(uploadDir, "meta.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.WorkDir, "downloads", "dead-up.download")); !os.IsNotExist(err) {
		t.Fatalf("download bundle %v", err)
	}
	recallBundles()
	transferMu.Lock()
	got := transfers["dead-up"]
	transferMu.Unlock()
	if got == nil || got.Status != "paused" || got.Message != "пауза" || got.Op != "upload" {
		t.Fatalf("%+v", got)
	}
	meta, err := readBundle(c, "dead-up")
	if err != nil || meta.Status != "paused" {
		t.Fatalf("%+v %v", meta, err)
	}
	settleBundle(c, "dead-up", nil)
	if _, err := os.Stat(uploadDir); !os.IsNotExist(err) {
		t.Fatalf("upload bundle stayed %v", err)
	}

	openBundle(c, "bad-up", "upload", "/tmp/clip.mov", "disk:/agent/out/bad.mov")
	markBundle(c, "bad-up", "failed")
	recallBundles()
	transferMu.Lock()
	bad := transfers["bad-up"]
	transferMu.Unlock()
	if bad == nil || bad.Status != "failed" || bad.Message != "ошибка" {
		t.Fatalf("%+v", bad)
	}

	openBundle(c, "live-up", "upload", "/tmp/clip.mov", "disk:/agent/out/live.mov")
	_, cancel := context.WithCancel(context.Background())
	fileCancels.Store("live-up", cancel)
	noteTransfer("live-up", "upload", "/tmp/clip.mov", "disk:/agent/out/live.mov", "working", "10%", 1, 10)
	recallBundles()
	meta, err = readBundle(c, "live-up")
	if err != nil || meta.Status != "working" {
		t.Fatalf("live flipped %+v %v", meta, err)
	}
}

func TestFilePublishTool(t *testing.T) {
	props := fileTool().InputSchema["properties"].(map[string]any)
	enum := props["op"].(map[string]any)["enum"].([]string)
	if strings.Join(enum, ",") != "upload,download,publish" {
		t.Fatalf("enum %v", enum)
	}
	required := fileTool().InputSchema["required"].([]string)
	if strings.Join(required, ",") != "op,remote" {
		t.Fatalf("required %v", required)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "OAuth secret" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/disk/resources/publish":
			if r.Method != http.MethodPut || r.URL.Query().Get("path") != "disk:/agent/out/ep.mp4" {
				http.Error(w, "bad publish", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"href":"https://cloud-api.example/meta","method":"GET","templated":false}`)
		case "/v1/disk/resources":
			fmt.Fprint(w, `{"public_url":"https://yadi.sk/i/clip"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, _ := newTestClient(t, newFakeDisk())
	dc := &DiskClient{Token: "secret", APIBase: srv.URL, API: srv.Client()}
	res, callErr := runMCPTool(c, dc, "file", []byte(`{"op":"publish","remote":"disk:/agent/out/ep.mp4"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	got := res["structuredContent"].(map[string]any)
	if got["public_url"] != "https://yadi.sk/i/clip" || got["remote"] != "disk:/agent/out/ep.mp4" || res["isError"] == true {
		t.Fatalf("%+v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"]
	if text != "https://yadi.sk/i/clip" {
		t.Fatalf("text %v", text)
	}
	if _, callErr = runMCPTool(c, dc, "file", []byte(`{"op":"publish"}`), t.TempDir()); callErr == nil {
		t.Fatal("publish without remote")
	}
	task := executeTask(c, dc, &Task{Action: "file", Op: "publish", Remote: "disk:/agent/out/ep.mp4"}, t.TempDir())
	if task.Status != "ok" || !strings.Contains(task.StdoutTail, "https://yadi.sk/i/clip") {
		t.Fatalf("%+v", task)
	}
}
