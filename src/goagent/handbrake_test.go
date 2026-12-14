package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHandbrakeProgressOnCarriageReturn(t *testing.T) {
	c := &Config{WorkDir: t.TempDir()}
	body := "Encoding: task 1 of 1, 10.00 % (8.00 fps, avg 8.00 fps, ETA 00h00m10s)\r" +
		"Encoding: task 1 of 1, 55.00 % (20.00 fps, avg 18.00 fps, ETA 00h00m02s)\r"
	readHandbrakeProgress(c, "hb-cr", strings.NewReader(body))
	var msg string
	var done int64
	for _, row := range listTransfers() {
		if row.ID == "hb-cr" {
			msg = row.Message
			done = row.Done
		}
	}
	if !strings.Contains(msg, "55%") || done != 55 {
		t.Fatalf("%q done %d", msg, done)
	}
}

func TestHandbrakeOutputSkipsExisting(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "clip.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clip.hb.mp4"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := handbrakeOutput(input)
	if err != nil || got != filepath.Join(dir, "clip.hb-2.mp4") {
		t.Fatalf("%v %s", err, got)
	}
}

func TestFreeRemoteNameAvoidsTakenFile(t *testing.T) {
	got, err := freeRemoteName("disk:/agent/out", "clip.hb.mp4", func(path string) bool {
		return path == "disk:/agent/out/clip.hb.mp4"
	})
	if err != nil || got != "disk:/agent/out/clip.hb-2.mp4" {
		t.Fatalf("%v %s", err, got)
	}
	file, err := freeRemoteName("disk:/agent/out/clip.mp4", "clip.hb.mp4", func(string) bool { return false })
	if err != nil || file != "disk:/agent/out/clip.mp4" {
		t.Fatalf("%v %s", err, file)
	}
}

func TestParseHandbrakeProgress(t *testing.T) {
	msg, pct, ok := parseHandbrakeProgress("Encoding: task 1 of 1, 12.50 % (45.00 fps, avg 40.00 fps, ETA 00h01m23s)")
	if !ok || pct != 12 || msg != "12% · 45.00 fps · осталось 1 мин 23 с" {
		t.Fatalf("%v %d %q", ok, pct, msg)
	}
	names := parsePresetNames("General/\n    Fast 1080p30\n        H.264 video\n    HQ 720p30 Surround\n")
	if strings.Join(names, ",") != "Fast 1080p30,HQ 720p30 Surround" {
		t.Fatalf("%v", names)
	}
}

func TestHandbrakeImportsCustomPreset(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "clip.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tools := filepath.Join(c.WorkDir, "tools")
	preset := filepath.Join(tools, "VK-qrf17-max.json")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"PresetList":[{"PresetName":"Mine","Folder":true,"ChildrenArray":[{"PresetName":"VK-qrf17-max","Folder":false}]}]}`
	if err := os.WriteFile(preset, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "notes.json"), []byte(`{"hello":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$(dirname \"$0\")/args.txt\"\necho General/ >&2\necho '    Fast 1080p30' >&2\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nif [ -n \"$out\" ]; then printf x > \"$out\"; fi\n")
	text, err := handbrakePresets(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Fast 1080p30") || !strings.Contains(text, "VK-qrf17-max") || strings.Contains(text, "Mine") {
		t.Fatalf("presets %q", text)
	}
	raw, err := startHandbrake(c, dc, json.RawMessage("1"), input, "VK-qrf17-max", "")
	if err != nil {
		t.Fatal(err)
	}
	waitChainStatus(t, taskIDFromRPC(t, raw), "completed")
	args, err := os.ReadFile(filepath.Join(tools, "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(args)
	if !strings.Contains(got, "--preset-import-file\n"+preset+"\n") || strings.Contains(got, "notes.json") || !strings.Contains(got, "-Z\nVK-qrf17-max\n") {
		t.Fatalf("args %q", got)
	}
}

func TestHandbrakePresetsComeFromStderr(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	writeHandbrakeStub(t, c, "#!/bin/sh\necho General/ >&2\necho '    Fast 1080p30' >&2\n")
	text, err := handbrakePresets(c)
	if err != nil || text != "Fast 1080p30" {
		t.Fatalf("%v %q", err, text)
	}
}

func TestHandbrakeEncodeUploadsBesideFile(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "clip.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\necho \"Encoding: task 1 of 1, 40.00 % (12.00 fps, avg 12.00 fps, ETA 00h00m05s)\" >&2\nprintf x > \"$out\"\n")
	prevUp, prevTaken := chainUpload, remoteTaken
	var gotLocal, gotRemote string
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		gotLocal, gotRemote = local, remote
		noteTransfer("file-test", "upload", local, remote, "completed", "100%", 1, 1)
		return "file-test", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { chainUpload, remoteTaken = prevUp, prevTaken })

	raw, err := startHandbrake(c, dc, json.RawMessage("1"), input, "Fast 1080p30", "disk:/agent/out")
	if err != nil {
		t.Fatal(err)
	}
	id := taskIDFromRPC(t, raw)
	job := waitChainStatus(t, id, "completed")
	if len(job.Steps) != 2 || job.Steps[0].Action != "handbrake" || job.Steps[1].Action != "file" || job.Steps[1].Op != "upload" || job.Steps[1].Ref != "file-test" {
		t.Fatalf("steps %+v", job.Steps)
	}
	output := filepath.Join(c.WorkDir, "clip.hb.mp4")
	if _, err := os.Stat(output); err != nil {
		t.Fatal(err)
	}
	if gotLocal != output || gotRemote != "disk:/agent/out/clip.hb.mp4" {
		t.Fatalf("upload %s %s", gotLocal, gotRemote)
	}
	hb, ok := transferByID(job.Steps[0].Ref)
	if !ok || strings.Contains(hb.Message, "выгрузка") {
		t.Fatalf("encode invented an upload: %+v", hb)
	}
	if _, err := os.Stat(input); err != nil {
		t.Fatal("source was removed")
	}
}

