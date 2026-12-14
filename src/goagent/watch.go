package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Сводка, статус передач и наблюдение за рендером — встроенные инструменты MCP.
// Они живут в агенте, потому что скорость передачи, мост Resolve и токен Диска
// есть только у процесса. Один короткий ответ заменяет серию вопросов.

func digestTool() mcpTool {
	return mcpTool{
		Name:        "digest",
		Title:       "Сводка машины",
		Description: "Короткий отчёт: место, аптайм, новые файлы, передачи, лог. only оставляет названные строки.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"only": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string", "enum": []string{"disk", "uptime", "files", "transfers", "log"}},
					"description": "Какие строки вернуть. Пусто — все.",
				},
			},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func transferStatusTool() mcpTool {
	return mcpTool{
		Name:        "transfer-status",
		Title:       "Статус передач",
		Description: "Живые передачи: статус, процент и скорость. since — метка времени, в ответ только более поздние.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"since": map[string]any{"type": "string", "description": "Момент RFC3339. Пусто — все передачи."},
			},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func renderWatchTool() mcpTool {
	return mcpTool{
		Name:  "render-watch",
		Title: "Рендер",
		Description: "Идёт ли рендер Resolve. Когда наблюдение включено, финал и ошибка " +
			"пишут уведомление. Цепочку этот вызов не ставит. Аргументы не нужны.",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func runDigestTool(c *Config, st *State, statePath string, args json.RawMessage) (map[string]any, *toolRPCError) {
	var p struct {
		Only []string `json:"only"`
	}
	if err := unmarshalExact(args, &p); err != nil {
		return nil, &toolRPCError{rpcInvalidParams, "arguments must match the tool schema"}
	}
	text, err := filterDigest(buildDigest(c), p.Only)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	if err := appendNotification(c, "сводка", text, digestLevel(text), ""); err != nil {
		return toolText(text+"\nуведомление: "+err.Error(), map[string]any{"status": "ok", "text": text}, false), nil
	}
	if st != nil {
		st.DigestLast = time.Now().Format(time.RFC3339)
		_ = saveState(statePath, st)
	}
	return toolText(text, map[string]any{"status": "ok", "text": text}, false), nil
}

func runTransferStatusTool(c *Config, args json.RawMessage) (map[string]any, *toolRPCError) {
	var p struct {
		Since string `json:"since"`
	}
	if err := unmarshalExact(args, &p); err != nil {
		return nil, &toolRPCError{rpcInvalidParams, "arguments must match the tool schema"}
	}
	var since time.Time
	if strings.TrimSpace(p.Since) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(p.Since))
		if err != nil {
			return nil, &toolRPCError{rpcInvalidParams, "since must be RFC3339"}
		}
		since = parsed
	}
	text := buildTransferStatus(c, since)
	return toolText(text, map[string]any{"status": "ok", "text": text}, false), nil
}

func runRenderWatchTool(c *Config) (map[string]any, *toolRPCError) {
	dir, preset, remote, _ := renderSnapshot(c)
	rememberRender(c, dir, preset, remote, "")
	statePath := agentStatePath(c)
	st := loadState(statePath)
	text := runRenderWatch(c, st, statePath, true)
	return toolText(text, map[string]any{"status": "ok", "text": text}, false), nil
}

func runScheduledDigest(c *Config, st *State, statePath string, now time.Time) {
	if !digestDue(c, st, now) {
		return
	}
	text := buildDigest(c)
	if err := appendNotification(c, "сводка", text, digestLevel(text), ""); err != nil {
		logf(c.WorkDir, "digest: %v", err)
	} else {
		logf(c.WorkDir, "digest: %s", oneLine(text))
	}
	st.DigestLast = now.Format(time.RFC3339)
	if err := saveState(statePath, st); err != nil {
		logf(c.WorkDir, "state save: %v", err)
	}
}

var digestMu sync.Mutex

func setDigest(c *Config, at string, hours int, dirs []string) {
	if c == nil {
		return
	}
	digestMu.Lock()
	c.DigestAt = at
	c.DigestHours = hours
	c.DigestDirs = append([]string(nil), dirs...)
	digestMu.Unlock()
}

func digestSnapshot(c *Config) (string, int, []string) {
	if c == nil {
		return "", 0, nil
	}
	digestMu.Lock()
	defer digestMu.Unlock()
	return c.DigestAt, c.DigestHours, append([]string(nil), c.DigestDirs...)
}

func digestDue(c *Config, st *State, now time.Time) bool {
	if c == nil || st == nil {
		return false
	}
	at, hours, _ := digestSnapshot(c)
	var last time.Time
	if st.DigestLast != "" {
		parsed, err := time.Parse(time.RFC3339, st.DigestLast)
		if err == nil {
			last = parsed
		}
	}
	if at != "" {
		clock, err := time.Parse("15:04", at)
		if err != nil {
			return false
		}
		slot := time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
		if now.Before(slot) {
			return false
		}
		return last.IsZero() || last.Before(slot)
	}
	if hours <= 0 {
		return false
	}
	if last.IsZero() {
		return true
	}
	return now.Sub(last) >= time.Duration(hours)*time.Hour
}

func digestLevel(text string) string {
	if strings.Contains(text, "лог: 0 ошибок") && strings.Contains(text, "0 с ошибкой") {
		return "ok"
	}
	return "error"
}

func buildDigest(c *Config) string {
	var lines []string
	if free, mount, err := diskFree(c.WorkDir); err != nil {
		lines = append(lines, "диск: не удалось узнать")
	} else {
		lines = append(lines, "диск: "+formatBytesShort(free)+" свободно на "+mount)
	}
	lines = append(lines, "аптайм: "+compactUptime(readUptime()))
	_, _, dirs := digestSnapshot(c)
	if len(dirs) == 0 {
		lines = append(lines, "новые за сутки: каталоги не заданы")
	} else {
		var parts []string
		for _, dir := range dirs {
			n, cut := countNewFiles(dir, time.Now().Add(-24*time.Hour), 20000)
			item := filepath.Base(dir) + " " + strconv.Itoa(n)
			if cut {
				item += "+"
			}
			parts = append(parts, item)
		}
		lines = append(lines, "новые за сутки: "+strings.Join(parts, ", "))
	}
	lines = append(lines, "передачи: "+transferCounts(c))
	n := countLogErrors(filepath.Join(c.WorkDir, "goagent.log"), time.Now().Add(-24*time.Hour))
	lines = append(lines, "лог: "+strconv.Itoa(n)+" ошибок за сутки")
	return strings.Join(lines, "\n")
}

func filterDigest(text string, only []string) (string, error) {
	if len(only) == 0 {
		return text, nil
	}
	want := map[string]bool{}
	for _, name := range only {
		switch name {
		case "disk", "uptime", "files", "transfers", "log":
			want[name] = true
		default:
			return "", fmt.Errorf("unknown digest part: %s", name)
		}
	}
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if want[digestSection(line)] {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), nil
}

func digestSection(line string) string {
	switch {
	case strings.HasPrefix(line, "диск:"):
		return "disk"
	case strings.HasPrefix(line, "аптайм:"):
		return "uptime"
	case strings.HasPrefix(line, "новые за сутки:"):
		return "files"
	case strings.HasPrefix(line, "передачи:"):
		return "transfers"
	case strings.HasPrefix(line, "лог:"):
		return "log"
	default:
		return ""
	}
}

func transferCounts(c *Config) string {
	lines := transferLines(c)
	active, bad := 0, 0
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "working "), strings.HasPrefix(line, "paused "):
			active++
		case strings.HasPrefix(line, "failed "), strings.HasPrefix(line, "cancelled "):
			bad++
		}
	}
	return strconv.Itoa(active) + " едет, " + strconv.Itoa(bad) + " с ошибкой"
}

