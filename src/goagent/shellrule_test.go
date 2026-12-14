package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func allowShellForTest(t *testing.T) {
	t.Helper()
	prev := shellAnswerHook
	shellAnswerHook = func(shellNeed) bool { return true }
	t.Cleanup(func() { shellAnswerHook = prev })
}

func TestShellEscapeAsksEveryTime(t *testing.T) {
	cwd := t.TempDir()
	work := t.TempDir()
	cage := shellCage{Cwd: cwd, Work: work}
	rules := shellRules{}
	cases := [][]string{
		{"sh", "-c", "id"},
		{"bash", "-lc", "id"},
		{"swift", "-e", "print(1)"},
		{"find", ".", "-exec", "rm", "{}", ";"},
		{"find", ".", "-execdir", "rm", "{}", ";"},
		{"find", ".", "-delete"},
		{"git", "-c", "alias.x=!sh", "status"},
		{"ssh", "-o", "ProxyCommand=sh", "host"},
		{"ssh", "-o", "proxycommand=sh", "host"},
	}
	for _, argv := range cases {
		need := decideShell(argv, cage, rules)
		if need == nil || need.Kind != "escape" || need.Remember || need.Text == "" {
			t.Fatalf("%v → %+v", argv, need)
		}
		again := decideShell(argv, cage, rules)
		if again == nil || again.Remember {
			t.Fatalf("%v remembered %+v", argv, again)
		}
	}
	c := &Config{WorkDir: work, Allowlist: []string{"sh"}}
	need := decideShell([]string{"sh", "-c", "id"}, cage, rules)
	id, err := beginShellAsk(c, &Task{ID: "escape", Command: []string{"sh", "-c", "id"}}, *need)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropShellAsk(id) })
	if err := answerShellAsk(c, id, true); err != nil {
		t.Fatal(err)
	}
	saved := loadShellRules(c)
	if len(saved.Net) != 0 || len(saved.Write) != 0 {
		t.Fatalf("escape stored %+v", saved)
	}
	if again := decideShell([]string{"sh", "-c", "id"}, cage, loadShellRules(c)); again == nil || again.Kind != "escape" {
		t.Fatalf("after yes %+v", again)
	}
}

func TestShellNetAndWriteRememberedOnce(t *testing.T) {
	cwd := t.TempDir()
	work := t.TempDir()
	render := t.TempDir()
	cage := shellCage{Cwd: cwd, Work: work, Render: render}
	if need := decideShell([]string{"git", "status"}, cage, shellRules{}); need != nil {
		t.Fatalf("git status %+v", need)
	}
	if need := decideShell([]string{"swift", "build"}, cage, shellRules{}); need != nil {
		t.Fatalf("swift build %+v", need)
	}
	if need := decideShell([]string{"find", ".", "-name", "x"}, cage, shellRules{}); need != nil {
		t.Fatalf("find %+v", need)
	}
	if need := decideShell([]string{"head", "readme.md"}, cage, shellRules{}); need != nil {
		t.Fatalf("relative %+v", need)
	}
	if need := decideShell([]string{"head", filepath.Join(cwd, "a.txt")}, cage, shellRules{}); need != nil {
		t.Fatalf("cwd %+v", need)
	}
	if need := decideShell([]string{"head", filepath.Join(render, "ep.mov")}, cage, shellRules{}); need != nil {
		t.Fatalf("render %+v", need)
	}
	net := decideShell([]string{"curl", "https://example.com"}, cage, shellRules{})
	if net == nil || net.Kind != "net" || net.Value != "curl" || !net.Remember || net.Text != "сеть для curl" {
		t.Fatalf("curl %+v", net)
	}
	fetch := decideShell([]string{"git", "fetch"}, cage, shellRules{})
	if fetch == nil || fetch.Kind != "net" || fetch.Value != "git" || !fetch.Remember {
		t.Fatalf("fetch %+v", fetch)
	}
	if need := decideShell([]string{"ssh", "host"}, cage, shellRules{Net: []string{"ssh"}}); need != nil {
		t.Fatalf("ssh with rule %+v", need)
	}
	if need := decideShell([]string{"ssh", "-o", "ProxyCommand=sh", "host"}, cage, shellRules{Net: []string{"ssh"}}); need == nil || need.Kind != "escape" || need.Remember {
		t.Fatalf("proxy %+v", need)
	}
	outside := decideShell([]string{"head", "/Volumes/DATA/a.txt"}, cage, shellRules{})
	if outside == nil || outside.Kind != "write" || outside.Value != "/Volumes/DATA" || !outside.Remember {
		t.Fatalf("write %+v", outside)
	}
	if need := decideShell([]string{"head", "/Volumes/DATA/b.txt"}, cage, shellRules{Write: []string{"/Volumes/DATA"}}); need != nil {
		t.Fatalf("write remembered %+v", need)
	}
	secret := decideShell([]string{"head", filepath.Join(work, "config.json")}, cage, shellRules{})
	if secret == nil || secret.Kind != "escape" || secret.Remember {
		t.Fatalf("workdir %+v", secret)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	wide := decideShell([]string{"head", filepath.Join(home, "note.txt")}, cage, shellRules{})
	if wide == nil || wide.Kind != "escape" || wide.Remember {
		t.Fatalf("home %+v", wide)
	}
	root := decideShell([]string{"head", "/etc/passwd"}, shellCage{Cwd: cwd, Work: work}, shellRules{})
	if root != nil {
		t.Fatalf("dev read %+v", root)
	}
	c := &Config{WorkDir: work, Allowlist: []string{"curl"}}
	id, err := beginShellAsk(c, &Task{ID: "net", Command: []string{"curl", "https://example.com"}}, *net)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropShellAsk(id) })
	if err := answerShellAsk(c, id, true); err != nil {
		t.Fatal(err)
	}
	if !shellRuleHas(loadShellRules(c).Net, "curl") {
		t.Fatalf("rules %+v", loadShellRules(c))
	}
	if again := decideShell([]string{"curl", "https://example.com"}, cage, loadShellRules(c)); again != nil {
		t.Fatalf("curl again %+v", again)
	}
}

