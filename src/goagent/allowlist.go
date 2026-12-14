package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// allowlistProposal — просьба с Диска. Сама по себе список не меняет.
type allowlistProposal struct {
	Description string   `json:"description"`
	Add         []string `json:"add"`
	Remove      []string `json:"remove"`
}

// allowlistPending — разница, которая ждёт ответа в терминале.
type allowlistPending struct {
	Description string   `json:"description,omitempty"`
	Add         []string `json:"add,omitempty"`
	Remove      []string `json:"remove,omitempty"`
	Next        []string `json:"next"`
	Hash        string   `json:"hash"`
	Source      string   `json:"source,omitempty"`
	TaskID      string   `json:"task_id,omitempty"`
}

var (
	allowlistMu      sync.Mutex
	errAllowlistBusy = errors.New("подтверждение уже ждёт ответа")
	errAllowlistSame = errors.New("список не меняется")
	errAllowlistNone = errors.New("нет предложения по белому списку")
)

type allowlistDiff struct {
	Description string   `json:"description,omitempty"`
	Add         []string `json:"add,omitempty"`
	Remove      []string `json:"remove,omitempty"`
}

func (c *Config) ProposalsDir() string {
	return c.BaseFolder + "/proposals/" + c.MachineID
}

func pendingPath(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "allowlist.pending.json")
}

