package main

import (
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

func disksTool() mcpTool {
	return mcpTool{
		Name:  "disks",
		Title: "Диски",
		Description: "Смонтированные диски и их пути: загрузочный, том Data и каталоги /Volumes. " +
			"Один вызов вместо поиска тома. Аргументы не нужны.",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func runDisksTool() (map[string]any, *toolRPCError) {
	text, err := buildDiskList()
	if err != nil {
		return toolText("диски: "+err.Error(), map[string]any{"status": "error"}, true), nil
	}
	return toolText(text, map[string]any{"status": "ok", "text": text}, false), nil
}

var dfAllRunner = func() (string, error) {
	out, err := exec.Command("df", "-kP").Output()
	return string(out), err
}

func buildDiskList() (string, error) {
	out, err := dfAllRunner()
	if err != nil {
		return "", err
	}
	var lines []string
	for _, row := range parseDisks(out) {
		lines = append(lines, row.name+"  "+row.path+"  "+formatBytesShort(row.free)+" свободно")
	}
	if len(lines) == 0 {
		return "дисков нет", nil
	}
	return strings.Join(lines, "\n"), nil
}

type mountedDisk struct {
	name string
	path string
	free int64
}

func parseDisks(out string) []mountedDisk {
	var rows []mountedDisk
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[0] == "Filesystem" {
			continue
		}
		avail, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			continue
		}
		path := strings.Join(fields[5:], " ")
		if !interestingMount(fields[0], path) || seen[path] {
			continue
		}
		seen[path] = true
		rows = append(rows, mountedDisk{name: diskName(path), path: path, free: avail * 1024})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].path < rows[j].path })
	return rows
}

func interestingMount(fs, path string) bool {
	switch {
	case fs == "devfs" || fs == "devtmpfs" || fs == "tmpfs" || strings.HasPrefix(fs, "map"):
		return false
	case path == "/" || path == "/System/Volumes/Data":
		return true
	case strings.HasPrefix(path, "/Volumes/") && path != "/Volumes/":
		return true
	case strings.HasPrefix(path, "/mnt/") || strings.HasPrefix(path, "/media/"):
		return true
	default:
		return false
	}
}

func diskName(path string) string {
	if path == "/" {
		return "система"
	}
	name := strings.TrimSpace(path[strings.LastIndex(path, "/")+1:])
	if name == "" {
		return path
	}
	return name
}
