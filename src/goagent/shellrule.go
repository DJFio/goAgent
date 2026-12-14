package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// shellAnswerHook отвечает вместо человека. В работе nil.
// true запускает этот раз с правом need и правило не пишет.
var shellAnswerHook func(need shellNeed) bool

// shellNeed — одно право, которого клетке не хватает.
// Remember: согласие пишется в state/shell-rules.json.
// After: клетка уже оборвала запуск, повтор один и без неё.
type shellNeed struct {
	Kind     string
	Value    string
	Remember bool
	After    bool
	Text     string
}

type shellCage struct {
	Cwd    string
	Work   string
	Render string
	Art    string
}

type shellRules struct {
	Net   []string `json:"net,omitempty"`
	Write []string `json:"write,omitempty"`
}

type shellAsk struct {
	ID       string   `json:"id"`
	Command  []string `json:"command"`
	Cwd      string   `json:"cwd,omitempty"`
	Kind     string   `json:"kind"`
	Value    string   `json:"value,omitempty"`
	Remember bool     `json:"remember"`
	After    bool     `json:"after,omitempty"`
	Right    string   `json:"right"`
	Created  string   `json:"created"`
}

type shellWait struct {
	Ask      shellAsk
	Path     string
	ch       chan bool
	answered bool
}

var shellMu sync.Mutex
var shellWaiters = map[string]*shellWait{}

var shellReadRoots = []string{
	"/usr", "/bin", "/sbin", "/opt", "/Library", "/System", "/Applications",
	"/dev", "/etc", "/private", "/var", "/tmp",
}

var shellNetBins = map[string]bool{
	"curl": true, "wget": true, "nc": true, "ncat": true, "netcat": true,
	"ssh": true, "scp": true, "sftp": true, "ping": true,
}

var gitNetSubs = map[string]bool{
	"clone": true, "fetch": true, "pull": true, "push": true,
	"ls-remote": true, "submodule": true,
}

func realPath(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(expandPath(p))
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	parent, base := filepath.Split(p)
	if parent != "" {
		if resolved, err := filepath.EvalSymlinks(filepath.Clean(parent)); err == nil {
			return filepath.Join(resolved, base)
		}
	}
	return p
}

func shellCageFor(c *Config, t *Task, art string) shellCage {
	cage := shellCage{}
	if t != nil && t.Cwd != "" {
		cage.Cwd = realPath(t.Cwd)
	}
	if c != nil {
		if c.WorkDir != "" {
			cage.Work = realPath(c.WorkDir)
		}
		if c.RenderDir != "" {
			cage.Render = realPath(c.RenderDir)
		}
	}
	if art != "" {
		cage.Art = realPath(art)
	}
	return cage
}

func shellBlock(c *Config, t *Task, art string) string {
	if c == nil || t == nil {
		return ""
	}
	if c.FolderAllow && len(t.Command) > 0 && shellEscape(filepath.Base(t.Command[0]), t.Command) {
		return notAllowed(c)
	}
	if c.FolderAllow && strings.TrimSpace(t.Cwd) == "" {
		return notAllowed(c)
	}
	cage := shellCageFor(c, t, art)
	if msg := pathBlock(c, t.Cwd); msg != "" {
		return msg
	}
	if msg := pathBlock(c, cage.Cwd); msg != "" {
		return msg
	}
	for _, p := range shellArgPaths(t.Command, cage.Cwd) {
		if msg := pathBlock(c, p); msg != "" {
			return msg
		}
	}
	return ""
}

func decideShell(argv []string, cage shellCage, rules shellRules) *shellNeed {
	if len(argv) == 0 {
		return nil
	}
	cage.Cwd = realPath(cage.Cwd)
	cage.Work = realPath(cage.Work)
	cage.Render = realPath(cage.Render)
	cage.Art = realPath(cage.Art)
	bin := filepath.Base(argv[0])
	if shellEscape(bin, argv) {
		return escapeNeed(false)
	}
	if cage.Cwd != "" && shellPathEscapes(cage.Cwd, cage.Work) {
		return escapeNeed(false)
	}
	paths := shellArgPaths(argv, cage.Cwd)
	for _, p := range paths {
		if cage.Art != "" && pathInside(p, cage.Art) {
			continue
		}
		if shellPathEscapes(p, cage.Work) || shellPathEscapes(writeRoot(p), cage.Work) {
			return escapeNeed(false)
		}
	}
	for _, p := range paths {
		if shellAllowed(p, cage, rules) {
			continue
		}
		dir := writeRoot(p)
		return &shellNeed{Kind: "write", Value: dir, Remember: true, Text: "запись " + dir}
	}
	if needsShellNet(bin, argv) && !shellRuleHas(rules.Net, bin) {
		return &shellNeed{Kind: "net", Value: bin, Remember: true, Text: "сеть для " + bin}
	}
	return nil
}

