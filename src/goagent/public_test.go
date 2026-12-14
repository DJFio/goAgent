package main

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPublicFolderKeepsNamesAndSkipsToken(t *testing.T) {
	bodyA := []byte("hello")
	bodyB := []byte("world")
	disk := newPublicDisk(map[string][]byte{"/a.txt": bodyA, "/sub/b.txt": bodyB})
	disk.name = "ГЗК УИ 1-24"
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, meta := diskBody(t, res)
	if strings.Contains(text, "secret-token-value") || disk.auth != "" {
		t.Fatalf("token leaked %q auth %q", text, disk.auth)
	}
	root := filepath.Join(dir, "ГЗК УИ 1-24")
	if !strings.Contains(text, filepath.Join(root, "a.txt")+"\t5") || !strings.Contains(text, filepath.Join(root, "sub", "b.txt")+"\t5") {
		t.Fatalf("%q", text)
	}
	if meta["count"] != 2 || meta["bytes"] != int64(10) {
		t.Fatalf("%#v", meta)
	}
	if got, err := os.ReadFile(filepath.Join(root, "sub", "b.txt")); err != nil || string(got) != "world" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "abc")); !os.IsNotExist(err) {
		t.Fatal("share name was added to the path")
	}
}

func TestPublicFolderKeepsTrailingSpace(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/обчитано в Москве /clip.wav": []byte("wav")})
	disk.name = "ГЗК УИ 1-24"
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	want := filepath.Join(dir, "ГЗК УИ 1-24", "обчитано в Москве ", "clip.wav")
	if !strings.Contains(text, want+"\t3") {
		t.Fatalf("%q", text)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != "wav" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestPublicSelectedFolderUsesItsOwnName(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/sub/b.txt": []byte("world")})
	disk.name = "ГЗК УИ 1-24"
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","path":"/sub","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	want := filepath.Join(dir, "sub", "b.txt")
	if !strings.Contains(text, want+"\t5") || strings.Contains(text, "ГЗК УИ 1-24") {
		t.Fatalf("%q", text)
	}
	if _, err := os.Stat(filepath.Join(dir, "ГЗК УИ 1-24")); !os.IsNotExist(err) {
		t.Fatal("share root name was used for a nested folder")
	}
}

func TestPublicFolderNameKeepsItsTrailingSpace(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	disk.name = "доп "
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	want := filepath.Join(dir, "доп ", "a.txt")
	if !strings.Contains(text, want+"\t5") {
		t.Fatalf("%q", text)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestPublicFileLinkUsesDownloadName(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/clip.txt": []byte("clip")})
	disk.file = true
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://yadi.sk/i/clip","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	if !strings.Contains(text, filepath.Join(dir, "clip.txt")+"\t4") {
		t.Fatalf("%q", text)
	}
}

func TestPublicLocalOverridesDownloadDir(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	c, dc := newPublicClient(t, disk)
	def := t.TempDir()
	over := t.TempDir()
	c.DownloadDir = def
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	if !strings.Contains(text, filepath.Join(def, "a.txt")+"\t5") || strings.Contains(text, over) {
		t.Fatalf("%q", text)
	}
	res, callErr = runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+over+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ = diskBody(t, res)
	if !strings.Contains(text, filepath.Join(over, "a.txt")+"\t5") {
		t.Fatalf("%q", text)
	}
}

func TestPublicBlocksConfigAndAllowList(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	c, dc := newPublicClient(t, disk)
	cfg := filepath.Join(c.WorkDir, "config")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	hole := filepath.Join(cfg, "alice-hole-test.txt")
	_, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","path":"/a.txt","local":"`+hole+`"}`), t.TempDir())
	if callErr == nil || callErr.Message != "path is restricted" || disk.hits != 0 {
		t.Fatalf("config %v hits %d", callErr, disk.hits)
	}
	if _, err := os.Stat(hole); !os.IsNotExist(err) {
		t.Fatalf("config file written %v", err)
	}

	open := t.TempDir()
	closed := t.TempDir()
	c.FolderAllow = true
	c.AllowDirs = []string{open}
	_, callErr = runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+closed+`"}`), t.TempDir())
	if callErr == nil || !strings.HasPrefix(callErr.Message, "path is not allowed") || !strings.Contains(callErr.Message, open) || disk.hits != 0 {
		t.Fatalf("outside %v hits %d", callErr, disk.hits)
	}
	if entries, _ := os.ReadDir(closed); len(entries) != 0 {
		t.Fatalf("outside written %#v", entries)
	}

	c.DownloadDir = closed
	_, callErr = runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc"}`), t.TempDir())
	if callErr == nil || !strings.HasPrefix(callErr.Message, "path is not allowed") || !strings.Contains(callErr.Message, open) || disk.hits != 0 {
		t.Fatalf("download_dir %v hits %d", callErr, disk.hits)
	}
	if entries, _ := os.ReadDir(closed); len(entries) != 0 {
		t.Fatalf("download_dir written %#v", entries)
	}

	link := filepath.Join(open, "out")
	if err := os.Symlink(closed, link); err != nil {
		t.Fatal(err)
	}
	_, callErr = runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+link+`"}`), t.TempDir())
	if callErr == nil || !strings.HasPrefix(callErr.Message, "path is not allowed") || disk.hits != 0 {
		t.Fatalf("symlink %v hits %d", callErr, disk.hits)
	}

	c.DownloadDir = open
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	if !strings.Contains(text, filepath.Join(open, "a.txt")+"\t5") || disk.hits == 0 {
		t.Fatalf("allowed default %q hits %d", text, disk.hits)
	}
}

