package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Task struct {
	ID          string          `json:"id"`
	Description string          `json:"description,omitempty"`
	Action      string          `json:"action"`
	Op          string          `json:"op,omitempty"`
	Local       string          `json:"local,omitempty"`
	Remote      string          `json:"remote,omitempty"`
	Command     []string        `json:"command"`
	Routine     string          `json:"routine"`
	Args        json.RawMessage `json:"args"`
	TimeoutSec  int             `json:"timeout_sec"`
	Cwd         string          `json:"cwd"`
	Steps       []chainStep     `json:"steps,omitempty"`
	StdoutPath  string          `json:"-"`
}

type Result struct {
	ID           string        `json:"id"`
	Description  string        `json:"description,omitempty"`
	Status       string        `json:"status"`
	ExitCode     int           `json:"exit_code"`
	StartedAt    string        `json:"started_at"`
	FinishedAt   string        `json:"finished_at"`
	StdoutTail   string        `json:"stdout_tail"`
	StderrTail   string        `json:"stderr_tail"`
	StdoutBytes  int           `json:"stdout_bytes,omitempty"`
	StderrBytes  int           `json:"stderr_bytes,omitempty"`
	StdoutStored int           `json:"stdout_stored,omitempty"`
	Error        string        `json:"error,omitempty"`
	Context      *agentContext `json:"context,omitempty"`
	// Hold — вопрос человеку. В отчёт не входит: опрос его не публикует.
	Hold string `json:"-"`
}

const (
	shellStdoutLimit   = 4000
	routineStdoutLimit = 8000
	stderrLimit        = 4000
	outputStoreLimit   = 1 << 20
)

// runningDiskTasks — путь задания на Диске, пока передача идёт в фоне.
// Файл задания лежит до отчёта, и следующий опрос иначе начал бы вторую копию.
var runningDiskTasks sync.Map

// fileRunHook блокирует уже запущенную передачу в тесте. В работе nil.
var fileRunHook func()

func diskTaskRunning(path string) bool {
	_, ok := runningDiskTasks.Load(path)
	return ok
}

func cutLine(shown, total, stored int) string {
	line := fmt.Sprintf("обрезано: показано последние %d из %d байт", shown, total)
	if stored > 0 && stored < total {
		line += fmt.Sprintf(", сохранено первые %d", stored)
	}
	return line
}