func escapeNeed(after bool) *shellNeed {
	text := "полный обход клетки, не запоминается"
	if after {
		text = "песочница оборвала команду. Этот запуск без клетки, не запоминается"
	}
	return &shellNeed{Kind: "escape", Remember: false, After: after, Text: text}
}

func shellEscape(bin string, args []string) bool {
	switch bin {
	case "sh", "bash", "zsh", "dash":
		return shellFlagC(args)
	case "swift":
		return shellHasArg(args, "-e")
	case "find":
		return shellHasAny(args, "-exec", "-execdir", "-ok", "-okdir", "-delete")
	case "git":
		return shellHasArg(args, "-c")
	case "ssh", "scp", "sftp":
		for _, a := range args {
			if strings.Contains(strings.ToLower(a), "proxycommand") {
				return true
			}
		}
	}
	return false
}

func shellFlagC(args []string) bool {
	for _, a := range args[1:] {
		if a == "-c" || a == "--command" {
			return true
		}
		if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.Contains(a, "c") && !strings.Contains(a, "=") {
			return true
		}
	}
	return false
}

func shellHasArg(args []string, want string) bool {
	for _, a := range args[1:] {
		if a == want {
			return true
		}
	}
	return false
}

func shellHasAny(args []string, wants ...string) bool {
	for _, a := range args[1:] {
		for _, want := range wants {
			if a == want {
				return true
			}
		}
	}
	return false
}

func shellArgPaths(args []string, cwd string) []string {
	var out []string
	skip := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		if skip {
			skip = false
			if p, ok := absShell(a, cwd); ok {
				out = append(out, p)
			}
			continue
		}
		if a == "--" {
			for _, rest := range args[i+1:] {
				if p, ok := absShell(rest, cwd); ok {
					out = append(out, p)
				}
			}
			break
		}
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			skip = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if p, ok := absShell(a, cwd); ok {
			out = append(out, p)
		}
	}
	return out
}

func absShell(arg, cwd string) (string, bool) {
	arg = expandPath(strings.TrimSpace(arg))
	if arg == "" || strings.HasPrefix(arg, "-") {
		return "", false
	}
	if filepath.IsAbs(arg) {
		return realPath(arg), true
	}
	if cwd == "" {
		return "", false
	}
	if arg == "." || arg == ".." || strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../") || strings.Contains(arg, "/") {
		return realPath(filepath.Join(cwd, arg)), true
	}
	return "", false
}

func writeRoot(path string) string {
	path = filepath.Clean(path)
	base := filepath.Base(path)
	if strings.Contains(base, ".") && base != "." && base != ".." {
		return filepath.Dir(path)
	}
	return path
}

func shellPathEscapes(path, work string) bool {
	if path == "" {
		return false
	}
	if shellTooWide(path) {
		return true
	}
	if work == "" {
		return false
	}
	return pathInside(path, work) || pathInside(work, path)
}

func shellTooWide(dir string) bool {
	dir = filepath.Clean(dir)
	if dir == "/" || dir == "" {
		return true
	}
	home, err := os.UserHomeDir()
	return err == nil && home != "" && filepath.Clean(home) == dir
}

