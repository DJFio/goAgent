// spotlight ищет файлы через Spotlight: mdfind для списка и mdls для метаданных.
// Ответ печатается в stdout и никуда не записывается: следующий вызов начинает сначала.
// Список короткий, потому что агент оставляет от рутины последние 8000 байт.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLimit   = 20
	maxLimit       = 30
	maxResultBytes = 7000
	maxMdfindBytes = 256 << 10
	searchTimeout  = 30 * time.Second
)

var metaNames = []string{
	"kMDItemDisplayName",
	"kMDItemKind",
	"kMDItemContentType",
	"kMDItemFSSize",
	"kMDItemFSCreationDate",
	"kMDItemFSContentChangeDate",
	"kMDItemTitle",
	"kMDItemAuthors",
	"kMDItemDurationSeconds",
	"kMDItemPixelWidth",
	"kMDItemPixelHeight",
	"kMDItemCodecs",
}

type Args struct {
	Query     string   `json:"query"`
	Name      string   `json:"name"`
	Path      string   `json:"path"`
	OnlyIn    string   `json:"onlyin"`
	Interpret bool     `json:"interpret"`
	Limit     int      `json:"limit"`
	Fields    []string `json:"fields"`
}

type Item struct {
	Path        string   `json:"path,omitempty"`
	Name        string   `json:"name,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	ContentType string   `json:"content_type,omitempty"`
	Size        int64    `json:"size,omitempty"`
	Created     string   `json:"created,omitempty"`
	Modified    string   `json:"modified,omitempty"`
	Title       string   `json:"title,omitempty"`
	Authors     []string `json:"authors,omitempty"`
	DurationSec float64  `json:"duration_sec,omitempty"`
	PixelWidth  int64    `json:"pixel_width,omitempty"`
	PixelHeight int64    `json:"pixel_height,omitempty"`
	Codecs      []string `json:"codecs,omitempty"`
}

type Result struct {
	Status    string `json:"status"`
	Query     string `json:"query,omitempty"`
	Name      string `json:"name,omitempty"`
	Path      string `json:"path,omitempty"`
	OnlyIn    string `json:"onlyin,omitempty"`
	Found     int    `json:"found"`
	Count     int    `json:"count"`
	Truncated bool   `json:"truncated,omitempty"`
	Items     []Item `json:"items,omitempty"`
	Error     string `json:"error,omitempty"`
}

type runner func(ctx context.Context, name string, args ...string) (string, bool, error)

func main() {
	args, err := readArgs()
	if err != nil {
		emit(Result{Status: "error", Error: err.Error()})
	}
	emit(search(args))
}

func readArgs() (Args, error) {
	var args Args
	if len(os.Args) > 1 {
		err := json.Unmarshal([]byte(os.Args[1]), &args)
		return args, err
	}
	err := json.NewDecoder(os.Stdin).Decode(&args)
	if err == io.EOF {
		return args, nil
	}
	return args, err
}

func emit(r Result) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(b))
	if r.Status != "ok" {
		os.Exit(1)
	}
}

func search(args Args) Result {
	if runtime.GOOS != "darwin" {
		return Result{Status: "error", Error: "spotlight is only available on macOS"}
	}
	if _, err := exec.LookPath("mdfind"); err != nil {
		return Result{Status: "error", Error: "spotlight is not available"}
	}
	return searchWith(args, execRunner)
}

func searchWith(args Args, run runner) Result {
	args.Query = strings.TrimSpace(args.Query)
	args.Name = strings.TrimSpace(args.Name)
	args.Path = strings.TrimSpace(args.Path)
	args.OnlyIn = strings.TrimSpace(args.OnlyIn)
	mode := 0
	if args.Query != "" {
		mode++
	}
	if args.Name != "" {
		mode++
	}
	if args.Path != "" {
		mode++
	}
	if mode != 1 {
		return Result{Status: "error", Error: "pass one of query, name or path"}
	}
	if strings.HasPrefix(args.Query, "-") || strings.HasPrefix(args.Name, "-") {
		return Result{Status: "error", Error: "query and name must not start with -"}
	}
	if args.Interpret && args.Query == "" {
		return Result{Status: "error", Error: "interpret is only for query"}
	}
	if args.Limit < 0 {
		return Result{Status: "error", Error: "limit must be >= 0"}
	}
	if err := knownSpotlightFields(args.Fields); err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	limit := args.Limit
	if limit == 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	ctx, cancel := context.WithTimeout(context.Background(), searchTimeout)
	defer cancel()
	if args.Path != "" {
		if args.OnlyIn != "" {
			return Result{Status: "error", Error: "onlyin is not used with path"}
		}
		path := expandPath(args.Path)
		if _, err := os.Stat(path); err != nil {
			return Result{Status: "error", Error: err.Error()}
		}
		item, err := metaItem(ctx, run, path)
		if err != nil {
			return Result{Status: "error", Error: err.Error()}
		}
		return fitResult(projectResult(Result{
			Status: "ok",
			Path:   path,
			Found:  1,
			Count:  1,
			Items:  []Item{item},
		}, args.Fields))
	}
	only := ""
	if args.OnlyIn != "" {
		only = expandPath(args.OnlyIn)
		st, err := os.Stat(only)
		if err != nil {
			return Result{Status: "error", Error: err.Error()}
		}
		if !st.IsDir() {
			return Result{Status: "error", Error: "onlyin is not a directory"}
		}
	}
	cmd := mdfindArgs(args.Query, args.Name, only, args.Interpret)
	text, cut, err := run(ctx, "mdfind", cmd...)
	if err != nil && strings.TrimSpace(text) == "" {
		return Result{Status: "error", Error: err.Error()}
	}
	if cut {
		// Обрезанный хвост — не целый путь, его нельзя отдавать как файл.
		if i := strings.LastIndex(text, "\n"); i >= 0 {
			text = text[:i]
		} else {
			text = ""
		}
	}
	paths, truncated := takePaths(text, limit)
	if cut {
		truncated = true
	}
	items := make([]Item, 0, len(paths))
	for _, path := range paths {
		item, err := metaItem(ctx, run, path)
		if err != nil {
			item = Item{Path: path, Name: filepath.Base(path)}
		}
		items = append(items, item)
	}
	res := Result{
		Status:    "ok",
		Query:     args.Query,
		Name:      args.Name,
		OnlyIn:    only,
		Found:     foundCount(text),
		Count:     len(items),
		Truncated: truncated,
		Items:     items,
	}
	return fitResult(projectResult(res, args.Fields))
}

func knownSpotlightFields(fields []string) error {
	for _, name := range fields {
		switch name {
		case "path", "name", "kind", "content_type", "size", "created", "modified", "title", "authors", "duration_sec", "pixel_width", "pixel_height", "codecs":
		default:
			return fmt.Errorf("unknown field: %s", name)
		}
	}
	return nil
}

func projectResult(res Result, fields []string) Result {
	if len(fields) == 0 {
		return res
	}
	want := map[string]bool{}
	for _, name := range fields {
		want[name] = true
	}
	for i := range res.Items {
		res.Items[i] = projectItem(res.Items[i], want)
	}
	return res
}

func projectItem(item Item, want map[string]bool) Item {
	var out Item
	if want["path"] {
		out.Path = item.Path
	}
	if want["name"] {
		out.Name = item.Name
	}
	if want["kind"] {
		out.Kind = item.Kind
	}
	if want["content_type"] {
		out.ContentType = item.ContentType
	}
	if want["size"] {
		out.Size = item.Size
	}
	if want["created"] {
		out.Created = item.Created
	}
	if want["modified"] {
		out.Modified = item.Modified
	}
	if want["title"] {
		out.Title = item.Title
	}
	if want["authors"] {
		out.Authors = item.Authors
	}
	if want["duration_sec"] {
		out.DurationSec = item.DurationSec
	}
	if want["pixel_width"] {
		out.PixelWidth = item.PixelWidth
	}
	if want["pixel_height"] {
		out.PixelHeight = item.PixelHeight
	}
	if want["codecs"] {
		out.Codecs = item.Codecs
	}
	return out
}

func mdfindArgs(query, name, onlyin string, interpret bool) []string {
	var args []string
	if onlyin != "" {
		args = append(args, "-onlyin", onlyin)
	}
	if interpret {
		args = append(args, "-interpret")
	}
	if name != "" {
		return append(args, "-name", name)
	}
	return append(args, query)
}

func takePaths(text string, limit int) ([]string, bool) {
	var paths []string
	truncated := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(paths) == limit {
			truncated = true
			break
		}
		paths = append(paths, line)
	}
	return paths, truncated
}

func foundCount(text string) int {
	n := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func metaItem(ctx context.Context, run runner, path string) (Item, error) {
	args := make([]string, 0, len(metaNames)*2+1)
	for _, name := range metaNames {
		args = append(args, "-name", name)
	}
	args = append(args, path)
	text, _, err := run(ctx, "mdls", args...)
	if err != nil && strings.TrimSpace(text) == "" {
		return Item{}, err
	}
	return itemFromFields(path, parseMdls(text)), nil
}

func parseMdls(text string) map[string]string {
	out := map[string]string{}
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		key, val, ok := strings.Cut(lines[i], " = ")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if val == "(null)" || val == "" {
			continue
		}
		if val == "(" {
			var parts []string
			for i++; i < len(lines); i++ {
				item := strings.TrimSpace(lines[i])
				if item == ")" {
					break
				}
				item = strings.TrimSuffix(item, ",")
				item = unquote(item)
				if item != "" {
					parts = append(parts, item)
				}
			}
			if len(parts) > 0 {
				out[key] = strings.Join(parts, "\n")
			}
			continue
		}
		out[key] = unquote(val)
	}
	return out
}

func itemFromFields(path string, fields map[string]string) Item {
	item := Item{Path: path, Name: filepath.Base(path)}
	if v := fields["kMDItemDisplayName"]; v != "" {
		item.Name = v
	}
	item.Kind = fields["kMDItemKind"]
	item.ContentType = fields["kMDItemContentType"]
	item.Created = fields["kMDItemFSCreationDate"]
	item.Modified = fields["kMDItemFSContentChangeDate"]
	item.Title = fields["kMDItemTitle"]
	if v := fields["kMDItemFSSize"]; v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			item.Size = n
		}
	}
	if v := fields["kMDItemDurationSeconds"]; v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			item.DurationSec = n
		}
	}
	if v := fields["kMDItemPixelWidth"]; v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			item.PixelWidth = n
		}
	}
	if v := fields["kMDItemPixelHeight"]; v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			item.PixelHeight = n
		}
	}
	if v := fields["kMDItemAuthors"]; v != "" {
		item.Authors = strings.Split(v, "\n")
	}
	if v := fields["kMDItemCodecs"]; v != "" {
		item.Codecs = strings.Split(v, "\n")
	}
	return item
}

func unquote(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
	}
	return v
}

func fitResult(res Result) Result {
	for len(res.Items) > 1 {
		b, err := json.MarshalIndent(res, "", "  ")
		if err != nil || len(b) <= maxResultBytes {
			return res
		}
		res.Items = res.Items[:len(res.Items)-1]
		res.Count = len(res.Items)
		res.Truncated = true
	}
	return res
}

func execRunner(ctx context.Context, name string, args ...string) (string, bool, error) {
	text, cut, err := runLimited(ctx, name, args, maxMdfindBytes)
	return text, cut, err
}

func runLimited(ctx context.Context, name string, args []string, n int) (string, bool, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	buf, readErr := io.ReadAll(io.LimitReader(stdout, int64(n+1)))
	cut := len(buf) > n
	if cut {
		buf = buf[:n]
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return string(buf), cut, readErr
	}
	if cut {
		return string(buf), true, nil
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return string(buf), false, fmt.Errorf("%s", msg)
	}
	return string(buf), false, nil
}

func expandPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
