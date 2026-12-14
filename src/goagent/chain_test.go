package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestChainEncodesThenUploads(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(c.WorkDir, "ep.hb.mp4")
	if err := os.WriteFile(kept, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\necho \"Encoding: task 1 of 1, 20.00 % (8.00 fps, avg 8.00 fps, ETA 00h00m02s)\" >&2\nprintf x > \"$out\"\n")
	prevUp, prevTaken := chainUpload, remoteTaken
	var gotLocal, gotRemote string
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		gotLocal, gotRemote = local, remote
		noteTransfer("up-chain", "upload", local, remote, "completed", "100%", 1, 1)
		return "up-chain", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { chainUpload, remoteTaken = prevUp, prevTaken })

	id, err := startChain(c, dc, "", "сжать и выложить", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := waitChainStatus(t, id, "completed")
	want := filepath.Join(c.WorkDir, "ep.hb-2.mp4")
	if job.Steps[0].Output != want {
		t.Fatalf("encode output %s", job.Steps[0].Output)
	}
	if gotLocal != want || gotRemote != "disk:/agent/out/ep.hb-2.mp4" {
		t.Fatalf("upload %s -> %s", gotLocal, gotRemote)
	}
	if b, err := os.ReadFile(kept); err != nil || string(b) != "keep" {
		t.Fatal("existing encode was overwritten")
	}
	if _, err := os.Stat(input); err != nil {
		t.Fatal("source was removed")
	}
}

func TestChainCancelSkipsLaterStep(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\necho \"Encoding: task 1 of 1, 10.00 % (5.00 fps, avg 5.00 fps, ETA 00h00m03s)\" >&2\nwhile true; do sleep 1; done\n")
	prev := chainUpload
	chainUpload = func(*Config, *DiskClient, string, string) (string, error) {
		t.Fatal("upload started after cancel")
		return "", nil
	}
	t.Cleanup(func() { chainUpload = prev })
	id, err := startChain(c, dc, "chain-cancel", "", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancelChain(id) })
	deadline := time.Now().Add(3 * time.Second)
	for {
		job, ok := chainSnapshot(id)
		if ok && job.Steps[0].Ref != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("encode did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cancelChain(id) {
		t.Fatal("cancel failed")
	}
	job := waitChainStatus(t, id, "cancelled")
	if job.Steps[1].Status != "cancelled" {
		t.Fatalf("later step %+v", job.Steps[1])
	}
}

func TestChainCancelBeforeRefStopsEncode(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\necho \"Encoding: task 1 of 1, 10.00 % (5.00 fps, avg 5.00 fps, ETA 00h00m03s)\" >&2\nwhile true; do sleep 1; done\n")
	prevUp, prevHook := chainUpload, hbAfterStart
	chainUpload = func(*Config, *DiskClient, string, string) (string, error) {
		t.Fatal("upload started after cancel")
		return "", nil
	}
	hbAfterStart = func(string) { cancelChain("chain-early") }
	t.Cleanup(func() { chainUpload, hbAfterStart = prevUp, prevHook })
	id, err := startChain(c, dc, "chain-early", "", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancelChain(id) })
	job := waitChainStatus(t, id, "cancelled")
	if job.Steps[1].Status != "cancelled" {
		t.Fatalf("later step %+v", job.Steps[1])
	}
}

func TestChainRestartContinuesAfterFailure(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\necho \"Encoding: task 1 of 1, 1.00 % (1.00 fps, avg 1.00 fps, ETA 00h00m09s)\" >&2\nexit 1\n")
	prevUp, prevTaken := chainUpload, remoteTaken
	uploads := 0
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		uploads++
		noteTransfer("up-retry", "upload", local, remote, "completed", "100%", 1, 1)
		return "up-retry", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { chainUpload, remoteTaken = prevUp, prevTaken })
	id, err := startChain(c, dc, "chain-retry", "", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitChainStatus(t, id, "failed")
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\n")
	if !restartChain(c, dc, id) {
		t.Fatal("restart failed")
	}
	job := waitChainStatus(t, id, "completed")
	if uploads != 1 || job.Steps[0].Status != "completed" || job.Steps[1].Status != "completed" {
		t.Fatalf("uploads %d %+v", uploads, job.Steps)
	}
}