func applyPassport(res *Result) {
	if res.StdoutBytes > len(res.StdoutTail) {
		res.StdoutTail = cutLine(len(res.StdoutTail), res.StdoutBytes, res.StdoutStored) + "\n" + res.StdoutTail
	}
	if res.StderrBytes > len(res.StderrTail) {
		res.StderrTail = cutLine(len(res.StderrTail), res.StderrBytes, 0) + "\n" + res.StderrTail
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func (c *Config) allowed(bin string) bool {
	for _, a := range c.Allowlist {
		if a == bin {
			return true
		}
	}
	return false
}

// spotlightScope в режиме списка не даёт mdfind обойти весь компьютер.
// Поиск без onlyin не запускается. Заданный onlyin и path проходят ту же проверку, что search.
func spotlightScope(c *Config, name string, args json.RawMessage) string {
	if name != "spotlight" {
		return ""
	}
	var p struct {
		OnlyIn string `json:"onlyin"`
		Path   string `json:"path"`
	}
	_ = json.Unmarshal(args, &p)
	only := strings.TrimSpace(p.OnlyIn)
	file := strings.TrimSpace(p.Path)
	if c != nil && c.FolderAllow && only == "" && file == "" {
		return "onlyin is required"
	}
	if only != "" {
		if msg := pathBlock(c, only); msg != "" {
			return msg
		}
	}
	if file != "" {
		if msg := pathBlock(c, file); msg != "" {
			return msg
		}
	}
	return ""
}

// lookScope не даёт рутине открыть кадр вне разрешённых папок.
// path обязателен. reference, если задан, проходит ту же проверку.
func lookScope(c *Config, name string, args json.RawMessage) string {
	if name != "look" {
		return ""
	}
	var p struct {
		Path      string `json:"path"`
		Reference string `json:"reference"`
	}
	_ = json.Unmarshal(args, &p)
	path := strings.TrimSpace(p.Path)
	if path == "" {
		return "path is required"
	}
	if msg := pathBlock(c, path); msg != "" {
		return msg
	}
	if ref := strings.TrimSpace(p.Reference); ref != "" {
		if msg := pathBlock(c, ref); msg != "" {
			return msg
		}
	}
	return ""
}

func (c *Config) routinePath(name string) string {
	p1 := filepath.Join(c.WorkDir, "plugins", name+"-"+runtime.GOOS+"-"+runtime.GOARCH)
	if _, err := os.Stat(p1); err == nil {
		return p1
	}
	p2 := filepath.Join(c.WorkDir, "plugins", name)
	if _, err := os.Stat(p2); err == nil {
		return p2
	}
	return p1
}

func artifactEnv(dir string) []string {
	return append(os.Environ(), "GOAGENT_ARTIFACTS_DIR="+dir)
}

func outboxDir(c *Config) string {
	return filepath.Join(c.WorkDir, "outbox")
}

func taskKey(path string) string {
	return sha256sum([]byte(path))
}

func outboxFile(c *Config, taskPath string) string {
	return filepath.Join(outboxDir(c), taskKey(taskPath)+".json")
}

func taskArtifactDir(c *Config, taskPath string) string {
	return filepath.Join(outboxDir(c), taskKey(taskPath)+"-artifacts")
}

// savedTask — команда уже выполнена, отчёт ещё может быть не на Диске.
type savedTask struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Result Result `json:"result"`
}

func taskTimeout(sec int) time.Duration {
	if sec <= 0 {
		return 10 * time.Minute
	}
	return time.Duration(sec) * time.Second
}

// trackProcCancel запоминает отмену, если для этого id её ещё не положили.
// У задачи MCP отмена уже лежит снаружи: её нельзя подменить таймером.
func trackProcCancel(id string, cancel context.CancelFunc) func() {
	if id == "" || cancel == nil {
		return func() {}
	}
	if _, loaded := procCancels.LoadOrStore(id, cancel); loaded {
		return func() {}
	}
	return func() { procCancels.Delete(id) }
}

// sh -c и рутина оставляют внуков. Обычный Kill снимает только прямой процесс,
// и sleep после него остаётся. Отмена бьёт по всей группе.
func armProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 3 * time.Second
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return os.ErrProcessDone
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func runGrouped(ctx context.Context, cmd *exec.Cmd, res *Result, stdoutLimit int, stdoutPath string) {
	armProcessGroup(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	runErr := cmd.Run()
	res.StdoutBytes = out.Len()
	res.StderrBytes = errb.Len()
	res.StdoutTail = tail(out.String(), stdoutLimit)
	res.StderrTail = tail(errb.String(), stderrLimit)
	if stdoutPath != "" && out.Len() > stdoutLimit {
		buf := out.Bytes()
		if len(buf) > outputStoreLimit {
			buf = buf[:outputStoreLimit]
		}
		if err := os.MkdirAll(filepath.Dir(stdoutPath), 0o755); err == nil {
			if writeErr := os.WriteFile(stdoutPath, append([]byte(nil), buf...), 0o600); writeErr == nil {
				res.StdoutStored = len(buf)
			}
		}
	}
	applyPassport(res)
	if errors.Is(ctx.Err(), context.Canceled) {
		res.Status = "cancelled"
		res.Error = "cancelled"
		res.ExitCode = -1
		return
	}
	if ee, ok := runErr.(*exec.ExitError); ok {
		res.ExitCode = ee.ExitCode()
	} else if runErr != nil {
		res.ExitCode = -1
		res.Error = runErr.Error()
	}
	if runErr != nil {
		res.Status = "error"
	}
}

func executeTask(c *Config, dc *DiskClient, t *Task, artDir string) Result {
	return executeTaskCtx(context.Background(), c, dc, t, artDir)
}

func executeTaskCtx(parent context.Context, c *Config, dc *DiskClient, t *Task, artDir string) (res Result) {
	if parent == nil {
		parent = context.Background()
	}
	res.ID = t.ID
	res.Status = "ok"
	res.StartedAt = time.Now().Format(time.RFC3339)
	defer func() { res.FinishedAt = time.Now().Format(time.RFC3339) }()

	switch t.Action {
	case "context":
		res.Context = buildContext(c)
		return
	case "file":
		if t.Op != "publish" {
			if msg := pathBlock(c, t.Local); msg != "" {
				res.Status, res.Error = "error", msg
				return
			}
		}
		if t.Op == "publish" {
			remote, link, err := publishDiskFile(dc, t.Remote)
			if err != nil {
				res.Status, res.Error = "error", err.Error()
				return
			}
			res.StdoutTail = link + "\n" + remote
			return
		}
		acquireTransfer(c, t.Op, t.ID)
		defer releaseTransfer(t.Op)
		ctx, cancel := fileContext(t.TimeoutSec)
		defer cancel()
		ctx, hint := withProgressHint(ctx)
		progress := newFileProgress()
		note := ""
		if cleaned, nerr := normalizeDiskPath(t.Remote); nerr == nil {
			note = diskTrimNote(t.Remote, cleaned)
		}
		noteTransfer(t.ID, t.Op, t.Local, t.Remote, "working", "0%", 0, 0)
		openBundle(c, t.ID, t.Op, t.Local, t.Remote)
		if fileRunHook != nil {
			fileRunHook()
		}
		var n int64
		var local, remote string
		err := runPausableTransfer(t.ID, ctx, func(runCtx context.Context) error {
			var runErr error
			n, local, remote, runErr = transferFile(runCtx, dc, t.Op, t.Local, t.Remote, func(done, total int64) {
				noteTransfer(t.ID, t.Op, t.Local, t.Remote, "working", fileMoveMessage(progress, hint, done, total), done, total)
			})
			return runErr
		})
		if err != nil {
			status := "failed"
			if errors.Is(err, context.Canceled) {
				status = "cancelled"
			}
			settleBundle(c, t.ID, err)
			noteTransfer(t.ID, t.Op, local, remote, status, err.Error(), 0, 0)
			res.Status, res.Error = "error", err.Error()
			if status == "cancelled" {
				res.Error = "cancelled"
			} else {
				res.Error = joinNote(note, res.Error)
			}
			return
		}
		settleBundle(c, t.ID, nil)
		noteTransfer(t.ID, t.Op, local, remote, "completed", fileStatusMessage(n, n), n, n)
		res.StdoutTail = joinNote(note, fmt.Sprintf("%s %d bytes\n%s\n%s", t.Op, n, local, remote))
		return
	case "shell":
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
		if msg := shellBlock(c, t, artDir); msg != "" {
			res.Status, res.Error = "error", msg
			return
		}
		path, err := exec.LookPath(t.Command[0])
		if err != nil {
			res.Status, res.Error = "error", "command not found: "+t.Command[0]
			return
		}
		ctx, cancel := context.WithTimeout(parent, taskTimeout(t.TimeoutSec))
		defer cancel()
		release := trackProcCancel(t.ID, cancel)
		defer release()
		need := decideShell(t.Command, shellCageFor(c, t, artDir), loadShellRules(c))
		if need != nil {
			openShellNeed(ctx, c, t, artDir, path, need, &res)
			return
		}
		runShellCommand(ctx, c, t, artDir, path, nil, &res)
		if sandboxStopped(&res) {
			openShellNeed(ctx, c, t, artDir, path, escapeNeed(true), &res)
		}
		return
	case "routine":
		if !pluginAllowed(c, t.Routine) {
			res.Status, res.Error = "error", "plugin disabled: "+t.Routine
			return
		}
		if msg := spotlightScope(c, t.Routine, t.Args); msg != "" {
			res.Status, res.Error = "error", msg
			return
		}
		if msg := lookScope(c, t.Routine, t.Args); msg != "" {
			res.Status, res.Error = "error", msg
			return
		}
		if m, ok := loadPlugin(filepath.Join(c.WorkDir, "plugins"), t.Routine); ok && m.Kind == "service" {
			res.Status, res.Error = "error", "plugin is a service: "+t.Routine
			return
		}
		rp := c.routinePath(t.Routine)
		if _, err := os.Stat(rp); err != nil {
			res.Status, res.Error = "error", "routine not installed: "+t.Routine
			return
		}
		args := t.Args
		if len(args) == 0 {
			args = []byte("{}")
		}
		ctx, cancel := context.WithTimeout(parent, taskTimeout(t.TimeoutSec))
		defer cancel()
		release := trackProcCancel(t.ID, cancel)
		defer release()
		cmd := exec.CommandContext(ctx, rp)
		cmd.Stdin = bytes.NewReader(args)
		// notify пишет список в рабочую папку агента и иначе не знает, куда.
		cmd.Env = append(artifactEnv(artDir), "GOAGENT_WORKDIR="+c.WorkDir)
		runGrouped(ctx, cmd, &res, routineStdoutLimit, t.StdoutPath)
		return
	default:
		res.Status, res.Error = "error", "unknown action: "+t.Action
		return
	}
}

func uploadArtifacts(c *Config, dc *DiskClient) {
	_ = uploadArtifactDir(c, dc, filepath.Join(c.WorkDir, "artifacts"))
}

func uploadArtifactDir(c *Config, dc *DiskClient, artDir string) error {
	entries, err := os.ReadDir(artDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var first error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Join(artDir, e.Name())
		f, err := os.Open(p)
		if err != nil {
			logf(c.WorkDir, "artifact open %s: %v", e.Name(), err)
			if first == nil {
				first = err
			}
			continue
		}
		dst := c.ResultsDir() + "/artifacts/" + e.Name()
		err = dc.Upload(dst, f)
		f.Close()
		if err != nil {
			logf(c.WorkDir, "artifact upload failed (%s): %v", e.Name(), err)
			if first == nil {
				first = err
			}
			continue
		}
		if err := os.Remove(p); err != nil {
			logf(c.WorkDir, "artifact remove %s: %v", e.Name(), err)
		}
		logf(c.WorkDir, "artifact uploaded: %s", e.Name())
	}
	return first
}

func saveOutbox(c *Config, it Item, res Result) error {
	if err := os.MkdirAll(outboxDir(c), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(savedTask{Path: it.Path, Name: it.Name, Result: res}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(outboxFile(c, it.Path), append(b, '\n'), 0o600)
}

func publishSaved(c *Config, dc *DiskClient, s savedTask) error {
	b, err := json.MarshalIndent(s.Result, "", "  ")
	if err != nil {
		return err
	}
	name := strings.TrimSuffix(s.Name, ".json") + ".result.json"
	if err := dc.Upload(c.ResultsDir()+"/"+name, bytes.NewReader(b)); err != nil {
		return fmt.Errorf("result upload: %w", err)
	}
	if err := uploadArtifactDir(c, dc, taskArtifactDir(c, s.Path)); err != nil {
		return err
	}
	return nil
}

// flushOutbox догружает готовые отчёты. Адресное задание удаляется только после
// записи в state.json. Задание из tasks/_all на Диске остаётся.
func flushOutbox(c *Config, dc *DiskClient, st *State, statePath string) {
	entries, err := os.ReadDir(outboxDir(c))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(outboxDir(c), e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			logf(c.WorkDir, "outbox read %s: %v", e.Name(), err)
			continue
		}
		var saved savedTask
		if err := json.Unmarshal(b, &saved); err != nil {
			logf(c.WorkDir, "outbox parse %s: %v", e.Name(), err)
			continue
		}
		if err := publishSaved(c, dc, saved); err != nil {
			logf(c.WorkDir, "task %s will retry upload: %v", saved.Name, err)
			continue
		}
		st.Processed[saved.Path] = true
		if err := saveState(statePath, st); err != nil {
			logf(c.WorkDir, "state save: %v", err)
			continue
		}
		if err := os.Remove(p); err != nil {
			logf(c.WorkDir, "outbox remove %s: %v", e.Name(), err)
		}
		_ = os.RemoveAll(taskArtifactDir(c, saved.Path))
		if !strings.HasPrefix(saved.Path, c.AllTasksDir()+"/") {
			if err := dc.Delete(saved.Path); err != nil {
				logf(c.WorkDir, "task delete failed: %v", err)
			}
		}
		logf(c.WorkDir, "task done: %s status=%s", saved.Result.ID, saved.Result.Status)
	}
}

// processTask выполняет задание один раз и кладёт отчёт в outbox.
// Ошибка здесь — только скачивание или запись локального файла: команду можно повторить.
func processTask(c *Config, dc *DiskClient, it Item) error {
	raw, err := dc.Download(it.File)
	if err != nil {
		logf(c.WorkDir, "task: %s", it.Name)
		return fmt.Errorf("download: %w", err)
	}
	artDir := taskArtifactDir(c, it.Path)
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		return err
	}
	var res Result
	var t Task
	if err := json.Unmarshal(raw, &t); err != nil {
		logf(c.WorkDir, "task: %s", it.Name)
		name := strings.TrimSuffix(it.Name, ".json")
		now := time.Now().Format(time.RFC3339)
		res = Result{
			ID: name, Status: "error", ExitCode: -1,
			StartedAt: now, FinishedAt: now,
			Error: "invalid task json",
		}
	} else {
		if t.ID == "" {
			t.ID = strings.TrimSuffix(it.Name, ".json")
		}
		note := strings.TrimSpace(t.Description)
		if note == "" {
			logf(c.WorkDir, "task: %s", it.Name)
		} else {
			logf(c.WorkDir, "task: %s — %s", it.Name, note)
		}
		if t.Action == "file" {
			if _, loaded := runningDiskTasks.LoadOrStore(it.Path, struct{}{}); loaded {
				return nil
			}
			go runDiskFileTask(c, dc, it, t, artDir)
			return nil
		}
		if t.Action == "chain" {
			if _, loaded := runningDiskTasks.LoadOrStore(it.Path, struct{}{}); loaded {
				return nil
			}
			go runDiskChainTask(c, dc, it, t)
			return nil
		}
		if t.Action == "shell" && diskTaskRunning(it.Path) {
			return nil
		}
		res = executeTask(c, dc, &t, artDir)
		res.Description = note
		if res.Status == "hold" {
			if _, loaded := runningDiskTasks.LoadOrStore(it.Path, struct{}{}); loaded {
				return nil
			}
			go finishDiskShell(c, dc, it, t, artDir, res.Hold, note)
			return nil
		}
	}
	if err := saveOutbox(c, it, res); err != nil {
		return err
	}
	return nil
}

// runDiskFileTask не держит опрос: сердцебиение, страница и следующие задания
// идут, пока файл едет. Отчёт попадает в outbox и уходит на Диск следующим опросом.
func runDiskFileTask(c *Config, dc *DiskClient, it Item, t Task, artDir string) {
	defer runningDiskTasks.Delete(it.Path)
	res := executeTask(c, dc, &t, artDir)
	res.Description = strings.TrimSpace(t.Description)
	if err := saveOutbox(c, it, res); err != nil {
		logf(c.WorkDir, "task %s will retry: %v", it.Name, err)
	}
}
