package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Кодирование живёт в агенте, как передача файла: прогресс, пауза и остановка
// видны на странице. HandBrakeCLI лежит в tools/ рабочей папки, не в плагине.
// Пауза — остановка процесса сигналом, стоп его обрывает. Выходной файл
// выбирается рядом с исходником и никогда не затирает уже существующий.

func handbrakeTool() mcpTool {
	return mcpTool{
		Name:  "handbrake",
		Title: "Кодирование",
		Description: "Кодирует локальный файл через HandBrakeCLI из tools/. " +
			"action encode ставит цепочку: input и preset, remote необязателен. " +
			"С remote второй шаг — выгрузка на Диск. " +
			"Имена пресетов — ресурс goagent://handbrake-presets. " +
			"action pause и stop — с id цепочки.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"encode", "presets", "help", "pause", "stop"}},
				"input":  map[string]any{"type": "string", "description": "Локальный файл. Можно с ~."},
				"preset": map[string]any{"type": "string", "description": "Имя пресета из goagent://handbrake-presets"},
				"remote": map[string]any{"type": "string", "description": "Папка или файл disk:/ куда положить результат. Пусто — только локально"},
				"id":     map[string]any{"type": "string", "description": "id задания для pause и stop"},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func handbrakeCall(c *Config, dc *DiskClient, id, args json.RawMessage) ([]byte, error) {
	var p struct {
		Action string `json:"action"`
		Input  string `json:"input"`
		Preset string `json:"preset"`
		Remote string `json:"remote"`
		ID     string `json:"id"`
	}
	if err := unmarshalExact(args, &p); err != nil || p.Action == "" {
		return rpcFail(id, rpcInvalidParams, "action is required")
	}
	switch p.Action {
	case "help":
		return rpcOK(id, toolText(handbrakeHelp, map[string]any{"status": "ok"}, false))
	case "presets":
		text, err := handbrakePresets(c)
		if err != nil {
			return rpcOK(id, toolText(err.Error(), map[string]any{"status": "error"}, true))
		}
		return rpcOK(id, toolText(text, map[string]any{"status": "ok", "text": text}, false))
	case "pause":
		jobID := strings.TrimSpace(p.ID)
		if jobID == "" || (!pauseChain(jobID) && !pauseTransfer(jobID)) {
			return rpcFail(id, rpcInvalidParams, "nothing to pause")
		}
		return rpcOK(id, toolText("пауза "+jobID, map[string]any{"id": jobID, "status": "paused"}, false))
	case "stop":
		jobID := strings.TrimSpace(p.ID)
		if jobID == "" || (!cancelChain(jobID) && !stopTransfer(c, jobID)) {
			return rpcFail(id, rpcInvalidParams, "nothing to stop")
		}
		return rpcOK(id, toolText("остановка "+jobID, map[string]any{"id": jobID, "status": "cancelled"}, false))
	case "encode":
		rememberHandbrake(c, p.Input, p.Preset, p.Remote)
		return startHandbrake(c, dc, id, p.Input, p.Preset, p.Remote)
	default:
		return rpcFail(id, rpcInvalidParams, "unknown action")
	}
}

const handbrakeHelp = `HandBrakeCLI лежит в tools/ рабочей папки. Нет файла — кодирование не стартует.
JSON-файлы рядом с ним подключаются как свои пресеты. Имя — поле PresetName.
encode: input — локальный файл, preset — имя из action presets.
Выход кладётся рядом с исходником: имя.hb.mp4. Если имя занято — имя.hb-2.mp4 и дальше. Исходник и чужие файлы не перезаписываются.
remote — папка или файл disk:/. encode ставит цепочку: кодирование, а с remote ещё выгрузку. Кодирование само передачу не запускает. Занятое имя на Диске получает суффикс -2.
Прогресс виден на странице. pause и stop принимают id цепочки. Пауза замирает процесс, стоп обрывает его и удаляет незаконченный файл.
Свои -i и -o не передаются: выход выбирает агент. Описание опций CLI: https://handbrake.fr/docs/en/1.1.0/cli/cli-guide.html`

func handbrakeBin(c *Config) (string, error) {
	if c == nil || c.WorkDir == "" {
		return "", fmt.Errorf("нет рабочей папки")
	}
	path := filepath.Join(c.WorkDir, "tools", "HandBrakeCLI")
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return "", fmt.Errorf("нет %s", path)
	}
	return path, nil
}

var (
	presetCacheMu   sync.Mutex
	presetCacheKey  string
	presetCacheText string
)

func handbrakePresetBody(c *Config) string {
	text, err := handbrakePresetCached(c)
	if err != nil {
		return err.Error()
	}
	return text
}

func handbrakePresetCached(c *Config) (string, error) {
	bin, err := handbrakeBin(c)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(bin)
	if err != nil {
		return "", err
	}
	key := bin + "\n" + st.ModTime().UTC().Format(time.RFC3339Nano)
	for _, file := range handbrakePresetFiles(bin) {
		if info, err := os.Stat(file); err == nil {
			key += "\n" + file + "\n" + info.ModTime().UTC().Format(time.RFC3339Nano)
		}
	}
	presetCacheMu.Lock()
	if key == presetCacheKey && presetCacheText != "" {
		text := presetCacheText
		presetCacheMu.Unlock()
		return text, nil
	}
	presetCacheMu.Unlock()
	text, err := handbrakePresets(c)
	if err != nil {
		return "", err
	}
	presetCacheMu.Lock()
	presetCacheKey = key
	presetCacheText = text
	presetCacheMu.Unlock()
	return text, nil
}

func handbrakePresets(c *Config) (string, error) {
	bin, err := handbrakeBin(c)
	if err != nil {
		return "", err
	}
	cmd := handbrakeCommand(bin, "--preset-list")
	// Список пресетов HandBrake печатает в stderr вместе со своим журналом.
	out, err := cmd.CombinedOutput()
	names := appendPresetNames(parsePresetNames(string(out)), presetNamesBeside(bin))
	if len(names) == 0 {
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("пресеты не прочитаны")
	}
	return strings.Join(names, "\n"), nil
}

func parsePresetNames(out string) []string {
	var names []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "     ") {
			continue
		}
		name := strings.TrimSpace(line)
		if name == "" || strings.HasSuffix(name, "/") || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// handbrakeCommand добавляет JSON-пресеты из каталога HandBrakeCLI.
// Без --preset-import-file имя из PresetName для -Z не существует.
func handbrakeCommand(bin string, args ...string) *exec.Cmd {
	var all []string
	for _, file := range handbrakePresetFiles(bin) {
		all = append(all, "--preset-import-file", file)
	}
	all = append(all, args...)
	return hbCommand(bin, all...)
}

func handbrakePresetFiles(bin string) []string {
	entries, err := os.ReadDir(filepath.Dir(bin))
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		path := filepath.Join(filepath.Dir(bin), e.Name())
		if len(presetNamesFromJSON(path)) == 0 {
			continue
		}
		files = append(files, path)
	}
	sort.Strings(files)
	return files
}