func pathInside(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == "" || root == "" || root == "." || root == "/" {
		return false
	}
	if path == root {
		return true
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

func shellAllowed(path string, cage shellCage, rules shellRules) bool {
	if cage.Cwd != "" && pathInside(path, cage.Cwd) {
		return true
	}
	if cage.Art != "" && pathInside(path, cage.Art) {
		return true
	}
	if cage.Render != "" && pathInside(path, cage.Render) {
		return true
	}
	for _, root := range shellReadRoots {
		if pathInside(path, root) {
			return true
		}
	}
	for _, root := range rules.Write {
		if pathInside(path, root) {
			return true
		}
	}
	return false
}

func needsShellNet(bin string, args []string) bool {
	if shellNetBins[bin] {
		return true
	}
	if bin != "git" {
		return false
	}
	return gitNetSubs[gitSubcommand(args)]
}

func gitSubcommand(args []string) string {
	skip := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		if skip {
			skip = false
			continue
		}
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			skip = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return ""
}

func shellRuleHas(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func shellRulesPath(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "shell-rules.json")
}

func shellAskDir(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "shell-asks")
}

func loadShellRules(c *Config) shellRules {
	if c == nil || c.WorkDir == "" {
		return shellRules{}
	}
	b, err := os.ReadFile(shellRulesPath(c))
	if err != nil {
		return shellRules{}
	}
	var rules shellRules
	if json.Unmarshal(b, &rules) != nil {
		return shellRules{}
	}
	return rules
}

func saveShellRule(c *Config, kind, value string) error {
	if c == nil || value == "" || (kind != "net" && kind != "write") {
		return nil
	}
	shellMu.Lock()
	defer shellMu.Unlock()
	rules := loadShellRules(c)
	switch kind {
	case "net":
		if shellRuleHas(rules.Net, value) {
			return nil
		}
		rules.Net = append(rules.Net, value)
	case "write":
		value = filepath.Clean(value)
		if shellRuleHas(rules.Write, value) {
			return nil
		}
		rules.Write = append(rules.Write, value)
	}
	if err := os.MkdirAll(filepath.Dir(shellRulesPath(c)), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(shellRulesPath(c), append(b, '\n'), 0o600)
}

func shellAskID(t *Task) string {
	id := ""
	if t != nil {
		id = t.ID
	}
	if id == "" {
		id = strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	id = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '.' {
			return '-'
		}
		return r
	}, id)
	return "shell-" + id
}

func beginShellAsk(c *Config, t *Task, need shellNeed) (string, error) {
	if c == nil {
		return "", errors.New("нет config")
	}
	id := shellAskID(t)
	path := filepath.Join(shellAskDir(c), id+".json")
	shellMu.Lock()
	defer shellMu.Unlock()
	if w, ok := shellWaiters[id]; ok {
		return w.Ask.ID, nil
	}
	ask := shellAsk{
		ID: id, Kind: need.Kind, Value: need.Value, Remember: need.Remember,
		After: need.After, Right: need.Text, Created: time.Now().Format(time.RFC3339),
	}
	if t != nil {
		ask.Command = append([]string(nil), t.Command...)
		ask.Cwd = t.Cwd
	}
	if b, err := os.ReadFile(path); err == nil {
		var saved shellAsk
		if json.Unmarshal(b, &saved) == nil && saved.ID != "" {
			ask = saved
		}
	} else {
		if err := os.MkdirAll(shellAskDir(c), 0o755); err != nil {
			return "", err
		}
		b, err := json.MarshalIndent(ask, "", "  ")
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
			return "", err
		}
	}
	shellWaiters[id] = &shellWait{Ask: ask, Path: path, ch: make(chan bool, 1)}
	return id, nil
}

func answerShellAsk(c *Config, id string, yes bool) error {
	shellMu.Lock()
	w := shellWaiters[id]
	if w == nil && c != nil {
		path := filepath.Join(shellAskDir(c), id+".json")
		if b, err := os.ReadFile(path); err == nil {
			var ask shellAsk
			if json.Unmarshal(b, &ask) == nil && ask.ID != "" {
				w = &shellWait{Ask: ask, Path: path, ch: make(chan bool, 1)}
				shellWaiters[id] = w
			}
		}
	}
	if w == nil || w.answered {
		shellMu.Unlock()
		return errors.New("нет вопроса")
	}
	w.answered = true
	ask := w.Ask
	path := w.Path
	shellMu.Unlock()
	if yes && ask.Remember {
		if err := saveShellRule(c, ask.Kind, ask.Value); err != nil {
			return err
		}
	}
	select {
	case w.ch <- yes:
	default:
	}
	if path != "" {
		_ = os.Remove(path)
	}
	return nil
}

func dropShellAsk(id string) {
	shellMu.Lock()
	w := shellWaiters[id]
	delete(shellWaiters, id)
	shellMu.Unlock()
	if w != nil && w.Path != "" {
		_ = os.Remove(w.Path)
	}
}

func listShellAsks(c *Config) []shellAsk {
	if c == nil {
		return nil
	}
	entries, err := os.ReadDir(shellAskDir(c))
	if err != nil {
		return nil
	}
	var out []shellAsk
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(shellAskDir(c), e.Name()))
		if err != nil {
			continue
		}
		var ask shellAsk
		if json.Unmarshal(b, &ask) != nil || ask.ID == "" {
			continue
		}
		out = append(out, ask)
	}
	return out
}