func buildTransferStatus(c *Config, since time.Time) string {
	lines := transferLinesSince(c, since)
	if len(lines) == 0 {
		return "передач нет"
	}
	if len(lines) > 12 {
		extra := len(lines) - 12
		lines = append(lines[:12], "ещё "+strconv.Itoa(extra))
	}
	return strings.Join(lines, "\n")
}

type transferRow struct {
	text string
	at   time.Time
}

func transferLines(c *Config) []string {
	return transferLinesSince(c, time.Time{})
}

func transferLinesSince(c *Config, since time.Time) []string {
	var lines []string
	for _, row := range transferRows(c) {
		if !since.IsZero() && (row.at.IsZero() || !row.at.After(since)) {
			continue
		}
		lines = append(lines, row.text)
	}
	return lines
}

func transferRows(c *Config) []transferRow {
	live := listTransfers()
	seen := map[string]bool{}
	var rows []transferRow
	for _, v := range live {
		seen[v.ID] = true
		name := filepath.Base(v.Local)
		if name == "" || name == "." {
			name = filepath.Base(v.Remote)
		}
		detail := v.Message
		if detail == "" && v.Total > 0 {
			detail = strconv.FormatInt(v.Done*100/v.Total, 10) + "%"
		}
		rows = append(rows, transferRow{text: strings.TrimSpace(v.Status + " " + v.Op + " " + name + " " + detail), at: v.Updated})
	}
	for _, meta := range listBundles(c) {
		if seen[meta.ID] {
			continue
		}
		seen[meta.ID] = true
		done := partialSize(meta.Partial)
		detail := meta.Status
		if meta.Size > 0 && done > 0 {
			detail = formatBytesShort(done) + "/" + formatBytesShort(meta.Size)
		}
		at, _ := time.Parse(time.RFC3339, meta.Updated)
		rows = append(rows, transferRow{text: strings.TrimSpace(meta.Status + " " + meta.Op + " " + filepath.Base(meta.Local) + " " + detail), at: at})
	}
	if c != nil {
		entries, _ := os.ReadDir(filepath.Join(c.WorkDir, "uploads"))
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			path := filepath.Join(c.WorkDir, "uploads", e.Name())
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var s uploadSession
			if json.Unmarshal(b, &s) != nil || s.Remote == "" {
				continue
			}
			var at time.Time
			if info, err := e.Info(); err == nil {
				at = info.ModTime()
			}
			rows = append(rows, transferRow{text: "upload ждёт " + filepath.Base(s.Remote) + " " + formatBytesShort(s.Size), at: at})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].text < rows[j].text })
	return rows
}