func checkCommandName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, `/\`) || s == "." || s == ".." {
		return "", fmt.Errorf("недопустимое имя команды: %q", s)
	}
	return s, nil
}

// applyAllowlist строит будущий список. Имена с путём отклоняются:
// в белый список входит только имя программы, как при запуске.
func applyAllowlist(current, add, remove []string) (next, added, removed []string, err error) {
	drop := map[string]bool{}
	for _, name := range remove {
		name, err = checkCommandName(name)
		if err != nil {
			return nil, nil, nil, err
		}
		drop[name] = true
	}
	have := map[string]bool{}
	for _, name := range current {
		if drop[name] {
			removed = append(removed, name)
			continue
		}
		if have[name] {
			continue
		}
		have[name] = true
		next = append(next, name)
	}
	for _, name := range add {
		name, err = checkCommandName(name)
		if err != nil {
			return nil, nil, nil, err
		}
		if drop[name] {
			return nil, nil, nil, fmt.Errorf("команда %q одновременно в add и remove", name)
		}
		if have[name] {
			continue
		}
		have[name] = true
		next = append(next, name)
		added = append(added, name)
	}
	return next, added, removed, nil
}

func loadPending(c *Config) (allowlistPending, error) {
	b, err := os.ReadFile(pendingPath(c))
	if err != nil {
		return allowlistPending{}, err
	}
	var p allowlistPending
	err = json.Unmarshal(b, &p)
	return p, err
}

func savePending(c *Config, p allowlistPending) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(pendingPath(c)), 0o700); err != nil {
		return err
	}
	return os.WriteFile(pendingPath(c), append(b, '\n'), 0o600)
}

func removePending(c *Config) {
	if err := os.Remove(pendingPath(c)); err != nil && !os.IsNotExist(err) {
		logf(c.WorkDir, "allowlist pending remove: %v", err)
	}
}

// syncAllowlistProposal запоминает предложение. Тот же файл, пока на него не ответили
// или уже ответили, заново не записывается. Исчезновение файла снимает ожидание.
func syncAllowlistProposal(c *Config, dc *DiskClient, st *State, statePath string) {
	allowlistMu.Lock()
	defer allowlistMu.Unlock()
	items, err := dc.List(c.ProposalsDir())
	if err != nil {
		logf(c.WorkDir, "allowlist proposal: %v", err)
		return
	}
	var raw []byte
	var found bool
	for _, it := range items {
		if it.Type == "file" && it.Name == "allowlist.json" {
			raw, err = dc.Download(it.File)
			if err != nil {
				logf(c.WorkDir, "allowlist proposal download: %v", err)
				return
			}
			found = true
			break
		}
	}
	if !found {
		if p, err := loadPending(c); err == nil && p.Source == "mcp" {
			return
		}
		removePending(c)
		return
	}
	if p, err := loadPending(c); err == nil && p.Source == "mcp" {
		return
	}
	sum := sha256sum(raw)
	if sum == st.AllowlistSeen {
		removePending(c)
		return
	}
	if p, err := loadPending(c); err == nil && p.Hash == sum {
		return
	}
	var prop allowlistProposal
	if err := json.Unmarshal(raw, &prop); err != nil {
		logf(c.WorkDir, "allowlist proposal: неверный json: %v", err)
		return
	}
	next, added, removed, err := applyAllowlist(c.Allowlist, prop.Add, prop.Remove)
	if err != nil {
		logf(c.WorkDir, "allowlist proposal: %v", err)
		return
	}
	if len(added) == 0 && len(removed) == 0 {
		st.AllowlistSeen = sum
		if err := saveState(statePath, st); err != nil {
			logf(c.WorkDir, "state save: %v", err)
			return
		}
		removePending(c)
		return
	}
	if err := savePending(c, allowlistPending{
		Description: strings.TrimSpace(prop.Description),
		Add:         added,
		Remove:      removed,
		Next:        next,
		Hash:        sum,
	}); err != nil {
		logf(c.WorkDir, "allowlist pending: %v", err)
		return
	}
	logf(c.WorkDir, "allowlist ждёт подтверждения: добавить %s, убрать %s", strings.Join(added, ","), strings.Join(removed, ","))
}

// allowlistOption — текст пункта «одобрить». Берётся из description запроса,
// чтобы в консоли это была читаемая опция, а не только имена команд.
func allowlistOption(p allowlistPending) string {
	if s := strings.TrimSpace(p.Description); s != "" {
		return s
	}
	var parts []string
	if len(p.Add) > 0 {
		parts = append(parts, "добавить "+strings.Join(p.Add, ", "))
	}
	if len(p.Remove) > 0 {
		parts = append(parts, "убрать "+strings.Join(p.Remove, ", "))
	}
	if len(parts) == 0 {
		return "изменить белый список"
	}
	return strings.Join(parts, ", ")
}

func approvesAllowlist(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "да", "yes", "y":
		return true
	default:
		return false
	}
}

func updateAllowlistFile(path string, next []string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	raw["allowlist"] = next
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func cleanAllowlist(names []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		var err error
		name, err = checkCommandName(name)
		if err != nil {
			return nil, err
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func readAllowlist(path string) ([]string, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, false, err
	}
	val, ok := raw["allowlist"]
	if !ok {
		return nil, false, nil
	}
	var names []string
	if err := json.Unmarshal(val, &names); err != nil {
		return nil, false, err
	}
	names, err = cleanAllowlist(names)
	if err != nil {
		return nil, false, err
	}
	return names, true, nil
}

func setAllowlist(c *Config, names []string) {
	if c == nil {
		return
	}
	c.Allowlist = append([]string(nil), names...)
}

// promptPendingAllowlist задаёт вопрос в консоли работающего агента.
// Без терминала ничего не читает: ответ остаётся за --confirm-allowlist.
// После «да» текущий процесс сразу берёт новый список, без перезапуска.
func promptPendingAllowlist(cfgPath string, c *Config, in io.Reader, out io.Writer) error {
	if _, err := loadPending(c); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := confirmAllowlistLive(cfgPath, c, in, out); err != nil {
		return err
	}
	fresh, err := LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	c.Allowlist = fresh.Allowlist
	return nil
}

// confirmAllowlist спрашивает в терминале и только после «да» пишет config.json.
// «нет» запоминает хеш предложения, чтобы тот же файл на Диске не спрашивал снова.
func confirmAllowlist(cfgPath string, in io.Reader, out io.Writer) error {
	return confirmAllowlistLive(cfgPath, nil, in, out)
}

func confirmAllowlistLive(cfgPath string, live *Config, in io.Reader, out io.Writer) error {
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	pending, err := loadPending(cfg)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintln(out, "нет предложения по белому списку")
			return nil
		}
		return err
	}
	fmt.Fprintln(out, "Белый список:")
	fmt.Fprintf(out, "  1) %s\n", allowlistOption(pending))
	fmt.Fprintln(out, "  2) оставить как есть")
	fmt.Fprint(out, "Номер: ")
	answer, err := readLine(bufio.NewReader(in))
	if err != nil {
		return err
	}
	yes := approvesAllowlist(answer)
	if err := settleAllowlist(cfgPath, live, yes); err != nil {
		if errors.Is(err, errAllowlistNone) {
			fmt.Fprintln(out, "нет предложения по белому списку")
			return nil
		}
		return err
	}
	if yes {
		fmt.Fprintln(out, "белый список обновлён")
	} else {
		fmt.Fprintln(out, "предложение отклонено")
	}
	return nil
}

// settleAllowlist применяет или отклоняет открытый вопрос.
// Для предложения с Диска запоминает хеш. Вопрос из MCP хеш Диска не занимает.
func settleAllowlist(cfgPath string, live *Config, yes bool) error {
	allowlistMu.Lock()
	defer allowlistMu.Unlock()
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	pending, err := loadPending(cfg)
	if err != nil {
		if os.IsNotExist(err) {
			return errAllowlistNone
		}
		return err
	}
	statePath := agentStatePath(cfg)
	st := loadState(statePath)
	if pending.Source != "mcp" {
		st.AllowlistSeen = pending.Hash
	}
	if !yes {
		if err := saveState(statePath, st); err != nil {
			return err
		}
		removePending(cfg)
		finishAllowlist(cfg, pending.TaskID, Result{Status: "error", Error: "предложение отклонено"})
		return nil
	}
	if err := updateAllowlistFile(cfgPath, pending.Next); err != nil {
		return err
	}
	if err := saveState(statePath, st); err != nil {
		return err
	}
	removePending(cfg)
	if live != nil {
		live.Allowlist = append([]string(nil), pending.Next...)
	}
	text := "белый список обновлён"
	if len(pending.Add) > 0 {
		text += "\nдобавлено: " + strings.Join(pending.Add, ", ")
	}
	if len(pending.Remove) > 0 {
		text += "\nубрано: " + strings.Join(pending.Remove, ", ")
	}
	finishAllowlist(cfg, pending.TaskID, Result{Status: "ok", StdoutTail: text + "\n"})
	go notifyResource("goagent://allowlist")
	return nil
}

func finishAllowlist(c *Config, id string, res Result) {
	if c == nil || id == "" {
		return
	}
	var dc *DiskClient
	if sup != nil {
		dc = sup.dc
	}
	finishCommandTask(c, dc, id, nil, res)
}

func pendingAllowlistView(c *Config) *allowlistDiff {
	p, err := loadPending(c)
	if err != nil {
		return nil
	}
	return &allowlistDiff{Description: p.Description, Add: p.Add, Remove: p.Remove}
}

// beginAllowlistConfirm запоминает вопрос от MCP. Список при этом не меняется.
func beginAllowlistConfirm(c *Config, desc string, add, remove []string, taskID string) error {
	allowlistMu.Lock()
	defer allowlistMu.Unlock()
	if _, err := loadPending(c); err == nil {
		return errAllowlistBusy
	} else if !os.IsNotExist(err) {
		return err
	}
	next, added, removed, err := applyAllowlist(c.Allowlist, add, remove)
	if err != nil {
		return err
	}
	if len(added) == 0 && len(removed) == 0 {
		return errAllowlistSame
	}
	body := desc + "\n" + strings.Join(added, ",") + "\n" + strings.Join(removed, ",")
	return savePending(c, allowlistPending{
		Description: strings.TrimSpace(desc),
		Add:         added,
		Remove:      removed,
		Next:        next,
		Hash:        sha256sum([]byte(body)),
		Source:      "mcp",
		TaskID:      taskID,
	})
}