func presetNamesBeside(bin string) []string {
	var names []string
	for _, file := range handbrakePresetFiles(bin) {
		names = appendPresetNames(names, presetNamesFromJSON(file))
	}
	return names
}

func presetNamesFromJSON(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var root struct {
		PresetList []json.RawMessage `json:"PresetList"`
	}
	if json.Unmarshal(b, &root) != nil {
		return nil
	}
	var names []string
	for _, item := range root.PresetList {
		names = append(names, presetLeafNames(item)...)
	}
	return names
}

func presetLeafNames(raw json.RawMessage) []string {
	var node struct {
		PresetName    string            `json:"PresetName"`
		Folder        bool              `json:"Folder"`
		ChildrenArray []json.RawMessage `json:"ChildrenArray"`
	}
	if json.Unmarshal(raw, &node) != nil {
		return nil
	}
	if node.Folder {
		var names []string
		for _, child := range node.ChildrenArray {
			names = append(names, presetLeafNames(child)...)
		}
		return names
	}
	name := strings.TrimSpace(node.PresetName)
	if name == "" {
		return nil
	}
	return []string{name}
}

func appendPresetNames(base, extra []string) []string {
	seen := map[string]bool{}
	for _, name := range base {
		seen[name] = true
	}
	for _, name := range extra {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		base = append(base, name)
	}
	return base
}

func handbrakeOutput(input string) (string, error) {
	dir := filepath.Dir(input)
	stem := strings.TrimSuffix(filepath.Base(input), filepath.Ext(input))
	stem = strings.TrimSpace(stem)
	if stem == "" || stem == "." {
		stem = "clip"
	}
	for n := 1; n < 1000; n++ {
		name := stem + ".hb.mp4"
		if n > 1 {
			name = fmt.Sprintf("%s.hb-%d.mp4", stem, n)
		}
		path := filepath.Join(dir, name)
		if path == input {
			continue
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path, nil
		}
	}
	return "", fmt.Errorf("нет свободного имени рядом с файлом")
}