func shellProfile(cage shellCage, grant *shellNeed, rules shellRules, bin string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n")
	b.WriteString("(allow process*)\n(allow signal (target self))\n(allow sysctl-read)\n(allow mach*)\n(allow ipc*)\n")
	b.WriteString("(allow file-map-executable)\n(allow file-read*)\n")
	// Последнее совпавшее правило побеждает. Дом закрывается после общего чтения,
	// каталог задания и work_dir открываются или закрываются ещё позже.
	home, _ := os.UserHomeDir()
	if home != "" {
		b.WriteString("(deny file-read* (subpath " + sbQuote(home) + "))\n")
		b.WriteString("(allow file-read-metadata (subpath " + sbQuote(home) + "))\n")
		b.WriteString("(allow file-read* (literal " + sbQuote(filepath.Join(home, ".gitconfig")) + "))\n")
		b.WriteString("(allow file-read* (subpath " + sbQuote(filepath.Join(home, ".config", "git")) + "))\n")
	}
	b.WriteString("(deny file-read* (subpath \"/Volumes\"))\n")
	b.WriteString("(deny file-write* (subpath \"/Volumes\"))\n")
	allowRead := func(path string) {
		if path == "" {
			return
		}
		b.WriteString("(allow file-read* (subpath " + sbQuote(path) + "))\n")
	}
	allowWrite := func(path string) {
		if path == "" {
			return
		}
		b.WriteString("(allow file-read* (subpath " + sbQuote(path) + "))\n")
		b.WriteString("(allow file-write* (subpath " + sbQuote(path) + "))\n")
	}
	allowRead(cage.Cwd)
	allowWrite(cage.Cwd)
	allowRead(cage.Render)
	allowWrite(cage.Art)
	b.WriteString("(allow file-read* (literal \"/dev/null\"))\n")
	b.WriteString("(allow file-write* (literal \"/dev/null\"))\n")
	b.WriteString("(allow file-ioctl (literal \"/dev/null\"))\n")
	for _, dir := range []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders"} {
		allowWrite(dir)
	}
	for _, dir := range rules.Write {
		allowWrite(dir)
	}
	if grant != nil && grant.Kind == "write" {
		allowWrite(grant.Value)
	}
	if cage.Work != "" {
		b.WriteString("(deny file-read* (subpath " + sbQuote(cage.Work) + "))\n")
		b.WriteString("(deny file-write* (subpath " + sbQuote(cage.Work) + "))\n")
	}
	if cage.Art != "" && (cage.Work == "" || pathInside(cage.Art, cage.Work)) && filepath.Clean(cage.Art) != filepath.Clean(cage.Work) {
		allowWrite(cage.Art)
	}
	b.WriteString("(deny network*)\n")
	if shellNetOpen(grant, rules, bin) {
		b.WriteString("(allow network*)\n")
	}
	return b.String()
}

func shellNetOpen(grant *shellNeed, rules shellRules, bin string) bool {
	if grant != nil && grant.Kind == "net" {
		return true
	}
	return shellRuleHas(rules.Net, bin)
}