func TestPublicSyncClosesTheCard(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	if _, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir()); callErr != nil {
		t.Fatal(callErr.Message)
	}
	var got transferView
	found := false
	for _, v := range listTransfers() {
		if v.Local == filepath.Join(dir, "a.txt") {
			got = v
			found = true
			break
		}
	}
	if !found || got.Status != "completed" || got.Done != 5 || got.Total != 5 {
		t.Fatalf("%+v", got)
	}

	disk.badSum = true
	badDir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+badDir+`"}`), t.TempDir())
	if callErr != nil || res["isError"] != true {
		t.Fatalf("%v %#v", callErr, res)
	}
	failed := false
	for _, v := range listTransfers() {
		if v.Status == "failed" && strings.Contains(v.Message, "md5 mismatch") && v.Local == badDir {
			failed = true
			break
		}
	}
	if !failed {
		t.Fatal("failed card stayed working")
	}
}

func TestPublicExactFilePath(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	c, dc := newPublicClient(t, disk)
	exact := filepath.Join(t.TempDir(), "renamed.txt")
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","path":"/a.txt","local":"`+exact+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, _ := diskBody(t, res)
	if !strings.HasPrefix(text, exact+"\t5") {
		t.Fatalf("%q", text)
	}
	got, err := os.ReadFile(exact)
	if err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestPublicBadURLDoesNotCall(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	c, dc := newPublicClient(t, disk)
	_, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://evil.example/d/x","local":"`+t.TempDir()+`"}`), t.TempDir())
	if callErr == nil || !strings.Contains(callErr.Message, "public url is invalid") || disk.hits != 0 {
		t.Fatalf("%v hits %d", callErr, disk.hits)
	}
	_, callErr = runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","path":"../x"}`), t.TempDir())
	if callErr == nil || !strings.Contains(callErr.Message, "public path is invalid") || disk.hits != 0 {
		t.Fatalf("%v hits %d", callErr, disk.hits)
	}
}

