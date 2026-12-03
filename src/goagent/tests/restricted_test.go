package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolsSkipRestrictedAndConfig(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	secret := t.TempDir()
	c.Restricted = []string{secret}
	cfg := filepath.Join(c.WorkDir, "config")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte("{\"token\":\"secret-token\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secret, "note.txt"), []byte("hidden-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	visible := filepath.Join(c.WorkDir, "note.txt")
	if err := os.WriteFile(visible, []byte("visible-token\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(c.WorkDir, "link.json")
	if err := os.Symlink(filepath.Join(cfg, "config.json"), link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(cfg, "config.json"), filepath.Join(secret, "note.txt"), link} {
		_, err := runReadTool(c, []byte(`{"path":"`+path+`"}`))
		if err == nil || err.Message != "path is restricted" {
			t.Fatalf("read %s: %v", path, err)
		}
	}
	got, err := runReadTool(c, []byte(`{"path":"`+visible+`"}`))
	if err != nil || !strings.Contains(got["content"].([]any)[0].(map[string]any)["text"].(string), "visible-token") {
		t.Fatalf("visible %v", err)
	}
	found, err := runSearchTool(c, []byte(`{"pattern":"token","onlyin":"`+c.WorkDir+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	text := found["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "visible-token") || strings.Contains(text, "secret-token") {
		t.Fatalf("search %q", text)
	}
	if _, err := runSearchTool(c, []byte(`{"pattern":"token","onlyin":"`+cfg+`"}`)); err == nil || err.Message != "path is restricted" {
		t.Fatalf("search dir %v", err)
	}
	up := executeTask(c, dc, &Task{
		Action: "file", Op: "upload", Local: filepath.Join(cfg, "config.json"), Remote: "disk:/agent/out/config.json",
	}, t.TempDir())
	if up.Status != "error" || up.Error != "path is restricted" {
		t.Fatalf("upload %+v", up)
	}
	c.Allowlist = []string{"head"}
	asked := false
	prev := shellAnswerHook
	shellAnswerHook = func(shellNeed) bool {
		asked = true
		return true
	}
	t.Cleanup(func() { shellAnswerHook = prev })
	sh := executeTask(c, dc, &Task{
		Action: "shell", Command: []string{"head", filepath.Join(cfg, "config.json")},
	}, t.TempDir())
	if sh.Status != "error" || sh.Error != "path is restricted" || asked {
		t.Fatalf("shell %+v asked %v", sh, asked)
	}
}

func TestFolderAllowOpensOnlyListedDirs(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	open := t.TempDir()
	closed := t.TempDir()
	c.FolderAllow = true
	c.AllowDirs = []string{open}
	if err := os.WriteFile(filepath.Join(open, "note.txt"), []byte("open-note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(closed, "note.txt"), []byte("closed-note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(c.WorkDir, "config")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte("{\"token\":\"secret-token\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.AllowDirs = []string{open, c.WorkDir}
	got, err := runReadTool(c, []byte(`{"path":"`+filepath.Join(open, "note.txt")+`"}`))
	if err != nil || !strings.Contains(got["content"].([]any)[0].(map[string]any)["text"].(string), "open-note") {
		t.Fatalf("open %v", err)
	}
	if _, err = runReadTool(c, []byte(`{"path":"`+filepath.Join(closed, "note.txt")+`"}`)); err == nil || !strings.HasPrefix(err.Message, "path is not allowed") || !strings.Contains(err.Message, open) {
		t.Fatalf("closed %v", err)
	}
	if _, err = runReadTool(c, []byte(`{"path":"`+filepath.Join(cfg, "config.json")+`"}`)); err == nil || err.Message != "path is restricted" {
		t.Fatalf("config %v", err)
	}
	out := filepath.Join(closed, "out.txt")
	if err := os.WriteFile(out, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(open, "out.txt")
	if err := os.Symlink(out, link); err != nil {
		t.Fatal(err)
	}
	if _, err = runReadTool(c, []byte(`{"path":"`+link+`"}`)); err == nil || !strings.HasPrefix(err.Message, "path is not allowed") || !strings.Contains(err.Message, open) {
		t.Fatalf("symlink %v", err)
	}
	c.Allowlist = []string{"head", "sh"}
	asked := false
	prev := shellAnswerHook
	shellAnswerHook = func(shellNeed) bool {
		asked = true
		return true
	}
	t.Cleanup(func() { shellAnswerHook = prev })
	bare := executeTask(c, dc, &Task{Action: "shell", Command: []string{"head", filepath.Join(open, "note.txt")}}, t.TempDir())
	if bare.Status != "error" || !strings.HasPrefix(bare.Error, "path is not allowed") || !strings.Contains(bare.Error, open) || asked {
		t.Fatalf("bare cwd %+v asked %v", bare, asked)
	}
	escape := executeTask(c, dc, &Task{
		Action: "shell", Cwd: open, Command: []string{"sh", "-c", "id"},
	}, t.TempDir())
	if escape.Status != "error" || !strings.HasPrefix(escape.Error, "path is not allowed") || !strings.Contains(escape.Error, open) || asked {
		t.Fatalf("escape %+v asked %v", escape, asked)
	}
}

func TestContextAndResourceNameAllowDirs(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	c.Token = "secret-token-value"
	off := buildContext(c)
	if off.FolderAllow || len(off.AllowDirs) != 0 || !strings.Contains(off.Reply, "folder_allow выключен") || strings.Contains(off.Reply, "secret-token-value") {
		t.Fatalf("off %+v %s", off.AllowDirs, off.Reply)
	}
	text, mime, err := resourceBody(c, "goagent://folders")
	if err != nil || mime != "application/json" || !strings.Contains(text, `"folder_allow":false`) || strings.Contains(text, "secret-token-value") {
		t.Fatalf("resource off %s %v", text, err)
	}
	dir := t.TempDir()
	c.FolderAllow = true
	c.AllowDirs = []string{dir}
	on := buildContext(c)
	if !on.FolderAllow || len(on.AllowDirs) != 1 || on.AllowDirs[0] != dir || !strings.Contains(on.Reply, dir) || strings.Contains(on.Reply, "secret-token-value") {
		t.Fatalf("on %+v %s", on.AllowDirs, on.Reply)
	}
	text, _, err = resourceBody(c, "goagent://folders")
	if err != nil || !strings.Contains(text, `"folder_allow":true`) || !strings.Contains(text, dir) {
		t.Fatalf("resource on %s %v", text, err)
	}
}

func TestRestrictedSettingsRoundTrip(t *testing.T) {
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
	res, err := http.Post("http://"+s.webAddr+"/api/restricted", "application/json", strings.NewReader(`{"dirs":["~/Secrets","~/Secrets"]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "~/Secrets") {
		t.Fatalf("%s %s", res.Status, body)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(saved)
	if !strings.Contains(text, `"token": "secret"`) || strings.Count(text, "~/Secrets") != 1 || strings.Contains(text, "folder_allow") {
		t.Fatalf("saved %s", text)
	}
	home, _ := os.UserHomeDir()
	if len(c.Restricted) != 1 || c.Restricted[0] != filepath.Join(home, "Secrets") {
		t.Fatalf("memory %v", c.Restricted)
	}
	wide, err := http.Post("http://"+s.webAddr+"/api/restricted", "application/json", strings.NewReader(`{"dirs":["~"]}`))
	if err != nil {
		t.Fatal(err)
	}
	wide.Body.Close()
	if wide.StatusCode != http.StatusBadRequest {
		t.Fatalf("wide %s", wide.Status)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != text {
		t.Fatal("wide path rewrote config")
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{"restricted-form", "restricted-dirs", "allow-dirs", "folder-allow", "только разрешённые папки", "Закрытые папки", "config с токенами закрыта всегда"} {
		if !strings.Contains(string(html), part) {
			t.Fatalf("page missing %s", part)
		}
	}
}

func TestSpotlightRequiresOnlyInWhenFolderAllow(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	open := t.TempDir()
	outside := t.TempDir()
	c.FolderAllow = true
	c.AllowDirs = []string{open}
	run := func(args string) Result {
		return executeTaskCtx(context.Background(), c, nil, &Task{
			Action: "routine", Routine: "spotlight", Args: []byte(args),
		}, t.TempDir())
	}
	if got := run(`{"query":"kind:movie"}`); got.Error != "onlyin is required" {
		t.Fatalf("empty %q", got.Error)
	}
	if got := run(`{"name":"a","onlyin":"` + outside + `"}`); !strings.HasPrefix(got.Error, "path is not allowed") || !strings.Contains(got.Error, open) {
		t.Fatalf("outside %q", got.Error)
	}
	link := filepath.Join(open, "out")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got := run(`{"query":"a","onlyin":"` + link + `"}`); !strings.HasPrefix(got.Error, "path is not allowed") {
		t.Fatalf("symlink %q", got.Error)
	}
	cfg := filepath.Join(c.WorkDir, "config")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := run(`{"path":"` + filepath.Join(cfg, "config.json") + `"}`); got.Error != "path is restricted" {
		t.Fatalf("config %q", got.Error)
	}
	if got := run(`{"name":"a","onlyin":"` + open + `"}`); got.Error != "routine not installed: spotlight" {
		t.Fatalf("inside %q", got.Error)
	}
	c.FolderAllow = false
	if got := run(`{"query":"kind:movie"}`); got.Error != "routine not installed: spotlight" {
		t.Fatalf("open mode %q", got.Error)
	}
	if got := run(`{"onlyin":"` + cfg + `","query":"token"}`); got.Error != "path is restricted" {
		t.Fatalf("config onlyin %q", got.Error)
	}
}

func TestLookChecksPathsBeforeStart(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	open := t.TempDir()
	outside := t.TempDir()
	c.FolderAllow = true
	c.AllowDirs = []string{open}
	run := func(args string) Result {
		return executeTaskCtx(context.Background(), c, nil, &Task{
			Action: "routine", Routine: "look", Args: []byte(args),
		}, t.TempDir())
	}
	if got := run(`{}`); got.Error != "path is required" {
		t.Fatalf("empty %q", got.Error)
	}
	if got := run(`{"path":"` + outside + `/a.jpg"}`); !strings.HasPrefix(got.Error, "path is not allowed") || !strings.Contains(got.Error, open) {
		t.Fatalf("outside %q", got.Error)
	}
	link := filepath.Join(open, "out")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got := run(`{"path":"` + link + `/a.jpg"}`); !strings.HasPrefix(got.Error, "path is not allowed") {
		t.Fatalf("symlink %q", got.Error)
	}
	inside := filepath.Join(open, "a.jpg")
	if got := run(`{"path":"` + inside + `","reference":"` + outside + `/b.jpg"}`); !strings.HasPrefix(got.Error, "path is not allowed") {
		t.Fatalf("reference %q", got.Error)
	}
	cfg := filepath.Join(c.WorkDir, "config")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := run(`{"path":"` + filepath.Join(cfg, "config.json") + `"}`); got.Error != "path is restricted" {
		t.Fatalf("config %q", got.Error)
	}
	if got := run(`{"path":"` + inside + `","reference":"` + filepath.Join(cfg, "config.json") + `"}`); got.Error != "path is restricted" {
		t.Fatalf("reference config %q", got.Error)
	}
	if got := run(`{"path":"` + inside + `"}`); got.Error != "routine not installed: look" {
		t.Fatalf("inside %q", got.Error)
	}
	c.FolderAllow = false
	if got := run(`{"path":"` + inside + `"}`); got.Error != "routine not installed: look" {
		t.Fatalf("open mode %q", got.Error)
	}
	if got := run(`{"path":"` + filepath.Join(cfg, "config.json") + `"}`); got.Error != "path is restricted" {
		t.Fatalf("config open %q", got.Error)
	}
}

func TestAllowlistSettingsRoundTrip(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"secret\",\n  \"allowlist\": [\"ls\"]\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	c.Allowlist = []string{"ls"}
	res, err := http.Get("http://" + s.webAddr + "/api/allowlist")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ls"`) {
		t.Fatalf("get %s %s", res.Status, body)
	}
	res, err = http.Post("http://"+s.webAddr+"/api/allowlist", "application/json", strings.NewReader(`{"names":["git","ls","git"]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "git") {
		t.Fatalf("post %s %s", res.Status, body)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(saved)
	if !strings.Contains(text, `"token": "secret"`) || strings.Count(text, `"git"`) != 1 || strings.Count(text, `"ls"`) != 1 {
		t.Fatalf("saved %s", text)
	}
	if !c.allowed("git") || !c.allowed("ls") || c.allowed("curl") {
		t.Fatalf("memory %v", c.Allowlist)
	}
	bad, err := http.Post("http://"+s.webAddr+"/api/allowlist", "application/json", strings.NewReader(`{"names":["/usr/bin/curl"]}`))
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("path name %s", bad.Status)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != text {
		t.Fatal("bad name rewrote config")
	}
	empty, err := http.Post("http://"+s.webAddr+"/api/allowlist", "application/json", strings.NewReader(`{"names":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	empty.Body.Close()
	if empty.StatusCode != http.StatusOK || c.allowed("ls") || len(c.Allowlist) != 0 {
		t.Fatalf("empty %s %v", empty.Status, c.Allowlist)
	}
	cleared, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(cleared), `"allowlist": []`) || !strings.Contains(string(cleared), `"token": "secret"`) {
		t.Fatalf("cleared %s", cleared)
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{"allowlist-form", "allowlist-names", "allowlist-chips", "Команды shell", "Enter добавляет имя"} {
		if !strings.Contains(string(html), part) {
			t.Fatalf("page missing %s", part)
		}
	}
}