func sbQuote(path string) string {
	path = strings.ReplaceAll(path, `\`, `\\`)
	path = strings.ReplaceAll(path, `"`, `\"`)
	return `"` + path + `"`
}

func seatbelt(cmd *exec.Cmd, profile string) (func(), error) {
	bin, err := exec.LookPath("sandbox-exec")
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp("", "goagent-sb-*.sb")
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(profile); err != nil {
		name := f.Name()
		f.Close()
		os.Remove(name)
		return nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	name := f.Name()
	cmd.Args = append([]string{bin, "-f", name, "--", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = bin
	return func() { _ = os.Remove(name) }, nil
}

func sandboxStopped(res *Result) bool {
	if res == nil || res.Status == "ok" || res.Status == "cancelled" || res.Error == "cancelled" {
		return false
	}
	blob := res.StderrTail + "\n" + res.Error
	if strings.Contains(blob, "Operation not permitted") || strings.Contains(strings.ToLower(blob), "sandbox-exec") {
		return true
	}
	return res.ExitCode == -1 && res.Status == "error"
}

func markSandboxStop(ctx context.Context, res *Result) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if sandboxStopped(res) {
		res.Status = "error"
		res.Error = "песочница оборвала команду"
	}
}

func resetShellResult(res *Result, id string) {
	started := res.StartedAt
	*res = Result{ID: id, Status: "ok", StartedAt: started}
	if res.StartedAt == "" {
		res.StartedAt = time.Now().Format(time.RFC3339)
	}
}

func runShellCommand(ctx context.Context, c *Config, t *Task, artDir, path string, grant *shellNeed, res *Result) {
	resetShellResult(res, t.ID)
	cmd := exec.CommandContext(ctx, path, t.Command[1:]...)
	if t.Cwd != "" {
		cmd.Dir = expandPath(t.Cwd)
	}
	cmd.Env = artifactEnv(artDir)
	caged := grant == nil || grant.Kind != "escape"
	if caged {
		profile := shellProfile(shellCageFor(c, t, artDir), grant, loadShellRules(c), filepath.Base(t.Command[0]))
		cleanup, err := seatbelt(cmd, profile)
		if err != nil {
			res.Status, res.Error = "error", "песочница недоступна"
			return
		}
		defer cleanup()
	}
	runGrouped(ctx, cmd, res, shellStdoutLimit, t.StdoutPath)
	if caged {
		markSandboxStop(ctx, res)
	}
}

func openShellNeed(ctx context.Context, c *Config, t *Task, artDir, path string, need *shellNeed, res *Result) {
	if shellAnswerHook != nil {
		if !shellAnswerHook(*need) {
			res.Status = "error"
			res.Error = "команда отклонена"
			if need.After {
				res.Error = "песочница оборвала команду"
			}
			res.ExitCode = -1
			return
		}
		runShellCommand(ctx, c, t, artDir, path, need, res)
		return
	}
	id, err := beginShellAsk(c, t, *need)
	if err != nil {
		res.Status, res.Error = "error", err.Error()
		return
	}
	res.Status = "hold"
	res.Hold = id
	res.Error = ""
}

func settleShellHold(parent context.Context, c *Config, t *Task, art string, res Result) Result {
	if res.Status != "hold" {
		return res
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, taskTimeout(t.TimeoutSec))
	defer cancel()
	shellMu.Lock()
	w := shellWaiters[res.Hold]
	shellMu.Unlock()
	if w == nil {
		return Result{ID: t.ID, Status: "error", ExitCode: -1, Error: "нет вопроса", StartedAt: res.StartedAt, FinishedAt: time.Now().Format(time.RFC3339)}
	}
	select {
	case yes := <-w.ch:
		ask := w.Ask
		dropShellAsk(res.Hold)
		if !yes {
			text := "команда отклонена"
			if ask.After {
				text = "песочница оборвала команду"
			}
			return Result{ID: t.ID, Status: "error", ExitCode: -1, Error: text, StartedAt: res.StartedAt, FinishedAt: time.Now().Format(time.RFC3339)}
		}
		return runApprovedShell(ctx, c, t, art, &shellNeed{Kind: ask.Kind, Value: ask.Value})
	case <-ctx.Done():
		dropShellAsk(res.Hold)
		if errors.Is(parent.Err(), context.Canceled) {
			return Result{ID: t.ID, Status: "error", ExitCode: -1, Error: "cancelled", StartedAt: res.StartedAt, FinishedAt: time.Now().Format(time.RFC3339)}
		}
		return Result{ID: t.ID, Status: "error", ExitCode: -1, Error: "команда отклонена", StartedAt: res.StartedAt, FinishedAt: time.Now().Format(time.RFC3339)}
	}
}

func runApprovedShell(ctx context.Context, c *Config, t *Task, art string, grant *shellNeed) (res Result) {
	res.ID = t.ID
	res.Status = "ok"
	res.StartedAt = time.Now().Format(time.RFC3339)
	defer func() { res.FinishedAt = time.Now().Format(time.RFC3339) }()
	if c != nil && c.ShellOff {
		res.Status, res.Error = "error", "shell disabled"
		return
	}
	if len(t.Command) == 0 {
		res.Status, res.Error = "error", "empty command"
		return
	}
	bin := filepath.Base(t.Command[0])
	if !c.allowed(bin) {
		res.Status, res.Error = "error", "command not in allowlist: "+bin
		return
	}
	path, err := exec.LookPath(t.Command[0])
	if err != nil {
		res.Status, res.Error = "error", "command not found: "+t.Command[0]
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	release := trackProcCancel(t.ID, cancel)
	defer release()
	runShellCommand(runCtx, c, t, art, path, grant, &res)
	if sandboxStopped(&res) {
		res.Status = "error"
		res.Error = "песочница оборвала команду"
	}
	return
}

func finishDiskShell(c *Config, dc *DiskClient, it Item, t Task, artDir, hold, note string) {
	defer runningDiskTasks.Delete(it.Path)
	ctx, cancel := context.WithTimeout(context.Background(), taskTimeout(t.TimeoutSec))
	defer cancel()
	res := settleShellHold(ctx, c, &t, artDir, Result{ID: t.ID, Status: "hold", Hold: hold})
	res.Description = note
	if err := saveOutbox(c, it, res); err != nil {
		logf(c.WorkDir, "task %s will retry: %v", it.Name, err)
	}
}
