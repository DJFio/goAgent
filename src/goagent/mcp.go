package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MCP — сообщения JSON-RPC по спецификации 2025-11-25.
// Первый способ — POST /mcp, второй — тот же адрес через обратный SSH.
// Файловый канал — файл запроса в requests/ и файл ответа с тем же именем в responses/.
// sampling, elicitation и roots сюда не входят.
// Подписка есть у allowlist, передач и рендера.
// Уже запущенные shell и рутина останавливаются: notifications/cancelled и tasks/cancel.

const (
	mcpProtocol        = "2025-11-25"
	rpcParseError      = -32700
	rpcInvalidRequest  = -32600
	rpcMethodNotFound  = -32601
	rpcInvalidParams   = -32602
	rpcInternal        = -32603
	rpcRequestCanceled = -32800
)

var mcpProtocols = map[string]bool{
	"2025-11-25": true,
	"2025-06-18": true,
	"2025-03-26": true,
}

func (c *Config) MCPDir() string       { return c.BaseFolder + "/mcp/" + c.MachineID }
func (c *Config) MCPRequests() string  { return c.MCPDir() + "/requests" }
func (c *Config) MCPResponses() string { return c.MCPDir() + "/responses" }
func (c *Config) MCPNotes() string     { return c.MCPDir() + "/notifications" }
func (c *Config) MCPAllRequests() string {
	return c.BaseFolder + "/mcp/_all/requests"
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErrorBody   `json:"error,omitempty"`
}

type mcpSaved struct {
	Path   string          `json:"path"`
	Name   string          `json:"name"`
	Body   json.RawMessage `json:"body"`
	ArtDir string          `json:"art_dir,omitempty"`
	Delete bool            `json:"delete"`
}

type mcpTaskState struct {
	TaskID        string `json:"taskId"`
	Status        string `json:"status"`
	StatusMessage string `json:"statusMessage,omitempty"`
	CreatedAt     string `json:"createdAt"`
	LastUpdatedAt string `json:"lastUpdatedAt"`
	TTL           int64  `json:"ttl"`
	PollInterval  int    `json:"pollInterval,omitempty"`
}

type storedTask struct {
	Task   mcpTaskState    `json:"task"`
	Result json.RawMessage `json:"result,omitempty"`
}

type mcpIncoming struct {
	Item     Item
	Raw      []byte
	Msg      rpcMessage
	Bad      string
	WaitTask bool
}

func mcpOutboxDir(c *Config) string { return filepath.Join(c.WorkDir, "mcp-outbox") }

func mcpOutboxFile(c *Config, requestPath string) string {
	return filepath.Join(mcpOutboxDir(c), taskKey(requestPath)+".json")
}

func mcpArtDir(c *Config, requestPath string) string {
	return filepath.Join(mcpOutboxDir(c), taskKey(requestPath)+"-artifacts")
}

// liveArtDirs — каталоги, которые прямо сейчас нужны команде.
// Пустую папку без этой отметки и без очереди outbox можно удалить.
var liveArtDirs sync.Map

func holdArtDir(path string) func() {
	if path == "" {
		return func() {}
	}
	liveArtDirs.Store(path, struct{}{})
	return func() { liveArtDirs.Delete(path) }
}

func dropEmptyDir(path string) {
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) > 0 {
		return
	}
	_ = os.Remove(path)
}

func sweepEmptyMCPArtifacts(c *Config) {
	if c == nil {
		return
	}
	dir := mcpOutboxDir(c)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	kept := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var saved mcpSaved
		if json.Unmarshal(b, &saved) == nil && saved.ArtDir != "" {
			kept[saved.ArtDir] = true
		}
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if kept[path] {
			continue
		}
		if _, held := liveArtDirs.Load(path); held {
			continue
		}
		dropEmptyDir(path)
	}
}

func processMCP(c *Config, dc *DiskClient, st *State, statePath string) {
	flushMCPOutbox(c, dc, st, statePath)
	var batch []mcpIncoming
	cancelled := map[string]bool{}
	for _, dir := range []string{c.MCPRequests(), c.MCPAllRequests()} {
		items, err := dc.List(dir)
		if err != nil {
			logf(c.WorkDir, "mcp list %s: %v", dir, err)
			continue
		}
		for _, it := range items {
			if it.Type != "file" || filepath.Ext(it.Name) != ".json" {
				continue
			}
			if st.Processed[it.Path] {
				continue
			}
			if _, err := os.Stat(mcpOutboxFile(c, it.Path)); err == nil {
				continue
			}
			raw, err := dc.Download(it.File)
			if err != nil {
				logf(c.WorkDir, "mcp %s will retry: %v", it.Name, err)
				continue
			}
			inc := mcpIncoming{Item: it, Raw: raw}
			if !jsonObject(raw) || json.Unmarshal(raw, &inc.Msg) != nil {
				inc.Bad = "parse error"
			} else if inc.Msg.Method == "notifications/cancelled" {
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				_ = json.Unmarshal(inc.Msg.Params, &p)
				if key := idKey(p.RequestID); key != "" {
					cancelled[key] = true
				}
				cancelRunningRequest(p.RequestID)
			}
			batch = append(batch, inc)
		}
	}
	sort.Slice(batch, func(i, j int) bool {
		if batch[i].Item.Name == batch[j].Item.Name {
			return batch[i].Item.Path < batch[j].Item.Path
		}
		return batch[i].Item.Name < batch[j].Item.Name
	})
	// Уведомления разбираются раньше запросов: initialized в этом же опросе
	// уже открывает tools/list, даже если файл уведомления назван позже.
	var requests []mcpIncoming
	for _, inc := range batch {
		if inc.Bad == "" && isNotification(inc.Msg) {
			handleNotification(c, st, "file", inc.Msg)
			st.Processed[inc.Item.Path] = true
			if err := saveState(statePath, st); err != nil {
				logf(c.WorkDir, "state save: %v", err)
				continue
			}
			if strings.HasPrefix(inc.Item.Path, c.MCPRequests()+"/") {
				if err := dc.Delete(inc.Item.Path); err != nil {
					logf(c.WorkDir, "mcp delete %s: %v", inc.Item.Name, err)
				}
			}
			continue
		}
		requests = append(requests, inc)
	}
	for _, inc := range requests {
		body, err := dispatchMCP(c, dc, st, inc, cancelled)
		if errors.Is(err, errTaskPending) {
			continue
		}
		if err != nil {
			logf(c.WorkDir, "mcp %s will retry: %v", inc.Item.Name, err)
			continue
		}
		saved := mcpSaved{
			Path:   inc.Item.Path,
			Name:   inc.Item.Name,
			Body:   body,
			Delete: strings.HasPrefix(inc.Item.Path, c.MCPRequests()+"/"),
		}
		if inc.Msg.Method == "tools/call" && !responseTaskWorking(body) {
			saved.ArtDir = mcpArtDir(c, inc.Item.Path)
		}
		if err := saveMCPOutbox(c, saved); err != nil {
			logf(c.WorkDir, "mcp outbox %s: %v", inc.Item.Name, err)
		}
	}
	flushMCPOutbox(c, dc, st, statePath)
	syncMCPCatalog(c, dc, st, statePath)
}

