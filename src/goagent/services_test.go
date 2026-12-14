package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testSupervisor(t *testing.T, c *Config, dc *DiskClient) *supervisor {
	t.Helper()
	c.WebAddr = "127.0.0.1:0"
	c.MCPAddr = "127.0.0.1:0"
	s := newSupervisor(c, dc)
	prev := sup
	sup = s
	t.Cleanup(func() {
		s.shutdown()
		if sup == s {
			sup = prev
		}
	})
	return s
}

func waitFile(t *testing.T, path string) []byte {
	t.Helper()
	var last error
	for i := 0; i < 50; i++ {
		b, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(b)) > 0 {
			return b
		}
		last = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("file %s: %v", path, last)
	return nil
}

func TestForbidStopsRoutineUntilAllowed(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	counter := filepath.Join(c.WorkDir, "counter")
	script := "#!/bin/sh\nprintf x >> " + strconv.Quote(counter) + "\n"
	path := filepath.Join(c.WorkDir, "plugins", "hello")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := withSwitches(c, func(sw *pluginSwitches) { sw.Off["hello"] = true }); err != nil {
		t.Fatal(err)
	}
	res := executeTask(c, nil, &Task{Action: "routine", Routine: "hello"}, t.TempDir())
	if res.Error != "plugin disabled: hello" {
		t.Fatalf("execute: %+v", res)
	}
	_, callErr := runMCPTool(c, nil, "hello", []byte(`{}`), t.TempDir())
	if callErr == nil || callErr.Message != "plugin disabled: hello" {
		t.Fatalf("mcp: %+v", callErr)
	}
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Fatal("forbidden plugin ran")
	}
	if _, callErr := runPluginsTool(c, nil, []byte(`{"action":"allow","name":"hello"}`)); callErr != nil {
		t.Fatal(callErr)
	}
	res = executeTask(c, nil, &Task{Action: "routine", Routine: "hello"}, t.TempDir())
	if res.Status != "ok" {
		t.Fatalf("allowed: %+v", res)
	}
	if string(mustRead(t, counter)) != "x" {
		t.Fatalf("counter %q", mustRead(t, counter))
	}
}

