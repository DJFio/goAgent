package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Чтение окна и поиск фразы живут в агенте: shell отдал бы хвост вывода,
// а здесь в ответ попадает только запрошенный кусок.

const (
	readDefaultLimit = 40
	readMaxLimit     = 80
	searchDefault    = 20
	searchMaxLimit   = 30
	shownLineCap     = 400
	searchMaxFiles   = 4000
	searchMaxBytes   = 32 << 20
	searchMaxFile    = 8 << 20
)

func readTool() mcpTool {
	return mcpTool{
		Name:        "read",
		Title:       "Кусок файла",
		Description: "Строки одного локального файла. offset — с какой строки, limit — сколько. Отрицательный offset берёт хвост: -80 — последние строки, не больше limit. В текст попадает только это окно. Папка config и пути из restricted не открываются. folder_allow открывает только allow_dirs.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Файл на машине. Можно с ~."},
				"offset": map[string]any{"type": "integer", "description": "Номер первой строки, с 1. Поле опущено — 1. Отрицательное — с конца: -80 и limit 80 отдают последние 80 строк."},
				"limit":  map[string]any{"type": "integer", "description": "Сколько строк. По умолчанию 40, больше 80 становится 80."},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func searchTool() mcpTool {
	return mcpTool{
		Name:        "search",
		Title:       "Поиск фразы",
		Description: "Ищет фразу в текстовых файлах каталога. В текст — путь, номер строки и сама строка, не больше limit. Папка config и пути из restricted не открываются. folder_allow открывает только allow_dirs.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Фраза как есть, без регулярных выражений."},
				"onlyin":  map[string]any{"type": "string", "description": "Каталог, внутри которого искать. Можно с ~."},
				"limit":   map[string]any{"type": "integer", "description": "Сколько строк вернуть. По умолчанию 20, больше 30 становится 30."},
			},
			"required":             []string{"pattern", "onlyin"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
		Execution:   toolExecution(),
	}
}

func runReadTool(c *Config, args json.RawMessage) (map[string]any, *toolRPCError) {
	var p struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := unmarshalExact(args, &p); err != nil || strings.TrimSpace(p.Path) == "" {
		return nil, &toolRPCError{rpcInvalidParams, "path is required"}
	}
	offset, limit, err := windowBounds(p.Offset, p.Limit, readDefaultLimit, readMaxLimit)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	if msg := pathBlock(c, p.Path); msg != "" {
		return nil, &toolRPCError{rpcInvalidParams, msg}
	}
	path, err := localFilePath(p.Path)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	text, offset, total, truncated, err := readFileWindow(path, offset, limit)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	return toolText(text, map[string]any{
		"status": "ok", "path": path, "offset": offset, "limit": limit,
		"total_lines": total, "truncated": truncated,
	}, false), nil
}

func runSearchTool(c *Config, args json.RawMessage) (map[string]any, *toolRPCError) {
	var p struct {
		Pattern string `json:"pattern"`
		OnlyIn  string `json:"onlyin"`
		Limit   int    `json:"limit"`
	}
	if err := unmarshalExact(args, &p); err != nil {
		return nil, &toolRPCError{rpcInvalidParams, "pattern and onlyin are required"}
	}
	p.Pattern = strings.TrimSpace(p.Pattern)
	if p.Pattern == "" || strings.TrimSpace(p.OnlyIn) == "" {
		return nil, &toolRPCError{rpcInvalidParams, "pattern and onlyin are required"}
	}
	_, limit, err := windowBounds(1, p.Limit, searchDefault, searchMaxLimit)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	if msg := pathBlock(c, p.OnlyIn); msg != "" {
		return nil, &toolRPCError{rpcInvalidParams, msg}
	}
	dir, err := localDirPath(p.OnlyIn)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	hits, found, truncated := searchTree(c, dir, p.Pattern, limit)
	text := "совпадений нет"
	if len(hits) > 0 {
		var b strings.Builder
		for i, hit := range hits {
			if i > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "%s:%d: %s", hit.path, hit.line, hit.text)
		}
		text = b.String()
	}
	return toolText(text, map[string]any{
		"status": "ok", "found": found, "count": len(hits), "truncated": truncated,
	}, false), nil
}

func windowBounds(offset, limit, def, max int) (int, int, error) {
	if limit < 0 {
		return 0, 0, fmt.Errorf("limit must be >= 0")
	}
	if offset == 0 {
		offset = 1
	}
	if limit == 0 {
		limit = def
	}
	if limit > max {
		limit = max
	}
	return offset, limit, nil
}

