package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchKeepsMCPChainAndEditedFile(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	oldFile := filepath.Join(c.WorkDir, "old.mov")
	newFile := filepath.Join(c.WorkDir, "new.mov")
	if err := os.WriteFile(oldFile, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\nout=\nprev=\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"-o\" ]; then out=$arg; fi\n  prev=$arg\ndone\nprintf x > \"$out\"\n")
	prevCmd, prevUp, prevTaken := hbCommand, chainUpload, remoteTaken
	hbCommand = func(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }
	chainUpload = func(_ *Config, _ *DiskClient, local, remote string) (string, error) {
		noteTransfer("up-page", "upload", local, remote, "completed", "100%", 1, 1)
		return "up-page", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { hbCommand, chainUpload, remoteTaken = prevCmd, prevUp, prevTaken })

	raw, err := chainCall(c, dc, json.RawMessage(`1`), []byte(`{"action":"start","steps":[{"action":"handbrake","input":"`+oldFile+`","preset":"Fast 1080p30"},{"action":"file","op":"upload","remote":"disk:/agent/out"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var started struct {
		Result struct {
			Structured map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &started) != nil {
		t.Fatalf("%s", raw)
	}
	first, _ := started.Result.Structured["id"].(string)
	if first == "" {
		t.Fatalf("no chain id: %s", raw)
	}
	waitChainStatus(t, first, "completed")

	page, err := http.Get("http://" + s.webAddr + "/api/launch")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	var view launchFile
	if json.Unmarshal(body, &view) != nil || view.Chain.Input != oldFile || view.Chain.Preset != "Fast 1080p30" || view.Chain.Remote != "disk:/agent/out" {
		t.Fatalf("launch view: %s", body)
	}

	res, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"chain","input":"`+newFile+`","preset":"Very Fast 1080p30","remote":"disk:/agent/other"}`))
	if err != nil {
		t.Fatal(err)
	}
	posted, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s", res.Status, posted)
	}
	var got struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(posted, &got) != nil || got.ID == "" {
		t.Fatalf("post: %s", posted)
	}
	job := waitChainStatus(t, got.ID, "completed")
	if job.Steps[0].Input != newFile || job.Steps[0].Preset != "Very Fast 1080p30" || job.Steps[1].Remote != "disk:/agent/other" {
		t.Fatalf("%+v", job.Steps)
	}

	coded, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"handbrake","input":"`+newFile+`","preset":"Fast 1080p30","remote":"disk:/agent/out"}`))
	if err != nil {
		t.Fatal(err)
	}
	codedBody, _ := io.ReadAll(coded.Body)
	coded.Body.Close()
	if coded.StatusCode != http.StatusOK {
		t.Fatalf("handbrake %s %s", coded.Status, codedBody)
	}
	var codedID struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(codedBody, &codedID) != nil || codedID.ID == "" {
		t.Fatalf("handbrake post: %s", codedBody)
	}
	codedJob := waitChainStatus(t, codedID.ID, "completed")
	if len(codedJob.Steps) != 2 || codedJob.Steps[0].Action != "handbrake" || codedJob.Steps[1].Action != "file" || codedJob.Steps[1].Op != "upload" || codedJob.Steps[1].Remote != "disk:/agent/out" {
		t.Fatalf("coding invented its own job: %+v", codedJob.Steps)
	}

	missing, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"handbrake","input":"/no/such.mov","preset":"Fast 1080p30"}`))
	if err != nil {
		t.Fatal(err)
	}
	missing.Body.Close()
	if missing.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing file %s", missing.Status)
	}
	again := loadLaunch(c)
	if again.Handbrake.Input != newFile || again.Handbrake.Preset != "Fast 1080p30" || again.Handbrake.Remote != "disk:/agent/out" {
		t.Fatalf("bad file replaced the form: %+v", again.Handbrake)
	}

	htmlRes, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer htmlRes.Body.Close()
	html, _ := io.ReadAll(htmlRes.Body)
	for _, part := range []string{"run-upload", "run-public", "run-hb", "run-chain", `data-open="run-public"`, "card launch down", "Публичная ссылка", "Файл с этой машины на Диск", "card svc", "launch-dialog", "Закрыть", `id="toasts"`, "Скачивание запущено", "::placeholder", "queue-form", "render-form", "Настройки сохранены", "без пресета"} {
		if !strings.Contains(string(html), part) {
			t.Fatalf("page missing %s", part)
		}
	}
	if strings.Contains(string(html), "run-render") {
		t.Fatal("render launch stayed on the page")
	}
}