func TestChainRestartSkipsCompletedEncode(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\n")
	prevCmd, prevUp, prevTaken := hbCommand, chainUpload, remoteTaken
	encodes := 0
	hbCommand = func(name string, args ...string) *exec.Cmd {
		encodes++
		return exec.Command(name, args...)
	}
	uploads := 0
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		uploads++
		if uploads == 1 {
			return "", fmt.Errorf("disk full")
		}
		noteTransfer("up-retry-2", "upload", local, remote, "completed", "100%", 1, 1)
		return "up-retry-2", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { hbCommand, chainUpload, remoteTaken = prevCmd, prevUp, prevTaken })
	id, err := startChain(c, dc, "chain-retry-upload", "", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	failed := waitChainStatus(t, id, "failed")
	if encodes != 1 || failed.Steps[0].Status != "completed" || failed.Steps[1].Status != "failed" {
		t.Fatalf("encodes %d %+v", encodes, failed.Steps)
	}
	if !restartChain(c, dc, id) {
		t.Fatal("restart failed")
	}
	job := waitChainStatus(t, id, "completed")
	if encodes != 1 || uploads != 2 || job.Index != 2 || job.Steps[0].Status != "completed" || job.Steps[1].Status != "completed" {
		t.Fatalf("encodes %d uploads %d %+v", encodes, uploads, job.Steps)
	}
}

func TestRenderDoneWithPresetStartsChain(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(t.TempDir(), "ep.mov")
	if err := os.WriteFile(path, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: work, RenderWatch: true, RenderPreset: "Fast 1080p30", RenderUpload: "disk:/agent/out"}
	st := &State{RenderSeen: map[string]string{}}
	prev := publishUpload
	called := false
	publishUpload = func(*DiskClient, string, []byte) error {
		called = true
		return nil
	}
	t.Cleanup(func() { publishUpload = prev })
	noteRenderFinished(c, st, []string{path})
	if len(listChains(c)) != 0 {
		t.Fatal("notice started a chain")
	}
	notes := readNotifications(c)
	if len(notes) != 1 || notes[0].Widget != "encode" || len(notes[0].Files) != 1 {
		t.Fatalf("%+v", notes)
	}
	noteRenderFinished(c, st, []string{path})
	if len(readNotifications(c)) != 1 {
		t.Fatal("same file notified twice")
	}
	id, err := startRenderBatch(c, nil, notes[0].Files, "Fast 1080p30", "disk:/agent/out")
	if err != nil {
		t.Fatal(err)
	}
	list := listChains(c)
	if len(list) != 1 || list[0].ID != id || len(list[0].Steps) != 2 || list[0].Steps[0].Preset != "Fast 1080p30" || list[0].Steps[1].Remote != "disk:/agent/out" {
		t.Fatalf("%+v", list)
	}
	if called {
		t.Fatal("raw file was queued")
	}
	onlyID, err := startRenderBatch(c, nil, []string{path}, "Fast 1080p30", "")
	if err != nil {
		t.Fatal(err)
	}
	only := mustChain(t, c, onlyID)
	if len(only.Steps) != 1 || only.Steps[0].Action != "handbrake" || only.Steps[0].Preset != "Fast 1080p30" {
		t.Fatalf("encode %+v", only.Steps)
	}
	if _, err := startRenderBatch(c, nil, []string{path}, "", ""); err == nil {
		t.Fatal("empty launch started")
	}
	// Бинарника нет, шаг падает. Ждём конец, иначе процесс ещё пишет state/.
	waitChainStatus(t, id, "failed")
	waitChainStatus(t, onlyID, "failed")
}

func mustChain(t *testing.T, c *Config, id string) chainJob {
	t.Helper()
	for _, job := range listChains(c) {
		if job.ID == id {
			return job
		}
	}
	t.Fatalf("missing chain %s", id)
	return chainJob{}
}