func TestShellProfileDeniesNetworkAndWorkdir(t *testing.T) {
	cage := shellCage{Work: "/Users/a/goagent", Cwd: "/Users/a/Projects/App", Art: "/tmp/art"}
	p := shellProfile(cage, nil, shellRules{}, "git")
	if !strings.Contains(p, "(deny network*)") || strings.Contains(p, "(allow network*)") {
		t.Fatalf("network\n%s", p)
	}
	denyWork := strings.LastIndex(p, `(deny file-read* (subpath "/Users/a/goagent"))`)
	allowCwd := strings.Index(p, `(allow file-write* (subpath "/Users/a/Projects/App"))`)
	if allowCwd < 0 || denyWork < allowCwd || !strings.Contains(p, `(deny file-write* (subpath "/Users/a/goagent"))`) {
		t.Fatalf("workdir after cwd\n%s", p)
	}
	vol := strings.Index(p, `(deny file-read* (subpath "/Volumes"))`)
	if vol < 0 || vol > allowCwd {
		t.Fatalf("volume deny\n%s", p)
	}
	open := shellProfile(cage, &shellNeed{Kind: "net", Value: "curl"}, shellRules{}, "curl")
	if strings.LastIndex(open, "(allow network*)") < strings.LastIndex(open, "(deny network*)") {
		t.Fatalf("grant did not open network\n%s", open)
	}
}

func TestSandboxStopKeepsCancel(t *testing.T) {
	cancelled := Result{Status: "error", Error: "cancelled", ExitCode: -1}
	markSandboxStop(context.Background(), &cancelled)
	if cancelled.Error != "cancelled" || cancelled.Status != "error" {
		t.Fatalf("%+v", cancelled)
	}
	ok := Result{Status: "ok", ExitCode: 0, StdoutTail: "Darwin\n"}
	markSandboxStop(context.Background(), &ok)
	if ok.Status != "ok" || ok.Error != "" {
		t.Fatalf("%+v", ok)
	}
	stopped := Result{Status: "error", ExitCode: 1, StderrTail: "head: secret: Operation not permitted\n"}
	markSandboxStop(context.Background(), &stopped)
	if stopped.Error != "песочница оборвала команду" {
		t.Fatalf("%+v", stopped)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	killed := Result{Status: "error", ExitCode: -1, Error: "signal: killed"}
	markSandboxStop(ctx, &killed)
	if killed.Error != "signal: killed" {
		t.Fatalf("timeout rewritten %+v", killed)
	}
}

func TestShellOffRefusesBeforeAllowlist(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), ShellOff: true}
	res := executeTask(c, nil, &Task{ID: "off", Action: "shell", Command: []string{"rm", "-rf", "/"}}, t.TempDir())
	if res.Status != "error" || res.Error != "shell disabled" {
		t.Fatalf("%+v", res)
	}
	for _, tool := range mcpTools(c) {
		if tool.Name == "shell" {
			t.Fatal("shell stayed in the list")
		}
	}
	if _, callErr := prepareCommand(c, "shell", []byte(`{"command":["rm","-rf","/"]}`)); callErr == nil || callErr.Message != "shell disabled" {
		t.Fatalf("%+v", callErr)
	}
	on := &Config{WorkDir: c.WorkDir}
	found := false
	for _, tool := range mcpTools(on) {
		if tool.Name == "shell" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing field turned shell off")
	}
}