func localFilePath(p string) (string, error) {
	path, err := cleanLocalPath(p)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("path is a directory")
	}
	return path, nil
}

func localDirPath(p string) (string, error) {
	path, err := cleanLocalPath(p)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("onlyin is not a directory")
	}
	return path, nil
}

func cleanLocalPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || strings.Contains(p, "\x00") {
		return "", fmt.Errorf("path is required")
	}
	return filepath.Clean(expandPath(p)), nil
}

func readFileWindow(path string, offset, limit int) (string, int, int, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, 0, false, err
	}
	defer f.Close()
	if binary, err := fileLooksBinary(f); err != nil {
		return "", 0, 0, false, err
	} else if binary {
		return "", 0, 0, false, fmt.Errorf("not a text file")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, 0, false, err
	}
	return scanWindow(f, offset, limit)
}

func fileLooksBinary(r io.Reader) (bool, error) {
	buf := make([]byte, 512)
	n, err := r.Read(buf)
	if err != nil && err != io.EOF {
		return false, err
	}
	return bytes.Contains(buf[:n], []byte{0}), nil
}

func scanWindow(r io.Reader, offset, limit int) (string, int, int, bool, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	if offset < 0 {
		return scanTail(sc, -offset, limit)
	}
	var lines []string
	total := 0
	clipped := false
	for sc.Scan() {
		total++
		if total < offset || len(lines) >= limit {
			continue
		}
		line, cut := clipLine(sc.Text())
		if cut {
			clipped = true
		}
		lines = append(lines, line)
	}
	if err := sc.Err(); err != nil {
		return "", offset, total, true, err
	}
	truncated := clipped || offset > 1 || (total > 0 && len(lines) < total)
	if offset > total {
		truncated = false
	}
	return strings.Join(lines, "\n"), offset, total, truncated, nil
}

// scanTail держит последние min(fromEnd, limit) строк. offset в ответе — номер первой из них с начала файла.
func scanTail(sc *bufio.Scanner, fromEnd, limit int) (string, int, int, bool, error) {
	want := fromEnd
	if want > limit {
		want = limit
	}
	if want < 1 {
		want = 1
	}
	ring := make([]string, 0, want)
	total := 0
	clipped := false
	for sc.Scan() {
		total++
		line, cut := clipLine(sc.Text())
		if cut {
			clipped = true
		}
		if len(ring) == want {
			ring = ring[1:]
		}
		ring = append(ring, line)
	}
	if err := sc.Err(); err != nil {
		return "", 0, total, true, err
	}
	start := 1
	if total > len(ring) {
		start = total - len(ring) + 1
	}
	truncated := clipped || start > 1
	return strings.Join(ring, "\n"), start, total, truncated, nil
}

func clipLine(s string) (string, bool) {
	if len(s) <= shownLineCap {
		return s, false
	}
	cut := 0
	for i := range s {
		if i > shownLineCap {
			break
		}
		cut = i
	}
	if cut == 0 {
		return "", true
	}
	return s[:cut], true
}

type searchHit struct {
	path string
	line int
	text string
}

func searchTree(c *Config, root, pattern string, limit int) ([]searchHit, int, bool) {
	var hits []searchHit
	found := 0
	files := 0
	scanned := 0
	truncated := false
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if pathBlock(c, path) != "" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		files++
		if files > searchMaxFiles || scanned > searchMaxBytes {
			truncated = true
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil || info.Size() > searchMaxFile {
			return nil
		}
		n, more, bytesRead := searchFileLines(path, pattern, limit-len(hits))
		scanned += bytesRead
		found += n
		hits = append(hits, more...)
		if n > len(more) {
			truncated = true
		}
		if scanned > searchMaxBytes {
			truncated = true
			return filepath.SkipAll
		}
		return nil
	})
	if found > len(hits) {
		truncated = true
	}
	return hits, found, truncated
}

func searchFileLines(path, pattern string, room int) (int, []searchHit, int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, 0
	}
	defer f.Close()
	if binary, err := fileLooksBinary(f); err != nil || binary {
		return 0, nil, 0
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, nil, 0
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	found := 0
	number := 0
	var hits []searchHit
	read := 0
	for sc.Scan() {
		number++
		line := sc.Text()
		read += len(line) + 1
		if !strings.Contains(line, pattern) {
			continue
		}
		found++
		if room <= 0 || len(hits) >= room {
			continue
		}
		text, _ := clipLine(line)
		hits = append(hits, searchHit{path: path, line: number, text: text})
	}
	return found, hits, read
}