func TestChainUploadDoesNotBlockNextEncode(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	a := filepath.Join(c.WorkDir, "a.mov")
	b := filepath.Join(c.WorkDir, "b.mov")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\n")
	prevCmd, prevUp, prevTaken := hbCommand, chainUpload, remoteTaken
	encodes := 0
	hbCommand = func(name string, args ...string) *exec.Cmd {
		encodes++
		return exec.Command(name, args...)
	}
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		noteTransfer("up-pipe", "upload", local, remote, "working", "0%", 0, 1)
		return "up-pipe", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { hbCommand, chainUpload, remoteTaken = prevCmd, prevUp, prevTaken })
	id, err := startChain(c, dc, "chain-pipe", "", []chainStep{
		{Action: "handbrake", Input: a, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
		{Action: "handbrake", Input: b, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for encodes < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("second encode waited for upload, encodes %d", encodes)
		}
		time.Sleep(20 * time.Millisecond)
	}
	noteTransfer("up-pipe", "upload", "", "", "completed", "100%", 1, 1)
	job := waitChainStatus(t, id, "completed")
	if job.Steps[1].Status != "completed" || job.Steps[3].Status != "completed" {
		t.Fatalf("%+v", job.Steps)
	}
}

func TestSecondChainWaitsForEncodeTurn(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	a := filepath.Join(c.WorkDir, "a.mov")
	b := filepath.Join(c.WorkDir, "b.mov")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nwhile true; do sleep 1; done\n")
	prev := hbCommand
	encodes := 0
	hbCommand = func(name string, args ...string) *exec.Cmd {
		encodes++
		return exec.Command(name, args...)
	}
	t.Cleanup(func() { hbCommand = prev })
	first, err := startChain(c, dc, "chain-turn-a", "", []chainStep{{Action: "handbrake", Input: a, Preset: "Fast 1080p30"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancelChain(first); cancelChain("chain-turn-b") })
	deadline := time.Now().Add(3 * time.Second)
	for encodes < 1 {
		if time.Now().After(deadline) {
			t.Fatal("first encode did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := startChain(c, dc, "chain-turn-b", "", []chainStep{{Action: "handbrake", Input: b, Preset: "Fast 1080p30"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if encodes != 1 {
		t.Fatalf("second encode started early: %d", encodes)
	}
	if !cancelChain(first) {
		t.Fatal("cancel")
	}
	deadline = time.Now().Add(3 * time.Second)
	for encodes < 2 {
		if time.Now().After(deadline) {
			t.Fatal("second encode did not start after the turn")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestChainTaskLeavesThePoll(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\necho \"Encoding: task 1 of 1, 10.00 % (5.00 fps, avg 5.00 fps, ETA 00h00m03s)\" >&2\nwhile true; do sleep 1; done\n")
	body, err := json.Marshal(Task{
		ID: "job", Action: "chain", Description: "цепочка",
		Steps: []chainStep{{Action: "handbrake", Input: input, Preset: "Fast 1080p30"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.files[c.TasksDir()+"/job.json"] = body
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	job, ok := chainSnapshot("job")
	if !ok || job.Status == "completed" || job.Status == "failed" {
		t.Fatalf("%+v", job)
	}
	if loadState(agentStatePath(c)).Processed[c.TasksDir()+"/job.json"] {
		t.Fatal("chain marked done while still running")
	}
	t.Cleanup(func() {
		cancelChain("job")
		waitChainStatus(t, "job", "cancelled")
		waitDiskTask(t, c.TasksDir()+"/job.json")
	})
}

func waitChainStatus(t *testing.T, id, status string) chainJob {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := chainSnapshot(id)
		if ok && job.Status == status {
			waitChainQuiet(t, id)
			job, _ = chainSnapshot(id)
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}
	job, _ := chainSnapshot(id)
	t.Fatalf("chain %s is %q, want %s", id, job.Status, status)
	return job
}

func waitChainQuiet(t *testing.T, id string) {
	t.Helper()
	chainMu.Lock()
	var done <-chan struct{}
	if live := chains[id]; live != nil {
		done = live.done
	}
	chainMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Fatalf("chain %s still running", id)
		}
	}
	job, ok := chainSnapshot(id)
	if !ok {
		return
	}
	for _, s := range job.Steps {
		if s.Ref != "" {
			waitHandbrakeIdle(t, s.Ref)
		}
	}
}

func waitDiskTask(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := runningDiskTasks.Load(path); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("chain task still writing")
}

func TestChainTextKeepsOnlyMarkedStep(t *testing.T) {
	text := chainText(chainJob{
		Description: "сжать",
		Status:      "completed",
		Steps: []chainStep{
			{Action: "handbrake", Status: "completed", Output: "/films/ep.hb.mp4"},
			{Action: "file", Status: "completed", Output: "disk:/agent/out/ep.mp4", Keep: true},
		},
	})
	if strings.Contains(text, "/films/ep.hb.mp4") || !strings.Contains(text, "disk:/agent/out/ep.mp4") || !strings.Contains(text, "сжать completed") {
		t.Fatalf("%s", text)
	}
	failed := chainText(chainJob{
		ID:     "job",
		Status: "failed",
		Steps: []chainStep{
			{Action: "handbrake", Status: "failed", Detail: "нет пресета"},
			{Action: "file", Status: "pending", Keep: true, Remote: "disk:/agent/out"},
		},
	})
	if !strings.Contains(failed, "нет пресета") || !strings.Contains(failed, "выгрузка pending") {
		t.Fatalf("%s", failed)
	}
	plain := chainText(chainJob{ID: "job", Status: "working", Steps: []chainStep{{Action: "handbrake", Status: "working", Output: "/films/ep.hb.mp4"}}})
	if strings.Contains(plain, "/films/ep.hb.mp4") || plain != "job working" {
		t.Fatalf("%s", plain)
	}
	sent := chainText(chainJob{
		ID:     "job",
		Status: "completed",
		Steps: []chainStep{{
			Action: "send", Status: "completed", Keep: true,
			Output: "/films/ep.hb.mp4", Detail: "в очереди, home",
		}},
	})
	if !strings.Contains(sent, "сообщение completed в очереди, home") || strings.Contains(sent, "/films/ep.hb.mp4") {
		t.Fatalf("%s", sent)
	}
}

func TestChainRejectsUnknownAndEmptySend(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	if _, err := startChain(c, dc, "", "", []chainStep{{Action: "notify"}}); err == nil || !strings.Contains(err.Error(), "unknown action") {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := startChain(c, dc, "", "", []chainStep{{Action: "send", Text: "привет"}}); err == nil || !strings.Contains(err.Error(), "tool and text") {
		t.Fatalf("empty tool: %v", err)
	}
	long := strings.Repeat("я", 4097)
	if _, err := startChain(c, dc, "", "", []chainStep{{Action: "send", Tool: "myahome__send", Text: long}}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("long: %v", err)
	}
}

func TestChainSendFailureSkipsUpload(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	prevSend, prevUp := chainSend, chainUpload
	chainSend = func(string, json.RawMessage) (string, error) {
		return "", fmt.Errorf("bridge down")
	}
	chainUpload = func(*Config, *DiskClient, string, string) (string, error) {
		t.Errorf("upload started after send failed")
		return "", nil
	}
	t.Cleanup(func() { chainSend, chainUpload = prevSend, prevUp })
	id, err := startChain(c, dc, "chain-send-fail", "", []chainStep{
		{Action: "send", Tool: "myahome__send", Text: "привет"},
		{Action: "file", Op: "upload", Local: filepath.Join(c.WorkDir, "ep.mov"), Remote: "disk:/agent/out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := waitChainStatus(t, id, "failed")
	if job.Steps[0].Detail != "bridge down" || job.Steps[1].Status != "cancelled" {
		t.Fatalf("%+v", job.Steps)
	}
}

func TestChainSendKeepsFileAndWaitsForUpload(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\n")
	prevSend, prevUp, prevTaken := chainSend, chainUpload, remoteTaken
	var mu sync.Mutex
	var order []string
	var gotLocal string
	uploadDone := false
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		mu.Lock()
		gotLocal = local
		order = append(order, "upload")
		mu.Unlock()
		noteTransfer("up-send", "upload", local, remote, "working", "0%", 0, 1)
		return "up-send", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	chainSend = func(tool string, args json.RawMessage) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if tool != "myahome__send" {
			return "", fmt.Errorf("tool %s", tool)
		}
		if strings.Contains(string(args), "выложено") && !uploadDone {
			return "", fmt.Errorf("second send before upload")
		}
		order = append(order, "send:"+string(args))
		return "в очереди, home", nil
	}
	t.Cleanup(func() { chainSend, chainUpload, remoteTaken = prevSend, prevUp, prevTaken })
	id, err := startChain(c, dc, "chain-send", "", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "send", Tool: "myahome__send", Text: "сжато", Chat: "home", Mode: "HTML"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
		{Action: "send", Tool: "myahome__send", Text: "выложено"},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := append([]string(nil), order...)
		mu.Unlock()
		if len(got) >= 2 && strings.HasPrefix(got[0], "send:") && got[1] == "upload" {
			if len(got) != 2 {
				t.Fatalf("send did not wait: %v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("order %v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	uploadDone = true
	first := order[0]
	local := gotLocal
	mu.Unlock()
	if !strings.Contains(first, `"text":"сжато"`) || !strings.Contains(first, `"chat":"home"`) || !strings.Contains(first, `"mode":"HTML"`) {
		t.Fatalf("args %s", first)
	}
	want := filepath.Join(c.WorkDir, "ep.hb.mp4")
	if local != want {
		t.Fatalf("upload got %s", local)
	}
	noteTransfer("up-send", "upload", local, "disk:/agent/out/ep.hb.mp4", "completed", "100%", 1, 1)
	job := waitChainStatus(t, id, "completed")
	if job.Steps[1].Output != want || job.Steps[1].Detail != "в очереди, home" || job.Steps[3].Detail != "в очереди, home" {
		t.Fatalf("%+v", job.Steps)
	}
	if job.Steps[2].Status != "completed" {
		t.Fatalf("upload %+v", job.Steps[2])
	}
}

func TestChainPublishFeedsSend(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "ep.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\n")
	prevUp, prevPub, prevSend, prevTaken := chainUpload, chainPublish, chainSend, remoteTaken
	var published string
	var sent string
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		noteTransfer("up-pub", "upload", local, remote, "completed", "100%", 1, 1)
		return "up-pub", nil
	}
	chainPublish = func(_ *DiskClient, path string) (string, error) {
		published = path
		return "https://yadi.sk/d/abc", nil
	}
	chainSend = func(_ string, args json.RawMessage) (string, error) {
		sent = string(args)
		return "в очереди, home", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { chainUpload, chainPublish, chainSend, remoteTaken = prevUp, prevPub, prevSend, prevTaken })
	if _, err := startChain(c, dc, "", "", []chainStep{{Action: "file", Op: "publish"}}); err == nil || !strings.Contains(err.Error(), "needs remote") {
		t.Fatalf("bare publish: %v", err)
	}
	id, err := startChain(c, dc, "chain-pub", "", []chainStep{
		{Action: "handbrake", Input: input, Preset: "Fast 1080p30"},
		{Action: "file", Op: "upload", Remote: "disk:/agent/out"},
		{Action: "file", Op: "publish"},
		{Action: "send", Tool: "myahome__send", Text: "готово: {prev.public_url}", Chat: "home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := waitChainStatus(t, id, "completed")
	want := "disk:/agent/out/ep.hb.mp4"
	if published != want || job.Steps[2].PublicURL != "https://yadi.sk/d/abc" || job.Steps[2].Output != "https://yadi.sk/d/abc" {
		t.Fatalf("publish %s %+v", published, job.Steps[2])
	}
	if !strings.Contains(sent, `"text":"готово: https://yadi.sk/d/abc"`) {
		t.Fatalf("sent %s", sent)
	}
}

func TestChainSendSkipsMissingLink(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	prev := chainSend
	chainSend = func(string, json.RawMessage) (string, error) {
		t.Errorf("send ran without a link")
		return "", nil
	}
	t.Cleanup(func() { chainSend = prev })
	id, err := startChain(c, dc, "chain-nolink", "", []chainStep{
		{Action: "send", Tool: "myahome__send", Text: "готово: {prev.public_url}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := waitChainStatus(t, id, "failed")
	if !strings.Contains(job.Steps[0].Detail, "no value for {prev.public_url}") {
		t.Fatalf("%+v", job.Steps[0])
	}
}

func TestDiskPublishReadsPublicURL(t *testing.T) {
	gets := 0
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
			gets++
			if r.URL.Query().Get("fields") != "public_url" {
				http.Error(w, "fields", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"public_url":"https://yadi.sk/d/abc"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dc := &DiskClient{Token: "secret", APIBase: srv.URL, API: srv.Client()}
	got, err := dc.Publish("disk:/agent/out/ep.mp4")
	if err != nil || got != "https://yadi.sk/d/abc" || gets != 1 {
		t.Fatalf("%s %v gets %d", got, err, gets)
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/disk/resources/publish" {
			fmt.Fprint(w, `{"public_url":"https://yadi.sk/i/ready"}`)
			return
		}
		t.Errorf("extra %s", r.URL.Path)
	})
	got, err = dc.Publish("/agent/out/ep.mp4")
	if err != nil || got != "https://yadi.sk/i/ready" {
		t.Fatalf("direct %s %v", got, err)
	}
}

func TestChainPublicKeepsFileStatusInside(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	prev := sup
	sup = &supervisor{c: c}
	t.Cleanup(func() {
		sup = prev
		chainMu.Lock()
		delete(chains, "chain-in")
		chainMu.Unlock()
		transferMu.Lock()
		delete(transfers, "public-parent")
		delete(transfers, "public-parent-1")
		delete(transfers, "loose-down")
		transferMu.Unlock()
	})
	chainMu.Lock()
	chains["chain-in"] = &liveChain{job: chainJob{
		ID: "chain-in", Status: "working",
		Steps: []chainStep{{Action: "public", Ref: "public-parent", Status: "working"}},
	}, c: c, gen: 1}
	chainMu.Unlock()
	local := filepath.Join(c.WorkDir, "a.txt")
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	noteTransfer("public-parent-1", "download", local, "https://disk.yandex.ru/d/abc", "completed", "100%", 1, 1)
	notes, err := loadNotifications(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("file status left the chain %+v", notes)
	}
	noteTransfer("loose-down", "download", local, "https://disk.yandex.ru/d/abc", "completed", "100%", 1, 1)
	notes, err = loadNotifications(c)
	if err != nil || len(notes) != 1 || notes[0].Title != "загрузка" {
		t.Fatalf("%v %+v", err, notes)
	}
}

func TestPublicChainFailureNotifies(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	prev := launchPublicFn
	launchPublicFn = func(_ *Config, _ *DiskClient, link, _, _ string) (string, error) {
		noteTransfer("public-fail", "download", "", link, "failed", "public http 404", 0, 0)
		return "public-fail", nil
	}
	t.Cleanup(func() { launchPublicFn = prev })
	id, err := startChain(c, dc, "chain-pub-fail", "загрузка", []chainStep{{
		Action: "public", URL: "https://disk.yandex.ru/d/abc",
	}})
	if err != nil {
		t.Fatal(err)
	}
	job := waitChainStatus(t, id, "failed")
	if job.Steps[0].Status != "failed" || !strings.Contains(job.Steps[0].Detail, "public http 404") {
		t.Fatalf("%+v", job.Steps[0])
	}
	notes, err := loadNotifications(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		if n.Title == "цепочка" && n.Level == "error" && strings.Contains(n.Text, "public http 404") {
			return
		}
	}
	t.Fatalf("no failure note: %+v", notes)
}

func TestInterruptedChainNotifies(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	dir := chainDir(c)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(chainJob{
		ID: "chain-dead", Description: "загрузка", Status: "working",
		Steps: []chainStep{{Action: "public", URL: "https://disk.yandex.ru/d/abc", Status: "working"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chain-dead.json"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	recallChains(c)
	t.Cleanup(func() {
		chainMu.Lock()
		delete(chains, "chain-dead")
		chainMu.Unlock()
	})
	job, ok := chainSnapshot("chain-dead")
	if !ok || job.Status != "failed" || job.Steps[0].Detail != "прервано перезапуском" {
		t.Fatalf("%v %+v", ok, job)
	}
	notes, err := loadNotifications(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		if n.Title == "цепочка" && n.Level == "error" && strings.Contains(n.Text, "прервано перезапуском") {
			return
		}
	}
	t.Fatalf("no restart note: %+v", notes)
}