func TestPublicHTTPErrorKeepsTokenOut(t *testing.T) {
	disk := newPublicDisk(nil)
	disk.miss = true
	c, dc := newPublicClient(t, disk)
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":" https://disk.yandex.ru/d/missing ","local":"`+t.TempDir()+`"}`), t.TempDir())
	if callErr != nil || res["isError"] != true {
		t.Fatalf("%v %#v", callErr, res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "пробел по краям снят") || !strings.Contains(text, "public http 404") || strings.Contains(text, "secret-token-value") {
		t.Fatalf("%q", text)
	}
}

func TestPublicEmptyFolderIsNotAnError(t *testing.T) {
	disk := newPublicDisk(nil)
	c, dc := newPublicClient(t, disk)
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/empty","local":"`+t.TempDir()+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	text, meta := diskBody(t, res)
	if text != "файлов нет" || meta["count"] != 0 {
		t.Fatalf("%q %#v", text, meta)
	}
}

func TestPublicBadSumRemovesFile(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	disk.badSum = true
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil || res["isError"] != true {
		t.Fatalf("%v %#v", callErr, res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "md5 mismatch") {
		t.Fatalf("%q", text)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("bad file kept %v", err)
	}
}

func TestPublicRangeContinuesPart(t *testing.T) {
	body := []byte("hello")
	disk := newPublicDisk(map[string][]byte{"/a.txt": body})
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	part := filepath.Join(dir, "a.txt.part")
	if err := os.WriteFile(part, body[:3], 0o644); err != nil {
		t.Fatal(err)
	}
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	diskBody(t, res)
	got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
	if !strings.Contains(disk.ranges, "bytes=3-") {
		t.Fatalf("ranges %q", disk.ranges)
	}
}

func TestPublicSkipsMatchingHash(t *testing.T) {
	body := []byte("hello")
	disk := newPublicDisk(map[string][]byte{"/a.txt": body})
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	res, callErr := runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr.Message)
	}
	diskBody(t, res)
	if disk.downloads != 0 {
		t.Fatalf("matching hash was downloaded, bytes %d", disk.downloads)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hellp"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, callErr = runMCPTool(c, dc, "public", []byte(`{"url":"https://disk.yandex.ru/d/abc","local":"`+dir+`"}`), t.TempDir()); callErr != nil {
		t.Fatal(callErr.Message)
	}
	if disk.downloads == 0 {
		t.Fatal("wrong hash was kept")
	}
	got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestPublicChainTitleUsesFolderName(t *testing.T) {
	files := []publicFile{{Name: "a.txt", Rel: "ГЗК УИ 1-24/a.txt"}, {Name: "b.txt", Rel: "ГЗК УИ 1-24/b.txt"}}
	if got := publicChainTitle(files, false); got != "ГЗК УИ 1-24" {
		t.Fatalf("%q", got)
	}
	one := []publicFile{{Name: "clip.txt", Path: "/clip.txt", Rel: "clip.txt"}}
	if got := publicChainTitle(one, true); got != "clip.txt" {
		t.Fatalf("%q", got)
	}
	if got := publicChainTitle([]publicFile{{Name: "a.txt", Rel: "a.txt"}}, false); got != "" {
		t.Fatalf("unnamed folder %q", got)
	}
}

func TestPublicChainTakesFolderName(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	t.Cleanup(func() {
		chainMu.Lock()
		delete(chains, "chain-name")
		chainMu.Unlock()
	})
	chainMu.Lock()
	chains["chain-name"] = &liveChain{job: chainJob{
		ID: "chain-name", Description: "загрузка", Status: "working",
		Steps: []chainStep{{Action: "public", Ref: "public-name", Status: "working"}},
	}, c: c, gen: 1}
	chainMu.Unlock()
	namePublicChain("public-name", "ГЗК УИ 1-24")
	job, ok := chainSnapshot("chain-name")
	if !ok || job.Description != "ГЗК УИ 1-24" {
		t.Fatalf("%v %q", ok, job.Description)
	}
	namePublicChain("public-name", "другое")
	job, _ = chainSnapshot("chain-name")
	if job.Description != "ГЗК УИ 1-24" {
		t.Fatalf("renamed %q", job.Description)
	}
}

func TestPublicFolderFilesAreChainSteps(t *testing.T) {
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello"), "/b.txt": []byte("world")})
	c, dc := newPublicClient(t, disk)
	dir := t.TempDir()
	id, err := startPublicChain(c, dc, "https://disk.yandex.ru/d/abc", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancelChain(id) })
	job, ok := chainSnapshot(id)
	if !ok || len(job.Steps) != 2 {
		t.Fatalf("%v %+v", ok, job.Steps)
	}
	refs := map[string]bool{}
	for _, s := range job.Steps {
		if s.Action != "public-file" || s.Ref == "" || s.Size != 5 {
			t.Fatalf("step %+v", s)
		}
		refs[s.Ref] = true
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		seen := 0
		outside := ""
		for _, v := range listTransfers() {
			if !strings.HasPrefix(v.Local, dir) {
				continue
			}
			seen++
			if !refs[v.ID] {
				outside = v.ID
			}
		}
		if seen == 2 && outside == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("files left the chain steps, seen %d outside %q", seen, outside)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestPublicFolderQueuesFiles(t *testing.T) {
	prev := downloadLane
	downloadLane = newLane()
	t.Cleanup(func() { downloadLane = prev })
	hold := make(chan struct{})
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello"), "/b.txt": []byte("world")})
	disk.hold = hold
	c, dc := newPublicClient(t, disk)
	c.DownloadParallel = 1
	dir := t.TempDir()
	id, err := startPublicChain(c, dc, "https://disk.yandex.ru/d/abc", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(hold)
		cancelChain(id)
	})
	deadline := time.Now().Add(3 * time.Second)
	var waiting, active transferView
	var gotBytes int
	for {
		job, ok := chainSnapshot(id)
		waiting, active = transferView{}, transferView{}
		if ok {
			for _, s := range job.Steps {
				view, seen := transferByID(s.Ref)
				if !seen {
					continue
				}
				if view.Message == "ждёт очередь" {
					waiting = view
				} else if view.Status == "working" {
					active = view
				}
			}
		}
		disk.mu.Lock()
		gotBytes = disk.downloads
		disk.mu.Unlock()
		if waiting.ID != "" && active.ID != "" && waiting.Total == 5 && active.Total == 5 && gotBytes == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue waiting %+v active %+v downloads %d", waiting, active, gotBytes)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !stopTransfer(c, active.ID) {
		t.Fatal("cancel did not see the file")
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		job, ok := chainSnapshot(id)
		other := ""
		for _, s := range job.Steps {
			if s.Ref != "" && s.Ref != active.ID {
				if view, seen := transferByID(s.Ref); seen {
					other = view.Local
				}
			}
		}
		ready := ok && job.Status == "completed"
		if ready && other != "" {
			if _, err := os.Stat(other); err == nil {
				if _, err := os.Stat(active.Local); !os.IsNotExist(err) {
					t.Fatalf("cancelled file saved %v", err)
				}
				return
			}
		}
		if ok && (job.Status == "cancelled" || job.Status == "failed") {
			t.Fatalf("chain %s %+v", job.Status, job.Steps)
		}
		if time.Now().After(deadline) {
			t.Fatalf("chain %+v", job)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestPublicWaitsForDownloadSlot(t *testing.T) {
	prev := downloadLane
	downloadLane = newLane()
	t.Cleanup(func() {
		downloadLane = prev
		transferMu.Lock()
		delete(transfers, "hold-pub")
		delete(transfers, "pub-wait")
		transferMu.Unlock()
	})
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	c, dc := newPublicClient(t, disk)
	c.DownloadParallel = 1
	acquireTransfer(c, "download", "hold-pub")
	held := true
	t.Cleanup(func() {
		if held {
			releaseTransfer("download")
		}
	})
	done := make(chan error, 1)
	go func() {
		_, err := downloadPublic(context.Background(), c, dc, "pub-wait", publicArgs{
			URL: "https://disk.yandex.ru/d/abc", Local: t.TempDir(),
		}, false, nil)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		view, ok := transferByID("pub-wait")
		if ok && view.Message == "ждёт очередь" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not wait %+v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseTransfer("download")
	held = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start after a slot freed")
	}
}

func TestDownloadDirDefaultsToDownloads(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "Downloads")
	if downloadDir(nil) != want || downloadDir(&Config{}) != want {
		t.Fatalf("%q %q", downloadDir(nil), downloadDir(&Config{}))
	}
	if downloadDir(&Config{DownloadDir: "~/Films"}) != filepath.Join(home, "Films") {
		t.Fatalf("%q", downloadDir(&Config{DownloadDir: "~/Films"}))
	}
}

func TestQueuePageSavesDownloadDir(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"secret\",\n  \"extra\": true\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(page.Body)
	page.Body.Close()
	pageText := string(html)
	if !strings.Contains(pageText, `id="public-form"`) || !strings.Contains(pageText, `id="public-dir"`) || !strings.Contains(pageText, "Папка загрузок") || !strings.Contains(pageText, "~/Downloads") {
		t.Fatal("settings field missing")
	}
	if strings.Contains(pageText, `id="queue-dir"`) {
		t.Fatal("download folder still sits in the queue form")
	}
	res, err := http.Post("http://"+s.webAddr+"/api/publicdir", "application/json", strings.NewReader(`{"dir":"~/Films"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("save %s", res.Status)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(saved)
	if !strings.Contains(text, `"token": "secret"`) || !strings.Contains(text, `"download_dir": "~/Films"`) || strings.Contains(text, `"download_parallel"`) {
		t.Fatalf("%s", text)
	}
	if c.DownloadDir != "~/Films" {
		t.Fatalf("memory %q", c.DownloadDir)
	}
	got, err := http.Get("http://" + s.webAddr + "/api/publicdir")
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.NewDecoder(got.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	got.Body.Close()
	if payload["dir"] != "~/Films" {
		t.Fatalf("%#v", payload)
	}
	kept, err := http.Post("http://"+s.webAddr+"/api/queue", "application/json", strings.NewReader(`{"upload":2,"download":1,"steps":4}`))
	if err != nil {
		t.Fatal(err)
	}
	kept.Body.Close()
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), `"download_dir": "~/Films"`) || c.DownloadDir != "~/Films" {
		t.Fatalf("queue save cleared dir %s %q", saved, c.DownloadDir)
	}
	empty, err := http.Post("http://"+s.webAddr+"/api/publicdir", "application/json", strings.NewReader(`{"dir":""}`))
	if err != nil {
		t.Fatal(err)
	}
	empty.Body.Close()
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "download_dir") || c.DownloadDir != "" {
		t.Fatalf("empty dir kept %s %q", saved, c.DownloadDir)
	}
}