func responseTaskWorking(body []byte) bool {
	var env struct {
		Result struct {
			Task struct {
				Status string `json:"status"`
			} `json:"task"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &env) != nil {
		return false
	}
	return env.Result.Task.Status == "working"
}

func isNotification(msg rpcMessage) bool {
	return strings.HasPrefix(msg.Method, "notifications/")
}

func handleNotification(c *Config, st *State, via string, msg rpcMessage) {
	logMCP(c, via, msg.Method, msg.Params)
	if msg.Method == "notifications/initialized" {
		st.MCPInitialized = true
		logf(c.WorkDir, "mcp: initialized")
	}
}

func mcpVia(path string) string {
	if strings.HasPrefix(path, "mcp-http/") {
		return "http"
	}
	return "file"
}

// logMCP пишет команду в консоль и в goagent.log, если mcp_log включён.
func logMCP(c *Config, via, method string, params json.RawMessage) {
	if c == nil || !c.MCPLog || method == "" {
		return
	}
	text := mcpParamsText(params)
	if text == "" {
		logf(c.WorkDir, "mcp %s %s", via, method)
		return
	}
	logf(c.WorkDir, "mcp %s %s %s", via, method, text)
}

func mcpParamsText(params json.RawMessage) string {
	raw := bytes.TrimSpace(params)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		raw = buf.Bytes()
	} else {
		raw = bytes.Join(bytes.Fields(raw), []byte(" "))
	}
	const max = 2000
	if len(raw) <= max {
		return string(raw)
	}
	cut := raw[:max]
	for len(cut) > 0 && cut[len(cut)-1]&0xC0 == 0x80 {
		cut = cut[:len(cut)-1]
	}
	return string(cut) + "…"
}

func dispatchMCP(c *Config, dc *DiskClient, st *State, inc mcpIncoming, cancelled map[string]bool) ([]byte, error) {
	if inc.Msg.Method != "" {
		logMCP(c, mcpVia(inc.Item.Path), inc.Msg.Method, inc.Msg.Params)
	}
	if inc.Bad != "" {
		return rpcFail(nil, rpcParseError, "parse error")
	}
	msg := inc.Msg
	if msg.JSONRPC != "2.0" || msg.Method == "" || len(msg.ID) == 0 {
		return rpcFail(msg.ID, rpcInvalidRequest, "invalid request")
	}
	if cancelled[idKey(msg.ID)] && msg.Method != "initialize" {
		return rpcFail(msg.ID, rpcRequestCanceled, "cancelled")
	}
	if msg.Method != "initialize" && msg.Method != "ping" && !st.MCPInitialized {
		return rpcFail(msg.ID, rpcInvalidRequest, "server not initialized")
	}
	switch msg.Method {
	case "ping":
		return rpcOK(msg.ID, map[string]any{})
	case "initialize":
		return mcpInitialize(c, msg)
	case "tools/list":
		if err := rejectCursor(msg.Params); err != nil {
			return rpcFail(msg.ID, rpcInvalidParams, err.Error())
		}
		return rpcOK(msg.ID, map[string]any{"tools": mcpTools(c)})
	case "tools/call":
		return mcpCallTool(c, dc, st, inc)
	case "resources/list":
		if err := rejectCursor(msg.Params); err != nil {
			return rpcFail(msg.ID, rpcInvalidParams, err.Error())
		}
		return rpcOK(msg.ID, map[string]any{"resources": mcpResources(c)})
	case "resources/templates/list":
		if err := rejectCursor(msg.Params); err != nil {
			return rpcFail(msg.ID, rpcInvalidParams, err.Error())
		}
		return rpcOK(msg.ID, map[string]any{"resourceTemplates": mcpResourceTemplates()})
	case "resources/subscribe":
		return mcpSubscribe(msg, true)
	case "resources/unsubscribe":
		return mcpSubscribe(msg, false)
	case "completion/complete":
		return mcpComplete(c, dc, msg)
	case "resources/read":
		return mcpReadResource(c, msg)
	case "prompts/list":
		if err := rejectCursor(msg.Params); err != nil {
			return rpcFail(msg.ID, rpcInvalidParams, err.Error())
		}
		return rpcOK(msg.ID, map[string]any{"prompts": mcpPrompts(c)})
	case "prompts/get":
		return mcpGetPrompt(c, msg)
	case "logging/setLevel":
		return mcpSetLevel(st, msg)
	case "tasks/list":
		if err := rejectCursor(msg.Params); err != nil {
			return rpcFail(msg.ID, rpcInvalidParams, err.Error())
		}
		return rpcOK(msg.ID, map[string]any{"tasks": listMCPTasks(c)})
	case "tasks/get":
		return mcpGetTask(c, msg)
	case "tasks/result":
		return mcpTaskResult(c, msg, inc.WaitTask)
	case "tasks/cancel":
		return mcpCancelTask(c, msg)
	case "tasks/resume":
		return mcpResumeTask(c, dc, msg)
	default:
		return rpcFail(msg.ID, rpcMethodNotFound, "method not found: "+msg.Method)
	}
}

func mcpInitialize(c *Config, msg rpcMessage) ([]byte, error) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := decodeParams(msg.Params, &p); err != nil || p.ProtocolVersion == "" {
		return rpcFail(msg.ID, rpcInvalidParams, "protocolVersion is required")
	}
	chosen := p.ProtocolVersion
	if !mcpProtocols[chosen] {
		chosen = mcpProtocol
	}
	result := map[string]any{
		"protocolVersion": chosen,
		"capabilities": map[string]any{
			"logging":     map[string]any{},
			"prompts":     map[string]any{"listChanged": true},
			"resources":   map[string]any{"subscribe": true, "listChanged": true},
			"completions": map[string]any{},
			"tools":       map[string]any{"listChanged": true},
			"tasks": map[string]any{
				"list":   map[string]any{},
				"cancel": map[string]any{},
				"requests": map[string]any{
					"tools": map[string]any{"call": map[string]any{}},
				},
			},
		},
		"serverInfo":   map[string]any{"name": "goagent", "version": version},
		"instructions": mcpInstructions(c),
	}
	return rpcOK(msg.ID, result)
}

type mcpTool struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitempty"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"inputSchema"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
	Annotations  map[string]any `json:"annotations,omitempty"`
	Execution    map[string]any `json:"execution,omitempty"`
	// schemaRaw и upstream не уходят клиенту. Подпись каталога берёт сырую схему:
	// json.Marshal карты каждый раз меняет порядок ключей.
	upstream  string
	schemaRaw string
}

func mcpInstructions(c *Config) string {
	return "Доступ по порядку: MCP, обратный SSH, файловый MCP через Яндекс Диск, задания. Следующий способ — только если предыдущий не отвечает. " +
		"Имена программ — ресурс goagent://allowlist. Режим папок и точные пути — goagent://folders. Длинные правила — prompts/get, имя call-rules."
}

func callRulesText(c *Config) string {
	return "Доступ по порядку: MCP, обратный SSH, файловый MCP через Яндекс Диск, задания. Следующий способ — только если предыдущий не отвечает. " +
		"Файловый канал: mcp/" + c.MachineID + "/requests/ГГГГММДД-ЧЧММСС-смысл.json. Ответ с тем же именем — в responses/. " +
		"Сначала initialize, затем файл notifications/initialized. До этого только ping и initialize. " +
		"Опрос раз в " + fmt.Sprint(c.PollIntervalSec) + " с. Тот же путь второй раз не выполняется. " +
		"Аргументы бери из tools/list. shell — массив argv, первое имя только из goagent://allowlist, без пайпа и cd. " +
		"Имени нет в списке — command not in allowlist, программа не запускалась. " +
		"shell в клетке: запись вне cwd и сеть программы спрашиваются один раз и запоминаются. " +
		"sh -c, swift -e, find -exec, git -c и ssh ProxyCommand спрашиваются каждый запуск и не запоминаются. " +
		"Обрыв клетки — ошибка «песочница оборвала команду». shell_off убирает инструмент, ошибка shell disabled. " +
		"В текст ответа shell попадают последние " + fmt.Sprint(shellStdoutLimit) + " байт stdout, рутины — последние " + fmt.Sprint(routineStdoutLimit) +
		" байт, stderr — последние " + fmt.Sprint(stderrLimit) + " байт. " +
		"Если вывод длиннее, первая строка говорит, сколько байт показано. Полный stdout задания читается tasks/result с offset и limit, команда снова не запускается. " +
		"read читает строки одного файла. Отрицательный offset — с конца: -80 отдаёт последние строки, не больше limit. search ищет фразу в каталоге. " +
		"folder_allow и точные папки — ресурс goagent://folders и поле allow_dirs в context. Путь из этого списка не угадывай. " +
		"disk отдаёт пути на Диске: sort uploaded, modified, created или size. Скачивание каждого пути — file. " +
		"public качает публичную ссылку disk.yandex.ru или yadi.sk. local как у file, пустое — download_dir, по умолчанию ~/Downloads. Оба пути проверяются так же, как путь file. Каждый файл берёт слот загрузки. " +
		"compare сверяет прямые файлы папки на машине и папки на Диске по имени и размеру и ничего не копирует. " +
		"Пробел по краям пути Диска снимается. Отчёт начинается со строки «пробел по краям снят» и пишет имя, которое использовалось. " +
		"digest принимает only. transfer-status принимает since. Имена пресетов — ресурс goagent://handbrake-presets. " +
		"У шага chain поле keep: в ответ статуса попадает последний такой шаг. " +
		"Долгий вызов: поле task, статус в tasks/get, итог в tasks/result. " +
		"Остановить shell, рутину или файл: tasks/cancel или notifications/cancelled с тем же id. " +
		"Отменённую передачу файла продолжает tasks/resume с тем же taskId. " +
		"Контракт по файлам на Диске: agents/mcp.md. README людям. sampling, elicitation и roots нет."
}

func toolExecution() map[string]any {
	return map[string]any{"taskSupport": "optional"}
}

func toolOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"exit_code": map[string]any{"type": "integer"},
			"status":    map[string]any{"type": "string"},
		},
		"required": []string{"exit_code", "status"},
	}
}

func mcpTools(c *Config) []mcpTool {
	tools := []mcpTool{{
		Name:  "shell",
		Title: "Команда из белого списка",
		Description: "Команда без оболочки. command — массив argv, пример [\"git\",\"status\",\"--short\"]. " +
			"Первое имя — из ресурса goagent://allowlist. Пайп и cd не работают, каталог — поле cwd. " +
			"Запись вне cwd и сеть программы ждут согласия на машине. Папка config и пути из restricted не открываются. folder_allow открывает только allow_dirs.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"minItems":    1,
					"description": "Массив argv. Первое имя — из списка в описании инструмента, дальше аргументы. Не строка shell",
				},
				"cwd":         map[string]any{"type": "string", "description": "Каталог запуска, можно с ~. Это не cd в command"},
				"timeout_sec": map[string]any{"type": "integer", "description": "Предел в секундах. Поле опущено — 600"},
			},
			"required":             []string{"command"},
			"additionalProperties": false,
		},
		OutputSchema: toolOutputSchema(),
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
		Execution:    toolExecution(),
	}, readTool(), searchTool(), diskTool(), compareTool(), pluginsTool(), allowlistTool(), fileTool(), publicTool(), handbrakeTool(), chainTool(), disksTool(), digestTool(), transferStatusTool(), renderWatchTool()}
	if c != nil && c.ShellOff {
		kept := make([]mcpTool, 0, len(tools))
		for _, tool := range tools {
			if tool.Name != "shell" {
				kept = append(kept, tool)
			}
		}
		tools = kept
	}
	dir := filepath.Join(c.WorkDir, "plugins")
	for _, r := range installedRoutines(dir) {
		if r.Name == "shell" || r.Kind == "service" {
			continue
		}
		tools = append(tools, routineTool(dir, r))
	}
	if sup != nil {
		tools = append(tools, sup.bridgeTools()...)
	}
	return tools
}

func allowlistTool() mcpTool {
	return mcpTool{
		Name:  "allowlist",
		Title: "Белый список",
		Description: "Просит человека на машине подтвердить изменение белого списка. Сам список не меняет. " +
			"action — propose. add и remove — имена программ без пути. description — фраза для человека. " +
			"В ответе task со статусом working. Итог в tasks/result: после согласия список уже новый, отказ — ошибка и список прежний. " +
			"Пока вопрос открыт, второй propose не принимается. Отмена — tasks/cancel с тем же taskId.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":      map[string]any{"type": "string", "enum": []string{"propose"}},
				"description": map[string]any{"type": "string", "description": "Фраза, которую увидит человек"},
				"add":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Имена, которые добавить"},
				"remove":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Имена, которые убрать"},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
		Execution:   map[string]any{"taskSupport": "required"},
	}
}

func allowlistTaskID(inc mcpIncoming) string {
	id := strings.TrimSuffix(inc.Item.Name, ".json")
	if id == "" || id == "http" || strings.ContainsAny(id, `/\`) {
		key := strings.Trim(idKey(inc.Msg.ID), `"`)
		if key != "" && !strings.ContainsAny(key, `/\`) {
			id = key
		} else {
			id = strconv.FormatInt(time.Now().UnixNano(), 10)
		}
	}
	return "allowlist-" + id
}

func startAllowlistProposal(c *Config, inc mcpIncoming, args json.RawMessage) ([]byte, error) {
	var p struct {
		Action      string   `json:"action"`
		Description string   `json:"description"`
		Add         []string `json:"add"`
		Remove      []string `json:"remove"`
	}
	if len(args) == 0 || string(args) == "null" {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "action propose is required")
	}
	if json.Unmarshal(args, &p) != nil {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "arguments must be an object")
	}
	if p.Action != "propose" {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "action propose is required")
	}
	if err := unmarshalExact(args, &p); err != nil {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "arguments must match the tool schema")
	}
	if len(p.Add) == 0 && len(p.Remove) == 0 {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "add or remove is required")
	}
	if sup == nil || sup.configPath == "" {
		return rpcFail(inc.Msg.ID, rpcInternal, "нет пути к config.json")
	}
	id := allowlistTaskID(inc)
	if err := beginAllowlistConfirm(c, p.Description, p.Add, p.Remove, id); err != nil {
		if errors.Is(err, errAllowlistSame) {
			return rpcOK(inc.Msg.ID, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "список не меняется"}},
				"isError": false,
			})
		}
		return rpcFail(inc.Msg.ID, rpcInvalidParams, err.Error())
	}
	now := time.Now().Format(time.RFC3339)
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working", StatusMessage: "ждёт подтверждения",
		CreatedAt: now, LastUpdatedAt: now, TTL: int64((24 * time.Hour) / time.Millisecond),
		PollInterval: c.PollIntervalSec * 1000,
	}}
	if err := saveMCPTask(c, rec); err != nil {
		allowlistMu.Lock()
		if cur, loadErr := loadPending(c); loadErr == nil && cur.TaskID == id {
			removePending(c)
		}
		allowlistMu.Unlock()
		return rpcFail(inc.Msg.ID, rpcInternal, err.Error())
	}
	return rpcOK(inc.Msg.ID, map[string]any{"task": rec.Task})
}

func pluginsTool() mcpTool {
	return mcpTool{
		Name:        "plugins",
		Title:       "Плагины и службы",
		Description: "Сначала action list и бери имена только из ответа. allow и forbid разрешают выполнение. redownload скачивает плагин с Диска заново. start и stop включают службу. Служба mcp по умолчанию выключена. Службы slow, tasks и update по умолчанию включены. Доступ по порядку: mcp, ssh, slow, tasks. Следующий способ — только если предыдущий не отвечает.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"list", "allow", "forbid", "redownload", "start", "stop"},
				},
				"name": map[string]any{"type": "string", "description": "Имя плагина. Для list не нужно."},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func fileTool() mcpTool {
	return mcpTool{
		Name:  "file",
		Title: "Файл на Диске",
		Description: "Один файл за вызов. Не через curl и не через shell: токен есть только здесь и в ответ не попадает. " +
			"op — upload, download или publish. local — путь на машине, можно с ~. remote — disk:/путь. " +
			"publish открывает уже лежащий файл: нужен только remote, в ответе public_url. Адрес тот, что вернул Диск, путь /d/ или /i/. " +
			"Папка config и пути из restricted не читаются и не выгружаются. folder_allow открывает только allow_dirs. " +
			"download в существующую папку кладёт файл под именем с Диска. .. в пути нельзя. " +
			"timeout_sec 0 или поле опущено — без предела. Задание в tasks/ опрос не держит. Долго через MCP: передай task. tasks/get пишет в statusMessage процент, скорость и сколько осталось. На странице у выгрузки есть Пауза и Продолжить. Стоп — tasks/cancel. Продолжить отменённую передачу — tasks/resume. " +
			"Обрыв продолжается с места разрыва.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"op":          map[string]any{"type": "string", "enum": []string{"upload", "download", "publish"}},
				"local":       map[string]any{"type": "string", "description": "Локальный файл или папка для скачивания. Можно с ~. У publish не нужен."},
				"remote":      map[string]any{"type": "string", "description": "Путь на Диске, disk:/папка/файл"},
				"timeout_sec": map[string]any{"type": "integer", "description": "Предел в секундах. 0 или поле не задано — без предела."},
			},
			"required":             []string{"op", "remote"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func routineTool(dir string, r routineInfo) mcpTool {
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"additionalProperties": true,
	}
	desc := "Установленная рутина."
	title := r.Name
	annotations := map[string]any{"openWorldHint": false}
	if m, ok := loadPlugin(dir, r.Name); ok {
		if m.Description != "" {
			desc = m.Description
		}
		if m.Title != "" {
			title = m.Title
		}
		if len(m.InputSchema) > 0 && string(m.InputSchema) != "null" {
			var parsed map[string]any
			if json.Unmarshal(m.InputSchema, &parsed) == nil {
				schema = parsed
			}
		}
		if m.Annotations != nil {
			annotations = m.Annotations
		}
	}
	desc += " Аргументы — JSON на stdin."
	return mcpTool{
		Name:         r.Name,
		Title:        title,
		Description:  desc,
		InputSchema:  schema,
		OutputSchema: toolOutputSchema(),
		Annotations:  annotations,
		Execution:    toolExecution(),
	}
}

func mcpResources(c *Config) []map[string]any {
	items := []struct {
		uri, name, title, desc string
	}{
		{"goagent://machine", "machine", "Машина", "Версия, идентификатор и как часто агент опрашивает Диск"},
		{"goagent://allowlist", "allowlist", "Белый список", "Имена, которые можно ставить первым элементом command. Другое имя shell не запускает"},
		{"goagent://folders", "folders", "Папки", "folder_allow и точные пути allow_dirs. Путь из списка не угадывай"},
		{"goagent://routines", "routines", "Рутины", "Установленные рутины и подписи из их манифестов"},
		{"goagent://transfers", "transfers", "Передачи", "Живые передачи, пакеты после обрыва и выгрузки со ссылкой"},
		{"goagent://render", "render", "Рендер", "Идёт ли рендер и какая последняя строка наблюдения"},
		{"goagent://handbrake-presets", "handbrake-presets", "Пресеты", "Имена пресетов HandBrake, по одному на строку"},
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		text, mime, _ := resourceBody(c, it.uri)
		out = append(out, map[string]any{
			"uri": it.uri, "name": it.name, "title": it.title, "description": it.desc,
			"mimeType": mime, "size": len(text),
		})
	}
	return out
}

func mcpResourceTemplates() []map[string]any {
	return []map[string]any{
		{"uriTemplate": "goagent://allowlist/{name}", "name": "allowlist-name", "title": "Имя из белого списка", "description": "Подсказка имени программы", "mimeType": "application/json"},
		{"uriTemplate": "goagent://handbrake-preset/{name}", "name": "handbrake-preset", "title": "Пресет", "description": "Подсказка имени пресета", "mimeType": "text/plain"},
		{"uriTemplate": "disk:/{path}", "name": "disk-path", "title": "Путь на Диске", "description": "Подсказка пути disk:/", "mimeType": "text/plain"},
	}
}

func mcpReadResource(c *Config, msg rpcMessage) ([]byte, error) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := decodeParams(msg.Params, &p); err != nil || p.URI == "" {
		return rpcFail(msg.ID, rpcInvalidParams, "uri is required")
	}
	text, mime, err := resourceBody(c, p.URI)
	if err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, err.Error())
	}
	return rpcOK(msg.ID, map[string]any{
		"contents": []any{map[string]any{"uri": p.URI, "mimeType": mime, "text": text}},
	})
}

func resourceBody(c *Config, uri string) (string, string, error) {
	switch uri {
	case "goagent://machine":
		host, _ := os.Hostname()
		b, err := json.Marshal(map[string]any{
			"agent": "goagent", "version": version, "machine_id": c.MachineID, "host": host,
			"goos": runtime.GOOS, "goarch": runtime.GOARCH,
			"poll_interval_sec": c.PollIntervalSec,
		})
		if err != nil {
			return "", "", err
		}
		return string(b), "application/json", nil
	case "goagent://allowlist":
		allow := c.Allowlist
		if allow == nil {
			allow = []string{}
		}
		b, err := json.Marshal(allow)
		if err != nil {
			return "", "", err
		}
		return string(b), "application/json", nil
	case "goagent://folders":
		dirs := []string{}
		if c != nil && c.FolderAllow {
			dirs = append(dirs, c.AllowDirs...)
		}
		allow := false
		if c != nil {
			allow = c.FolderAllow
		}
		b, err := json.Marshal(map[string]any{"folder_allow": allow, "allow_dirs": dirs})
		if err != nil {
			return "", "", err
		}
		return string(b), "application/json", nil
	case "goagent://routines":
		b, err := json.Marshal(installedRoutines(filepath.Join(c.WorkDir, "plugins")))
		if err != nil {
			return "", "", err
		}
		return string(b), "application/json", nil
	case "goagent://transfers":
		return buildTransferStatus(c, time.Time{}), "text/plain", nil
	case "goagent://render":
		return renderResourceText(), "text/plain", nil
	case "goagent://handbrake-presets":
		return handbrakePresetBody(c), "text/plain", nil
	default:
		return "", "", fmt.Errorf("resource not found: %s", uri)
	}
}

var (
	resourceSubMu sync.Mutex
	resourceSubs  = map[string]struct{}{}
)

func setResourceSub(uri string, on bool) error {
	switch uri {
	case "goagent://allowlist", "goagent://folders", "goagent://transfers", "goagent://render":
	default:
		return fmt.Errorf("resource cannot be subscribed: %s", uri)
	}
	resourceSubMu.Lock()
	defer resourceSubMu.Unlock()
	if on {
		resourceSubs[uri] = struct{}{}
	} else {
		delete(resourceSubs, uri)
	}
	return nil
}

func notifyResource(uri string) {
	resourceSubMu.Lock()
	_, on := resourceSubs[uri]
	resourceSubMu.Unlock()
	if !on || sup == nil || sup.c == nil || sup.dc == nil {
		return
	}
	_ = writeMCPNote(sup.c, sup.dc, "resource-updated", mustNote("notifications/resources/updated", map[string]any{"uri": uri}))
}

func mcpSubscribe(msg rpcMessage, on bool) ([]byte, error) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := decodeParams(msg.Params, &p); err != nil || p.URI == "" {
		return rpcFail(msg.ID, rpcInvalidParams, "uri is required")
	}
	if err := setResourceSub(p.URI, on); err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, err.Error())
	}
	return rpcOK(msg.ID, map[string]any{})
}

func mcpComplete(c *Config, dc *DiskClient, msg rpcMessage) ([]byte, error) {
	var p struct {
		Ref struct {
			Type string `json:"type"`
			URI  string `json:"uri"`
		} `json:"ref"`
		Argument struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"argument"`
	}
	if err := decodeParams(msg.Params, &p); err != nil || p.Ref.Type == "" || p.Argument.Name == "" {
		return rpcFail(msg.ID, rpcInvalidParams, "ref and argument are required")
	}
	switch {
	case p.Ref.Type == "ref/resource" && p.Ref.URI == "goagent://allowlist/{name}" && p.Argument.Name == "name":
		return rpcOK(msg.ID, completionResult(c.Allowlist, p.Argument.Value))
	case p.Ref.Type == "ref/resource" && p.Ref.URI == "goagent://handbrake-preset/{name}" && p.Argument.Name == "name":
		text, err := handbrakePresetCached(c)
		if err != nil {
			return rpcOK(msg.ID, completionResult(nil, p.Argument.Value))
		}
		return rpcOK(msg.ID, completionResult(strings.Split(text, "\n"), p.Argument.Value))
	case p.Ref.Type == "ref/resource" && p.Ref.URI == "disk:/{path}" && p.Argument.Name == "path":
		values, err := completeDiskPaths(dc, p.Argument.Value)
		if err != nil {
			return rpcFail(msg.ID, rpcInvalidParams, err.Error())
		}
		return rpcOK(msg.ID, completionResult(values, ""))
	default:
		return rpcFail(msg.ID, rpcInvalidParams, "completion is not available")
	}
}

func completionResult(values []string, prefix string) map[string]any {
	prefix = strings.TrimSpace(prefix)
	matched := make([]string, 0)
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if prefix == "" || strings.HasPrefix(value, prefix) {
			matched = append(matched, value)
		}
	}
	sort.Strings(matched)
	total := len(matched)
	hasMore := false
	if len(matched) > 20 {
		matched = matched[:20]
		hasMore = true
	}
	return map[string]any{"completion": map[string]any{"values": matched, "total": total, "hasMore": hasMore}}
}

func completeDiskPaths(dc *DiskClient, value string) ([]string, error) {
	if dc == nil {
		return nil, nil
	}
	parent, prefix := diskCompleteParent(value)
	if parent == "" {
		return nil, fmt.Errorf("path must start with disk:/")
	}
	items, err := dc.List(parent)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, item := range items {
		path := item.Path
		if path == "" {
			path = strings.TrimRight(parent, "/") + "/" + item.Name
		}
		if prefix == "" || strings.HasPrefix(path, prefix) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func diskCompleteParent(value string) (parent, prefix string) {
	value = strings.TrimSpace(value)
	if value == "" || value == "disk:" || value == "disk:/" {
		return "disk:/", "disk:/"
	}
	if !strings.HasPrefix(value, "disk:/") {
		return "", ""
	}
	if strings.HasSuffix(value, "/") {
		parent = strings.TrimRight(value, "/")
		if parent == "disk:" {
			parent = "disk:/"
		}
		return parent, value
	}
	i := strings.LastIndex(value, "/")
	parent = value[:i]
	if parent == "disk:" {
		parent = "disk:/"
	}
	return parent, value
}

func storedStdoutWindow(c *Config, id json.RawMessage, taskID string, offset, limit int) ([]byte, error) {
	offset, limit, err := windowBounds(offset, limit, readDefaultLimit, readMaxLimit)
	if err != nil {
		return rpcFail(id, rpcInvalidParams, err.Error())
	}
	text, _, total, truncated, err := readFileWindow(filepath.Join(c.WorkDir, "mcp-tasks", taskID+".stdout"), offset, limit)
	if err != nil {
		if os.IsNotExist(err) {
			return rpcFail(id, rpcInvalidParams, "полный вывод не сохранялся")
		}
		return rpcFail(id, rpcInvalidParams, err.Error())
	}
	return rpcOK(id, toolText(text, map[string]any{
		"status": "ok", "total_lines": total, "truncated": truncated,
	}, false))
}

func mcpPrompts(c *Config) []map[string]any {
	out := []map[string]any{
		{
			"name":        "call-rules",
			"title":       "Правила вызова",
			"description": "Длинные правила этой машины. Их читают один раз",
		},
		{
			"name":        "inspect-machine",
			"title":       "Что умеет машина",
			"description": "Просит модель прочитать инструменты и ресурсы этой машины",
		},
	}
	for _, p := range promptsFromPlugins(filepath.Join(c.WorkDir, "plugins")) {
		item := map[string]any{"name": p.Name, "title": p.Title, "description": p.Description}
		if len(p.Arguments) > 0 {
			args := make([]any, 0, len(p.Arguments))
			for _, a := range p.Arguments {
				args = append(args, map[string]any{
					"name": a.Name, "title": a.Title, "description": a.Description, "required": a.Required,
				})
			}
			item["arguments"] = args
		}
		out = append(out, item)
	}
	return out
}

func mcpGetPrompt(c *Config, msg rpcMessage) ([]byte, error) {
	var p struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if err := decodeParams(msg.Params, &p); err != nil || p.Name == "" {
		return rpcFail(msg.ID, rpcInvalidParams, "name is required")
	}
	if p.Name == "call-rules" {
		return rpcOK(msg.ID, map[string]any{
			"description": "Правила вызова этой машины",
			"messages": []any{map[string]any{
				"role":    "user",
				"content": map[string]any{"type": "text", "text": callRulesText(c)},
			}},
		})
	}
	if p.Name == "inspect-machine" {
		return rpcOK(msg.ID, map[string]any{
			"description": "Обзор возможностей машины",
			"messages": []any{map[string]any{
				"role":    "user",
				"content": map[string]any{"type": "text", "text": "Вызови tools/list и resources/read для goagent://allowlist. Для shell бери только имена из этого списка. command — массив argv, без пайпа и cd. Программу не из списка не предлагай."},
			}},
		})
	}
	for _, prompt := range promptsFromPlugins(filepath.Join(c.WorkDir, "plugins")) {
		if prompt.Name != p.Name {
			continue
		}
		for _, arg := range prompt.Arguments {
			if arg.Required && strings.TrimSpace(p.Arguments[arg.Name]) == "" {
				return rpcFail(msg.ID, rpcInvalidParams, arg.Name+" is required")
			}
		}
		text := prompt.Template
		if text == "" {
			text = prompt.Description
		}
		return rpcOK(msg.ID, map[string]any{
			"description": prompt.Description,
			"messages": []any{map[string]any{
				"role":    "user",
				"content": map[string]any{"type": "text", "text": fillTemplate(text, prompt.tool, p.Arguments)},
			}},
		})
	}
	return rpcFail(msg.ID, rpcInvalidParams, "prompt not found: "+p.Name)
}

func noteProgress(c *Config, dc *DiskClient, token json.RawMessage, progress int) {
	if len(token) == 0 || string(token) == "null" {
		return
	}
	note := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/progress",
		"params": map[string]any{
			"progressToken": json.RawMessage(token),
			"progress":      progress,
			"total":         1,
		},
	}
	b, err := json.Marshal(note)
	if err != nil {
		return
	}
	_ = writeMCPNote(c, dc, "progress-"+fmt.Sprint(progress), b)
}

func mcpSetLevel(st *State, msg rpcMessage) ([]byte, error) {
	var p struct {
		Level string `json:"level"`
	}
	if err := decodeParams(msg.Params, &p); err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, "level is required")
	}
	if _, ok := mcpLevelRank(p.Level); !ok {
		return rpcFail(msg.ID, rpcInvalidParams, "unknown logging level")
	}
	st.MCPLogLevel = p.Level
	return rpcOK(msg.ID, map[string]any{})
}