func freeRemoteName(remote, base string, taken func(string) bool) (string, error) {
	remote = strings.TrimRight(strings.TrimSpace(remote), "/")
	if remote == "" || base == "" {
		return "", fmt.Errorf("remote path is empty")
	}
	last := remote[strings.LastIndex(remote, "/")+1:]
	dest := remote + "/" + base
	if strings.Contains(last, ".") {
		dest = remote
	}
	if taken == nil {
		taken = func(string) bool { return false }
	}
	if !taken(dest) {
		return dest, nil
	}
	ext := filepath.Ext(dest)
	stem := strings.TrimSuffix(dest, ext)
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s-%d%s", stem, n, ext)
		if !taken(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("нет свободного имени на Диске")
}

func startHandbrake(c *Config, dc *DiskClient, rpcID json.RawMessage, input, preset, remote string) ([]byte, error) {
	id, err := startHandbrakeChain(c, dc, input, preset, remote)
	if err != nil {
		return rpcFail(rpcID, rpcInvalidParams, err.Error())
	}
	return rpcOK(rpcID, toolText(id, map[string]any{"id": id, "status": "working"}, false))
}

// startHandbrakeChain — вход кодирования: страница и инструмент handbrake.
// Шаги те же, что у цепочки со страницы. Выгрузку ставит шаг file, не кодирование.
func startHandbrakeChain(c *Config, dc *DiskClient, input, preset, remote string) (string, error) {
	if _, err := handbrakeBin(c); err != nil {
		return "", err
	}
	path := expandPath(strings.TrimSpace(input))
	if msg := pathBlock(c, path); msg != "" {
		return "", fmt.Errorf("%s", msg)
	}
	steps, err := chainFromForm(c, input, preset, remote)
	if err != nil {
		return "", err
	}
	return startChain(c, dc, "", "кодирование "+filepath.Base(path), steps)
}

func launchHandbrake(c *Config, input, preset, owner string) (string, error) {
	input = expandPath(strings.TrimSpace(input))
	preset = strings.TrimSpace(preset)
	if input == "" || preset == "" || strings.HasPrefix(preset, "-") {
		return "", &fileArgError{"input and preset are required"}
	}
	if msg := pathBlock(c, input); msg != "" {
		return "", &fileArgError{msg}
	}
	st, err := os.Stat(input)
	if err != nil || st.IsDir() {
		return "", &fileArgError{"input file is missing"}
	}
	if _, err := handbrakeBin(c); err != nil {
		return "", &fileArgError{err.Error()}
	}
	output, err := handbrakeOutput(input)
	if err != nil {
		return "", &fileArgError{err.Error()}
	}
	id := "hb-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	now := time.Now().Format(time.RFC3339)
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working", StatusMessage: "0%",
		CreatedAt: now, LastUpdatedAt: now,
		TTL:          int64((24 * time.Hour) / time.Millisecond),
		PollInterval: c.PollIntervalSec * 1000,
	}}
	if err := saveMCPTask(c, rec); err != nil {
		return "", err
	}
	noteTransfer(id, "handbrake", output, input, "working", "0%", 0, 100)
	watchHandbrake(id)
	go func() {
		if owner == "" {
			acquireEncodeTurn(id)
			defer releaseEncodeTurn(id)
		}
		defer finishHandbrakeWatch(id)
		runHandbrake(c, id, input, preset, output)
	}()
	return id, nil
}

var (
	hbCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command(name, args...)
	}
	chainUpload = startChainedUpload
	remoteTaken = func(dc *DiskClient, path string) bool {
		ok, _ := diskFileExists(dc, path)
		return ok
	}
	hbProcs      sync.Map
	hbAfterStart func(id string)
	hbIdleMu     sync.Mutex
	hbIdle       = map[string]chan struct{}{}
)

// watchHandbrake отмечается до горутины, чтобы отмена и тест видели процесс
// сразу после старта, а не после того как он успеет дойти до Store.
func watchHandbrake(id string) {
	ch := make(chan struct{})
	hbIdleMu.Lock()
	hbIdle[id] = ch
	hbIdleMu.Unlock()
}

func finishHandbrakeWatch(id string) {
	hbIdleMu.Lock()
	ch := hbIdle[id]
	delete(hbIdle, id)
	hbIdleMu.Unlock()
	if ch != nil {
		close(ch)
	}
}

type hbProc struct {
	pid    int
	mu     sync.Mutex
	paused bool
	held   bool
}

var renderHeld sync.Map

func (p *hbProc) signal(sig syscall.Signal) error {
	if p == nil || p.pid <= 0 {
		return fmt.Errorf("no process")
	}
	return syscall.Kill(-p.pid, sig)
}