func TestLaunchUploadSendsFile(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	local := filepath.Join(c.WorkDir, "clip.mov")
	if err := os.WriteFile(local, []byte("clip"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevUp, prevTaken := chainUpload, remoteTaken
	var gotLocal, gotRemote string
	chainUpload = func(_ *Config, _ *DiskClient, file, remote string) (string, error) {
		gotLocal, gotRemote = file, remote
		return "up-plain", nil
	}
	remoteTaken = func(*DiskClient, string) bool { return false }
	t.Cleanup(func() { chainUpload, remoteTaken = prevUp, prevTaken })
	res, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"upload","input":"`+local+`","remote":"disk:/agent/out"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "up-plain") {
		t.Fatalf("%s %s", res.Status, body)
	}
	if gotLocal != local || gotRemote != "disk:/agent/out/clip.mov" {
		t.Fatalf("upload %s -> %s", gotLocal, gotRemote)
	}
	if loadLaunch(c).Upload.Remote != "disk:/agent/out" || loadLaunch(c).Upload.Input != local {
		t.Fatalf("%+v", loadLaunch(c).Upload)
	}
	missing, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"upload","input":"/no/such.mov","remote":"disk:/agent/out"}`))
	if err != nil {
		t.Fatal(err)
	}
	missing.Body.Close()
	if missing.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing %s", missing.Status)
	}
}

func TestLaunchPublicDownloadsLink(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	disk := newPublicDisk(map[string][]byte{"/a.txt": []byte("hello")})
	srv := httptest.NewServer(disk)
	t.Cleanup(srv.Close)
	dc.APIBase = srv.URL
	s := testSupervisor(t, c, dc)
	s.reconcile()
	dir := t.TempDir()
	res, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"public","url":"https://disk.yandex.ru/d/abc","dir":"`+dir+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s", res.Status, body)
	}
	var got struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &got) != nil || !strings.HasPrefix(got.ID, "chain-") {
		t.Fatalf("post: %s", body)
	}
	job := waitChainStatus(t, got.ID, "completed")
	if len(job.Steps) != 1 || job.Steps[0].Action != "public-file" || job.Steps[0].URL != "https://disk.yandex.ru/d/abc" || job.Steps[0].Size != 5 {
		t.Fatalf("public launch %+v", job.Steps)
	}
	t.Cleanup(func() {
		transferMu.Lock()
		if len(job.Steps) > 0 {
			delete(transfers, job.Steps[0].Ref)
		}
		transferMu.Unlock()
	})
	waitFile(t, filepath.Join(dir, "a.txt"))
	saved := loadLaunch(c)
	if saved.Public.URL != "https://disk.yandex.ru/d/abc" || saved.Public.Dir != dir {
		t.Fatalf("%+v", saved.Public)
	}
	bad, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"public","url":"https://evil.example/d/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad url %s", bad.Status)
	}
	if loadLaunch(c).Public.URL != "https://disk.yandex.ru/d/abc" {
		t.Fatal("bad url replaced the saved link")
	}
	empty, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"public","url":""}`))
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(empty.Body)
	empty.Body.Close()
	if empty.StatusCode != http.StatusBadRequest || !strings.Contains(string(msg), "нужна ссылка") {
		t.Fatalf("empty %s %s", empty.Status, msg)
	}
}

func TestLaunchRenderKeepsToken(t *testing.T) {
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
	dir := filepath.Join(c.WorkDir, "out")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	prev := renderingProbe
	renderingProbe = func() resolveRender { return resolveRender{} }
	t.Cleanup(func() { renderingProbe = prev })

	res, err := http.Post("http://"+s.webAddr+"/api/render", "application/json", strings.NewReader(`{"action":"save","dir":"`+dir+`","preset":"Fast 1080p30","remote":"disk:/agent/out"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s", res.Status, body)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, `"token": "secret"`) || !strings.Contains(text, `"extra": true`) {
		t.Fatalf("config lost fields: %s", text)
	}
	if strings.Contains(text, `"render_watch"`) || !strings.Contains(text, dir) || !strings.Contains(text, `"render_handbrake_preset": "Fast 1080p30"`) || !strings.Contains(text, `"render_upload_remote": "disk:/agent/out"`) {
		t.Fatalf("render fields: %s", text)
	}
	gotDir, preset, remote, watch := renderSnapshot(c)
	if gotDir != dir || preset != "Fast 1080p30" || remote != "disk:/agent/out" || watch {
		t.Fatalf("memory %s %s %s %v", gotDir, preset, remote, watch)
	}
	queue, err := http.Post("http://"+s.webAddr+"/api/queue", "application/json", strings.NewReader(`{"upload":3,"download":1,"steps":40}`))
	if err != nil {
		t.Fatal(err)
	}
	queue.Body.Close()
	if queue.StatusCode != http.StatusOK {
		t.Fatalf("queue %s", queue.Status)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text = string(saved)
	if !strings.Contains(text, `"upload_parallel": 3`) || !strings.Contains(text, `"download_parallel": 1`) || !strings.Contains(text, `"max_chain_steps": 40`) || strings.Contains(text, `"render_watch"`) {
		t.Fatalf("queue fields: %s", text)
	}
	if c.UploadParallel != 3 || c.DownloadParallel != 1 || c.MaxChainSteps != 40 {
		t.Fatalf("memory queue %d %d %d", c.UploadParallel, c.DownloadParallel, c.MaxChainSteps)
	}
}

func TestLaunchPresetMenuListsCustomName(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	tools := filepath.Join(c.WorkDir, "tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "mine.json"), []byte(`{"PresetList":[{"PresetName":"VK-qrf17-max","Folder":false}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHandbrakeStub(t, c, "#!/bin/sh\necho General/ >&2\necho '    Fast 1080p30' >&2\n")
	res, err := http.Get("http://" + s.webAddr + "/api/launch")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var view struct {
		Presets []string `json:"presets"`
	}
	if json.Unmarshal(body, &view) != nil || !strings.Contains(strings.Join(view.Presets, "\n"), "Fast 1080p30") || !strings.Contains(strings.Join(view.Presets, "\n"), "VK-qrf17-max") {
		t.Fatalf("presets %s", body)
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	if !strings.Contains(string(html), `<select name="preset">`) || !strings.Contains(string(html), "без пресета") {
		t.Fatal("preset dropdown missing")
	}
}

func TestLaunchRenderKindIsGone(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	res, err := http.Post("http://"+s.webAddr+"/api/launch", "application/json", strings.NewReader(`{"kind":"render","dir":"/tmp/out","preset":"Fast 1080p30"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "unknown kind") {
		t.Fatalf("%s %s", res.Status, body)
	}
	if len(listChains(c)) != 0 {
		t.Fatal("render kind started a chain")
	}
}