func TestPublicDirRejectsRestrictedFolder(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"secret\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	closed := t.TempDir()
	c.Restricted = []string{closed}
	res, err := http.Post("http://"+s.webAddr+"/api/publicdir", "application/json", strings.NewReader(`{"dir":"`+closed+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode == http.StatusOK || !strings.Contains(string(body), "path is restricted") {
		t.Fatalf("status %s body %s", res.Status, body)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "download_dir") || c.DownloadDir != "" {
		t.Fatalf("restricted dir saved %s %q", saved, c.DownloadDir)
	}
}

type publicDisk struct {
	mu        sync.Mutex
	bodies    map[string][]byte
	auth      string
	hits      int
	downloads int
	ranges    string
	miss      bool
	badSum    bool
	file      bool
	name      string
	hold      chan struct{}
	held      bool
}

func newPublicDisk(bodies map[string][]byte) *publicDisk {
	if bodies == nil {
		bodies = map[string][]byte{}
	}
	return &publicDisk{bodies: bodies}
}

func (s *publicDisk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hits++
	if auth := r.Header.Get("Authorization"); auth != "" {
		s.auth = auth
	}
	s.mu.Unlock()
	switch r.URL.Path {
	case "/v1/disk/public/resources":
		s.serveList(w, r)
	case "/v1/disk/public/resources/download":
		s.serveLink(w, r)
	case "/bytes":
		s.serveBytes(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *publicDisk) serveList(w http.ResponseWriter, r *http.Request) {
	if s.miss {
		http.NotFound(w, r)
		return
	}
	path := r.URL.Query().Get("path")
	if s.file || (path != "" && s.bodies[path] != nil && !strings.Contains(strings.Trim(path, "/"), "/")) && path != "" && !s.hasChild(path) {
		if body, ok := s.bodies[path]; ok {
			s.writeFile(w, path, body)
			return
		}
	}
	if s.file {
		for p, body := range s.bodies {
			s.writeFile(w, p, body)
			return
		}
	}
	if path == "" || path == "/" {
		s.writeDir(w, "/")
		return
	}
	s.writeDir(w, path)
}

func (s *publicDisk) hasChild(path string) bool {
	prefix := strings.TrimRight(path, "/") + "/"
	for p := range s.bodies {
		if strings.HasPrefix(p, prefix) && p != path {
			return true
		}
	}
	return false
}

func (s *publicDisk) writeFile(w http.ResponseWriter, path string, body []byte) {
	name := strings.Trim(path, "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	sum, sha := publicSums(body)
	if s.badSum {
		sum = "00000000000000000000000000000000"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "file", "name": name, "path": path, "size": len(body), "md5": sum, "sha256": sha,
	})
}

func (s *publicDisk) writeDir(w http.ResponseWriter, path string) {
	prefix := "/"
	if path != "/" {
		prefix = strings.TrimRight(path, "/") + "/"
	}
	seenDir := map[string]bool{}
	var items []map[string]any
	for p, body := range s.bodies {
		if path != "/" && !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		if path == "/" {
			rest = strings.TrimPrefix(p, "/")
		}
		if rest == "" || strings.Contains(rest, "/") {
			dir := strings.Split(rest, "/")[0]
			if dir == "" || seenDir[dir] {
				continue
			}
			seenDir[dir] = true
			items = append(items, map[string]any{"type": "dir", "name": dir, "path": prefix + dir})
			continue
		}
		sum, sha := publicSums(body)
		if s.badSum {
			sum = "00000000000000000000000000000000"
		}
		items = append(items, map[string]any{
			"type": "file", "name": rest, "path": prefix + rest, "size": len(body), "md5": sum, "sha256": sha,
		})
	}
	if items == nil {
		items = []map[string]any{}
	}
	name := s.name
	if path != "" && path != "/" {
		name = path
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "dir", "name": name, "path": path, "_embedded": map[string]any{"items": items},
	})
}

func (s *publicDisk) serveLink(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		for p := range s.bodies {
			path = p
			break
		}
	}
	q := url.Values{"path": {path}}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"href": "http://" + r.Host + "/bytes?" + q.Encode(), "method": "GET", "templated": false,
	})
}

func (s *publicDisk) serveBytes(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.downloads++
	wait := false
	if s.hold != nil && !s.held {
		s.held = true
		wait = true
	}
	hold := s.hold
	body := s.bodies[r.URL.Query().Get("path")]
	s.mu.Unlock()
	if wait {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	start := 0
	if rg := r.Header.Get("Range"); rg != "" {
		s.mu.Lock()
		s.ranges = rg
		s.mu.Unlock()
		fmt.Sscanf(rg, "bytes=%d-", &start)
		if start < 0 || start > len(body) {
			http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[start:])
		return
	}
	_, _ = w.Write(body)
}

func publicSums(body []byte) (string, string) {
	m := md5.Sum(body)
	s := sha256.Sum256(body)
	return hex.EncodeToString(m[:]), hex.EncodeToString(s[:])
}

func newPublicClient(t *testing.T, disk *publicDisk) (*Config, *DiskClient) {
	t.Helper()
	srv := httptest.NewServer(disk)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Config{
		Token:           "secret-token-value",
		APIBase:         srv.URL,
		BaseFolder:      "disk:/agent",
		MachineID:       "mac",
		PollIntervalSec: 30,
		WorkDir:         dir,
	}
	return c, NewDiskClient(c)
}