func partialSize(path string) int64 {
	if path == "" {
		return 0
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return 0
	}
	return st.Size()
}

func countNewFiles(dir string, since time.Time, limit int) (int, bool) {
	n := 0
	seen := 0
	truncated := false
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		seen++
		if seen > limit {
			truncated = true
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if !info.ModTime().Before(since) {
			n++
		}
		return nil
	})
	return n, truncated
}

func countLogErrors(path string, since time.Time) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	if len(b) > 512<<10 {
		b = b[len(b)-512<<10:]
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if len(line) < 20 {
			continue
		}
		ts, err := time.ParseInLocation("2006-01-02 15:04:05", line[:19], time.Local)
		if err != nil || ts.Before(since) {
			continue
		}
		msg := strings.ToLower(line[19:])
		if strings.Contains(msg, "error") || strings.Contains(msg, "failed") {
			n++
		}
	}
	return n
}

var (
	dfRunner = func(path string) (string, error) {
		out, err := exec.Command("df", "-kP", path).Output()
		return string(out), err
	}
	uptimeRunner = func() string {
		out, err := exec.Command("uptime").Output()
		if err != nil {
			return ""
		}
		return string(out)
	}
	renderingProbe = probeResolveRendering
	publishUpload  = func(dc *DiskClient, remote string, body []byte) error {
		if dc == nil {
			return fmt.Errorf("no disk")
		}
		return dc.Upload(remote, bytes.NewReader(body))
	}
)

func diskFree(path string) (int64, string, error) {
	if path == "" {
		path = "."
	}
	out, err := dfRunner(path)
	if err != nil {
		return 0, "", err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return 0, "", fmt.Errorf("df")
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 6 {
		return 0, "", fmt.Errorf("df")
	}
	avail, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return 0, "", err
	}
	return avail * 1024, strings.Join(fields[5:], " "), nil
}

func readUptime() string { return uptimeRunner() }

func compactUptime(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "up "); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.Index(s, " user"); i >= 0 {
		s = strings.TrimRight(s[:i], " ")
		if j := strings.LastIndex(s, ","); j >= 0 {
			if _, err := strconv.Atoi(strings.TrimSpace(s[j+1:])); err == nil {
				s = s[:j]
			}
		}
	}
	for _, cut := range []string{",  load", ", load"} {
		if i := strings.Index(s, cut); i >= 0 {
			s = s[:i]
		}
	}
	s = strings.Trim(s, " ,")
	if s == "" {
		return "неизвестно"
	}
	return s
}