func runHandbrake(c *Config, id, input, preset, output string) {
	defer hbProcs.Delete(id)
	defer fileCancels.Delete(id)
	bin, err := handbrakeBin(c)
	if err != nil {
		finishHandbrake(c, id, output, err)
		return
	}
	cmd := handbrakeCommand(bin, "-i", input, "-o", output, "-Z", preset)
	cmd.Stdout = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, pipeErr := cmd.StderrPipe()
	if pipeErr != nil {
		finishHandbrake(c, id, output, pipeErr)
		return
	}
	if err := waitRenderIdle(id); err != nil {
		finishHandbrake(c, id, output, err)
		return
	}
	if err := cmd.Start(); err != nil {
		finishHandbrake(c, id, output, err)
		return
	}
	if hbAfterStart != nil {
		hbAfterStart(id)
	}
	proc := &hbProc{pid: cmd.Process.Pid}
	hbProcs.Store(id, proc)
	stop := context.CancelFunc(func() {
		_ = proc.signal(syscall.SIGCONT)
		_ = proc.signal(syscall.SIGTERM)
	})
	fileCancels.Store(id, stop)
	// Остановка могла прийти раньше, чем процесс отметился. Иначе sleep остаётся.
	if _, stopped := fileStopped.Load(id); stopped {
		stop()
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		readHandbrakeProgress(c, id, stderr)
	}()
	err = cmd.Wait()
	<-readDone
	if _, stopped := fileStopped.Load(id); stopped {
		err = context.Canceled
	}
	if err == nil {
		info, statErr := os.Stat(output)
		if statErr != nil || info.Size() == 0 {
			err = fmt.Errorf("кодирование не создало файл")
		}
	}
	if err != nil {
		_ = os.Remove(output)
	}
	finishHandbrake(c, id, output, err)
}

func readHandbrakeProgress(c *Config, id string, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	// HandBrake обновляет строку через \r и перевод строки пишет только в конце.
	sc.Split(scanHandbrakeLine)
	for sc.Scan() {
		msg, pct, ok := parseHandbrakeProgress(sc.Text())
		if !ok {
			continue
		}
		if _, paused := filePaused.Load(id); paused {
			continue
		}
		if _, held := renderHeld.Load(id); held {
			continue
		}
		if _, stopped := fileStopped.Load(id); stopped {
			continue
		}
		noteTransfer(id, "", "", "", "working", msg, int64(pct), 100)
		_ = updateMCPTask(c, id, func(rec *storedTask) error {
			if taskTerminal(rec.Task.Status) || rec.Task.Status == "paused" {
				return nil
			}
			rec.Task.Status = "working"
			rec.Task.StatusMessage = msg
			rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
			return nil
		})
	}
}

var (
	hbPct = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?) %`)
	hbFPS = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?) fps`)
	hbETA = regexp.MustCompile(`ETA ([0-9]+h[0-9]+m[0-9]+s)`)
)

func scanHandbrakeLine(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		if b == '\r' || b == '\n' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func parseHandbrakeProgress(line string) (string, int, bool) {
	if !strings.Contains(line, "Encoding:") {
		return "", 0, false
	}
	m := hbPct.FindStringSubmatch(line)
	if m == nil {
		return "", 0, false
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return "", 0, false
	}
	pct := int(f)
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	msg := strconv.Itoa(pct) + "%"
	if fps := hbFPS.FindStringSubmatch(line); fps != nil {
		msg += " · " + fps[1] + " fps"
	}
	if eta := hbETA.FindStringSubmatch(line); eta != nil {
		if text := formatHBETA(eta[1]); text != "" {
			msg += " · осталось " + text
		}
	}
	return msg, pct, true
}

func formatHBETA(s string) string {
	var h, m, sec int
	if _, err := fmt.Sscanf(s, "%dh%dm%ds", &h, &m, &sec); err != nil {
		return ""
	}
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%d ч %d мин", h, m)
	case h > 0:
		return fmt.Sprintf("%d ч", h)
	case m > 0 && sec > 0:
		return fmt.Sprintf("%d мин %d с", m, sec)
	case m > 0:
		return fmt.Sprintf("%d мин", m)
	case sec > 0:
		return fmt.Sprintf("%d с", sec)
	default:
		return ""
	}
}

