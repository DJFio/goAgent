package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSourcesAreLinkedIntoTests(t *testing.T) {
	parent, err := os.ReadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range parent {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		got, err := os.Readlink(name)
		if err != nil || got != "../"+name {
			t.Fatalf("%s link %q %v", name, got, err)
		}
	}
}

func TestAgentDocsAreSeparateContracts(t *testing.T) {
	root := filepath.Join("..", "..", "..", "agents")
	need := map[string][]string{
		"START.md":           {"README.md", "tasks.md", "shell.md", "file.md", "mcp.md", "spotlight.md", "look.md", "finder.md", "notify.md", "disks.md", "handbrake.md", "chain.md", "read.md", "search.md", "disk.md", "public.md", "compare.md", "digest.md", "transfer-status.md", "render-watch.md", "last_seen", "Доступ по порядку: MCP, обратный SSH, файловый MCP через Яндекс Диск, задания"},
		"public.md":          {"download_dir", "~/Downloads", "local", "download_parallel", "md5", "sha256", "tasks/resume", "public http", "файлов нет", "public url is invalid", "local path must be a directory", "пробел по краям снят", ".part", "Range", "path is restricted", "path is not allowed"},
		"compare.md":         {"local", "remote", "нет на Диске", "только на Диске", "размер не совпал", "различий нет", "truncated", "path is not a directory", "пробел по краям снят"},
		"disk.md":            {"uploaded", "last-uploaded", "resources/files", "created", "size", "video", "limit", "файлов нет", "truncated", "path is a file", "file", "unknown sort"},
		"handbrake.md":       {"HandBrakeCLI", "tools/", "hb.mp4", "remote", "pause", "PresetName", "--preset-import-file", "списка"},
		"chain.md":           {"handbrake", "upload", "render_handbrake_preset", "start", "pause", "cancel", "keep"},
		"read.md":            {"offset", "limit", "total_lines", "truncated", "not a text file", "с конца", "path is restricted", "path is not allowed"},
		"search.md":          {"pattern", "onlyin", "found", "совпадений нет", "8 МБ", "path is restricted", "path is not allowed"},
		"disks.md":           {"/Volumes", "disks", "Data"},
		"digest.md":          {"digest_at", "digest_hours", "digest_dirs", "уведомлен", "config.json", "only"},
		"transfer-status.md": {"передач нет", "downloads", "since"},
		"render-watch.md":    {"render_watch", "render_dir", "render_upload_remote", "render_handbrake_preset", "IsRenderingInProgress", "GetRenderJobStatus", "JobStatus", "Complete", "Failed", "TargetDir", "OutputFilename", ".DS_Store", "hb.mp4"},
		"finder.md":          {"open -R", "path", "папк"},
		"notify.md":          {"150", "path", "finder", "widget", "notifications.json"},
		"spotlight.md":       {"mdfind", "query", "name", "path", "onlyin", "limit", "не сохран", "fields", "onlyin is required", "path is not allowed", "path is restricted"},
		"look.md":            {"path", "reference", "parts", "scene", "text", "faces", "color", "quality", "compare", "psnr", "ssim", "vmaf", "ffmpeg libvmaf is not available", "path is required", "path is restricted", "path is not allowed", "samples", "motion", "span", "frame", "clip", "at", "не сохран", "skin_rgb", "bars", "reference is required", "shadow_clip", "1280", "grade", "offset", "gain", "delta_e", "skin_delta_e", "residual", "linear"},
		"shell.md":           {"массив argv", "allowlist", "4000", "cwd", "stat", "shell_off", "sh -c", "ProxyCommand", "песочница оборвала команду", "shell-rules.json", "path is restricted", "path is not allowed"},
		"file.md":            {"timeout_sec", "disk:/", "tasks/cancel", "tasks/resume", "statusMessage", "осталось", "не останавливает", "ту же ссылку", ".download", ".upload", ".part", "md5", "sha256", "no such file or directory", "60 с", "Content-Range", "412", "30 минут", "restart", "100-continue", "resources/upload", "409", "ydisk3", "403", "пробел по краям снят", "инструмент `public`", "path is restricted", "path is not allowed"},
		"mcp.md":             {"Доступ по порядку", "обратный SSH", "Файловый MCP", "notifications/initialized", "4000", "8000", "tasks/cancel", "tasks/resume", "goagent://allowlist", "goagent://folders", "action` `propose", "call-rules", "resources/subscribe", "completion/complete", "size", "disk.md", "public.md", "файлов нет", "compare.md", "различий нет", "пробел по краям снят", "shell_off", "песочница оборвала команду", "с конца", "download_dir"},
		"tasks.md":           {"id", "4000", "8000", "invalid task json", "command not in allowlist", "_status.json", "сортир", "Четвёртый способ"},
	}
	for name, parts := range need {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		for _, part := range parts {
			if !strings.Contains(text, part) {
				t.Fatalf("%s missing %q", name, part)
			}
		}
		for _, human := range []string{"вкладк", "страниц", "крестик", "всплыва", "Safari", "Алиса", "кнопк"} {
			if strings.Contains(strings.ToLower(text), human) {
				t.Fatalf("%s has human text %q", name, human)
			}
		}
	}
	readme, err := os.ReadFile(filepath.Join(root, "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	page := string(readme)
	for _, part := range []string{"Крестик", "всплывающее", "Выключить", "вкладка «настройки»", "mcp.json", "Пауза", "reverse_port", "8756", "Доступ по порядку", "обратный SSH"} {
		if !strings.Contains(page, part) {
			t.Fatalf("README missing %q", part)
		}
	}
}