func TestRedownloadReplacesMatchingPlugin(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	body := []byte("#!/bin/sh\nprintf fresh\n")
	dir := c.BaseFolder + "/plugins/"
	f.files[dir+"hello"] = body
	f.files[dir+"hello.sha256"] = []byte(sha256sum(body))
	if err := processPlugins(c, dc); err != nil {
		t.Fatal(err)
	}
	bin := dir + "hello"
	f.mu.Lock()
	before := f.gets[bin]
	f.mu.Unlock()
	if err := processPlugins(c, dc); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	same := f.gets[bin]
	f.mu.Unlock()
	if same != before {
		t.Fatalf("unchanged plugin was downloaded again: %d -> %d", before, same)
	}
	local := filepath.Join(c.WorkDir, "plugins", "hello")
	if err := os.WriteFile(local, body, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, callErr := runPluginsTool(c, dc, []byte(`{"action":"redownload","name":"hello"}`)); callErr != nil {
		t.Fatal(callErr)
	}
	f.mu.Lock()
	after := f.gets[bin]
	f.mu.Unlock()
	if after <= same {
		t.Fatalf("redownload did not fetch the binary: %d -> %d", same, after)
	}
	got := mustRead(t, local)
	if string(got) != string(body) {
		t.Fatalf("local %q", got)
	}
	if err := os.WriteFile(local, []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := redownloadPlugin(c, dc, "hello"); err != nil {
		t.Fatal(err)
	}
	if string(mustRead(t, local)) != string(body) {
		t.Fatalf("tampered file stayed: %q", mustRead(t, local))
	}
}

func TestServiceRestartsThenStops(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	name := "watch"
	script := "#!/bin/sh\necho $$ > \"$GOAGENT_WORKDIR/services/$GOAGENT_SERVICE.pid\"\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"name":"watch","kind":"service","description":"тестовая служба"}`)
	if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", name+".plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tool := range mcpTools(c) {
		if tool.Name == name {
			t.Fatal("service is listed as a tool")
		}
	}
	_, callErr := runMCPTool(c, dc, name, []byte(`{}`), t.TempDir())
	if callErr == nil || callErr.Message != "plugin is a service: watch" {
		t.Fatalf("call: %+v", callErr)
	}
	if _, callErr := runPluginsTool(c, dc, []byte(`{"action":"start","name":"watch"}`)); callErr != nil {
		t.Fatal(callErr)
	}
	pidPath := filepath.Join(c.WorkDir, "services", name+".pid")
	first := pidOf(t, string(waitFile(t, pidPath)))
	if err := syscall.Kill(first, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var second int
	for i := 0; i < 50; i++ {
		s.reconcile()
		b, err := os.ReadFile(pidPath)
		if err == nil {
			second = pidOf(t, string(b))
			if second != first && syscall.Kill(second, 0) == nil {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if second == first || syscall.Kill(second, 0) != nil {
		t.Fatalf("service did not restart, pid %d", second)
	}
	if _, callErr := runPluginsTool(c, dc, []byte(`{"action":"stop","name":"watch"}`)); callErr != nil {
		t.Fatal(callErr)
	}
	if syscall.Kill(second, 0) == nil {
		t.Fatal("service still running")
	}
}

func TestMCPHTTPOffUntilStart(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	if s.running(serviceMCP) {
		t.Fatal("mcp is on by default")
	}
	if !s.running(serviceWeb) {
		t.Fatal("web is off by default")
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if !bytes.Contains(html, []byte("Перескачать")) || !bytes.Contains(html, []byte("Запретить")) || !bytes.Contains(html, []byte(`className = "bar"`)) || !bytes.Contains(html, []byte("goagent>")) || !bytes.Contains(html, []byte("сейчас разрешён")) || !bytes.Contains(html, []byte("сейчас выключен")) || !bytes.Contains(html, []byte("Пауза")) || !bytes.Contains(html, []byte("Продолжить")) || !bytes.Contains(html, []byte("Заново")) || !bytes.Contains(html, []byte("В Finder")) || !bytes.Contains(html, []byte(`"card " + (hb ? "hb" : (up ? "up" : "down"))`)) || !bytes.Contains(html, []byte("на диск")) || !bytes.Contains(html, []byte("кодирование")) || !bytes.Contains(html, []byte("цепочка")) || !bytes.Contains(html, []byte("Повторить")) || !bytes.Contains(html, []byte(`data-tab="notes"`)) || !bytes.Contains(html, []byte("уведомления")) || !bytes.Contains(html, []byte("Второй способ доступа")) || !bytes.Contains(html, []byte(`id="allow-ask"`)) || !bytes.Contains(html, []byte("Оставить как есть")) || !bytes.Contains(html, []byte("/api/allowlist")) {
		t.Fatal("page has no plugin controls")
	}
	res, err := http.Post("http://"+s.webAddr+"/api/plugins", "application/json", bytes.NewReader([]byte(`{"action":"start","name":"mcp"}`)))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("start mcp: %s", res.Status)
	}
	deadline := time.Now().Add(time.Second)
	for !s.running(serviceMCP) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !s.running(serviceMCP) {
		t.Fatal("mcp did not start")
	}
	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	got := postMCP(t, s.mcpAddr, initBody)
	if !bytes.Contains(got, []byte(`"protocolVersion": "2025-11-25"`)) {
		t.Fatalf("initialize: %s", got)
	}
	listed := postMCP(t, s.mcpAddr, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	if !bytes.Contains(listed, []byte("server not initialized")) {
		t.Fatalf("tools/list before initialized: %s", listed)
	}
	note, err := http.Post("http://"+s.mcpAddr+"/mcp", "application/json", bytes.NewReader([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	if err != nil {
		t.Fatal(err)
	}
	note.Body.Close()
	if note.StatusCode != http.StatusAccepted {
		t.Fatalf("initialized: %s", note.Status)
	}
	listed = postMCP(t, s.mcpAddr, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`))
	if !bytes.Contains(listed, []byte(`"name": "plugins"`)) {
		t.Fatalf("tools/list: %s", listed)
	}
	caps, err := http.Get("http://" + s.webAddr + "/api/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	defer caps.Body.Close()
	var payload map[string]any
	if json.NewDecoder(caps.Body).Decode(&payload) != nil || payload["tools"] == nil {
		t.Fatal("capabilities")
	}
}

func TestLoopbackFallback(t *testing.T) {
	c := &Config{WebAddr: "0.0.0.0:8755", MCPAddr: "192.168.1.2:1"}
	if c.webListen() != "127.0.0.1:8755" || c.mcpListen() != "127.0.0.1:8756" {
		t.Fatalf("web %s mcp %s", c.webListen(), c.mcpListen())
	}
}

func TestRevealPrefersFinalFile(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(local, []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local+".part", []byte("part"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := stubReveal(t)
	noteTransfer("reveal-final", "download", local, "disk:/agent/out/clip.mp4", "completed", "100%", 4, 4)
	t.Cleanup(func() {
		transferMu.Lock()
		delete(transfers, "reveal-final")
		transferMu.Unlock()
	})
	path, err := revealTransfer(nil, "reveal-final")
	if err != nil || path != local || len(got()) != 1 || got()[0] != local {
		t.Fatalf("path %s err %v calls %v", path, err, got())
	}
}

func TestRevealOpensPartialWhileDownloading(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "clip.mp4")
	part := filepath.Join(dir, "inside.part")
	if err := os.WriteFile(part, []byte("part"), 0o644); err != nil {
		t.Fatal(err)
	}
	remote := "disk:/agent/out/clip.mp4"
	downloadParts.Store(partialKey(local, remote), part)
	t.Cleanup(func() { downloadParts.Delete(partialKey(local, remote)) })
	got := stubReveal(t)
	noteTransfer("reveal-part", "download", local, remote, "working", "1%", 4, 100)
	t.Cleanup(func() {
		transferMu.Lock()
		delete(transfers, "reveal-part")
		transferMu.Unlock()
	})
	path, err := revealTransfer(nil, "reveal-part")
	if err != nil || path != part {
		t.Fatalf("path %s err %v", path, err)
	}
	if len(got()) != 1 || got()[0] != part {
		t.Fatalf("calls %v", got())
	}
}

func TestRevealArgsSelectFileOnMac(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip()
	}
	args := revealArgs("/tmp/a.bin", false)
	if len(args) != 3 || args[0] != "open" || args[1] != "-R" || args[2] != "/tmp/a.bin" {
		t.Fatalf("%v", args)
	}
	dirArgs := revealArgs("/tmp", true)
	if len(dirArgs) != 2 || dirArgs[0] != "open" || dirArgs[1] != "/tmp" {
		t.Fatalf("%v", dirArgs)
	}
}

func TestRevealUnknownTransfer(t *testing.T) {
	if _, err := revealTransfer(nil, "missing-transfer"); err == nil || !strings.Contains(err.Error(), "unknown transfer") {
		t.Fatal(err)
	}
}

func stubReveal(t *testing.T) func() []string {
	t.Helper()
	var got []string
	prev := revealRunner
	revealRunner = func(path string) error {
		got = append(got, path)
		return nil
	}
	t.Cleanup(func() { revealRunner = prev })
	return func() []string { return append([]string(nil), got...) }
}

func TestNotificationFinderUsesStoredPath(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	file := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(file, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`[{"id":"n1","text":"список скачан","level":"ok","widget":"finder","path":"` + file + `"}]`)
	if err := os.WriteFile(filepath.Join(c.WorkDir, "notifications.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got := stubReveal(t)
	res, err := http.Post("http://"+s.webAddr+"/api/notifications", "application/json", bytes.NewReader([]byte(`{"action":"finder","id":"n1"}`)))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(file)) {
		t.Fatalf("%s %s", res.Status, body)
	}
	if len(got()) != 1 || got()[0] != file {
		t.Fatalf("revealed %v", got())
	}
	other, err := http.Post("http://"+s.webAddr+"/api/notifications", "application/json", bytes.NewReader([]byte(`{"action":"finder","id":"missing"}`)))
	if err != nil {
		t.Fatal(err)
	}
	other.Body.Close()
	if other.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing %s", other.Status)
	}
	page, err := http.Get("http://" + s.webAddr + "/api/notifications")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	listed, _ := io.ReadAll(page.Body)
	if !bytes.Contains(listed, []byte(`"widget":"finder"`)) && !bytes.Contains(listed, []byte(`"widget": "finder"`)) {
		t.Fatalf("list %s", listed)
	}
}

func TestSectionTabsSitOnTheLeft(t *testing.T) {
	navStart := strings.Index(webPageHTML, `<nav class="tabs">`)
	navEnd := strings.Index(webPageHTML, "</nav>")
	mainAt := strings.Index(webPageHTML, "<main>")
	if navStart < 0 || navEnd < navStart || mainAt < navEnd {
		t.Fatal("section buttons are not a rail before the page")
	}
	nav := webPageHTML[navStart:navEnd]
	want := []string{
		`data-tab="xf"`,
		`data-tab="notes"`,
		`data-tab="run"`,
		`data-tab="services"`,
		`data-tab="routines"`,
		`data-tab="digest"`,
		`data-tab="ask"`,
	}
	pos := 0
	for _, tab := range want {
		i := strings.Index(nav[pos:], tab)
		if i < 0 {
			t.Fatalf("order missing %s", tab)
		}
		pos += i + len(tab)
	}
	if !strings.Contains(webPageHTML, `.frame { display: flex;`) || !strings.Contains(webPageHTML, `.tabs {
    display: flex; flex-direction: column;`) {
		t.Fatal("tabs are not a left column")
	}
}

func TestNotesAgeFilterDoesNotDelete(t *testing.T) {
	for _, part := range []string{
		`id="notes-1h"`,
		`title="за час"`,
		`title="за день"`,
		`title="за неделю"`,
		`id="notes-all"`,
		`setNotesAge("1h")`,
		`setNotesAge("1d")`,
		`setNotesAge("1w")`,
		"function noteVisible",
		"notesAge = notesAge === age ? \"\" : age",
		"return Date.now() - t <= win",
		"Number.isNaN(t)) return true",
	} {
		if !strings.Contains(webPageHTML, part) {
			t.Fatalf("notes filter missing %s", part)
		}
	}
	if strings.Contains(webPageHTML, `clearNotes("1h"`) || strings.Contains(webPageHTML, `body.older`) {
		t.Fatal("age buttons still delete")
	}
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	now := time.Now()
	seed := func() {
		t.Helper()
		notes := []storedNote{
			{ID: "fresh", At: now.Add(-10 * time.Minute).Format(time.RFC3339), Text: "свежее", Level: "info"},
			{ID: "hour", At: now.Add(-2 * time.Hour).Format(time.RFC3339), Text: "два часа", Level: "info"},
			{ID: "day", At: now.Add(-26 * time.Hour).Format(time.RFC3339), Text: "сутки", Level: "info"},
			{ID: "week", At: now.Add(-8 * 24 * time.Hour).Format(time.RFC3339), Text: "неделя", Level: "info"},
			{ID: "bare", Text: "без времени", Level: "info"},
		}
		raw, err := json.MarshalIndent(notes, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(c.WorkDir, "state", "notifications.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ids := func() []string {
		t.Helper()
		var got []string
		for _, n := range readNotifications(c) {
			got = append(got, n.ID)
		}
		return got
	}
	post := func(body string) (int, string) {
		t.Helper()
		res, err := http.Post("http://"+s.webAddr+"/api/notifications", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	seed()
	if code, raw := post(`{"action":"clear","older":"1h"}`); code == http.StatusOK || !strings.Contains(raw, "older is not used") {
		t.Fatalf("age clear %d %s", code, raw)
	}
	if strings.Join(ids(), ",") != "fresh,hour,day,week,bare" {
		t.Fatalf("filter must not delete %#v", ids())
	}
	if code, raw := post(`{"action":"clear","id":"fresh"}`); code == http.StatusOK || !strings.Contains(raw, "id is not used") {
		t.Fatalf("clear with id %d %s", code, raw)
	}
	if strings.Join(ids(), ",") != "fresh,hour,day,week,bare" {
		t.Fatalf("id must not clear %#v", ids())
	}
	if code, raw := post(`{"action":"clear"}`); code != http.StatusOK {
		t.Fatalf("all %d %s", code, raw)
	}
	if len(ids()) != 0 {
		t.Fatalf("clear all %#v", ids())
	}
}

func TestDigestSettingsKeepOtherConfig(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\n  \"token\": \"secret\",\n  \"extra\": true,\n  \"digest_hours\": 2\n}\n")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	res, err := http.Post("http://"+s.webAddr+"/api/digest", "application/json", strings.NewReader(`{"at":"9:00","hours":0,"dirs":["~/Films","  "]}`))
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
	if strings.Contains(text, "digest_hours") || !strings.Contains(text, `"digest_at": "09:00"`) || !strings.Contains(text, `~/Films`) {
		t.Fatalf("digest fields: %s", text)
	}
	at, hours, dirs := digestSnapshot(c)
	home, _ := os.UserHomeDir()
	if at != "09:00" || hours != 0 || len(dirs) != 1 || dirs[0] != filepath.Join(home, "Films") {
		t.Fatalf("memory %s %d %v", at, hours, dirs)
	}
	bad, err := http.Post("http://"+s.webAddr+"/api/digest", "application/json", strings.NewReader(`{"at":"25:99","hours":4,"dirs":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad clock %s", bad.Status)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != text {
		t.Fatal("bad clock rewrote config")
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{"digest-dirs", "digest-at", "digest-hours", "id=\"reveal-config\"", "id=\"reveal-mcp\""} {
		if !bytes.Contains(html, []byte(part)) {
			t.Fatalf("page missing %s", part)
		}
	}
}

func TestRevealConfigAndMCP(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	cfg := filepath.Join(c.WorkDir, "config", "config.json")
	mcp := bridgePath(c)
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = cfg
	got := stubReveal(t)
	res, err := http.Post("http://"+s.webAddr+"/api/config", "application/json", strings.NewReader(`{"name":"config"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(got()) != 1 || got()[0] != cfg {
		t.Fatalf("config %s %v", res.Status, got())
	}
	missing, err := http.Post("http://"+s.webAddr+"/api/config", "application/json", strings.NewReader(`{"name":"mcp"}`))
	if err != nil {
		t.Fatal(err)
	}
	missing.Body.Close()
	if missing.StatusCode != http.StatusBadRequest || len(got()) != 1 {
		t.Fatalf("missing mcp %s %v", missing.Status, got())
	}
	if err := os.WriteFile(mcp, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ok, err := http.Post("http://"+s.webAddr+"/api/config", "application/json", strings.NewReader(`{"name":"mcp"}`))
	if err != nil {
		t.Fatal(err)
	}
	ok.Body.Close()
	if ok.StatusCode != http.StatusOK || len(got()) != 2 || got()[1] != mcp {
		t.Fatalf("mcp %s %v", ok.Status, got())
	}
}

func postMCP(t *testing.T, addr string, body []byte) []byte {
	t.Helper()
	res, err := http.Post("http://"+addr+"/mcp", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %s body %s", res.Status, got)
	}
	return got
}

func TestStopRenderWatchKeepsToken(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"secret\",\n  \"render_watch\": true\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	c.RenderWatch = true
	before := pluginNamed(t, s.webAddr, serviceRender)
	if !before.Enabled || !before.Fixed {
		t.Fatalf("%+v", before)
	}
	res, err := http.Post("http://"+s.webAddr+"/api/plugins", "application/json", strings.NewReader(`{"action":"stop","name":"render"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s", res.Status)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, `"token": "secret"`) || !strings.Contains(text, `"render_watch": false`) {
		t.Fatalf("%s", text)
	}
	if _, _, _, watch := renderSnapshot(c); watch {
		t.Fatal("watch stayed on")
	}
	if pluginNamed(t, s.webAddr, serviceRender).Enabled {
		t.Fatal("service stayed on")
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	if !strings.Contains(string(html), "Выключить") || !strings.Contains(string(html), "p.fixed") || strings.Contains(string(html), "render-watch") {
		t.Fatal("render is not one service")
	}
}

func TestAskTabShowsCapabilityCards(t *testing.T) {
	for _, part := range []string{
		`id="ask-list"`, `id="cap-info"`, `id="cap-info-json"`, `function renderCaps`,
		`function schemaFields`, `function showCapInfo`, `textContent = "инфо"`,
		`JSON.stringify(item, null, 2)`, `schemaFields(t.inputSchema)`,
	} {
		if !strings.Contains(webPageHTML, part) {
			t.Fatalf("page missing %s", part)
		}
	}
	if strings.Contains(webPageHTML, `textContent = JSON.stringify(data, null, 2)`) || strings.Contains(webPageHTML, `id="out"`) {
		t.Fatal("ask tab still dumps the raw MCP body")
	}
}

func TestEncodeNotificationStartsChain(t *testing.T) {
	for _, part := range []string{`запустить кодирование`, `id="encode-dialog"`, `id="encode-preset"`, `id="encode-remote"`, `action:"encode"`, `openEncode(n)`, `fillEncodePresets([], "")`, `function encodeFileLine`, `encodeFileLine(n.files)`, `#encode-files`, `white-space: nowrap`} {
		if !strings.Contains(webPageHTML, part) {
			t.Fatalf("page missing %s", part)
		}
	}
	if strings.Contains(webPageHTML, `names.join(", ")`) {
		t.Fatal("encode dialog lists every file name")
	}
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	dir := t.TempDir()
	path := filepath.Join(dir, "ep.mov")
	if err := os.WriteFile(path, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.RenderWatch = true
	c.RenderDir = dir
	c.RenderPreset = "Fast 1080p30"
	c.RenderUpload = "disk:/agent/out"
	st := &State{RenderSeen: map[string]string{}, RenderWasOn: true, RenderJobs: map[string]string{"j1": "Rendering"}}
	prev := renderingProbe
	renderingProbe = func() resolveRender {
		return resolveRender{Known: true, Jobs: []resolveJob{{ID: "j1", Status: "Complete", Dir: dir, File: "ep.mov"}}}
	}
	t.Cleanup(func() { renderingProbe = prev })
	runRenderWatch(c, st, filepath.Join(c.WorkDir, "state.json"), false)
	if len(listChains(c)) != 0 {
		t.Fatal("finish started a chain")
	}
	notes := readNotifications(c)
	if len(notes) != 1 || notes[0].Widget != "encode" || len(notes[0].Files) != 1 {
		t.Fatalf("%+v", notes)
	}
	empty, err := http.Post("http://"+s.webAddr+"/api/notifications", "application/json", strings.NewReader(`{"action":"encode","id":"`+notes[0].ID+`","preset":"","remote":""}`))
	if err != nil {
		t.Fatal(err)
	}
	emptyBody, _ := io.ReadAll(empty.Body)
	empty.Body.Close()
	if empty.StatusCode == http.StatusOK || !bytes.Contains(emptyBody, []byte("нужен пресет или папка на Диске")) {
		t.Fatalf("empty %s %s", empty.Status, emptyBody)
	}
	res, err := http.Post("http://"+s.webAddr+"/api/notifications", "application/json", strings.NewReader(`{"action":"encode","id":"`+notes[0].ID+`","preset":"Fast 1080p30","remote":"disk:/agent/out"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s", res.Status, body)
	}
	var started struct {
		Chain string `json:"chain"`
	}
	if json.Unmarshal(body, &started) != nil || started.Chain == "" {
		t.Fatalf("%s", body)
	}
	job := mustChain(t, c, started.Chain)
	if len(job.Steps) != 2 || job.Steps[0].Preset != "Fast 1080p30" || job.Steps[0].Input != path || job.Steps[1].Remote != "disk:/agent/out" {
		t.Fatalf("%+v", job.Steps)
	}
	waitChainStatus(t, job.ID, "failed")
}

func pluginNamed(t *testing.T, addr, name string) pluginView {
	t.Helper()
	res, err := http.Get("http://" + addr + "/api/plugins")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		Plugins []pluginView `json:"plugins"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	var found pluginView
	n := 0
	for _, p := range body.Plugins {
		if p.Name == name {
			found = p
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%s count %d", name, n)
	}
	return found
}

func TestChooseDialogFillsPath(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	prev := chooseRunner
	chooseRunner = func(kind string) (string, error) {
		if kind == "folder" {
			return "/Volumes/RENDER/UI_OUT", nil
		}
		return "", errChooseCanceled
	}
	t.Cleanup(func() { chooseRunner = prev })
	res, err := http.Post("http://"+s.webAddr+"/api/choose", "application/json", strings.NewReader(`{"kind":"folder"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "/Volumes/RENDER/UI_OUT") {
		t.Fatalf("%s %s", res.Status, body)
	}
	cancel, err := http.Post("http://"+s.webAddr+"/api/choose", "application/json", strings.NewReader(`{"kind":"file"}`))
	if err != nil {
		t.Fatal(err)
	}
	cancel.Body.Close()
	if cancel.StatusCode != http.StatusNoContent {
		t.Fatalf("cancel %s", cancel.Status)
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{`data-pick="file"`, `data-pick="folder"`, `data-for="render-dir"`, `data-for="digest-dirs"`} {
		if !strings.Contains(string(html), part) {
			t.Fatalf("page missing %s", part)
		}
	}
}

func TestDismissDropsFinishedHistory(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	dir := filepath.Join(c.WorkDir, "state", "chains")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\n  \"id\": \"old-chain\",\n  \"description\": \"старая\",\n  \"status\": \"completed\",\n  \"steps\": [{\"action\": \"handbrake\", \"status\": \"completed\", \"output\": \"/Volumes/RENDER/ep.hb.mp4\"}]\n}\n")
	if err := os.WriteFile(filepath.Join(dir, "old-chain.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	chainMu.Lock()
	chains["live-chain"] = &liveChain{job: chainJob{ID: "live-chain", Status: "working"}, c: c, gen: 1}
	chainMu.Unlock()
	// Ранние тесты оставляют карточки в общей карте. Сверх лимита новая
	// завершённая сразу вытесняется, и её уже нечего убрать.
	transferMu.Lock()
	if len(transfers) > 30 {
		for id, v := range transfers {
			if taskTerminal(v.Status) {
				delete(transfers, id)
			}
		}
	}
	transferMu.Unlock()
	noteTransfer("old-up", "upload", "/films/ep.mp4", "disk:/agent/out/ep.mp4", "completed", "100%", 1, 1)
	noteTransfer("live-up", "upload", "/films/now.mp4", "disk:/agent/out/now.mp4", "working", "10%", 1, 10)
	t.Cleanup(func() {
		chainMu.Lock()
		delete(chains, "old-chain")
		delete(chains, "live-chain")
		chainMu.Unlock()
		transferMu.Lock()
		delete(transfers, "old-up")
		delete(transfers, "live-up")
		transferMu.Unlock()
	})
	post := func(id string) int {
		t.Helper()
		res, err := http.Post("http://"+s.webAddr+"/api/transfers", "application/json", strings.NewReader(`{"action":"dismiss","id":"`+id+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if post("old-chain") != http.StatusOK {
		t.Fatal("finished chain stayed")
	}
	if _, err := os.Stat(filepath.Join(dir, "old-chain.json")); !os.IsNotExist(err) {
		t.Fatal("history file stayed")
	}
	for _, job := range listChains(c) {
		if job.ID == "old-chain" {
			t.Fatal("chain came back")
		}
	}
	if post("live-chain") == http.StatusOK {
		t.Fatal("running chain was dismissed")
	}
	if _, ok := chainSnapshot("live-chain"); !ok {
		t.Fatal("running chain disappeared")
	}
	if post("old-up") != http.StatusOK || post("live-up") == http.StatusOK {
		t.Fatal("transfer dismiss")
	}
	seen := false
	for _, row := range listTransfers() {
		if row.ID == "old-up" {
			t.Fatal("finished transfer stayed")
		}
		if row.ID == "live-up" && row.Status == "working" {
			seen = true
		}
	}
	if !seen {
		t.Fatal("running transfer disappeared")
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	if !strings.Contains(string(html), "убрать из истории") {
		t.Fatal("dismiss control missing")
	}
}

func TestYandexTokenSettings(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\n  \"token\": \"secret\",\n  \"extra\": true\n}\n")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	bad, err := http.Post("http://"+s.webAddr+"/api/yandex", "application/json", strings.NewReader(`{"token":"  "}`))
	if err != nil {
		t.Fatal(err)
	}
	badBody, _ := io.ReadAll(bad.Body)
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty token %s %s", bad.Status, badBody)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(raw) {
		t.Fatalf("empty token rewrote config: %s", got)
	}
	res, err := http.Post("http://"+s.webAddr+"/api/yandex", "application/json", strings.NewReader(`{"token":"new-token","client_id":"app123456"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s", res.Status, body)
	}
	only, err := http.Post("http://"+s.webAddr+"/api/yandex", "application/json", strings.NewReader(`{"token":"newer"}`))
	if err != nil {
		t.Fatal(err)
	}
	only.Body.Close()
	if only.StatusCode != http.StatusOK {
		t.Fatalf("token only %s", only.Status)
	}
	text := string(mustRead(t, path))
	if !strings.Contains(text, `"token": "newer"`) || !strings.Contains(text, `"extra": true`) || !strings.Contains(text, `"oauth_client_id": "app123456"`) {
		t.Fatalf("config %s", text)
	}
	if c.Token != "newer" || dc.Token != "newer" || c.OAuthClientID != "app123456" {
		t.Fatalf("memory token=%s disk=%s id=%s", c.Token, dc.Token, c.OAuthClientID)
	}
	kept := text
	badID, err := http.Post("http://"+s.webAddr+"/api/yandex", "application/json", strings.NewReader(`{"client_id":"bad id"}`))
	if err != nil {
		t.Fatal(err)
	}
	badID.Body.Close()
	if badID.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad id %s", badID.Status)
	}
	if got := string(mustRead(t, path)); got != kept {
		t.Fatalf("bad id rewrote config: %s", got)
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{"disk-token", "disk-get", "disk-client", "response_type=token", "oauth.yandex.ru/verification_code", "oauth.yandex.ru/authorize", "location.hash", "hashchange"} {
		if !bytes.Contains(html, []byte(part)) {
			t.Fatalf("page missing %s", part)
		}
	}
}

func TestPollServicesStopAndStart(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	task := c.TasksDir() + "/job.json"
	f.files[task] = []byte(`{"id":"job","action":"nope"}`)
	req := c.MCPRequests() + "/ping.json"
	f.files[req] = []byte(`{"jsonrpc":"2.0","id":"p","method":"ping"}`)
	body := []byte("plugin-bytes")
	plug := c.BaseFolder + "/plugins/"
	f.files[plug+"ok.sha256"] = []byte(sha256sum(body))
	f.files[plug+"ok"] = body

	stop := func(name string) {
		t.Helper()
		if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[name] = false }); err != nil {
			t.Fatal(err)
		}
	}
	start := func(name string) {
		t.Helper()
		if err := withSwitches(c, func(sw *pluginSwitches) {
			delete(sw.Off, name)
			sw.On[name] = true
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{serviceTasks, serviceSlow, serviceUpdate} {
		if !serviceWanted(c, name) {
			t.Fatalf("%s default off", name)
		}
		stop(name)
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[c.ResultsDir()+"/job.result.json"]; ok {
		t.Fatal("task ran while tasks is off")
	}
	if _, ok := f.files[task]; !ok {
		t.Fatal("task file removed while tasks is off")
	}
	if _, ok := f.files[req]; !ok {
		t.Fatal("mcp request removed while slow is off")
	}
	if _, ok := f.files[c.MCPResponses()+"/ping.json"]; ok {
		t.Fatal("slow mcp answered while off")
	}
	if _, err := os.Stat(filepath.Join(c.WorkDir, "plugins", "ok")); !os.IsNotExist(err) {
		t.Fatalf("plugin installed while update is off: %v", err)
	}
	if _, ok := f.files[c.ResultsDir()+"/_status.json"]; ok {
		t.Fatal("status written while slow and tasks are off")
	}

	start(serviceTasks)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[c.ResultsDir()+"/job.result.json"]; !ok {
		t.Fatal("task did not run after start")
	}
	if _, ok := f.files[req]; !ok {
		t.Fatal("slow mcp ran while off")
	}
	if _, err := os.Stat(filepath.Join(c.WorkDir, "plugins", "ok")); !os.IsNotExist(err) {
		t.Fatalf("update ran while off: %v", err)
	}
	var hb Heartbeat
	if err := json.Unmarshal(f.files[c.ResultsDir()+"/_status.json"], &hb); err != nil {
		t.Fatal(err)
	}
	if !hb.Tasks || hb.Slow || hb.Update {
		t.Fatalf("status after tasks %+v", hb)
	}

	start(serviceSlow)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[req]; ok {
		t.Fatal("mcp request stayed after slow start")
	}
	if _, err := os.Stat(filepath.Join(c.WorkDir, "plugins", "ok")); !os.IsNotExist(err) {
		t.Fatalf("update ran while off: %v", err)
	}

	start(serviceUpdate)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(c.WorkDir, "plugins", "ok"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("plugin %v %q", err, got)
	}
}

func TestStatusWrittenWhenOnlySlow(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	for _, name := range []string{serviceSlow, serviceTasks} {
		if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[name] = false }); err != nil {
			t.Fatal(err)
		}
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[c.ResultsDir()+"/_status.json"]; ok {
		t.Fatal("status written while slow and tasks are off")
	}
	if err := withSwitches(c, func(sw *pluginSwitches) {
		delete(sw.Off, serviceSlow)
		sw.On[serviceSlow] = true
	}); err != nil {
		t.Fatal(err)
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	var hb Heartbeat
	if err := json.Unmarshal(f.files[c.ResultsDir()+"/_status.json"], &hb); err != nil {
		t.Fatal(err)
	}
	if !hb.Slow || hb.Tasks || hb.LastSeen == "" {
		t.Fatalf("status with only slow %+v", hb)
	}
}

func TestPollServicesListed(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), MachineID: "mac", BaseFolder: "disk:/agent"}
	got := map[string]pluginView{}
	for _, p := range describePlugins(c) {
		got[p.Name] = p
	}
	for _, name := range []string{serviceSlow, serviceTasks, serviceUpdate} {
		p, ok := got[name]
		if !ok || !p.Builtin || p.Kind != "service" || !p.Enabled || !p.Running || !p.Allowed {
			t.Fatalf("%s %+v", name, p)
		}
	}
	if got[serviceMCP].Description != "MCP. Первый способ доступа." {
		t.Fatalf("mcp %q", got[serviceMCP].Description)
	}
	if got[serviceSSH].Description != "Обратный SSH к тому же MCP. Второй способ, если прямой MCP недоступен." || strings.Contains(got[serviceSSH].Description, "вначале") {
		t.Fatalf("ssh %q", got[serviceSSH].Description)
	}
	if got[serviceSlow].Description != "Файловый MCP через Яндекс Диск. Третий способ, если MCP и обратный SSH недоступны." {
		t.Fatalf("slow %q", got[serviceSlow].Description)
	}
	if got[serviceTasks].Description != "Задания tasks/ и отчёты results/. Четвёртый способ, если MCP недоступен." {
		t.Fatalf("tasks %q", got[serviceTasks].Description)
	}
	var order []string
	for _, p := range describePlugins(c) {
		order = append(order, p.Name)
	}
	pos := map[string]int{}
	for i, name := range order {
		pos[name] = i
	}
	if !(pos[serviceMCP] < pos[serviceSSH] && pos[serviceSSH] < pos[serviceSlow] && pos[serviceSlow] < pos[serviceTasks]) {
		t.Fatalf("access order %v", order)
	}
}

func TestChainCardSpoilerListsStepResults(t *testing.T) {
	for _, part := range []string{
		`steps.className = "steps"`,
		"function stepLines",
		"function stepName",
		"function stepCard",
		"function transferCard",
		"function chainRank",
		"function transferRank",
		"openChains",
		"s.public_url",
		`return "публикация"`,
		`return "сообщение"`,
		`return "загрузка"`,
		`sum.textContent = "Шаги · " + count`,
		"vol.n > items.length",
		`stat(stats, "ход", pct + "%")`,
		"publicChildren(s.ref, byID)",
		`nest.className = "nest"`,
		"transferCard(byID.get(s.ref), true)",
		`if (s.action === "public-file") return publicStepCard(s, byID);`,
		"function publicStepCard",
		"function chainBytes",
		`s.action !== "public"`,
		"function chainOwns",
		"function publicChildren",
		"function publicGroupCard",
		"chainOwns(refs, t.id)",
		"chainOwns(chainRefs(xfChains), t.id)",
		"if (a.rank !== b.rank) return a.rank - b.rank",
		"waitingText",
		`id="xf-sort"`,
		`id="xf-filter"`,
		`id="xf-pause"`,
		`id="xf-stop"`,
		`id="xf-done"`,
		`id="xf-clear"`,
		"pause-all",
		"stop-all",
		"dismiss-done",
	} {
		if !strings.Contains(webPageHTML, part) {
			t.Fatalf("chain card missing %s", part)
		}
	}
}

func TestTransferBoardBulk(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	chainMu.Lock()
	chains["run-chain"] = &liveChain{job: chainJob{
		ID: "run-chain", Status: "working",
		Steps: []chainStep{{Action: "file", Op: "upload", Status: "working", Ref: "run-up"}},
	}, c: c, gen: 1}
	chains["old-chain"] = &liveChain{job: chainJob{
		ID: "old-chain", Status: "completed",
		Steps: []chainStep{{Action: "file", Op: "upload", Status: "completed", Ref: "old-up", Output: "/films/ep.mp4"}},
	}, c: c, gen: 1}
	chainMu.Unlock()
	transferMu.Lock()
	if len(transfers) > 30 {
		for id, v := range transfers {
			if taskTerminal(v.Status) {
				delete(transfers, id)
			}
		}
	}
	transferMu.Unlock()
	noteTransfer("run-up", "upload", "/films/now.mp4", "disk:/agent/out/now.mp4", "working", "10%", 1, 10)
	noteTransfer("solo-live", "upload", "/films/solo.mp4", "disk:/agent/out/solo.mp4", "working", "ждёт очередь", 0, 0)
	noteTransfer("old-up", "upload", "/films/ep.mp4", "disk:/agent/out/ep.mp4", "completed", "100%", 1, 1)
	noteTransfer("solo-done", "download", "/films/z.mp4", "disk:/agent/out/z.mp4", "completed", "100%", 1, 1)
	t.Cleanup(func() {
		chainMu.Lock()
		delete(chains, "run-chain")
		delete(chains, "old-chain")
		chainMu.Unlock()
		transferMu.Lock()
		delete(transfers, "run-up")
		delete(transfers, "solo-live")
		delete(transfers, "old-up")
		delete(transfers, "solo-done")
		transferMu.Unlock()
	})
	post := func(body string) (int, string) {
		t.Helper()
		res, err := http.Post("http://"+s.webAddr+"/api/transfers", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	if code, raw := post(`{"action":"pause-all","id":"run-chain"}`); code == http.StatusOK || !strings.Contains(raw, "id is not used") {
		t.Fatalf("pause-all with id %d %s", code, raw)
	}
	if code, raw := post(`{"action":"pause-all"}`); code != http.StatusOK {
		t.Fatalf("pause-all %d %s", code, raw)
	}
	job, ok := chainSnapshot("run-chain")
	if !ok || job.Status != "paused" {
		t.Fatalf("running chain %+v %v", job, ok)
	}
	old, ok := chainSnapshot("old-chain")
	if !ok || old.Status != "completed" {
		t.Fatalf("finished chain %+v %v", old, ok)
	}
	seen := map[string]string{}
	for _, row := range listTransfers() {
		seen[row.ID] = row.Status
	}
	if seen["run-up"] != "working" || seen["solo-live"] != "working" || seen["old-up"] != "completed" || seen["solo-done"] != "completed" {
		t.Fatalf("after pause %#v", seen)
	}
	if code, raw := post(`{"action":"dismiss-done"}`); code != http.StatusOK {
		t.Fatalf("dismiss-done %d %s", code, raw)
	}
	if _, ok := chainSnapshot("old-chain"); ok {
		t.Fatal("finished chain stayed")
	}
	if _, ok := chainSnapshot("run-chain"); !ok {
		t.Fatal("paused chain was removed")
	}
	seen = map[string]string{}
	for _, row := range listTransfers() {
		seen[row.ID] = row.Status
	}
	if _, ok := seen["old-up"]; ok {
		t.Fatal("finished chain step stayed as its own transfer")
	}
	if _, ok := seen["solo-done"]; ok {
		t.Fatal("finished transfer stayed")
	}
	if seen["run-up"] != "working" || seen["solo-live"] != "working" {
		t.Fatalf("live transfers %#v", seen)
	}
	if code, raw := post(`{"action":"clear"}`); code != http.StatusOK {
		t.Fatalf("clear %d %s", code, raw)
	}
	if _, ok := chainSnapshot("run-chain"); ok {
		t.Fatal("queue still has the chain")
	}
	for _, row := range listTransfers() {
		if row.ID == "run-up" || row.ID == "solo-live" || row.ID == "old-up" || row.ID == "solo-done" {
			t.Fatalf("queue still has %s %s", row.ID, row.Status)
		}
	}
}

func TestTransferDoneNotifies(t *testing.T) {
	if !strings.Contains(webPageHTML, "function publicSourceLink") || !strings.Contains(webPageHTML, ".card a.src") || !strings.Contains(webPageHTML, "a.href = remote") {
		t.Fatal("public url is not a link on the download card")
	}
	c := &Config{WorkDir: t.TempDir()}
	prev := sup
	sup = &supervisor{c: c}
	ids := []string{"note-down", "note-up", "note-hb", "note-fail"}
	t.Cleanup(func() {
		sup = prev
		transferMu.Lock()
		for _, id := range ids {
			delete(transfers, id)
		}
		transferMu.Unlock()
	})
	local := filepath.Join(c.WorkDir, "clip.mp4")
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := "https://disk.yandex.ru/d/abc"
	noteTransfer("note-down", "download", local, link, "working", "1%", 1, 10)
	if notes := readNotifications(c); len(notes) != 0 {
		t.Fatalf("early %#v", notes)
	}
	noteTransfer("note-down", "download", local, link, "completed", "100%", 10, 10)
	notes := readNotifications(c)
	if len(notes) != 1 || notes[0].Title != "загрузка" || notes[0].Level != "ok" || notes[0].Text != "clip.mp4\n"+link || notes[0].Path != local || notes[0].Widget != "finder" {
		t.Fatalf("%#v", notes)
	}
	noteTransfer("note-down", "download", local, link, "completed", "100%", 10, 10)
	if notes = readNotifications(c); len(notes) != 1 {
		t.Fatalf("twice %#v", notes)
	}
	noteTransfer("note-fail", "download", local, "disk:/x", "failed", "обрыв", 0, 0)
	if notes = readNotifications(c); len(notes) != 1 {
		t.Fatalf("failed %#v", notes)
	}
	noteTransfer("note-up", "upload", local, "disk:/agent/out/clip.mp4", "completed", "100%", 1, 1)
	notes = readNotifications(c)
	if len(notes) != 2 || notes[0].Title != "выгрузка" || !strings.Contains(notes[0].Text, "disk:/agent/out/clip.mp4") || notes[0].Path != local {
		t.Fatalf("%#v", notes)
	}
	noteTransfer("note-hb", "handbrake", local, "", "completed", "100%", 1, 1)
	if notes = readNotifications(c); len(notes) != 2 {
		t.Fatalf("handbrake %#v", notes)
	}
}

func pidOf(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		t.Fatalf("pid %q: %v", s, err)
	}
	return n
}