func formatBytesShort(n int64) string {
	if n < 0 {
		n = 0
	}
	units := []string{"Б", "КБ", "МБ", "ГБ", "ТБ"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 || v >= 10 {
		return strconv.FormatInt(int64(v), 10) + " " + units[i]
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + " " + units[i]
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " · ")
	if len(s) > 240 {
		return s[:240]
	}
	return s
}

// resolveRenderScript читает флаг рендера и JobStatus очереди.
// Песочница run_script уже даёт project. Файлов и сети скрипт не трогает.
const resolveRenderScript = `
rendering = False
jobs = []
if project is not None:
    rendering = bool(project.IsRenderingInProgress())
    for job in project.GetRenderJobList() or []:
        jid = job.get("JobId")
        st = project.GetRenderJobStatus(jid) or {}
        names = job.get("OutputFilename") or ""
        if isinstance(names, (list, tuple)):
            names = "\n".join(str(x) for x in names if x)
        jobs.append({
            "id": jid or "",
            "name": job.get("RenderJobName") or "",
            "status": st.get("JobStatus") or "",
            "percent": st.get("CompletionPercentage") or 0,
            "error": st.get("Error") or "",
            "dir": job.get("TargetDir") or "",
            "file": names if isinstance(names, str) else "",
        })
result = {"rendering": rendering, "jobs": jobs}
`

type resolveJob struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Error   string `json:"error"`
	Dir     string `json:"dir"`
	File    string `json:"file"`
	Percent int    `json:"percent"`
}

type resolveRender struct {
	Rendering bool
	Known     bool
	Jobs      []resolveJob
}

func probeResolveRendering() resolveRender {
	if sup == nil {
		return resolveRender{}
	}
	args, err := json.Marshal(map[string]any{"script": resolveRenderScript, "timeout": 15})
	if err != nil {
		return resolveRender{}
	}
	logCall := sup.c == nil || !sup.c.MCPLogSkipRender
	res, callErr, ok := sup.forwardBridge("davinci-resolve__run_script", args, logCall)
	if !ok || callErr != nil || res == nil || res["isError"] == true {
		return resolveRender{}
	}
	return parseResolveRender(toolResultText(res))
}