func finishHandbrake(c *Config, id, output string, runErr error) {
	var status, message string
	text := output
	_ = updateMCPTask(c, id, func(rec *storedTask) error {
		if taskTerminal(rec.Task.Status) {
			status = rec.Task.Status
			message = rec.Task.StatusMessage
			return nil
		}
		rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
		if runErr != nil {
			if runErr == context.Canceled {
				rec.Task.Status = "cancelled"
				rec.Task.StatusMessage = "cancelled"
			} else {
				rec.Task.Status = "failed"
				rec.Task.StatusMessage = runErr.Error()
			}
			raw, _ := json.Marshal(toolText(rec.Task.StatusMessage, map[string]any{"status": "error"}, true))
			rec.Result = raw
			status = rec.Task.Status
			message = rec.Task.StatusMessage
			return nil
		}
		rec.Task.Status = "completed"
		rec.Task.StatusMessage = "100%"
		raw, _ := json.Marshal(toolText(text, map[string]any{
			"status": "ok", "output": output,
		}, false))
		rec.Result = raw
		status = rec.Task.Status
		message = rec.Task.StatusMessage
		return nil
	})
	if status != "" {
		noteTransfer(id, "", "", "", status, message, 100, 100)
	}
}

func pauseHandbrake(id string) bool {
	v, ok := hbProcs.Load(id)
	if !ok {
		return false
	}
	p := v.(*hbProc)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.paused {
		if err := p.signal(syscall.SIGSTOP); err != nil {
			return false
		}
		p.paused = true
	}
	filePaused.Store(id, struct{}{})
	noteTransfer(id, "", "", "", "paused", "пауза", 0, 0)
	return true
}

func resumeHandbrake(id string) bool {
	v, ok := hbProcs.Load(id)
	if !ok {
		return false
	}
	p := v.(*hbProc)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.paused {
		return false
	}
	p.paused = false
	filePaused.Delete(id)
	if renderBusy.Load() {
		p.held = true
		renderHeld.Store(id, struct{}{})
		noteTransfer(id, "", "", "", "working", "ждёт рендер", 0, 100)
		return true
	}
	if err := p.signal(syscall.SIGCONT); err != nil {
		p.paused = true
		filePaused.Store(id, struct{}{})
		return false
	}
	p.held = false
	renderHeld.Delete(id)
	noteTransfer(id, "", "", "", "working", "продолжение", 0, 100)
	return true
}

func waitRenderIdle(id string) error {
	for renderBusy.Load() {
		if _, stopped := fileStopped.Load(id); stopped {
			return context.Canceled
		}
		noteTransfer(id, "", "", "", "working", "ждёт рендер", 0, 0)
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

func holdHandbrakeForRender(busy bool) {
	hbProcs.Range(func(key, val any) bool {
		id, _ := key.(string)
		p, _ := val.(*hbProc)
		if id == "" || p == nil {
			return true
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if busy {
			if p.held {
				return true
			}
			p.held = true
			renderHeld.Store(id, struct{}{})
			if !p.paused {
				_ = p.signal(syscall.SIGSTOP)
				noteTransfer(id, "", "", "", "working", "ждёт рендер", 0, 0)
			}
			return true
		}
		if !p.held {
			return true
		}
		p.held = false
		renderHeld.Delete(id)
		if !p.paused {
			_ = p.signal(syscall.SIGCONT)
			noteTransfer(id, "", "", "", "working", "продолжение", 0, 100)
		}
		return true
	})
}

func startChainedUpload(c *Config, dc *DiskClient, local, remote string) (string, error) {
	info, err := os.Stat(local)
	if err != nil || info.IsDir() {
		return "", err
	}
	id := "file-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	now := time.Now().Format(time.RFC3339)
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working", StatusMessage: "0%",
		CreatedAt: now, LastUpdatedAt: now,
		TTL:          int64((24 * time.Hour) / time.Millisecond),
		PollInterval: c.PollIntervalSec * 1000,
	}}
	if err := saveMCPTask(c, rec); err != nil {
		return "", err
	}
	openBundle(c, id, "upload", local, remote)
	noteTransfer(id, "upload", local, remote, "working", "0%", 0, info.Size())
	ctx, cancel := fileContext(0)
	go func() {
		defer cancel()
		runFileTask(c, dc, id, "upload", local, remote, info.Size(), nil, ctx)
	}()
	return id, nil
}

func diskFileExists(dc *DiskClient, path string) (bool, error) {
	if dc == nil {
		return false, fmt.Errorf("no disk")
	}
	code, b, err := dc.api("GET", "/v1/disk/resources", url.Values{"path": {path}, "fields": {"type"}}, nil, "")
	if err != nil {
		return false, err
	}
	if code == 404 {
		return false, nil
	}
	if code != 200 {
		return false, fmt.Errorf("stat %s: http %d", path, code)
	}
	var meta struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &meta) != nil {
		return true, nil
	}
	return meta.Type == "file", nil
}
