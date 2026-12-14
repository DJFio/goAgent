package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Цепочка — одно задание из шагов. Вид шага регистрируется отдельно:
// движок знает только, ждать его, поставить в очередь или выполнить сразу.
// Следующий шаг получает файл предыдущего. Шаг, который файл не создаёт,
// передаёт тот же путь дальше.

// maxChainSteps оставлен как запасное имя. Рабочий предел — max_chain_steps.

type chainStep struct {
	Action    string `json:"action"`
	Input     string `json:"input,omitempty"`
	Preset    string `json:"preset,omitempty"`
	Op        string `json:"op,omitempty"`
	Local     string `json:"local,omitempty"`
	Remote    string `json:"remote,omitempty"`
	URL       string `json:"url,omitempty"`
	Path      string `json:"path,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Text      string `json:"text,omitempty"`
	Chat      string `json:"chat,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Keep      bool   `json:"keep,omitempty"`
	Size      int64  `json:"size,omitempty"`
	MD5       string `json:"md5,omitempty"`
	SHA       string `json:"sha256,omitempty"`
	Status    string `json:"status"`
	Output    string `json:"output,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Ref       string `json:"ref,omitempty"`
	PublicURL string `json:"public_url,omitempty"`
}

type chainJob struct {
	ID          string      `json:"id"`
	Description string      `json:"description,omitempty"`
	Status      string      `json:"status"`
	Index       int         `json:"index"`
	Steps       []chainStep `json:"steps"`
	Added       string      `json:"added,omitempty"`
	Updated     string      `json:"updated"`
}

type liveChain struct {
	job  chainJob
	c    *Config
	dc   *DiskClient
	gen  int
	done chan struct{} // закрывается, когда горутина этого поколения вышла
}

var (
	chainMu   sync.Mutex
	chainCond = sync.NewCond(&chainMu)
	chains    = map[string]*liveChain{}
)

func chainTool() mcpTool {
	return mcpTool{
		Name:  "chain",
		Title: "Цепочка",
		Description: "Одно задание из зарегистрированных шагов: handbrake, file и send. " +
			"file upload выкладывает файл. file publish открывает его: PUT /v1/disk/resources/publish, ссылка в public_url. " +
			"send вызывает tool моста. В text подставляются {prev.public_url} и {prev.output}. " +
			"action start принимает description и steps. У шага keep оставляет его текст в ответе: берётся последний такой шаг. " +
			"pause, resume, cancel и restart принимают id. status без id перечисляет цепочки. " +
			"Следующий шаг берёт файл предыдущего. Ничего не перезаписывается.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":      map[string]any{"type": "string", "enum": []string{"start", "pause", "resume", "cancel", "restart", "status"}},
				"id":          map[string]any{"type": "string"},
				"description": map[string]any{"type": "string"},
				"steps": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"action": map[string]any{"type": "string"},
							"input":  map[string]any{"type": "string"},
							"preset": map[string]any{"type": "string"},
							"op":     map[string]any{"type": "string", "description": "upload или publish"},
							"local":  map[string]any{"type": "string"},
							"remote": map[string]any{"type": "string"},
							"tool":   map[string]any{"type": "string", "description": "Инструмент моста для send, например myahome__send"},
							"text":   map[string]any{"type": "string", "description": "Текст send, до 4096 символов"},
							"chat":   map[string]any{"type": "string", "description": "Куда send. Пустое поле отдаёт инструмент как есть"},
							"mode":   map[string]any{"type": "string", "description": "Режим send. Пустое поле — обычный текст, HTML — разметка"},
							"keep":   map[string]any{"type": "boolean", "description": "Текст этого шага попадает в ответ. Берётся последний такой шаг."},
						},
					},
				},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func chainCall(c *Config, dc *DiskClient, id, args json.RawMessage) ([]byte, error) {
	var p struct {
		Action      string      `json:"action"`
		ID          string      `json:"id"`
		Description string      `json:"description"`
		Steps       []chainStep `json:"steps"`
	}
	if err := unmarshalExact(args, &p); err != nil || p.Action == "" {
		return rpcFail(id, rpcInvalidParams, "action is required")
	}
	switch p.Action {
	case "start":
		rememberChain(c, p.Steps)
		cid, err := startChain(c, dc, "", p.Description, p.Steps)
		if err != nil {
			return rpcFail(id, rpcInvalidParams, err.Error())
		}
		return rpcOK(id, toolText(cid, map[string]any{"id": cid, "status": "working"}, false))
	case "status":
		if strings.TrimSpace(p.ID) == "" {
			return rpcOK(id, toolText(chainsText(c), map[string]any{"status": "ok"}, false))
		}
		job, ok := chainSnapshot(p.ID)
		if !ok {
			return rpcFail(id, rpcInvalidParams, "unknown chain")
		}
		return rpcOK(id, toolText(chainText(job), map[string]any{"id": job.ID, "status": job.Status}, false))
	case "pause":
		if !pauseChain(p.ID) {
			return rpcFail(id, rpcInvalidParams, "nothing to pause")
		}
		return rpcOK(id, toolText("пауза "+p.ID, map[string]any{"id": p.ID, "status": "paused"}, false))
	case "resume":
		if !resumeChain(p.ID) {
			return rpcFail(id, rpcInvalidParams, "nothing to resume")
		}
		return rpcOK(id, toolText("продолжение "+p.ID, map[string]any{"id": p.ID, "status": "working"}, false))
	case "cancel":
		if !cancelChain(p.ID) {
			return rpcFail(id, rpcInvalidParams, "nothing to cancel")
		}
		return rpcOK(id, toolText("отмена "+p.ID, map[string]any{"id": p.ID, "status": "cancelled"}, false))
	case "restart":
		if !restartChain(c, dc, p.ID) {
			return rpcFail(id, rpcInvalidParams, "nothing to restart")
		}
		return rpcOK(id, toolText("повтор "+p.ID, map[string]any{"id": p.ID, "status": "working"}, false))
	default:
		return rpcFail(id, rpcInvalidParams, "unknown action")
	}
}

func startChain(c *Config, dc *DiskClient, id, description string, steps []chainStep) (string, error) {
	if c == nil {
		return "", fmt.Errorf("нет конфигурации")
	}
	if err := normalizeChain(c, steps); err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		id = "chain-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	if strings.ContainsAny(id, `/\`) || id == "." {
		return "", fmt.Errorf("bad chain id")
	}
	now := time.Now().Format(time.RFC3339)
	job := chainJob{
		ID: id, Description: strings.TrimSpace(description),
		Status: "working", Steps: steps, Added: now, Updated: now,
	}
	for i := range job.Steps {
		job.Steps[i].Status = "pending"
	}
	chainMu.Lock()
	if live, ok := chains[id]; ok && (live.job.Status == "working" || live.job.Status == "paused") {
		chainMu.Unlock()
		return "", fmt.Errorf("цепочка уже идёт")
	}
	done := make(chan struct{})
	live := &liveChain{job: job, c: c, dc: dc, gen: 1, done: done}
	chains[id] = live
	if err := saveChainLocked(live); err != nil {
		delete(chains, id)
		chainMu.Unlock()
		return "", err
	}
	gen := live.gen
	chainMu.Unlock()
	_ = appendNotification(c, "цепочка", chainTitle(job), "info", firstChainPath(job))
	go func() {
		defer close(done)
		runChain(id, gen)
	}()
	return id, nil
}

type chainPace int

const (
	paceWait chainPace = iota
	paceQueue
	paceInline
	pacePool
)

// chainKind — один вид шага. Новый вид регистрируется здесь и не добавляет
// ветку в проход цепочки.
type chainKind struct {
	name     string
	title    string
	pace     chainPace
	paceOf   func(chainStep) chainPace
	encode   bool
	validate func(step chainStep, index int) error
	start    func(live *liveChain, index int) (string, error)
	run      func(live *liveChain, index int) (detail, output, public string, err error)
	output   func(view transferView) string
}

var (
	chainKinds   = map[string]chainKind{}
	chainSend    = defaultChainSend
	chainPublish = func(dc *DiskClient, path string) (string, error) {
		if dc == nil {
			return "", fmt.Errorf("no disk client")
		}
		return dc.Publish(path)
	}
)

func registerChainKind(kind chainKind) {
	chainKinds[kind.name] = kind
}

func chainKindBy(action string) (chainKind, bool) {
	kind, ok := chainKinds[action]
	return kind, ok
}

func (k chainKind) stepPace(step chainStep) chainPace {
	if k.paceOf != nil {
		return k.paceOf(step)
	}
	return k.pace
}

func init() {
	registerChainKind(chainKind{
		name: "handbrake", title: "кодирование", pace: paceWait, encode: true,
		validate: validateHandbrake, start: startHandbrakeStep, output: func(view transferView) string { return view.Local },
	})
	registerChainKind(chainKind{
		name: "file", title: "выгрузка", pace: paceQueue, paceOf: filePace,
		validate: validateFile, start: startUploadStep, run: runPublishStep,
		output: func(view transferView) string { return view.Remote },
	})
	registerChainKind(chainKind{
		name: "send", title: "сообщение", pace: paceInline,
		validate: validateSend, run: runSendStep,
	})
	registerChainKind(chainKind{
		name: "public", title: "загрузка", pace: paceWait,
		validate: validatePublic, start: startPublicStep,
		output: func(view transferView) string { return view.Local },
	})
	registerChainKind(chainKind{
		name: "public-file", title: "загрузка", pace: pacePool,
		validate: validatePublicFile, start: startPublicFileStep,
		output: func(view transferView) string { return view.Local },
	})
}

func normalizeChain(c *Config, steps []chainStep) error {
	limit := maxChainStepsOf(c)
	if publicFileChain(steps) {
		limit = publicMaxFiles
	}
	if len(steps) == 0 || len(steps) > limit {
		return fmt.Errorf("chain needs 1..%d steps", limit)
	}
	for i, s := range steps {
		kind, ok := chainKindBy(s.Action)
		if !ok {
			return fmt.Errorf("step %d: unknown action", i+1)
		}
		if err := kind.validate(s, i); err != nil {
			return err
		}
	}
	return nil
}

func validateHandbrake(step chainStep, index int) error {
	if strings.TrimSpace(step.Preset) == "" || strings.HasPrefix(strings.TrimSpace(step.Preset), "-") {
		return fmt.Errorf("step %d needs a preset", index+1)
	}
	if index == 0 && strings.TrimSpace(step.Input) == "" {
		return fmt.Errorf("step 1 needs input")
	}
	return nil
}

func filePace(step chainStep) chainPace {
	if step.Op == "publish" {
		return paceInline
	}
	return paceQueue
}

func validateFile(step chainStep, index int) error {
	switch step.Op {
	case "upload":
		return validateUpload(step, index)
	case "publish":
		if strings.TrimSpace(step.Remote) == "" {
			if index == 0 {
				return fmt.Errorf("step 1 needs remote")
			}
			return nil
		}
		_, err := normalizeDiskPath(step.Remote)
		return err
	default:
		return fmt.Errorf("step %d must upload or publish", index+1)
	}
}

func validateUpload(step chainStep, index int) error {
	if strings.TrimSpace(step.Remote) == "" {
		return fmt.Errorf("step %d must upload to disk:/", index+1)
	}
	if _, err := normalizeDiskPath(step.Remote); err != nil {
		return err
	}
	if index == 0 && strings.TrimSpace(step.Local) == "" {
		return fmt.Errorf("step 1 needs local")
	}
	return nil
}

func publicFileChain(steps []chainStep) bool {
	if len(steps) == 0 {
		return false
	}
	for _, s := range steps {
		if s.Action != "public-file" {
			return false
		}
	}
	return true
}

func validatePublicFile(step chainStep, index int) error {
	if _, err := publicURL(step.URL); err != nil {
		return fmt.Errorf("step %d: %s", index+1, err.Error())
	}
	if strings.TrimSpace(step.Local) == "" {
		return fmt.Errorf("step %d needs local", index+1)
	}
	return nil
}

func validatePublic(step chainStep, index int) error {
	if _, err := publicURL(step.URL); err != nil {
		return fmt.Errorf("step %d: %s", index+1, err.Error())
	}
	if _, err := publicInnerPath(step.Path); err != nil {
		return fmt.Errorf("step %d: %s", index+1, err.Error())
	}
	return nil
}

func validateSend(step chainStep, index int) error {
	if strings.TrimSpace(step.Tool) == "" || strings.TrimSpace(step.Text) == "" {
		return fmt.Errorf("step %d needs tool and text", index+1)
	}
	if len([]rune(step.Text)) > 4096 {
		return fmt.Errorf("step %d text is too long", index+1)
	}
	return nil
}

func chainStepEncodes(step chainStep) bool {
	kind, ok := chainKindBy(step.Action)
	return ok && kind.encode
}

func runChain(id string, gen int) {
	holds := chainHasHandbrake(id, gen)
	if holds {
		acquireEncodeTurn(id)
	}
	released := false
	release := func() {
		if holds && !released {
			released = true
			releaseEncodeTurn(id)
		}
	}
	defer release()
	var uploads []string
	for {
		chainMu.Lock()
		live := chains[id]
		if live == nil || live.gen != gen {
			chainMu.Unlock()
			return
		}
		job := live.job
		status := job.Status
		chainMu.Unlock()
		if status == "cancelled" || status == "failed" {
			return
		}
		if status == "paused" {
			waitChain(id, gen)
			continue
		}
		if job.Index >= len(job.Steps) {
			release()
			if err := waitChainUploads(id, gen, uploads); err != nil {
				if job, ok := chainSnapshot(id); !ok || (job.Status != "cancelled" && job.Status != "failed") {
					finishChain(id, gen, "failed", err.Error())
				}
				return
			}
			if publicFileChain(job.Steps) {
				status, detail, stop := waitPublicFiles(id, gen, true)
				if stop {
					return
				}
				finishPoolChain(id, gen, status, detail)
				return
			}
			finishChain(id, gen, "completed", "")
			return
		}
		step := job.Steps[job.Index]
		kind, known := chainKindBy(step.Action)
		if !known {
			finishChain(id, gen, "failed", "unknown step")
			return
		}
		if kind.stepPace(step) != pacePool && chainHasPublicFiles(job) {
			status, detail, stop := waitPublicFiles(id, gen, false)
			if stop {
				return
			}
			if status == "failed" {
				finishChain(id, gen, "failed", detail)
				return
			}
		}
		if kind.stepPace(step) == pacePool {
			if !startPoolStep(id, gen, live, job.Index) {
				return
			}
			continue
		}
		if kind.stepPace(step) == paceInline {
			if err := waitChainUploads(id, gen, uploads); err != nil {
				if job, ok := chainSnapshot(id); !ok || (job.Status != "cancelled" && job.Status != "failed") {
					finishChain(id, gen, "failed", err.Error())
				}
				return
			}
			if !runInlineStep(id, gen, live) {
				return
			}
			continue
		}
		if kind.stepPace(step) == paceQueue && step.Ref == "" {
			if msg := failedUpload(uploads); msg != "" {
				finishChain(id, gen, "failed", msg)
				return
			}
			ref, err := startChainStep(live, job.Index)
			if err != nil {
				finishChain(id, gen, "failed", err.Error())
				return
			}
			started := false
			stopNow := false
			updateChain(id, gen, func(j *chainJob) {
				if j.Index >= len(j.Steps) {
					stopNow = true
					return
				}
				j.Steps[j.Index].Ref = ref
				switch j.Status {
				case "cancelled", "failed":
					stopNow = true
				case "paused":
					j.Steps[j.Index].Status = "paused"
					started = true
				default:
					j.Steps[j.Index].Status = "working"
					j.Index++
					started = true
				}
			})
			if !started || stopNow {
				stopChainTransfer(id, ref)
				return
			}
			uploads = append(uploads, ref)
			if !laterHandbrake(id, gen) {
				release()
			}
			continue
		}
		if step.Ref == "" && kind.encode {
			if msg := failedUpload(uploads); msg != "" {
				finishChain(id, gen, "failed", msg)
				return
			}
		}
		if step.Ref == "" {
			ref, err := startChainStep(live, job.Index)
			if err != nil {
				finishChain(id, gen, "failed", err.Error())
				return
			}
			// Отмена могла прийти, пока шаг ещё не записал ref. Иначе процесс
			// остаётся, а следующий шаг не стартует только на бумаге.
			started := false
			stopNow := false
			updateChain(id, gen, func(j *chainJob) {
				if j.Index >= len(j.Steps) {
					stopNow = true
					return
				}
				j.Steps[j.Index].Ref = ref
				switch j.Status {
				case "cancelled", "failed":
					stopNow = true
				case "paused":
					j.Steps[j.Index].Status = "paused"
					started = true
				default:
					j.Steps[j.Index].Status = "working"
					started = true
				}
			})
			if !started || stopNow {
				stopChainTransfer(id, ref)
				return
			}
			if chainsPaused(id) {
				pauseTransfer(ref)
			}
			continue
		}
		view, ok := transferByID(step.Ref)
		if !ok {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		switch view.Status {
		case "working":
			updateChain(id, gen, func(j *chainJob) {
				j.Steps[j.Index].Detail = view.Message
			})
			time.Sleep(150 * time.Millisecond)
		case "paused":
			updateChain(id, gen, func(j *chainJob) {
				j.Status = "paused"
				j.Steps[j.Index].Status = "paused"
			})
		case "completed":
			output := chainOutput(step.Action, view)
			advanced := false
			updateChain(id, gen, func(j *chainJob) {
				if j.Steps[j.Index].Ref != step.Ref {
					return
				}
				j.Steps[j.Index].Status = "completed"
				j.Steps[j.Index].Output = output
				j.Steps[j.Index].Detail = "готово"
				j.Index++
				advanced = true
			})
			if !advanced {
				return
			}
		case "failed", "cancelled":
			finishChain(id, gen, view.Status, view.Message)
			return
		default:
			time.Sleep(150 * time.Millisecond)
		}
	}
}

func chainHasHandbrake(id string, gen int) bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	live := chains[id]
	if live == nil || live.gen != gen {
		return false
	}
	for _, s := range live.job.Steps {
		if chainStepEncodes(s) {
			return true
		}
	}
	return false
}

func laterHandbrake(id string, gen int) bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	live := chains[id]
	if live == nil || live.gen != gen {
		return false
	}
	for i := live.job.Index; i < len(live.job.Steps); i++ {
		if chainStepEncodes(live.job.Steps[i]) {
			return true
		}
	}
	return false
}

func noteUploadStep(id string, gen int, ref string) {
	view, ok := transferByID(ref)
	if !ok {
		return
	}
	updateChain(id, gen, func(j *chainJob) {
		for i := range j.Steps {
			if j.Steps[i].Ref != ref || j.Steps[i].Status == "completed" {
				continue
			}
			switch view.Status {
			case "completed":
				j.Steps[i].Status = "completed"
				j.Steps[i].Output = chainOutput(j.Steps[i].Action, view)
				j.Steps[i].Detail = "готово"
			case "failed", "cancelled":
				j.Steps[i].Status = view.Status
				j.Steps[i].Detail = view.Message
			}
		}
	})
}

func failedUpload(refs []string) string {
	for _, ref := range refs {
		view, ok := transferByID(ref)
		if !ok {
			continue
		}
		if view.Status == "failed" || view.Status == "cancelled" {
			if view.Message != "" {
				return view.Message
			}
			return view.Status
		}
	}
	return ""
}

func waitChainUploads(id string, gen int, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	for {
		chainMu.Lock()
		live := chains[id]
		if live == nil || live.gen != gen {
			chainMu.Unlock()
			return fmt.Errorf("цепочка прервана")
		}
		status := live.job.Status
		chainMu.Unlock()
		if status == "cancelled" || status == "failed" {
			return fmt.Errorf("%s", status)
		}
		if status == "paused" {
			waitChain(id, gen)
			continue
		}
		if msg := failedUpload(refs); msg != "" {
			for _, ref := range refs {
				noteUploadStep(id, gen, ref)
			}
			return fmt.Errorf("%s", msg)
		}
		done := true
		for _, ref := range refs {
			view, ok := transferByID(ref)
			if !ok || view.Status != "completed" {
				done = false
				continue
			}
			noteUploadStep(id, gen, ref)
		}
		if done {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func startChainStep(live *liveChain, index int) (string, error) {
	chainMu.Lock()
	action := live.job.Steps[index].Action
	chainMu.Unlock()
	kind, ok := chainKindBy(action)
	if !ok || kind.start == nil {
		return "", fmt.Errorf("unknown step")
	}
	return kind.start(live, index)
}

func startHandbrakeStep(live *liveChain, index int) (string, error) {
	chainMu.Lock()
	job := live.job
	c := live.c
	chainMu.Unlock()
	step := job.Steps[index]
	input := strings.TrimSpace(step.Input)
	if input == "" && index > 0 {
		input = job.Steps[index-1].Output
	}
	return launchHandbrake(c, input, step.Preset, job.ID)
}

func startPublicStep(live *liveChain, index int) (string, error) {
	chainMu.Lock()
	step := live.job.Steps[index]
	c, dc := live.c, live.dc
	chainMu.Unlock()
	return launchPublicFn(c, dc, step.URL, step.Path, step.Local)
}

func startPublicFileStep(live *liveChain, index int) (string, error) {
	chainMu.Lock()
	step := live.job.Steps[index]
	c, dc := live.c, live.dc
	chainMu.Unlock()
	return launchPublicFile(c, dc, step)
}

func chainHasPublicFiles(job chainJob) bool {
	for _, s := range job.Steps {
		if s.Action == "public-file" {
			return true
		}
	}
	return false
}

func poolStepQueued(step chainStep) bool {
	switch step.Status {
	case "failed", "cancelled", "completed":
		return true
	case "", "pending":
		return false
	default:
		return step.Ref != ""
	}
}

func startPoolStep(id string, gen int, live *liveChain, index int) bool {
	chainMu.Lock()
	step := live.job.Steps[index]
	chainMu.Unlock()
	if poolStepQueued(step) {
		updateChain(id, gen, func(j *chainJob) {
			if j.Index == index {
				j.Index++
			}
		})
		return true
	}
	ref, err := startChainStep(live, index)
	if err != nil {
		updateChain(id, gen, func(j *chainJob) {
			if j.Index != index {
				return
			}
			j.Steps[index].Status = "failed"
			j.Steps[index].Detail = err.Error()
			j.Index++
		})
		return true
	}
	view, viewed := transferByID(ref)
	stopNow := false
	updateChain(id, gen, func(j *chainJob) {
		if j.Index != index {
			stopNow = true
			return
		}
		j.Steps[index].Ref = ref
		switch j.Status {
		case "cancelled", "failed":
			stopNow = true
		default:
			if viewed && taskTerminal(view.Status) {
				j.Steps[index].Status = view.Status
				j.Steps[index].Output = view.Local
				j.Steps[index].Detail = view.Message
			} else {
				j.Steps[index].Status = "working"
			}
			j.Index++
		}
	})
	if stopNow {
		stopChainTransfer(id, ref)
		return false
	}
	return true
}

func waitPublicFiles(id string, gen int, finish bool) (status, detail string, stop bool) {
	for {
		chainMu.Lock()
		live := chains[id]
		if live == nil || live.gen != gen {
			chainMu.Unlock()
			return "", "", true
		}
		st := live.job.Status
		steps := append([]chainStep(nil), live.job.Steps...)
		chainMu.Unlock()
		if st == "cancelled" || st == "failed" {
			return "", "", true
		}
		if st == "paused" {
			waitChain(id, gen)
			continue
		}
		pending := false
		failed := false
		var msg string
		for i, s := range steps {
			if s.Action != "public-file" {
				continue
			}
			switch s.Status {
			case "completed":
				continue
			case "failed":
				failed = true
				if msg == "" {
					msg = s.Detail
				}
				continue
			case "cancelled":
				continue
			}
			if s.Ref == "" {
				if finish {
					failed = true
					if msg == "" {
						msg = "не стартовал"
					}
					updateChain(id, gen, func(j *chainJob) {
						if j.Steps[i].Status == "pending" || j.Steps[i].Status == "working" {
							j.Steps[i].Status = "failed"
							j.Steps[i].Detail = "не стартовал"
						}
					})
				}
				continue
			}
			view, ok := transferByID(s.Ref)
			if !ok || !taskTerminal(view.Status) {
				pending = true
				if ok && view.Message != "" {
					updateChain(id, gen, func(j *chainJob) {
						if j.Steps[i].Ref == s.Ref && !taskTerminal(j.Steps[i].Status) {
							j.Steps[i].Detail = view.Message
						}
					})
				}
				continue
			}
			updateChain(id, gen, func(j *chainJob) {
				if j.Steps[i].Ref != s.Ref || taskTerminal(j.Steps[i].Status) {
					return
				}
				j.Steps[i].Status = view.Status
				j.Steps[i].Output = view.Local
				j.Steps[i].Detail = view.Message
				if view.Status == "completed" && j.Steps[i].Detail == "" {
					j.Steps[i].Detail = "готово"
				}
			})
			if view.Status == "failed" {
				failed = true
				if msg == "" {
					msg = view.Message
				}
			}
		}
		if !pending {
			if failed {
				return "failed", msg, false
			}
			return "completed", "", false
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func finishPoolChain(id string, gen int, status, detail string) {
	var job chainJob
	var c *Config
	already := false
	ok := updateChain(id, gen, func(j *chainJob) {
		if j.Status == "cancelled" || j.Status == "failed" || j.Status == "completed" {
			already = true
			return
		}
		j.Status = status
		if detail != "" {
			for i := range j.Steps {
				if j.Steps[i].Status == "failed" && j.Steps[i].Detail == "" {
					j.Steps[i].Detail = detail
				}
			}
		}
		job = *j
		c = chains[id].c
	})
	if !ok || already || c == nil {
		return
	}
	level := "ok"
	if status != "completed" {
		level = "error"
	}
	_ = appendNotification(c, "цепочка", chainText(job), level, firstChainPath(job))
}

func startUploadStep(live *liveChain, index int) (string, error) {
	chainMu.Lock()
	job := live.job
	c, dc := live.c, live.dc
	chainMu.Unlock()
	step := job.Steps[index]
	local := strings.TrimSpace(step.Local)
	if local == "" && index > 0 {
		local = job.Steps[index-1].Output
	}
	if msg := pathBlock(c, local); msg != "" {
		return "", fmt.Errorf("%s", msg)
	}
	remote, err := freeRemoteName(step.Remote, filepath.Base(local), func(path string) bool {
		return remoteTaken(dc, path)
	})
	if err != nil {
		return "", err
	}
	return chainUpload(c, dc, local, remote)
}

func runInlineStep(id string, gen int, live *liveChain) bool {
	chainMu.Lock()
	if live.gen != gen || live.job.Index >= len(live.job.Steps) {
		chainMu.Unlock()
		return false
	}
	index := live.job.Index
	file := ""
	if index > 0 {
		file = live.job.Steps[index-1].Output
	}
	kind, ok := chainKindBy(live.job.Steps[index].Action)
	chainMu.Unlock()
	if !ok || kind.run == nil {
		finishChain(id, gen, "failed", "unknown step")
		return false
	}
	detail, output, public, err := kind.run(live, index)
	if err != nil {
		if job, ok := chainSnapshot(id); ok && (job.Status == "cancelled" || job.Status == "failed") {
			return false
		}
		finishChain(id, gen, "failed", err.Error())
		return false
	}
	if output == "" {
		output = file
	}
	advanced := false
	updateChain(id, gen, func(j *chainJob) {
		if j.Index != index {
			return
		}
		switch j.Status {
		case "cancelled", "failed":
			return
		}
		j.Steps[index].Status = "completed"
		j.Steps[index].Output = output
		j.Steps[index].Detail = detail
		j.Steps[index].PublicURL = public
		j.Index++
		advanced = true
	})
	return advanced
}

func runSendStep(live *liveChain, index int) (string, string, string, error) {
	chainMu.Lock()
	step := live.job.Steps[index]
	var prev chainStep
	if index > 0 {
		prev = live.job.Steps[index-1]
	}
	chainMu.Unlock()
	text, err := fillPrev(step.Text, prev)
	if err != nil {
		return "", "", "", fmt.Errorf("step %d: %w", index+1, err)
	}
	if len([]rune(text)) > 4096 {
		return "", "", "", fmt.Errorf("step %d text is too long", index+1)
	}
	payload := map[string]string{"text": text}
	if strings.TrimSpace(step.Chat) != "" {
		payload["chat"] = step.Chat
	}
	if strings.TrimSpace(step.Mode) != "" {
		payload["mode"] = step.Mode
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", "", err
	}
	detail, err := chainSend(step.Tool, raw)
	if err != nil {
		return "", "", "", err
	}
	return detail, "", "", nil
}

func fillPrev(text string, prev chainStep) (string, error) {
	values := []struct{ key, val string }{
		{"{prev.public_url}", prev.PublicURL},
		{"{prev.output}", prev.Output},
	}
	for _, item := range values {
		if !strings.Contains(text, item.key) {
			continue
		}
		if item.val == "" {
			return "", fmt.Errorf("no value for %s", item.key)
		}
		text = strings.ReplaceAll(text, item.key, item.val)
	}
	if strings.Contains(text, "{prev.") {
		return "", fmt.Errorf("unknown placeholder")
	}
	return text, nil
}

func runPublishStep(live *liveChain, index int) (string, string, string, error) {
	chainMu.Lock()
	step := live.job.Steps[index]
	remote := strings.TrimSpace(step.Remote)
	if remote == "" && index > 0 {
		remote = live.job.Steps[index-1].Output
	}
	dc := live.dc
	chainMu.Unlock()
	remote, err := normalizeDiskPath(remote)
	if err != nil {
		return "", "", "", err
	}
	link, err := chainPublish(dc, remote)
	if err != nil {
		return "", "", "", err
	}
	return link, link, link, nil
}

func defaultChainSend(tool string, args json.RawMessage) (string, error) {
	if sup == nil {
		return "", fmt.Errorf("мост не запущен: %s", tool)
	}
	res, callErr, ok := sup.forwardBridge(tool, args, true)
	if !ok {
		return "", fmt.Errorf("мост не запущен: %s", tool)
	}
	if callErr != nil {
		return "", fmt.Errorf("%s", callErr.Message)
	}
	text := chainResultText(res)
	if res["isError"] == true {
		if text == "" {
			text = "send failed"
		}
		return "", fmt.Errorf("%s", text)
	}
	return text, nil
}

func chainResultText(res map[string]any) string {
	blocks, _ := res["content"].([]any)
	if len(blocks) == 0 {
		return ""
	}
	block, _ := blocks[0].(map[string]any)
	text, _ := block["text"].(string)
	return text
}

func chainOutput(action string, view transferView) string {
	if kind, ok := chainKindBy(action); ok && kind.output != nil {
		return kind.output(view)
	}
	return view.Local
}

func finishChain(id string, gen int, status, detail string) {
	var job chainJob
	var c *Config
	ok := updateChain(id, gen, func(j *chainJob) {
		j.Status = status
		if j.Index < len(j.Steps) {
			j.Steps[j.Index].Status = status
			if detail != "" {
				j.Steps[j.Index].Detail = detail
			}
			for i := j.Index + 1; i < len(j.Steps); i++ {
				if j.Steps[i].Status == "pending" {
					j.Steps[i].Status = "cancelled"
				}
			}
		}
		job = *j
		c = chains[id].c
	})
	if !ok || c == nil {
		return
	}
	level := "ok"
	if status != "completed" {
		level = "error"
	}
	_ = appendNotification(c, "цепочка", chainText(job), level, firstChainPath(job))
}

func pauseChain(id string) bool {
	var ref string
	var refs []string
	ok := updateChain(id, 0, func(j *chainJob) {
		if j.Status != "working" {
			return
		}
		j.Status = "paused"
		refs = publicFileRefs(j, true)
		if len(refs) > 0 {
			for i := range j.Steps {
				if j.Steps[i].Action == "public-file" && j.Steps[i].Status == "working" {
					j.Steps[i].Status = "paused"
				}
			}
			return
		}
		if j.Index < len(j.Steps) {
			j.Steps[j.Index].Status = "paused"
			ref = j.Steps[j.Index].Ref
		}
	})
	if !ok {
		return false
	}
	if len(refs) > 0 {
		for _, id := range refs {
			pauseTransfer(id)
		}
	} else if ref != "" {
		pauseTransfer(ref)
	}
	chainCond.Broadcast()
	return true
}

func resumeChain(id string) bool {
	var ref string
	var refs []string
	ok := updateChain(id, 0, func(j *chainJob) {
		if j.Status != "paused" {
			return
		}
		j.Status = "working"
		refs = publicFileRefs(j, true)
		if len(refs) > 0 {
			for i := range j.Steps {
				if j.Steps[i].Action == "public-file" && j.Steps[i].Status == "paused" {
					j.Steps[i].Status = "working"
				}
			}
			return
		}
		if j.Index < len(j.Steps) {
			j.Steps[j.Index].Status = "working"
			ref = j.Steps[j.Index].Ref
		}
	})
	if !ok {
		return false
	}
	if len(refs) > 0 {
		for _, id := range refs {
			resumeTransfer(id)
		}
	} else if ref != "" {
		resumeTransfer(ref)
	}
	chainCond.Broadcast()
	return true
}

func stopChainTransfer(id, ref string) {
	if ref == "" {
		return
	}
	chainMu.Lock()
	var c *Config
	if live := chains[id]; live != nil {
		c = live.c
	}
	chainMu.Unlock()
	stopTransfer(c, ref)
}

func chainsPaused(id string) bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	live := chains[id]
	return live != nil && live.job.Status == "paused"
}

func publicFileRefs(j *chainJob, onlyLive bool) []string {
	var refs []string
	for _, s := range j.Steps {
		if s.Action != "public-file" || s.Ref == "" {
			continue
		}
		if onlyLive && (s.Status == "completed" || s.Status == "failed" || s.Status == "cancelled") {
			continue
		}
		refs = append(refs, s.Ref)
	}
	return refs
}

func cancelChain(id string) bool {
	var ref string
	var refs []string
	var c *Config
	ok := updateChain(id, 0, func(j *chainJob) {
		if j.Status != "working" && j.Status != "paused" {
			return
		}
		j.Status = "cancelled"
		refs = publicFileRefs(j, true)
		if len(refs) > 0 {
			for i := range j.Steps {
				if j.Steps[i].Action == "public-file" && j.Steps[i].Status != "completed" {
					j.Steps[i].Status = "cancelled"
				}
			}
			c = chains[id].c
			return
		}
		if j.Index < len(j.Steps) {
			j.Steps[j.Index].Status = "cancelled"
			ref = j.Steps[j.Index].Ref
			for i := j.Index + 1; i < len(j.Steps); i++ {
				j.Steps[i].Status = "cancelled"
			}
		}
		c = chains[id].c
	})
	if !ok {
		return false
	}
	if len(refs) > 0 {
		for _, id := range refs {
			stopTransfer(c, id)
		}
	} else if ref != "" {
		stopTransfer(c, ref)
	}
	chainCond.Broadcast()
	if c != nil {
		if job, seen := chainSnapshot(id); seen {
			_ = appendNotification(c, "цепочка", chainText(job), "error", firstChainPath(job))
		}
	}
	return true
}

func restartChain(c *Config, dc *DiskClient, id string) bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	live := chains[id]
	if live == nil {
		recallChainsLocked(c)
		live = chains[id]
	}
	if live == nil {
		return false
	}
	if live.job.Status == "working" || live.job.Status == "paused" {
		return false
	}
	start := 0
	allDone := true
	for i, s := range live.job.Steps {
		if s.Status != "completed" {
			start = i
			allDone = false
			break
		}
	}
	if allDone {
		start = 0
	}
	for i := start; i < len(live.job.Steps); i++ {
		live.job.Steps[i].Status = "pending"
		live.job.Steps[i].Ref = ""
		live.job.Steps[i].Output = ""
		live.job.Steps[i].PublicURL = ""
		live.job.Steps[i].Detail = ""
	}
	live.job.Index = start
	live.job.Status = "working"
	live.c = c
	live.dc = dc
	live.gen++
	done := make(chan struct{})
	live.done = done
	gen := live.gen
	if err := saveChainLocked(live); err != nil {
		return false
	}
	chainCond.Broadcast()
	go func() {
		defer close(done)
		runChain(id, gen)
	}()
	return true
}

func updateChain(id string, gen int, fn func(*chainJob)) bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	live := chains[id]
	if live == nil || (gen != 0 && live.gen != gen) {
		return false
	}
	before := live.job.Status
	fn(&live.job)
	live.job.Updated = time.Now().Format(time.RFC3339)
	if err := saveChainLocked(live); err != nil {
		logf(live.c.WorkDir, "chain %s: %v", id, err)
	}
	chainCond.Broadcast()
	return live.job.Status != before || gen != 0
}

func waitChain(id string, gen int) {
	chainMu.Lock()
	defer chainMu.Unlock()
	for {
		live := chains[id]
		if live == nil || live.gen != gen || live.job.Status != "paused" {
			return
		}
		chainCond.Wait()
	}
}

func chainSnapshot(id string) (chainJob, bool) {
	chainMu.Lock()
	defer chainMu.Unlock()
	live := chains[id]
	if live == nil {
		return chainJob{}, false
	}
	return live.job, true
}

func listChains(c *Config) []chainJob {
	chainMu.Lock()
	defer chainMu.Unlock()
	if c != nil {
		recallChainsLocked(c)
	}
	out := make([]chainJob, 0, len(chains))
	for _, live := range chains {
		if c != nil && live.c != nil && live.c.WorkDir != c.WorkDir {
			continue
		}
		out = append(out, live.job)
	}
	sortChains(out)
	return out
}

func forgetChain(c *Config, id string) bool {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return false
	}
	chainMu.Lock()
	defer chainMu.Unlock()
	if c != nil {
		recallChainsLocked(c)
	}
	live := chains[id]
	if live == nil || live.job.ID != id || !taskTerminal(live.job.Status) {
		return false
	}
	delete(chains, id)
	if c == nil {
		return true
	}
	err := os.Remove(filepath.Join(chainDir(c), id+".json"))
	if err != nil && !os.IsNotExist(err) {
		chains[id] = live
		return false
	}
	return true
}

func sortChains(out []chainJob) {
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].ID < out[i].ID {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
}

func publicChildID(ref, id string) bool {
	prefix := ref + "-"
	if ref == "" || !strings.HasPrefix(id, prefix) {
		return false
	}
	tail := id[len(prefix):]
	if tail == "" {
		return false
	}
	for _, r := range tail {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func namePublicChain(ref, title string) {
	title = strings.TrimSpace(title)
	if ref == "" || title == "" || title == "загрузка" {
		return
	}
	chainMu.Lock()
	defer chainMu.Unlock()
	for _, live := range chains {
		if live == nil {
			continue
		}
		hit := false
		for _, s := range live.job.Steps {
			if s.Ref == ref {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		if live.job.Description != "" && live.job.Description != "загрузка" {
			return
		}
		live.job.Description = title
		live.job.Updated = time.Now().Format(time.RFC3339)
		_ = saveChainLocked(live)
		return
	}
}

func chainOwnsTransfer(id string) bool {
	if id == "" {
		return false
	}
	chainMu.Lock()
	defer chainMu.Unlock()
	for _, live := range chains {
		if live == nil {
			continue
		}
		for _, s := range live.job.Steps {
			if s.Ref == "" {
				continue
			}
			if s.Ref == id || publicChildID(s.Ref, id) {
				return true
			}
		}
	}
	return false
}

func chainTransferIDs(refs []string) []string {
	set := map[string]bool{}
	for _, ref := range refs {
		if ref != "" {
			set[ref] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	transferMu.Lock()
	defer transferMu.Unlock()
	for id := range transfers {
		for ref := range set {
			if publicChildID(ref, id) {
				set[id] = true
				break
			}
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func transferByID(id string) (transferView, bool) {
	transferMu.Lock()
	defer transferMu.Unlock()
	v := transfers[id]
	if v == nil {
		return transferView{}, false
	}
	return *v, true
}

func chainDir(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "chains")
}

func saveChainLocked(live *liveChain) error {
	if live == nil || live.c == nil {
		return nil
	}
	dir := chainDir(live.c)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(live.job, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, live.job.ID+".json"), append(raw, '\n'), 0o600)
}

func recallChains(c *Config) {
	chainMu.Lock()
	defer chainMu.Unlock()
	recallChainsLocked(c)
}

func recallChainsLocked(c *Config) {
	if c == nil {
		return
	}
	entries, err := os.ReadDir(chainDir(c))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if _, ok := chains[id]; ok {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(chainDir(c), e.Name()))
		if err != nil {
			continue
		}
		var job chainJob
		if json.Unmarshal(raw, &job) != nil || job.ID == "" {
			continue
		}
		interrupted := false
		if job.Status == "working" || job.Status == "paused" {
			job.Status = "failed"
			interrupted = true
			if job.Index < len(job.Steps) {
				job.Steps[job.Index].Status = "failed"
				job.Steps[job.Index].Detail = "прервано перезапуском"
			}
		}
		live := &liveChain{job: job, c: c, gen: 1}
		chains[id] = live
		_ = saveChainLocked(live)
		if interrupted {
			_ = appendNotification(c, "цепочка", chainText(job), "error", firstChainPath(job))
		}
	}
}

func chainTitle(job chainJob) string {
	if job.Description != "" {
		return job.Description
	}
	return job.ID
}

func firstChainPath(job chainJob) string {
	for _, s := range job.Steps {
		if s.Input != "" {
			return s.Input
		}
		if s.Local != "" {
			return s.Local
		}
		if s.Output != "" && !strings.HasPrefix(s.Output, "disk:") {
			return s.Output
		}
	}
	return ""
}

func chainText(job chainJob) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", chainTitle(job), job.Status)
	lastKeep := -1
	failed := -1
	for i, s := range job.Steps {
		if s.Keep {
			lastKeep = i
		}
		if s.Status == "failed" {
			failed = i
		}
	}
	if lastKeep >= 0 {
		writeChainStep(&b, lastKeep, job.Steps[lastKeep])
	}
	if failed >= 0 && failed != lastKeep {
		writeChainStep(&b, failed, job.Steps[failed])
	}
	return b.String()
}

func writeChainStep(b *strings.Builder, i int, s chainStep) {
	name := s.Action
	inline := false
	if kind, ok := chainKindBy(s.Action); ok {
		if kind.title != "" {
			name = kind.title
		}
		inline = kind.pace == paceInline || (kind.paceOf != nil && kind.paceOf(s) == paceInline)
	}
	if s.Action == "file" && s.Op == "publish" {
		name = "публикация"
	}
	fmt.Fprintf(b, "\n%d %s %s", i+1, name, s.Status)
	if inline && s.Detail != "" {
		fmt.Fprintf(b, " %s", s.Detail)
		return
	}
	if s.Output != "" {
		fmt.Fprintf(b, " %s", s.Output)
	} else if s.Detail != "" {
		fmt.Fprintf(b, " %s", s.Detail)
	}
}

func chainsText(c *Config) string {
	list := listChains(c)
	if len(list) == 0 {
		return "цепочек нет"
	}
	var b strings.Builder
	for i, job := range list {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s %s шаг %d/%d", job.ID, job.Status, job.Index+1, len(job.Steps))
	}
	return b.String()
}

func runDiskChainTask(c *Config, dc *DiskClient, it Item, t Task) {
	defer runningDiskTasks.Delete(it.Path)
	rememberChain(c, t.Steps)
	now := time.Now().Format(time.RFC3339)
	res := Result{ID: t.ID, Description: strings.TrimSpace(t.Description), StartedAt: now}
	id, err := startChain(c, dc, t.ID, t.Description, t.Steps)
	if err != nil {
		res.Status = "error"
		res.ExitCode = -1
		res.FinishedAt = time.Now().Format(time.RFC3339)
		res.Error = err.Error()
		_ = saveOutbox(c, it, res)
		return
	}
	for {
		job, ok := chainSnapshot(id)
		if ok && (job.Status == "completed" || job.Status == "failed" || job.Status == "cancelled") {
			res.FinishedAt = time.Now().Format(time.RFC3339)
			res.StdoutTail = chainText(job)
			if job.Status == "completed" {
				res.Status = "ok"
			} else {
				res.Status = "error"
				res.ExitCode = -1
				res.Error = job.Status
			}
			_ = saveOutbox(c, it, res)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}