func parseResolveRender(s string) resolveRender {
	var wrap struct {
		Result struct {
			Rendering bool         `json:"rendering"`
			Jobs      []resolveJob `json:"jobs"`
		} `json:"result"`
		Rendering bool         `json:"rendering"`
		Jobs      []resolveJob `json:"jobs"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(s)), &wrap) != nil {
		return resolveRender{}
	}
	out := resolveRender{Rendering: wrap.Rendering, Jobs: wrap.Jobs, Known: true}
	if wrap.Result.Rendering || len(wrap.Result.Jobs) > 0 || strings.Contains(s, `"result"`) {
		out.Rendering = wrap.Result.Rendering
		out.Jobs = wrap.Result.Jobs
	}
	return out
}

func toolResultText(res map[string]any) string {
	blocks, _ := res["content"].([]any)
	var b strings.Builder
	for _, block := range blocks {
		m, _ := block.(map[string]any)
		if text, ok := m["text"].(string); ok {
			b.WriteString(text)
		}
	}
	return b.String()
}

var renderMu sync.Mutex

type renderWatchView struct {
	On        bool   `json:"on"`
	Rendering bool   `json:"rendering"`
	Known     bool   `json:"known"`
	Detail    string `json:"detail,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Dir       string `json:"dir,omitempty"`
}

var (
	renderWatchMu    sync.Mutex
	renderWatchState renderWatchView
)

func noteRenderWatch(c *Config, rendering, known bool, detail string, outcome *string) {
	dir, _, _, on := renderSnapshot(c)
	renderWatchMu.Lock()
	prevOutcome := renderWatchState.Outcome
	next := renderWatchView{
		On: on, Rendering: on && known && rendering, Known: known, Detail: detail, Outcome: prevOutcome, Dir: dir,
	}
	if outcome != nil {
		next.Outcome = *outcome
	}
	changed := renderWatchState != next
	renderWatchState = next
	renderWatchMu.Unlock()
	if changed {
		notifyResource("goagent://render")
	}
}

func renderResourceText() string {
	renderWatchMu.Lock()
	v := renderWatchState
	renderWatchMu.Unlock()
	if !v.On && !v.Rendering && v.Detail == "" {
		return "рендер не наблюдают"
	}
	state := "стоп"
	if v.Rendering {
		state = "рендер"
	}
	if v.Detail == "" {
		return state
	}
	return state + " " + v.Detail
}

func renderWatchCard(c *Config) renderWatchView {
	_, _, _, on := renderSnapshot(c)
	renderWatchMu.Lock()
	v := renderWatchState
	renderWatchMu.Unlock()
	if !on {
		v.On = false
		v.Rendering = false
		return v
	}
	v.On = true
	if v.Detail == "" {
		dir, _, _, _ := renderSnapshot(c)
		v.Dir = dir
		v.Detail = "ждёт сигнал DaVinci"
	}
	return v
}

func stopRenderWatch(c *Config, configPath string) error {
	return setRenderWatch(c, configPath, false)
}

func setRenderWatch(c *Config, configPath string, on bool) error {
	if c != nil {
		renderMu.Lock()
		c.RenderWatch = on
		renderMu.Unlock()
	}
	blank := ""
	if on {
		noteRenderWatch(c, false, false, "", &blank)
	} else {
		noteRenderWatch(c, false, false, "остановлено", &blank)
	}
	if configPath == "" {
		return nil
	}
	return saveRenderWatch(configPath, on)
}

func setRender(c *Config, dir, preset, remote string, enable bool) {
	if c == nil {
		return
	}
	renderMu.Lock()
	defer renderMu.Unlock()
	c.RenderDir = expandPath(strings.TrimSpace(dir))
	c.RenderPreset = strings.TrimSpace(preset)
	c.RenderUpload = strings.TrimSpace(remote)
	if enable {
		c.RenderWatch = true
	}
}

func renderSnapshot(c *Config) (dir, preset, remote string, watch bool) {
	if c == nil {
		return "", "", "", false
	}
	renderMu.Lock()
	defer renderMu.Unlock()
	return c.RenderDir, c.RenderPreset, c.RenderUpload, c.RenderWatch
}

func runRenderWatch(c *Config, st *State, statePath string, fromTool bool) string {
	if c == nil || st == nil {
		return "рендер: нет состояния"
	}
	dir, _, _, watch := renderSnapshot(c)
	if !watch {
		setRenderBusy(false)
		blank := ""
		noteRenderWatch(c, false, false, "остановлено", &blank)
		if !fromTool {
			return "наблюдение выключено"
		}
		probe := renderingProbe()
		if !probe.Known {
			return "наблюдение выключено, мост не ответил"
		}
		if probe.Rendering {
			return "наблюдение выключено, рендер идёт"
		}
		return "наблюдение выключено, рендер не идёт"
	}
	if st.RenderSeen == nil {
		st.RenderSeen = map[string]string{}
	}
	var notes []string
	var outcome *string
	probe := renderingProbe()
	if probe.Known {
		if probe.Rendering {
			st.RenderWasOn = true
			if st.RenderSince == "" {
				st.RenderSince = time.Now().Add(-2 * time.Minute).Format(time.RFC3339)
			}
		}
		busy := probe.Rendering || (st.RenderWasOn && jobsPending(probe.Jobs))
		setRenderBusy(busy)
		if busy {
			st.RenderJobs = rememberSessionJobs(st.RenderJobs, probe.Jobs)
			if probe.Rendering {
				notes = append(notes, "рендер идёт")
			} else {
				notes = append(notes, "очередь ждёт")
			}
			blank := ""
			outcome = &blank
		} else if st.RenderWasOn {
			st.RenderJobs = rememberSessionJobs(st.RenderJobs, probe.Jobs)
			ok, line := renderVerdict(st.RenderJobs, probe.Jobs)
			ready := renderReadyPaths(dir, probe.Jobs, parseRenderSince(st))
			st.RenderJobs = nil
			st.RenderSig = nil
			st.RenderWasOn = false
			st.RenderSince = ""
			if !ok {
				noteRenderStopped(c, st, line, ready)
				notes = append(notes, "стоп "+line)
				s := "стоп: " + line
				outcome = &s
			} else {
				noteRenderFinished(c, st, ready)
				bit := finishBit(ready)
				bit += " · " + line
				notes = append(notes, bit)
				s := "финиш: " + line
				outcome = &s
				logf(c.WorkDir, "render status: %s", oneLine(line))
			}
		} else {
			notes = append(notes, "рендер не идёт")
		}
	} else {
		notes = append(notes, "мост не ответил")
	}
	if err := saveState(statePath, st); err != nil && c.WorkDir != "" {
		logf(c.WorkDir, "state save: %v", err)
	}
	text := "наблюдение включено"
	if len(notes) > 0 {
		text = strings.Join(notes, "\n")
	}
	noteRenderWatch(c, probe.Rendering, probe.Known, text, outcome)
	return text
}

// rememberSessionJobs копит задания сессии. Без id остаётся метка "*":
// финал без JobStatus цепочку не соберёт.
func rememberSessionJobs(prev map[string]string, jobs []resolveJob) map[string]string {
	out := map[string]string{}
	for id, status := range prev {
		if id != "*" {
			out[id] = status
		}
	}
	for _, j := range jobs {
		if j.ID == "" {
			continue
		}
		out[j.ID] = j.Status
	}
	if len(out) == 0 {
		out["*"] = "Rendering"
	}
	return out
}

func jobsPending(jobs []resolveJob) bool {
	for _, j := range jobs {
		switch j.Status {
		case "Ready", "Rendering", "Ready for background render", "Ready to remotely render":
			return true
		}
	}
	return false
}

func finishBit(files []string) string {
	switch len(files) {
	case 0:
		return "финиш"
	case 1:
		return "финиш " + filepath.Base(files[0])
	default:
		return "финиш " + strconv.Itoa(len(files))
	}
}

// renderVerdict пускает цепочку только если каждое замеченное задание Complete.
// Failed, Cancelled и пропавшее из очереди задание — стоп, файл мог оборваться.
func renderVerdict(tracked map[string]string, jobs []resolveJob) (bool, string) {
	if len(tracked) == 0 || (tracked["*"] == "Rendering" && len(tracked) == 1) {
		return false, "статус неизвестен"
	}
	byID := map[string]resolveJob{}
	for _, j := range jobs {
		byID[j.ID] = j
	}
	var ids []string
	for id := range tracked {
		if id == "*" {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return false, "статус неизвестен"
	}
	allComplete := true
	var lines []string
	for _, id := range ids {
		j, ok := byID[id]
		if !ok {
			allComplete = false
			lines = append(lines, "нет в очереди")
			continue
		}
		if j.Status != "Complete" {
			allComplete = false
		}
		lines = append(lines, jobStatusLine(j))
	}
	return allComplete, strings.Join(lines, "; ")
}

func jobStatusLine(j resolveJob) string {
	bit := j.Status
	if bit == "" {
		bit = "нет статуса"
	}
	if j.Error != "" {
		bit += " — " + oneLine(j.Error)
	}
	if j.Name != "" {
		return j.Name + ": " + bit
	}
	return bit
}

func noteRenderStopped(c *Config, st *State, line string, files []string) {
	if c == nil {
		return
	}
	fresh := freshRenderFiles(st, files)
	if err := appendEncodeNote(c, "ошибка рендера", line, "error", fresh); err != nil {
		logf(c.WorkDir, "render notify: %v", err)
	}
	rememberTold(st, fresh)
	logf(c.WorkDir, "render stopped: %s", oneLine(line))
}

// isTranscodeName — выход HandBrake рядом с рендером: имя.hb.mp4 и имя.hb-2.mp4.
// Такой файл наблюдение не подхватывает, иначе кодирование запускает само себя.
func isTranscodeName(name string) bool {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if strings.HasSuffix(base, ".hb") {
		return true
	}
	i := strings.LastIndex(base, ".hb-")
	if i < 0 {
		return false
	}
	n := base[i+4:]
	if n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func fileSig(path string) string {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() <= 0 {
		return ""
	}
	return strconv.FormatInt(st.Size(), 10) + ":" + strconv.FormatInt(st.ModTime().Unix(), 10)
}

func jobOutputPaths(j resolveJob) []string {
	raw := strings.TrimSpace(j.File)
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ';'
	})
	var out []string
	dir := strings.TrimSpace(j.Dir)
	for _, name := range parts {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if filepath.IsAbs(name) {
			out = append(out, name)
			continue
		}
		if dir == "" {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

func underDir(root, path string) bool {
	root = filepath.Clean(strings.TrimSpace(root))
	path = filepath.Clean(strings.TrimSpace(path))
	if root == "" || root == "." || path == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func skipRenderName(path string) bool {
	base := filepath.Base(path)
	return strings.HasPrefix(base, ".") || isTranscodeName(base) || strings.HasSuffix(base, ".part") || strings.HasSuffix(base, ".download")
}

func parseRenderSince(st *State) time.Time {
	if st == nil || st.RenderSince == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, st.RenderSince)
	if err != nil {
		return time.Time{}
	}
	return t
}

// resolveMoreSuffix — хвост OutputFilename, когда Resolve пишет несколько файлов
// и в имени оставляет только одно: «клип.mov and more».
const resolveMoreSuffix = " and more"

func resolveMoreName(name string) (first string, more bool) {
	name = strings.TrimSpace(name)
	if !strings.HasSuffix(name, resolveMoreSuffix) {
		return name, false
	}
	first = strings.TrimSpace(strings.TrimSuffix(name, resolveMoreSuffix))
	return first, first != ""
}

// renderReadyPaths берёт пути Complete-заданий. Размер файла не смотрит.
// «имя and more» путём не считается: это файлы прямо в TargetDir, изменённые в сессии.
func renderReadyPaths(dir string, jobs []resolveJob, since time.Time) []string {
	seen := map[string]bool{}
	var ready []string
	add := func(path string) {
		if seen[path] || !underDir(dir, path) || skipRenderName(path) {
			return
		}
		seen[path] = true
		ready = append(ready, path)
	}
	for _, j := range jobs {
		if j.Status != "Complete" {
			continue
		}
		for _, path := range jobOutputPaths(j) {
			first, more := resolveMoreName(filepath.Base(path))
			if !more {
				add(path)
				continue
			}
			found := filesInRenderDir(filepath.Dir(path), since)
			if len(found) == 0 {
				add(filepath.Join(filepath.Dir(path), first))
				continue
			}
			for _, extra := range found {
				add(extra)
			}
		}
	}
	return ready
}

func filesInRenderDir(dir string, since time.Time) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if skipRenderName(path) {
			continue
		}
		if !since.IsZero() {
			info, err := e.Info()
			if err != nil || info.ModTime().Before(since) {
				continue
			}
		}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func freshRenderFiles(st *State, files []string) []string {
	var fresh []string
	for _, local := range files {
		if st != nil && st.RenderSeen[local] == "told:"+fileSig(local) {
			continue
		}
		fresh = append(fresh, local)
	}
	return fresh
}

func rememberTold(st *State, files []string) {
	if st == nil {
		return
	}
	if st.RenderSeen == nil {
		st.RenderSeen = map[string]string{}
	}
	for _, local := range files {
		st.RenderSeen[local] = "told:" + fileSig(local)
	}
}

func noteRenderFinished(c *Config, st *State, files []string) {
	if c == nil {
		return
	}
	_, _, _, watch := renderSnapshot(c)
	if !watch {
		return
	}
	fresh := freshRenderFiles(st, files)
	if len(files) > 0 && len(fresh) == 0 {
		return
	}
	text := "Рендер закончился"
	switch len(fresh) {
	case 1:
		text = "Готово: " + filepath.Base(fresh[0])
	default:
		if len(fresh) > 1 {
			text = "Готово: " + strconv.Itoa(len(fresh))
		}
	}
	if err := appendEncodeNote(c, "рендер закончился", text, "ok", fresh); err != nil {
		logf(c.WorkDir, "render notify: %v", err)
	}
	rememberTold(st, fresh)
}

func renderEncodeSteps(files []string, preset, upload string) []chainStep {
	preset = strings.TrimSpace(preset)
	upload = strings.TrimSpace(upload)
	var steps []chainStep
	for _, file := range files {
		if preset != "" {
			steps = append(steps, chainStep{Action: "handbrake", Input: file, Preset: preset})
		}
		if upload != "" {
			step := chainStep{Action: "file", Op: "upload", Remote: upload}
			if preset == "" {
				step.Local = file
			}
			steps = append(steps, step)
		}
	}
	return steps
}

func startRenderBatch(c *Config, dc *DiskClient, files []string, preset, upload string) (string, error) {
	steps := renderEncodeSteps(files, preset, upload)
	if len(steps) == 0 {
		return "", fmt.Errorf("нужен пресет или папка на Диске")
	}
	return startChain(c, dc, "", renderChainTitle(files), steps)
}

func renderChainTitle(files []string) string {
	if len(files) == 1 {
		return "рендер " + filepath.Base(files[0])
	}
	return "рендер " + strconv.Itoa(len(files))
}