func mcpCallTool(c *Config, dc *DiskClient, st *State, inc mcpIncoming) ([]byte, error) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Task      json.RawMessage `json:"task"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if err := decodeParams(inc.Msg.Params, &p); err != nil || p.Name == "" {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "name is required")
	}
	if p.Name == "allowlist" {
		return startAllowlistProposal(c, inc, p.Arguments)
	}
	if p.Name == "chain" {
		return chainCall(c, dc, inc.Msg.ID, p.Arguments)
	}
	if p.Name == "handbrake" {
		return handbrakeCall(c, dc, inc.Msg.ID, p.Arguments)
	}
	if p.Name == "file" && taskRequested(p.Task) {
		return startFileTask(c, dc, inc, p.Arguments, p.Meta.ProgressToken, p.Task)
	}
	if p.Name == "public" && taskRequested(p.Task) {
		return startPublicTask(c, dc, inc, p.Arguments, p.Meta.ProgressToken, p.Task)
	}
	if taskRequested(p.Task) && isLocalCommand(c, p.Name) {
		return startCommandTask(c, dc, inc, p.Name, p.Arguments, p.Meta.ProgressToken, p.Task)
	}
	ctx, stopCancel := commandCancel(c, dc, inc, p.Name)
	defer stopCancel()
	art := mcpArtDir(c, inc.Item.Path)
	noteProgress(c, dc, p.Meta.ProgressToken, 0)
	callResult, callErr := runMCPToolCtx(ctx, c, dc, p.Name, p.Arguments, art)
	if errors.Is(ctx.Err(), context.Canceled) {
		return rpcFail(inc.Msg.ID, rpcRequestCanceled, "cancelled")
	}
	if callErr != nil {
		return rpcFail(inc.Msg.ID, callErr.Code, callErr.Message)
	}
	noteProgress(c, dc, p.Meta.ProgressToken, 1)
	if callResult["isError"] == true {
		if blocks, ok := callResult["content"].([]any); ok && len(blocks) > 0 {
			if m, ok := blocks[0].(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					emitMCPLog(c, dc, st, "error", p.Name+": "+text)
				}
			}
		}
	}
	if len(p.Task) == 0 || string(p.Task) == "null" {
		return rpcOK(inc.Msg.ID, callResult)
	}
	var meta struct {
		TTL int64 `json:"ttl"`
	}
	_ = json.Unmarshal(p.Task, &meta)
	ttl := meta.TTL
	if ttl <= 0 {
		ttl = int64((24 * time.Hour) / time.Millisecond)
	}
	now := time.Now().Format(time.RFC3339)
	taskID := strings.TrimSuffix(inc.Item.Name, ".json")
	rawResult, err := json.Marshal(callResult)
	if err != nil {
		return nil, err
	}
	status := "completed"
	message := ""
	if callResult["isError"] == true {
		message = "tool returned an error"
	}
	rec := storedTask{Task: mcpTaskState{
		TaskID: taskID, Status: status, StatusMessage: message,
		CreatedAt: now, LastUpdatedAt: now, TTL: ttl,
		PollInterval: c.PollIntervalSec * 1000,
	}, Result: rawResult}
	if err := saveMCPTask(c, rec); err != nil {
		return nil, err
	}
	_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", rec.Task))
	return rpcOK(inc.Msg.ID, map[string]any{"task": rec.Task})
}

type toolRPCError struct {
	Code    int
	Message string
}

func runMCPTool(c *Config, dc *DiskClient, name string, args json.RawMessage, artDir string) (map[string]any, *toolRPCError) {
	return runMCPToolCtx(context.Background(), c, dc, name, args, artDir)
}

func runMCPToolCtx(ctx context.Context, c *Config, dc *DiskClient, name string, args json.RawMessage, artDir string) (map[string]any, *toolRPCError) {
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	if !json.Valid(args) || args[0] != '{' {
		return nil, &toolRPCError{rpcInvalidParams, "arguments must be an object"}
	}
	if sup != nil {
		if res, callErr, ok := sup.forwardBridge(name, args, true); ok {
			return res, callErr
		}
	}
	switch name {
	case "plugins":
		return runPluginsTool(c, dc, args)
	case "disks":
		return runDisksTool()
	case "read":
		return runReadTool(c, args)
	case "search":
		return runSearchTool(c, args)
	case "disk":
		return runDiskTool(dc, args)
	case "compare":
		return runCompareTool(c, dc, args)
	case "digest":
		return runDigestTool(c, loadState(agentStatePath(c)), agentStatePath(c), args)
	case "transfer-status":
		return runTransferStatusTool(c, args)
	case "render-watch":
		return runRenderWatchTool(c)
	case "public":
		return runPublicTool(ctx, c, dc, args)
	case "file":
		var fp struct {
			Op         string `json:"op"`
			Local      string `json:"local"`
			Remote     string `json:"remote"`
			TimeoutSec int    `json:"timeout_sec"`
		}
		if err := unmarshalExact(args, &fp); err != nil {
			return nil, &toolRPCError{rpcInvalidParams, "op, local and remote are required"}
		}
		if fp.TimeoutSec < 0 {
			return nil, &toolRPCError{rpcInvalidParams, "timeout_sec must be >= 0"}
		}
		if fp.Op != "publish" {
			if msg := pathBlock(c, fp.Local); msg != "" {
				return nil, &toolRPCError{rpcInvalidParams, msg}
			}
		}
		if fp.Op == "publish" {
			remote, link, err := publishDiskFile(dc, fp.Remote)
			if err != nil {
				if _, ok := err.(*fileArgError); ok {
					return nil, &toolRPCError{rpcInvalidParams, err.Error()}
				}
				return toolText(err.Error(), map[string]any{"op": "publish", "status": "error"}, true), nil
			}
			return toolText(link, map[string]any{
				"op": "publish", "remote": remote, "public_url": link, "status": "ok",
			}, false), nil
		}
		ctx, cancel := fileContext(fp.TimeoutSec)
		ctx, hint := withProgressHint(ctx)
		id := "file-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		fileCancels.Store(id, cancel)
		defer func() {
			fileCancels.Delete(id)
			cancel()
		}()
		progress := newFileProgress()
		note := ""
		if cleaned, nerr := normalizeDiskPath(fp.Remote); nerr == nil {
			note = diskTrimNote(fp.Remote, cleaned)
		}
		noteTransfer(id, fp.Op, fp.Local, fp.Remote, "working", "0%", 0, 0)
		acquireTransfer(c, fp.Op, id)
		defer releaseTransfer(fp.Op)
		n, local, remote, err := transferFile(ctx, dc, fp.Op, fp.Local, fp.Remote, func(done, total int64) {
			noteTransfer(id, fp.Op, fp.Local, fp.Remote, "working", fileMoveMessage(progress, hint, done, total), done, total)
		})
		if err != nil {
			status := "failed"
			if errors.Is(err, context.Canceled) {
				status = "cancelled"
			}
			noteTransfer(id, fp.Op, local, remote, status, err.Error(), 0, 0)
			if _, ok := err.(*fileArgError); ok {
				return nil, &toolRPCError{rpcInvalidParams, joinNote(note, err.Error())}
			}
			return toolText(joinNote(note, err.Error()), map[string]any{"op": fp.Op, "status": "error"}, true), nil
		}
		noteTransfer(id, fp.Op, local, remote, "completed", fileStatusMessage(n, n), n, n)
		text := joinNote(note, fmt.Sprintf("%s %d bytes\n%s\n%s", fp.Op, n, local, remote))
		return toolText(text, map[string]any{
			"op": fp.Op, "local": local, "remote": remote, "bytes": n, "status": "ok",
		}, false), nil
	default:
		task, callErr := prepareCommand(c, name, args)
		if callErr != nil {
			return nil, callErr
		}
		if err := os.MkdirAll(artDir, 0o755); err != nil {
			return nil, &toolRPCError{rpcInternal, err.Error()}
		}
		release := holdArtDir(artDir)
		defer release()
		res := executeTaskCtx(ctx, c, dc, &task, artDir)
		res = settleShellHold(ctx, c, &task, artDir, res)
		dropEmptyDir(artDir)
		return commandToolResult(res), nil
	}
}

func commandToolResult(res Result) map[string]any {
	text := res.StdoutTail
	if text == "" {
		text = res.Error
	}
	if text == "" && res.Status != "ok" {
		text = res.Status
	}
	content := []any{}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	if res.StderrTail != "" {
		content = append(content, map[string]any{"type": "text", "text": res.StderrTail})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	out := map[string]any{
		"content": content,
		"structuredContent": map[string]any{
			"exit_code": res.ExitCode,
			"status":    res.Status,
		},
		"isError": res.Status != "ok",
	}
	return out
}

func listMCPTasks(c *Config) []mcpTaskState {
	dir := filepath.Join(c.WorkDir, "mcp-tasks")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []mcpTaskState{}
	}
	var out []mcpTaskState
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rec, err := loadMCPTask(c, strings.TrimSuffix(e.Name(), ".json"))
		if err != nil || !taskFresh(rec.Task) {
			continue
		}
		out = append(out, rec.Task)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out
}

func mcpGetTask(c *Config, msg rpcMessage) ([]byte, error) {
	id, err := taskIDParam(msg.Params)
	if err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, err.Error())
	}
	rec, err := loadMCPTask(c, id)
	if err != nil || !taskFresh(rec.Task) {
		return rpcFail(msg.ID, rpcInvalidParams, "unknown task: "+id)
	}
	return rpcOK(msg.ID, rec.Task)
}

func mcpTaskResult(c *Config, msg rpcMessage, wait bool) ([]byte, error) {
	id, err := taskIDParam(msg.Params)
	if err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, err.Error())
	}
	rec, err := loadMCPTask(c, id)
	if err != nil || !taskFresh(rec.Task) {
		return rpcFail(msg.ID, rpcInvalidParams, "unknown task: "+id)
	}
	if rec.Task.Status == "working" || rec.Task.Status == "input_required" {
		if !wait {
			return nil, errTaskPending
		}
		rec, err = waitMCPTask(c, id)
		if err != nil {
			return nil, err
		}
	}
	if rec.Task.Status == "cancelled" {
		return rpcFail(msg.ID, rpcRequestCanceled, "task cancelled")
	}
	if (rec.Task.Status != "completed" && rec.Task.Status != "failed") || len(rec.Result) == 0 {
		return rpcFail(msg.ID, rpcInvalidParams, "task is not completed")
	}
	var window struct {
		Offset int `json:"offset"`
		Limit  int `json:"limit"`
	}
	_ = decodeParams(msg.Params, &window)
	if window.Offset != 0 || window.Limit != 0 {
		return storedStdoutWindow(c, msg.ID, id, window.Offset, window.Limit)
	}
	var result any
	if err := json.Unmarshal(rec.Result, &result); err != nil {
		return rpcFail(msg.ID, rpcInternal, "bad stored task result")
	}
	return rpcOK(msg.ID, result)
}

func mcpResumeTask(c *Config, dc *DiskClient, msg rpcMessage) ([]byte, error) {
	id, err := taskIDParam(msg.Params)
	if err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, err.Error())
	}
	if !resumeBundle(c, dc, id) {
		return rpcFail(msg.ID, rpcInvalidParams, "nothing to resume: "+id)
	}
	_ = updateMCPTask(c, id, func(rec *storedTask) error {
		rec.Task.Status = "working"
		rec.Task.StatusMessage = "продолжение"
		rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
		return nil
	})
	return rpcOK(msg.ID, map[string]any{"taskId": id, "status": "working"})
}

func mcpCancelTask(c *Config, msg rpcMessage) ([]byte, error) {
	id, err := taskIDParam(msg.Params)
	if err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, err.Error())
	}
	allowlistMu.Lock()
	defer allowlistMu.Unlock()
	rec, err := loadMCPTask(c, id)
	if err != nil || !taskFresh(rec.Task) {
		return rpcFail(msg.ID, rpcInvalidParams, "unknown task: "+id)
	}
	err = updateMCPTask(c, id, func(rec *storedTask) error {
		if taskTerminal(rec.Task.Status) {
			return errTaskTerminal
		}
		rec.Task.Status = "cancelled"
		rec.Task.StatusMessage = "cancelled"
		rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
		return nil
	})
	if errors.Is(err, errTaskTerminal) {
		return rpcFail(msg.ID, rpcInvalidParams, "cannot cancel task: already in terminal status")
	}
	if err != nil {
		return rpcFail(msg.ID, rpcInvalidParams, "unknown task: "+id)
	}
	if p, err := loadPending(c); err == nil && p.TaskID == id {
		removePending(c)
	}
	if v, ok := fileCancels.Load(id); ok {
		v.(context.CancelFunc)()
	}
	if v, ok := procCancels.Load(id); ok {
		v.(context.CancelFunc)()
	}
	rec, err = loadMCPTask(c, id)
	if err != nil {
		return nil, err
	}
	if hasTransfer(id) {
		noteTransfer(id, "", "", "", "cancelled", "cancelled", 0, 0)
	}
	return rpcOK(msg.ID, rec.Task)
}

func taskIDParam(params json.RawMessage) (string, error) {
	var p struct {
		TaskID string `json:"taskId"`
	}
	if err := decodeParams(params, &p); err != nil || strings.TrimSpace(p.TaskID) == "" {
		return "", fmt.Errorf("taskId is required")
	}
	id := filepath.Base(p.TaskID)
	if id == "." || id == string(filepath.Separator) || strings.ContainsAny(id, `/\`) {
		return "", fmt.Errorf("bad taskId")
	}
	return id, nil
}

var (
	errTaskPending  = errors.New("task still working")
	errTaskTerminal = errors.New("task already finished")
	errPaused       = errors.New("paused")
	mcpTaskMu       sync.Mutex
	fileCancels     sync.Map
	filePauses      sync.Map
	fileHolds       sync.Map
	filePaused      sync.Map
	procCancels     sync.Map
	reqCancels      sync.Map
	// Пока shell или рутина держат опрос, файл отмены иначе не виден до конца команды.
	cancelWatchInterval = time.Second
	// commandTaskDone вызывается после фоновой команды. В тесте он дожидается конца.
	commandTaskDone func(id string)
	// fileProgressHook блокирует тест на первом байте, чтобы tasks/get
	// успел увидеть working. В обычной работе он nil.
	fileProgressHook func(done, total int64)
)

func taskRequested(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func taskTerminal(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

func isLocalCommand(c *Config, name string) bool {
	if name == "shell" {
		return true
	}
	if name == "plugins" || name == "file" || strings.Contains(name, "__") {
		return false
	}
	for _, r := range installedRoutines(filepath.Join(c.WorkDir, "plugins")) {
		if r.Name == name && r.Kind != "service" {
			return true
		}
	}
	return false
}

func commandCancel(c *Config, dc *DiskClient, inc mcpIncoming, name string) (context.Context, func()) {
	if !isLocalCommand(c, name) {
		return context.Background(), func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	key := idKey(inc.Msg.ID)
	if key != "" {
		reqCancels.Store(key, cancel)
	}
	stopWatch := watchRequestCancel(ctx, c, dc, key)
	return ctx, func() {
		stopWatch()
		if key != "" {
			reqCancels.Delete(key)
		}
		cancel()
	}
}

func cancelRunningRequest(id json.RawMessage) {
	key := idKey(id)
	if key == "" {
		return
	}
	if v, ok := reqCancels.Load(key); ok {
		v.(context.CancelFunc)()
	}
}

func watchRequestCancel(ctx context.Context, c *Config, dc *DiskClient, requestKey string) func() {
	if dc == nil || c == nil || requestKey == "" {
		return func() {}
	}
	var once sync.Once
	stop := make(chan struct{})
	go func() {
		seen := map[string]bool{}
		tick := time.NewTicker(cancelWatchInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-tick.C:
				if requestCancelPosted(dc, c, requestKey, seen) {
					if v, ok := reqCancels.Load(requestKey); ok {
						v.(context.CancelFunc)()
					}
					return
				}
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

func requestCancelPosted(dc *DiskClient, c *Config, requestKey string, seen map[string]bool) bool {
	for _, dir := range []string{c.MCPRequests(), c.MCPAllRequests()} {
		items, err := dc.List(dir)
		if err != nil {
			continue
		}
		for _, it := range items {
			if it.Type != "file" || filepath.Ext(it.Name) != ".json" || seen[it.Path] {
				continue
			}
			raw, err := dc.Download(it.File)
			if err != nil {
				continue
			}
			seen[it.Path] = true
			var msg rpcMessage
			if json.Unmarshal(raw, &msg) != nil || msg.Method != "notifications/cancelled" {
				continue
			}
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &p) != nil {
				continue
			}
			if idKey(p.RequestID) == requestKey {
				return true
			}
		}
	}
	return false
}

func hasTransfer(id string) bool {
	transferMu.Lock()
	defer transferMu.Unlock()
	_, ok := transfers[id]
	return ok
}

func fileTaskID(inc mcpIncoming) string {
	id := strings.TrimSuffix(inc.Item.Name, ".json")
	if id == "" || id == "http" {
		id = "file-" + filepath.Base(inc.Item.Path)
	}
	if id == "." || id == "" || strings.ContainsAny(id, `/\`) {
		return "file"
	}
	return id
}

func startCommandTask(c *Config, dc *DiskClient, inc mcpIncoming, name string, args, token, taskMeta json.RawMessage) ([]byte, error) {
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	if !json.Valid(args) || args[0] != '{' {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "arguments must be an object")
	}
	task, callErr := prepareCommand(c, name, args)
	if callErr != nil {
		return rpcFail(inc.Msg.ID, callErr.Code, callErr.Message)
	}
	art := mcpArtDir(c, inc.Item.Path)
	if err := os.MkdirAll(art, 0o755); err != nil {
		return nil, err
	}
	release := holdArtDir(art)
	ttl := int64((24 * time.Hour) / time.Millisecond)
	var meta struct {
		TTL int64 `json:"ttl"`
	}
	_ = json.Unmarshal(taskMeta, &meta)
	if meta.TTL > 0 {
		ttl = meta.TTL
	}
	now := time.Now().Format(time.RFC3339)
	id := fileTaskID(inc)
	task.ID = id
	task.StdoutPath = filepath.Join(c.WorkDir, "mcp-tasks", id+".stdout")
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working",
		CreatedAt: now, LastUpdatedAt: now, TTL: ttl,
		PollInterval: c.PollIntervalSec * 1000,
	}}
	ctx, cancel := context.WithCancel(context.Background())
	procCancels.Store(id, cancel)
	if err := saveMCPTask(c, rec); err != nil {
		procCancels.Delete(id)
		cancel()
		release()
		dropEmptyDir(art)
		return nil, err
	}
	noteProgress(c, dc, token, 0)
	_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", rec.Task))
	go func() {
		defer release()
		runCommandTask(c, dc, task, art, token, ctx, cancel)
	}()
	return rpcOK(inc.Msg.ID, map[string]any{"task": rec.Task})
}

func prepareCommand(c *Config, name string, args json.RawMessage) (Task, *toolRPCError) {
	if name == "shell" {
		if c != nil && c.ShellOff {
			return Task{}, &toolRPCError{rpcInvalidParams, "shell disabled"}
		}
		var p struct {
			Command    []string `json:"command"`
			Cwd        string   `json:"cwd"`
			TimeoutSec int      `json:"timeout_sec"`
		}
		if err := unmarshalExact(args, &p); err != nil || len(p.Command) == 0 {
			return Task{}, &toolRPCError{rpcInvalidParams, "command must be a non-empty array of strings"}
		}
		return Task{Action: "shell", Command: p.Command, Cwd: p.Cwd, TimeoutSec: p.TimeoutSec}, nil
	}
	if m, ok := loadPlugin(filepath.Join(c.WorkDir, "plugins"), name); ok && m.Kind == "service" {
		return Task{}, &toolRPCError{rpcInvalidParams, "plugin is a service: " + name}
	}
	known := false
	for _, tool := range mcpTools(c) {
		if tool.Name == name {
			known = true
			break
		}
	}
	if !known {
		return Task{}, &toolRPCError{rpcInvalidParams, "unknown tool: " + name}
	}
	if !pluginAllowed(c, name) {
		return Task{}, &toolRPCError{rpcInvalidParams, "plugin disabled: " + name}
	}
	if m, ok := loadPlugin(filepath.Join(c.WorkDir, "plugins"), name); ok {
		if err := validatePluginArgs(m.InputSchema, args); err != nil {
			return Task{}, &toolRPCError{rpcInvalidParams, err.Error()}
		}
	}
	return Task{Action: "routine", Routine: name, Args: args}, nil
}

func runCommandTask(c *Config, dc *DiskClient, task Task, art string, token json.RawMessage, ctx context.Context, cancel context.CancelFunc) {
	defer func() {
		procCancels.Delete(task.ID)
		cancel()
		if commandTaskDone != nil {
			commandTaskDone(task.ID)
		}
	}()
	res := executeTaskCtx(ctx, c, dc, &task, art)
	res = settleShellHold(ctx, c, &task, art, res)
	if dc != nil {
		if err := uploadArtifactDir(c, dc, art); err != nil {
			logf(c.WorkDir, "mcp artifacts %s: %v", task.ID, err)
		} else {
			_ = os.RemoveAll(art)
		}
	}
	finishCommandTask(c, dc, task.ID, token, res)
}

func finishCommandTask(c *Config, dc *DiskClient, id string, token json.RawMessage, res Result) {
	status := "completed"
	message := ""
	var result json.RawMessage
	if res.Status == "cancelled" {
		status = "cancelled"
		message = "cancelled"
	} else if res.Status != "ok" {
		status = "failed"
		message = res.Error
		if message == "" {
			message = "error"
		}
		result, _ = json.Marshal(commandToolResult(res))
	} else {
		result, _ = json.Marshal(commandToolResult(res))
	}
	if status != "cancelled" {
		noteProgress(c, dc, token, 1)
	}
	now := time.Now().Format(time.RFC3339)
	var published mcpTaskState
	kept := ""
	_ = updateMCPTask(c, id, func(rec *storedTask) error {
		if taskTerminal(rec.Task.Status) {
			kept = rec.Task.Status
			published = rec.Task
			return nil
		}
		rec.Task.Status = status
		rec.Task.StatusMessage = message
		rec.Task.LastUpdatedAt = now
		if len(result) > 0 {
			rec.Result = result
		}
		kept = status
		published = rec.Task
		return nil
	})
	if kept == "" || kept == "cancelled" || dc == nil {
		return
	}
	_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", published))
}

func startFileTask(c *Config, dc *DiskClient, inc mcpIncoming, args, token, taskMeta json.RawMessage) ([]byte, error) {
	var fp struct {
		Op         string `json:"op"`
		Local      string `json:"local"`
		Remote     string `json:"remote"`
		TimeoutSec int    `json:"timeout_sec"`
	}
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	if err := unmarshalExact(args, &fp); err != nil {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "op, local and remote are required")
	}
	if fp.TimeoutSec < 0 {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "timeout_sec must be >= 0")
	}
	if fp.Op != "publish" {
		if msg := pathBlock(c, fp.Local); msg != "" {
			return rpcFail(inc.Msg.ID, rpcInvalidParams, msg)
		}
	}
	remote, err := normalizeDiskPath(fp.Remote)
	if err != nil {
		return rpcFail(inc.Msg.ID, rpcInvalidParams, err.Error())
	}
	var total int64
	switch fp.Op {
	case "upload":
		_, info, err := localFile(fp.Local)
		if err != nil {
			return rpcFail(inc.Msg.ID, rpcInvalidParams, err.Error())
		}
		total = info.Size()
	case "download":
		if _, err := downloadDest(fp.Local, remote); err != nil {
			return rpcFail(inc.Msg.ID, rpcInvalidParams, err.Error())
		}
		total = -1
	case "publish":
		_, link, err := publishDiskFile(dc, remote)
		if err != nil {
			if _, ok := err.(*fileArgError); ok {
				return rpcFail(inc.Msg.ID, rpcInvalidParams, err.Error())
			}
			return rpcOK(inc.Msg.ID, toolText(err.Error(), map[string]any{"op": "publish", "status": "error"}, true))
		}
		return rpcOK(inc.Msg.ID, toolText(link, map[string]any{
			"op": "publish", "remote": remote, "public_url": link, "status": "ok",
		}, false))
	default:
		return rpcFail(inc.Msg.ID, rpcInvalidParams, "op must be upload, download or publish")
	}
	ttl := int64((24 * time.Hour) / time.Millisecond)
	var meta struct {
		TTL int64 `json:"ttl"`
	}
	_ = json.Unmarshal(taskMeta, &meta)
	if meta.TTL > 0 {
		ttl = meta.TTL
	}
	now := time.Now().Format(time.RFC3339)
	message := "0 bytes"
	if total >= 0 {
		message = "0%"
	}
	id := fileTaskID(inc)
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working", StatusMessage: message,
		CreatedAt: now, LastUpdatedAt: now, TTL: ttl,
		PollInterval: c.PollIntervalSec * 1000,
	}}
	if err := saveMCPTask(c, rec); err != nil {
		return nil, err
	}
	ctx, cancel := fileContext(fp.TimeoutSec)
	openBundle(c, id, fp.Op, fp.Local, remote)
	noteTransfer(id, fp.Op, fp.Local, remote, "working", message, 0, total)
	go func() {
		defer cancel()
		runFileTask(c, dc, id, fp.Op, fp.Local, remote, total, token, ctx)
	}()
	noteFileProgress(c, dc, token, 0, total, "")
	_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", rec.Task))
	return rpcOK(inc.Msg.ID, map[string]any{"task": rec.Task})
}

func runFileTask(c *Config, dc *DiskClient, id, op, local, remote string, total int64, token json.RawMessage, ctx context.Context) {
	acquireTransfer(c, op, id)
	defer releaseTransfer(op)
	var lastNote time.Time
	progress := newFileProgress()
	var n int64
	var abs, diskPath string
	ctx, hint := withProgressHint(ctx)
	err := runPausableTransfer(id, ctx, func(runCtx context.Context) error {
		var runErr error
		n, abs, diskPath, runErr = transferFile(runCtx, dc, op, local, remote, func(done, size int64) {
			if size > 0 {
				total = size
			}
			message := fileMoveMessage(progress, hint, done, total)
			rememberFileProgress(c, id, done, total, message)
			if fileProgressHook != nil {
				fileProgressHook(done, total)
			}
			if time.Since(lastNote) >= 5*time.Second {
				lastNote = time.Now()
				noteFileProgress(c, dc, token, done, total, message)
			}
		})
		return runErr
	})
	settleBundle(c, id, err)
	finishFileTask(c, dc, id, op, abs, diskPath, n, total, token, err)
}

func rememberFileProgress(c *Config, id string, done, total int64, message string) {
	if _, paused := filePaused.Load(id); paused {
		return
	}
	if message == "" {
		message = fileStatusMessage(done, total)
	}
	_ = updateMCPTask(c, id, func(rec *storedTask) error {
		if taskTerminal(rec.Task.Status) {
			return nil
		}
		rec.Task.Status = "working"
		rec.Task.StatusMessage = message
		rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
		return nil
	})
	noteTransfer(id, "", "", "", "working", message, done, total)
}

func reopenFileTask(c *Config, id, message string) {
	_ = updateMCPTask(c, id, func(rec *storedTask) error {
		rec.Task.Status = "working"
		rec.Task.StatusMessage = message
		rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
		rec.Result = nil
		return nil
	})
}

func finishFileTask(c *Config, dc *DiskClient, id, op, local, remote string, n, total int64, token json.RawMessage, xferErr error) {
	var status, message string
	updated := updateMCPTask(c, id, func(rec *storedTask) error {
		if taskTerminal(rec.Task.Status) {
			status = rec.Task.Status
			message = rec.Task.StatusMessage
			return nil
		}
		now := time.Now().Format(time.RFC3339)
		rec.Task.LastUpdatedAt = now
		if xferErr != nil {
			if errors.Is(xferErr, context.Canceled) {
				rec.Task.Status = "cancelled"
				rec.Task.StatusMessage = "cancelled"
				status = rec.Task.Status
				message = rec.Task.StatusMessage
				return nil
			}
			rec.Task.Status = "failed"
			rec.Task.StatusMessage = xferErr.Error()
			raw, _ := json.Marshal(toolText(xferErr.Error(), map[string]any{"op": op, "status": "error"}, true))
			rec.Result = raw
			status = rec.Task.Status
			message = rec.Task.StatusMessage
			return nil
		}
		if total < n {
			total = n
		}
		rec.Task.Status = "completed"
		rec.Task.StatusMessage = fileStatusMessage(n, total)
		text := fmt.Sprintf("%s %d bytes\n%s\n%s", op, n, local, remote)
		raw, _ := json.Marshal(toolText(text, map[string]any{
			"op": op, "local": local, "remote": remote, "bytes": n, "status": "ok",
		}, false))
		rec.Result = raw
		status = rec.Task.Status
		message = rec.Task.StatusMessage
		return nil
	})
	if updated != nil {
		if errors.Is(xferErr, context.Canceled) {
			status, message = "cancelled", "cancelled"
		} else if xferErr != nil {
			status, message = "failed", xferErr.Error()
		} else {
			if total < n {
				total = n
			}
			status, message = "completed", fileStatusMessage(n, total)
		}
	}
	if status != "" {
		noteTransfer(id, op, local, remote, status, message, n, total)
	}
	if status == "cancelled" {
		return
	}
	noteFileProgress(c, dc, token, n, total, "")
	rec, err := loadMCPTask(c, id)
	if err == nil {
		_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", rec.Task))
	}
}

func noteFileProgress(c *Config, dc *DiskClient, token json.RawMessage, done, total int64, message string) {
	if dc == nil || len(token) == 0 || string(token) == "null" {
		return
	}
	shown := total
	if shown < 0 {
		shown = 0
	}
	if message == "" {
		message = fileStatusMessage(done, shown)
	}
	params := map[string]any{
		"progressToken": json.RawMessage(token),
		"progress":      done,
		"message":       message,
	}
	if shown > 0 {
		params["total"] = shown
	}
	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/progress",
		"params":  params,
	})
	if err != nil {
		return
	}
	_ = writeMCPNote(c, dc, "progress", b)
}

func updateMCPTask(c *Config, id string, fn func(*storedTask) error) error {
	mcpTaskMu.Lock()
	defer mcpTaskMu.Unlock()
	rec, err := loadMCPTaskUnlocked(c, id)
	if err != nil {
		return err
	}
	if err := fn(&rec); err != nil {
		return err
	}
	return saveMCPTaskUnlocked(c, rec)
}

func waitMCPTask(c *Config, id string) (storedTask, error) {
	for {
		rec, err := loadMCPTask(c, id)
		if err != nil {
			return storedTask{}, err
		}
		if taskTerminal(rec.Task.Status) {
			return rec, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// fileHold помнит, чего ждать после паузы: продолжить или остановить.
// Один слот, последнее нажатие важнее предыдущего.
type fileHold struct {
	mu   sync.Mutex
	want string
	wake chan struct{}
}

func newFileHold() *fileHold {
	return &fileHold{wake: make(chan struct{}, 1)}
}

func (h *fileHold) signal(want string) {
	h.mu.Lock()
	h.want = want
	h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *fileHold) wait(ctx context.Context) string {
	select {
	case <-h.wake:
	case <-ctx.Done():
		return "stop"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	w := h.want
	h.want = ""
	select {
	case <-h.wake:
	default:
	}
	return w
}

// runPausableTransfer выполняет передачу, пока её не остановят.
// Пауза отменяет только текущий запрос и держит задание открытым.
func runPausableTransfer(id string, base context.Context, run func(context.Context) error) error {
	if base == nil {
		base = context.Background()
	}
	if id == "" {
		return run(base)
	}
	hold := newFileHold()
	fileHolds.Store(id, hold)
	defer fileHolds.Delete(id)
	defer filePaused.Delete(id)
	for {
		ctx, cancel := context.WithCancel(base)
		pctx, pause := context.WithCancelCause(ctx)
		fileCancels.Store(id, cancel)
		filePauses.Store(id, pause)
		err := run(pctx)
		filePauses.Delete(id)
		fileCancels.Delete(id)
		cancel()
		if context.Cause(pctx) != errPaused || base.Err() != nil {
			return err
		}
		noteTransfer(id, "", "", "", "paused", "пауза", 0, 0)
		if hold.wait(base) != "resume" {
			return context.Canceled
		}
		filePaused.Delete(id)
		noteTransfer(id, "", "", "", "working", "продолжение", 0, 0)
	}
}

func pauseTransfer(id string) bool {
	if pauseHandbrake(id) {
		return true
	}
	v, ok := filePauses.Load(id)
	if !ok {
		return false
	}
	filePaused.Store(id, struct{}{})
	v.(context.CancelCauseFunc)(errPaused)
	if sup != nil {
		markBundle(sup.c, id, "paused")
	}
	noteTransfer(id, "", "", "", "paused", "пауза", 0, 0)
	// В пути байтов больше, чем Диск уже принял. На паузе показываем принятое,
	// иначе после продолжения полоса прыгает назад.
	if sup != nil {
		alignPausedUpload(sup.dc, id)
	}
	return true
}

func alignPausedUpload(dc *DiskClient, id string) {
	if dc == nil {
		return
	}
	transferMu.Lock()
	v := transfers[id]
	var remote, op string
	var total int64
	if v != nil {
		remote, op, total = v.Remote, v.Op, v.Total
	}
	transferMu.Unlock()
	if op != "upload" || remote == "" || total <= 0 {
		return
	}
	sess := dc.loadUploadSession(remote, total)
	if sess == nil || sess.Href == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, err := dc.uploadedOffset(ctx, sess.Href, sess.MD5, sess.SHA256, total)
	if err != nil || got <= 0 {
		return
	}
	noteTransfer(id, "", "", "", "paused", "пауза", got, total)
}

func resumeTransfer(id string) bool {
	if resumeHandbrake(id) {
		return true
	}
	if _, ok := filePaused.Load(id); !ok {
		fileStopped.Delete(id)
		if sup == nil {
			return false
		}
		return resumeBundle(sup.c, sup.dc, id)
	}
	h, ok := fileHolds.Load(id)
	if !ok {
		return false
	}
	filePaused.Delete(id)
	if sup != nil {
		markBundle(sup.c, id, "working")
	}
	h.(*fileHold).signal("resume")
	return true
}

func fileContext(sec int) (context.Context, context.CancelFunc) {
	if sec > 0 {
		return context.WithTimeout(context.Background(), time.Duration(sec)*time.Second)
	}
	return context.WithCancel(context.Background())
}

type transferView struct {
	ID      string    `json:"id"`
	Op      string    `json:"op"`
	Local   string    `json:"local"`
	Remote  string    `json:"remote"`
	Status  string    `json:"status"`
	Message string    `json:"message"`
	Done    int64     `json:"done"`
	Total   int64     `json:"total"`
	Added   time.Time `json:"added,omitempty"`
	Updated time.Time `json:"-"`
}

var (
	transferMu sync.Mutex
	transfers  = map[string]*transferView{}
)

func noteTransfer(id, op, local, remote, status, message string, done, total int64) {
	if id == "" {
		return
	}
	statusChanged := false
	var finished *transferView
	func() {
		transferMu.Lock()
		defer transferMu.Unlock()
		v := transfers[id]
		if v == nil {
			v = &transferView{ID: id, Added: time.Now()}
			transfers[id] = v
			trimTransfers()
		}
		if op != "" {
			v.Op = op
		}
		if local != "" {
			v.Local = local
		}
		if remote != "" {
			v.Remote = remote
		}
		// Поздний процент не должен снять паузу, пока передачу не продолжили.
		if _, paused := filePaused.Load(id); paused && status == "working" {
			return
		}
		if _, stopped := fileStopped.Load(id); stopped && status == "working" {
			return
		}
		prev := v.Status
		// Новая попытка после ошибки или остановки возвращает карточку в работу.
		if status == "working" && (v.Status == "failed" || v.Status == "cancelled") {
			v.Status = "working"
		}
		if status != "" && !taskTerminal(v.Status) {
			v.Status = status
		}
		if message != "" && !taskTerminal(v.Status) {
			v.Message = message
		}
		if taskTerminal(status) {
			v.Status = status
			if message != "" {
				v.Message = message
			}
		}
		if done > 0 || total > 0 {
			if !taskTerminal(v.Status) || taskTerminal(status) {
				v.Done = done
				if total > 0 {
					v.Total = total
				}
			}
		}
		v.Updated = time.Now()
		statusChanged = prev != v.Status
		if statusChanged && v.Status == "completed" && (v.Op == "upload" || v.Op == "download") {
			copy := *v
			finished = &copy
		}
	}()
	if chainOwnsTransfer(id) {
		return
	}
	if statusChanged {
		notifyResource("goagent://transfers")
	}
	if finished != nil {
		notifyTransferDone(finished)
	}
}

func notifyTransferDone(v *transferView) {
	if v == nil || sup == nil || sup.c == nil {
		return
	}
	name := filepath.Base(v.Local)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = filepath.Base(v.Remote)
	}
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = v.ID
	}
	title := "загрузка"
	if v.Op == "upload" {
		title = "выгрузка"
	}
	text := name
	if remote := strings.TrimSpace(v.Remote); remote != "" && remote != name {
		text += "\n" + remote
	}
	path := ""
	if v.Local != "" {
		if _, err := os.Stat(v.Local); err == nil {
			path = v.Local
		}
	}
	if err := appendNotification(sup.c, title, text, "ok", path); err != nil {
		logf(sup.c.WorkDir, "transfer notify: %v", err)
	}
}

func trimTransfers() {
	if len(transfers) <= 40 {
		return
	}
	for id, v := range transfers {
		if taskTerminal(v.Status) {
			delete(transfers, id)
			if len(transfers) <= 30 {
				return
			}
		}
	}
}

func forgetTransfer(c *Config, id string) bool {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return false
	}
	transferMu.Lock()
	v := transfers[id]
	if v == nil || !taskTerminal(v.Status) {
		transferMu.Unlock()
		return false
	}
	delete(transfers, id)
	transferMu.Unlock()
	if c != nil {
		removeBundle(c, id)
	}
	return true
}

func listTransfers() []transferView {
	recallBundles()
	transferMu.Lock()
	defer transferMu.Unlock()
	out := make([]transferView, 0, len(transfers))
	for _, v := range transfers {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if taskTerminal(out[i].Status) != taskTerminal(out[j].Status) {
			return !taskTerminal(out[i].Status)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func stopTransfer(c *Config, id string) bool {
	if h, ok := fileHolds.Load(id); ok {
		h.(*fileHold).signal("stop")
	}
	filePaused.Delete(id)
	fileStopped.Store(id, struct{}{})
	// Отмена не стирает пакет и не забывает ссылку: tasks/resume продолжает передачу.
	if sup != nil {
		markBundle(sup.c, id, "cancelled")
	}
	_, live := fileCancels.Load(id)
	if c != nil {
		err := updateMCPTask(c, id, func(rec *storedTask) error {
			if taskTerminal(rec.Task.Status) {
				return errTaskTerminal
			}
			rec.Task.Status = "cancelled"
			rec.Task.StatusMessage = "cancelled"
			rec.Task.LastUpdatedAt = time.Now().Format(time.RFC3339)
			return nil
		})
		if err == nil {
			live = true
		}
	}
	if v, ok := fileCancels.Load(id); ok {
		v.(context.CancelFunc)()
		live = true
	}
	transferMu.Lock()
	if v := transfers[id]; v != nil && !taskTerminal(v.Status) {
		v.Status = "cancelled"
		v.Message = "cancelled"
		live = true
	}
	transferMu.Unlock()
	return live
}

func taskFile(c *Config, id string) string {
	return filepath.Join(c.WorkDir, "mcp-tasks", id+".json")
}

func saveMCPTask(c *Config, rec storedTask) error {
	mcpTaskMu.Lock()
	defer mcpTaskMu.Unlock()
	return saveMCPTaskUnlocked(c, rec)
}

func loadMCPTask(c *Config, id string) (storedTask, error) {
	mcpTaskMu.Lock()
	defer mcpTaskMu.Unlock()
	return loadMCPTaskUnlocked(c, id)
}

func saveMCPTaskUnlocked(c *Config, rec storedTask) error {
	if err := os.MkdirAll(filepath.Join(c.WorkDir, "mcp-tasks"), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(taskFile(c, rec.Task.TaskID), append(b, '\n'), 0o600)
}

func loadMCPTaskUnlocked(c *Config, id string) (storedTask, error) {
	b, err := os.ReadFile(taskFile(c, id))
	if err != nil {
		return storedTask{}, err
	}
	var rec storedTask
	err = json.Unmarshal(b, &rec)
	return rec, err
}

func taskFresh(t mcpTaskState) bool {
	if t.TTL <= 0 {
		return true
	}
	created, err := time.Parse(time.RFC3339, t.CreatedAt)
	if err != nil {
		return false
	}
	return time.Since(created) < time.Duration(t.TTL)*time.Millisecond
}

func syncMCPCatalog(c *Config, dc *DiskClient, st *State, statePath string) {
	toolSig := toolCatalogSig(c)
	resSig := resourceCatalogSig()
	promptSig := promptCatalogSig(c)
	if !st.MCPSigReady {
		st.MCPToolsSig = toolSig
		st.MCPResourcesSig = resSig
		st.MCPPromptsSig = promptSig
		st.MCPSigReady = true
		_ = saveState(statePath, st)
		return
	}
	changed := false
	if noteCatalog(c, dc, st.MCPInitialized, &st.MCPToolsSig, toolSig, "tools-list-changed", "notifications/tools/list_changed") {
		changed = true
	}
	if noteCatalog(c, dc, st.MCPInitialized, &st.MCPResourcesSig, resSig, "resources-list-changed", "notifications/resources/list_changed") {
		changed = true
	}
	if noteCatalog(c, dc, st.MCPInitialized, &st.MCPPromptsSig, promptSig, "prompts-list-changed", "notifications/prompts/list_changed") {
		changed = true
	}
	if changed {
		_ = saveState(statePath, st)
	}
}

func noteCatalog(c *Config, dc *DiskClient, initialized bool, saved *string, sig, slug, method string) bool {
	if *saved == sig {
		return false
	}
	if initialized {
		if writeMCPNote(c, dc, slug, mustNote(method, nil)) != nil {
			return false
		}
	}
	*saved = sig
	return true
}

func emitMCPLog(c *Config, dc *DiskClient, st *State, level, data string) {
	want, ok := mcpLevelRank(st.MCPLogLevel)
	got, ok2 := mcpLevelRank(level)
	if !ok || !ok2 || got < want {
		return
	}
	_ = writeMCPNote(c, dc, "log-"+level, mustNote("notifications/message", map[string]any{
		"level": level, "logger": "goagent", "data": data,
	}))
}

func mcpLevelRank(level string) (int, bool) {
	order := []string{"debug", "info", "notice", "warning", "error", "critical", "alert", "emergency"}
	for i, name := range order {
		if level == name {
			return i, true
		}
	}
	return 0, false
}

func writeMCPNote(c *Config, dc *DiskClient, slug string, body []byte) error {
	name := time.Now().Format("20060102-150405") + fmt.Sprintf("-%06d-", time.Now().Nanosecond()/1000) + slug + ".json"
	return dc.Upload(c.MCPNotes()+"/"+name, bytes.NewReader(body))
}

func mustNote(method string, params any) []byte {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	b, _ := json.MarshalIndent(msg, "", "  ")
	return append(b, '\n')
}

func toolCatalogSig(c *Config) string {
	dir := filepath.Join(c.WorkDir, "plugins")
	var b strings.Builder
	for _, tool := range mcpTools(c) {
		b.WriteString(tool.Name)
		b.WriteByte(0)
		b.WriteString(tool.Title)
		b.WriteByte(0)
		b.WriteString(tool.Description)
		b.WriteByte(0)
		b.WriteString(tool.schemaRaw)
		b.WriteByte(0)
	}
	for _, r := range installedRoutines(dir) {
		if raw, err := os.ReadFile(manifestFile(dir, r.Name)); err == nil {
			b.Write(raw)
			b.WriteByte(0)
		}
	}
	return sha256sum([]byte(b.String()))
}

func promptCatalogSig(c *Config) string {
	var b strings.Builder
	b.WriteString("call-rules")
	b.WriteByte(0)
	b.WriteString("inspect-machine")
	b.WriteByte(0)
	for _, p := range promptsFromPlugins(filepath.Join(c.WorkDir, "plugins")) {
		b.WriteString(p.Name)
		b.WriteByte(0)
		b.WriteString(p.Template)
		b.WriteByte(0)
	}
	return sha256sum([]byte(b.String()))
}

func resourceCatalogSig() string {
	var b strings.Builder
	for _, uri := range []string{
		"goagent://machine", "goagent://allowlist", "goagent://folders", "goagent://routines",
		"goagent://transfers", "goagent://render", "goagent://handbrake-presets",
	} {
		b.WriteString(uri)
		b.WriteByte(0)
	}
	return sha256sum([]byte(b.String()))
}

func saveMCPOutbox(c *Config, saved mcpSaved) error {
	if err := os.MkdirAll(mcpOutboxDir(c), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(mcpOutboxFile(c, saved.Path), append(b, '\n'), 0o600)
}

func flushMCPOutbox(c *Config, dc *DiskClient, st *State, statePath string) {
	sweepEmptyMCPArtifacts(c)
	entries, err := os.ReadDir(mcpOutboxDir(c))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(mcpOutboxDir(c), e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var saved mcpSaved
		if err := json.Unmarshal(b, &saved); err != nil {
			logf(c.WorkDir, "mcp outbox parse %s: %v", e.Name(), err)
			continue
		}
		if err := dc.Upload(c.MCPResponses()+"/"+saved.Name, bytes.NewReader(saved.Body)); err != nil {
			logf(c.WorkDir, "mcp %s will retry upload: %v", saved.Name, err)
			continue
		}
		if saved.ArtDir != "" {
			if err := uploadArtifactDir(c, dc, saved.ArtDir); err != nil {
				logf(c.WorkDir, "mcp artifacts %s: %v", saved.Name, err)
				continue
			}
		}
		st.Processed[saved.Path] = true
		if err := saveState(statePath, st); err != nil {
			logf(c.WorkDir, "state save: %v", err)
			continue
		}
		_ = os.Remove(p)
		if saved.ArtDir != "" {
			_ = os.RemoveAll(saved.ArtDir)
		}
		if saved.Delete {
			if err := dc.Delete(saved.Path); err != nil {
				logf(c.WorkDir, "mcp delete %s: %v", saved.Name, err)
			}
		}
		logf(c.WorkDir, "mcp done: %s", saved.Name)
	}
}

func rejectCursor(params json.RawMessage) error {
	var p struct {
		Cursor string `json:"cursor"`
	}
	if err := decodeParams(params, &p); err != nil {
		return err
	}
	if p.Cursor != "" {
		return fmt.Errorf("cursor is not supported")
	}
	return nil
}

func jsonObject(raw []byte) bool {
	return len(raw) > 0 && raw[0] == '{' && json.Valid(raw)
}

func unmarshalExact(raw []byte, dest any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dest)
}

func decodeParams(raw json.RawMessage, dest any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, dest)
}

func idKey(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

func rpcOK(id json.RawMessage, result any) ([]byte, error) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, err := json.MarshalIndent(rpcResponse{JSONRPC: "2.0", ID: id, Result: result}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func rpcFail(id json.RawMessage, code int, message string) ([]byte, error) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, err := json.MarshalIndent(rpcResponse{
		JSONRPC: "2.0", ID: id, Error: &rpcErrorBody{Code: code, Message: message},
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
