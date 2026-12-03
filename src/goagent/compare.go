package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
)

// Сверка папки живёт в агенте: в ответ попадают только различия имён и размеров.
// Файлы не копируются.

const (
	compareDefaultLimit = 20
	compareMaxLimit     = 30
)

type compareItem struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	LocalSize int64  `json:"local_size"`
	DiskSize  int64  `json:"disk_size"`
}

func compareTool() mcpTool {
	return mcpTool{
		Name:  "compare",
		Title: "Сверка папки",
		Description: "Прямые файлы папки на машине и папки на Диске: чего нет и где размер другой. " +
			"Вложенные папки не открываются. Файлы не копируются.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"local":  map[string]any{"type": "string", "description": "Папка на машине. Можно с ~."},
				"remote": map[string]any{"type": "string", "description": "Папка disk:/."},
				"limit":  map[string]any{"type": "integer", "description": "Сколько строк вернуть. По умолчанию 20, больше 30 становится 30."},
			},
			"required":             []string{"local", "remote"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": true},
		Execution:   toolExecution(),
	}
}

func runCompareTool(c *Config, dc *DiskClient, args json.RawMessage) (map[string]any, *toolRPCError) {
	if dc == nil {
		return nil, &toolRPCError{rpcInternal, "disk client is not configured"}
	}
	var p struct {
		Local  string `json:"local"`
		Remote string `json:"remote"`
		Limit  int    `json:"limit"`
	}
	if err := unmarshalExact(args, &p); err != nil || strings.TrimSpace(p.Local) == "" || strings.TrimSpace(p.Remote) == "" {
		return nil, &toolRPCError{rpcInvalidParams, "local and remote are required"}
	}
	if p.Limit < 0 {
		return nil, &toolRPCError{rpcInvalidParams, "limit must be >= 0"}
	}
	if p.Limit == 0 {
		p.Limit = compareDefaultLimit
	}
	if p.Limit > compareMaxLimit {
		p.Limit = compareMaxLimit
	}
	if msg := pathBlock(c, p.Local); msg != "" {
		return nil, &toolRPCError{rpcInvalidParams, msg}
	}
	dir, err := compareLocalDir(p.Local)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	remote, err := diskFolderPath(p.Remote)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	if remote == "" {
		return nil, &toolRPCError{rpcInvalidParams, "remote is required"}
	}
	note := diskTrimNote(p.Remote, remote)
	localFiles, err := localFolderFiles(dir)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	diskFiles, err := diskFolderFiles(dc, remote)
	if err != nil {
		if err.Error() == "path is a file" {
			return nil, &toolRPCError{rpcInvalidParams, joinNote(note, err.Error())}
		}
		return toolText(joinNote(note, err.Error()), map[string]any{"status": "error"}, true), nil
	}
	items := buildCompare(localFiles, diskFiles)
	found := len(items)
	truncated := false
	if found > p.Limit {
		items = items[:p.Limit]
		truncated = true
	}
	return toolText(joinNote(note, compareLines(items)), map[string]any{
		"status": "ok", "found": found, "count": len(items), "truncated": truncated,
		"items": items,
	}, false), nil
}

func compareLocalDir(p string) (string, error) {
	path, err := cleanLocalPath(p)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("path is not a directory")
	}
	return path, nil
}

func localFolderFiles(dir string) (map[string]int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		out[e.Name()] = info.Size()
	}
	return out, nil
}

func diskFolderFiles(dc *DiskClient, path string) (map[string]int64, error) {
	page, err := dc.diskGet("/v1/disk/resources", url.Values{
		"path":  {path},
		"limit": {"1"},
	})
	if err != nil {
		return nil, err
	}
	if page.Type == "file" {
		return nil, fmt.Errorf("path is a file")
	}
	items, err := dc.List(path)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, it := range items {
		if it.Type == "dir" || it.Name == "" {
			continue
		}
		out[it.Name] = it.Size
	}
	return out, nil
}

func buildCompare(local, remote map[string]int64) []compareItem {
	names := make([]string, 0, len(local)+len(remote))
	seen := map[string]bool{}
	for name := range local {
		names = append(names, name)
		seen[name] = true
	}
	for name := range remote {
		if !seen[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var onlyLocal, onlyDisk, sizes []compareItem
	for _, name := range names {
		localSize, inLocal := local[name]
		diskSize, inDisk := remote[name]
		switch {
		case inLocal && !inDisk:
			onlyLocal = append(onlyLocal, compareItem{Kind: "local", Name: name, LocalSize: localSize})
		case inDisk && !inLocal:
			onlyDisk = append(onlyDisk, compareItem{Kind: "disk", Name: name, DiskSize: diskSize})
		case localSize != diskSize:
			sizes = append(sizes, compareItem{Kind: "size", Name: name, LocalSize: localSize, DiskSize: diskSize})
		}
	}
	out := make([]compareItem, 0, len(onlyLocal)+len(onlyDisk)+len(sizes))
	out = append(out, onlyLocal...)
	out = append(out, onlyDisk...)
	out = append(out, sizes...)
	return out
}

func compareLines(items []compareItem) string {
	if len(items) == 0 {
		return "различий нет"
	}
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		switch it.Kind {
		case "local":
			fmt.Fprintf(&b, "нет на Диске\t%s\t%d", it.Name, it.LocalSize)
		case "disk":
			fmt.Fprintf(&b, "только на Диске\t%s\t%d", it.Name, it.DiskSize)
		default:
			fmt.Fprintf(&b, "размер не совпал\t%s\t%d\t%d", it.Name, it.LocalSize, it.DiskSize)
		}
	}
	return b.String()
}