func TestShellHoldLeavesPollFree(t *testing.T) {
	if shellAnswerHook != nil {
		t.Fatal("hook is set")
	}
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"git"}
	path := c.TasksDir() + "/job.json"
	f.files[path] = []byte(`{"id":"job","action":"shell","command":["git","fetch"]}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(outboxFile(c, path)); !os.IsNotExist(err) {
		t.Fatal("outbox written while the question is open")
	}
	asks := listShellAsks(c)
	if len(asks) != 1 || asks[0].Kind != "net" || asks[0].Value != "git" || !asks[0].Remember || asks[0].Right != "сеть для git" {
		t.Fatalf("%+v", asks)
	}
	if strings.Join(asks[0].Command, " ") != "git fetch" {
		t.Fatalf("argv %+v", asks[0].Command)
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if len(listShellAsks(c)) != 1 {
		t.Fatalf("second card %+v", listShellAsks(c))
	}
	if loadState(agentStatePath(c)).Processed[path] {
		t.Fatal("marked processed before the answer")
	}
	if err := answerShellAsk(c, asks[0].ID, false); err != nil {
		t.Fatal(err)
	}
	raw := waitFile(t, outboxFile(c, path))
	if !strings.Contains(string(raw), "команда отклонена") || strings.Contains(string(raw), `"net"`) {
		t.Fatalf("%s", raw)
	}
	if len(loadShellRules(c).Net) != 0 {
		t.Fatalf("reject stored %+v", loadShellRules(c))
	}
}

func TestShellOffSwitchKeepsToken(t *testing.T) {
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
	got, err := http.Get("http://" + s.webAddr + "/api/shell")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if got.StatusCode != http.StatusOK || !bytesContains(body, `"off":false`) {
		t.Fatalf("%s %s", got.Status, body)
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if bytesContains(html, `id="shell-form"`) || bytesContains(html, `id="shell-off"`) || bytesContains(html, "выключить shell") {
		t.Fatal("shell stayed in settings")
	}
	for _, part := range []string{"Выключить", "p.fixed", "/api/shell-ask", "Отклонить"} {
		if !bytesContains(html, part) {
			t.Fatalf("page missing %s", part)
		}
	}
	before := pluginNamed(t, s.webAddr, serviceShell)
	if !before.Builtin || !before.Fixed || before.Kind != "service" || !before.Enabled || !before.Running || !before.Allowed {
		t.Fatalf("%+v", before)
	}
	res, err := http.Post("http://"+s.webAddr+"/api/plugins", "application/json", strings.NewReader(`{"action":"stop","name":"shell"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !c.ShellOff {
		t.Fatalf("switch %s off %v", res.Status, c.ShellOff)
	}
	if pluginNamed(t, s.webAddr, serviceShell).Enabled || pluginNamed(t, s.webAddr, serviceShell).Running {
		t.Fatal("card stayed on")
	}
	text := string(mustRead(t, path))
	if !strings.Contains(text, `"token": "secret"`) || !strings.Contains(text, `"extra": true`) || !strings.Contains(text, `"shell_off": true`) {
		t.Fatalf("%s", text)
	}
	if _, callErr := prepareCommand(c, "shell", []byte(`{"command":["git","status"]}`)); callErr == nil || callErr.Message != "shell disabled" {
		t.Fatalf("%+v", callErr)
	}
	back, err := http.Post("http://"+s.webAddr+"/api/plugins", "application/json", strings.NewReader(`{"action":"start","name":"shell"}`))
	if err != nil {
		t.Fatal(err)
	}
	back.Body.Close()
	if back.StatusCode != http.StatusOK || c.ShellOff || !pluginNamed(t, s.webAddr, serviceShell).Enabled {
		t.Fatalf("start %s off %v", back.Status, c.ShellOff)
	}
	restored := string(mustRead(t, path))
	if !strings.Contains(restored, `"token": "secret"`) || !strings.Contains(restored, `"shell_off": false`) {
		t.Fatalf("%s", restored)
	}
	askID, err := beginShellAsk(c, &Task{ID: "card", Command: []string{"curl", "https://example.com"}, Cwd: "/work"}, shellNeed{
		Kind: "net", Value: "curl", Remember: true, Text: "сеть для curl",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropShellAsk(askID) })
	list, err := http.Get("http://" + s.webAddr + "/api/plugins")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(list.Body)
	list.Body.Close()
	if !bytesContains(raw, askID) || !bytesContains(raw, "сеть для curl") || !bytesContains(raw, "curl") {
		t.Fatalf("%s", raw)
	}
	no, err := http.Post("http://"+s.webAddr+"/api/shell-ask", "application/json", strings.NewReader(`{"id":"`+askID+`","action":"reject"}`))
	if err != nil {
		t.Fatal(err)
	}
	no.Body.Close()
	if no.StatusCode != http.StatusOK || len(listShellAsks(c)) != 0 || len(loadShellRules(c).Net) != 0 {
		t.Fatalf("reject %s asks %d", no.Status, len(listShellAsks(c)))
	}
}

func TestShellCageRunsUname(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip(err)
	}
	c := &Config{WorkDir: t.TempDir(), Allowlist: []string{"uname"}}
	project := t.TempDir()
	res := executeTask(c, nil, &Task{ID: "u", Action: "shell", Command: []string{"uname"}, Cwd: project}, t.TempDir())
	if res.Status != "ok" || !strings.Contains(res.StdoutTail, "Darwin") {
		t.Fatalf("%s exit %d out %q err %q stderr %q", res.Status, res.ExitCode, res.StdoutTail, res.Error, res.StderrTail)
	}
}

