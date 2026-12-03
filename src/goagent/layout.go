package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Конфиг и состояние лежат не в корне рабочей папки: там остаются передачи,
// плагины и журнал. Старый файл из корня переносится, если нового ещё нет.

func defaultConfigPath() string {
	return expandPath("~/goagent/config/config.json")
}

func agentStatePath(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "state.json")
}

func adoptConfig(path string) string {
	if path == "" || filepath.Base(path) != "config.json" {
		return path
	}
	dir := filepath.Dir(path)
	var legacy, next string
	if filepath.Base(dir) == "config" {
		next = path
		legacy = filepath.Join(filepath.Dir(dir), "config.json")
	} else {
		legacy = path
		next = filepath.Join(dir, "config", "config.json")
	}
	if _, err := os.Stat(next); err == nil {
		return next
	}
	if _, err := os.Stat(legacy); err != nil {
		return path
	}
	if err := os.MkdirAll(filepath.Dir(next), 0o700); err != nil {
		return path
	}
	if err := os.Rename(legacy, next); err != nil {
		return path
	}
	return next
}

func migrateWorkJSON(work string) {
	if work == "" {
		return
	}
	moves := [][2]string{
		{"mcp.json", filepath.Join("config", "mcp.json")},
		{"state.json", filepath.Join("state", "state.json")},
		{"plugins.state.json", filepath.Join("state", "plugins.state.json")},
		{"allowlist.pending.json", filepath.Join("state", "allowlist.pending.json")},
	}
	for _, m := range moves {
		moveIfAbsent(filepath.Join(work, m[0]), filepath.Join(work, m[1]))
	}
	foldLegacyNotes(&Config{WorkDir: work})
}

func moveIfAbsent(old, next string) {
	if _, err := os.Stat(next); err == nil {
		return
	}
	if _, err := os.Stat(old); err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(next), 0o700); err != nil {
		return
	}
	_ = os.Rename(old, next)
}

func foldLegacyNotes(c *Config) {
	if c == nil || c.WorkDir == "" {
		return
	}
	oldPath := filepath.Join(c.WorkDir, "notifications.json")
	b, err := os.ReadFile(oldPath)
	if err != nil {
		return
	}
	var old []storedNote
	if json.Unmarshal(b, &old) != nil {
		return
	}
	next := filepath.Join(c.WorkDir, "state", "notifications.json")
	var cur []storedNote
	if nb, err := os.ReadFile(next); err == nil {
		_ = json.Unmarshal(nb, &cur)
	}
	seen := map[string]bool{}
	var out []storedNote
	for _, n := range append(old, cur...) {
		if n.ID == "" || seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		out = append(out, n)
	}
	if len(out) > 150 {
		out = out[:150]
	}
	if err := os.MkdirAll(filepath.Dir(next), 0o700); err != nil {
		return
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	tmp := next + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, next); err != nil {
		return
	}
	_ = os.Remove(oldPath)
}