func TestHandbrakePauseThenStopRemovesPartial(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "clip.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\necho \"Encoding: task 1 of 1, 10.00 % (5.00 fps, avg 5.00 fps, ETA 00h00m03s)\" >&2\nwhile true; do sleep 1; done\n")
	raw, err := startHandbrake(c, nil, json.RawMessage("1"), input, "Fast 1080p30", "")
	if err != nil {
		t.Fatal(err)
	}
	chainID := taskIDFromRPC(t, raw)
	id := waitChainStepRef(t, chainID)
	t.Cleanup(func() {
		cancelChain(chainID)
		stopTransfer(c, id)
		waitHandbrakeIdle(t, id)
	})
	waitTransfer(t, id, "working")
	v, ok := hbProcs.Load(id)
	if !ok {
		t.Fatal("process was not tracked")
	}
	pid := v.(*hbProc).pid
	if !pauseTransfer(id) {
		t.Fatal("pause failed")
	}
	// ps в песочнице не отвечает. Когда отвечает, состояние T значит, что процесс замер.
	if state, ok := processState(pid); ok && !strings.HasPrefix(state, "T") {
		t.Fatalf("state %q", state)
	}
	if !resumeTransfer(id) {
		t.Fatal("resume failed")
	}
	if state, ok := processState(pid); ok && strings.HasPrefix(state, "T") {
		t.Fatalf("still stopped %q", state)
	}
	if !stopTransfer(c, id) {
		t.Fatal("stop failed")
	}
	output := filepath.Join(c.WorkDir, "clip.hb.mp4")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(output); os.IsNotExist(err) {
			waitHandbrakeIdle(t, id)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("partial output stayed")
}

func writeHandbrakeStub(t *testing.T, c *Config, script string) {
	t.Helper()
	dir := filepath.Join(c.WorkDir, "tools")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "HandBrakeCLI")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func taskIDFromRPC(t *testing.T, raw []byte) string {
	t.Helper()
	var env struct {
		Result struct {
			Structured struct {
				ID string `json:"id"`
			} `json:"structuredContent"`
			Task mcpTaskState `json:"task"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Result.Structured.ID != "" {
		return env.Result.Structured.ID
	}
	if env.Result.Task.TaskID == "" {
		t.Fatalf("%s", raw)
	}
	return env.Result.Task.TaskID
}

func waitChainStepRef(t *testing.T, id string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := chainSnapshot(id)
		if ok && len(job.Steps) > 0 && job.Steps[0].Ref != "" {
			return job.Steps[0].Ref
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("chain %s has no step", id)
	return ""
}

func waitTransfer(t *testing.T, id, status string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, row := range listTransfers() {
			if row.ID != id {
				continue
			}
			if status == "working" && strings.Contains(row.Message, "fps") {
				return
			}
			if status != "working" && row.Status == status {
				waitHandbrakeIdle(t, id)
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("transfer %s did not become %s", id, status)
}

func waitHandbrakeIdle(t *testing.T, id string) {
	t.Helper()
	hbIdleMu.Lock()
	ch, ok := hbIdle[id]
	hbIdleMu.Unlock()
	if !ok {
		return
	}
	select {
	case <-ch:
	case <-time.After(4 * time.Second):
		t.Fatalf("handbrake %s still running", id)
	}
}

func TestHandbrakeStopBeforeRegisterKillsProcess(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	input := filepath.Join(c.WorkDir, "clip.mov")
	if err := os.WriteFile(input, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nwhile true; do sleep 1; done\n")
	prev := hbAfterStart
	hbAfterStart = func(id string) { fileStopped.Store(id, struct{}{}) }
	t.Cleanup(func() { hbAfterStart = prev })
	raw, err := startHandbrake(c, nil, json.RawMessage("1"), input, "Fast 1080p30", "")
	if err != nil {
		t.Fatal(err)
	}
	chainID := taskIDFromRPC(t, raw)
	id := waitChainStepRef(t, chainID)
	t.Cleanup(func() {
		cancelChain(chainID)
		stopTransfer(c, id)
		waitHandbrakeIdle(t, id)
		fileStopped.Delete(id)
	})
	waitTransfer(t, id, "cancelled")
}

func processState(pid int) (string, bool) {
	out, err := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}