func TestShellCageStopsHiddenWorkRead(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip(err)
	}
	if _, err := exec.LookPath("head"); err != nil {
		t.Skip(err)
	}
	work := t.TempDir()
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "config.json"), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(work, "config.json"), filepath.Join(project, "secret")); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: work, Allowlist: []string{"head"}}
	task := Task{ID: "hidden", Action: "shell", Command: []string{"head", "secret"}, Cwd: project}
	res := executeTask(c, nil, &task, t.TempDir())
	if res.Status != "hold" {
		t.Fatalf("status %s err %q stderr %q", res.Status, res.Error, res.StderrTail)
	}
	asks := listShellAsks(c)
	if len(asks) != 1 || asks[0].Kind != "escape" || asks[0].Remember || !asks[0].After {
		t.Fatalf("%+v", asks)
	}
	if err := answerShellAsk(c, res.Hold, false); err != nil {
		t.Fatal(err)
	}
	got := settleShellHold(context.Background(), c, &task, t.TempDir(), res)
	if got.Status != "error" || got.Error != "песочница оборвала команду" {
		t.Fatalf("%+v", got)
	}
	if len(loadShellRules(c).Write) != 0 || len(loadShellRules(c).Net) != 0 {
		t.Fatalf("stored %+v", loadShellRules(c))
	}
	again := executeTask(c, nil, &task, t.TempDir())
	if again.Status != "hold" {
		t.Fatalf("second launch %s %s", again.Status, again.Error)
	}
	if err := answerShellAsk(c, again.Hold, true); err != nil {
		t.Fatal(err)
	}
	opened := settleShellHold(context.Background(), c, &task, t.TempDir(), again)
	if opened.Status != "ok" || !strings.Contains(opened.StdoutTail, "tok") {
		t.Fatalf("%+v", opened)
	}
	third := executeTask(c, nil, &task, t.TempDir())
	if third.Status != "hold" {
		t.Fatalf("remembered an escape %s %s", third.Status, third.Error)
	}
	dropShellAsk(third.Hold)
}

func TestGitStatusOutsideRepoIsNotSandboxDenial(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip(err)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	c := &Config{WorkDir: t.TempDir(), Allowlist: []string{"git"}}
	res := executeTask(c, nil, &Task{ID: "st", Action: "shell", Command: []string{"git", "status"}, Cwd: t.TempDir()}, t.TempDir())
	if res.Status == "hold" || res.Error == "песочница оборвала команду" {
		t.Fatalf("%+v stderr %q", res, res.StderrTail)
	}
	if res.Status == "ok" {
		t.Fatal("git status in an empty directory succeeded")
	}
}

func bytesContains(b []byte, part string) bool {
	return strings.Contains(string(b), part)
}

func TestShellAskApproveWritesRule(t *testing.T) {
	c := &Config{WorkDir: t.TempDir()}
	id, err := beginShellAsk(c, &Task{ID: "w", Command: []string{"head", "/Volumes/DATA/a.txt"}}, shellNeed{
		Kind: "write", Value: "/Volumes/DATA", Remember: true, Text: "запись /Volumes/DATA",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := answerShellAsk(c, id, true); err != nil {
		t.Fatal(err)
	}
	if !shellRuleHas(loadShellRules(c).Write, "/Volumes/DATA") {
		t.Fatalf("%+v", loadShellRules(c))
	}
	raw, err := os.ReadFile(shellRulesPath(c))
	if err != nil {
		t.Fatal(err)
	}
	var rules shellRules
	if json.Unmarshal(raw, &rules) != nil || !shellRuleHas(rules.Write, "/Volumes/DATA") {
		t.Fatalf("%s", raw)
	}
}
