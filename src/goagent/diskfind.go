package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Список файлов на Диске живёт в агенте: в ответ попадают путь, размер и время.
// Скачивание этих путей — отдельный вызов file.

const (
	diskDefaultLimit = 20
	diskMaxLimit     = 30
)

type diskItem struct {
	Name      string `json:"name,omitempty"`
	Path      string `json:"path"`
	Type      string `json:"type,omitempty"`
	Size      int64  `json:"size"`
	Created   string `json:"created,omitempty"`
	Modified  string `json:"modified,omitempty"`
	MediaType string `json:"media_type,omitempty"`
}

type diskPage struct {
	Type     string     `json:"type"`
	Items    []diskItem `json:"items"`
	Embedded struct {
		Items []diskItem `json:"items"`
	} `json:"_embedded"`
}

func diskTool() mcpTool {
	return mcpTool{
		Name:  "disk",
		Title: "Файлы на Диске",
		Description: "Список файлов на Диске. sort — uploaded, modified, created или size, по убыванию. " +
			"media — video, image, audio или document. path — папка disk:/. " +
			"В текст — путь, размер и время, не больше limit. Скачивание — file.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sort":  map[string]any{"type": "string", "enum": []string{"uploaded", "modified", "created", "size"}, "description": "Порядок по убыванию. Поле опущено — uploaded."},
				"media": map[string]any{"type": "string", "enum": []string{"video", "image", "audio", "document"}, "description": "Тип файла. Пусто — все."},
				"path":  map[string]any{"type": "string", "description": "Папка disk:/. Пусто — весь Диск. Внутри папки только прямые файлы."},
				"limit": map[string]any{"type": "integer", "description": "Сколько путей вернуть. По умолчанию 20, больше 30 становится 30."},
			},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": true},
		Execution:   toolExecution(),
	}
}

func runDiskTool(dc *DiskClient, args json.RawMessage) (map[string]any, *toolRPCError) {
	if dc == nil {
		return nil, &toolRPCError{rpcInternal, "disk client is not configured"}
	}
	var p struct {
		Sort  string `json:"sort"`
		Media string `json:"media"`
		Path  string `json:"path"`
		Limit int    `json:"limit"`
	}
	if err := unmarshalExact(args, &p); err != nil {
		return nil, &toolRPCError{rpcInvalidParams, "arguments must match the tool schema"}
	}
	p.Sort = strings.TrimSpace(p.Sort)
	p.Media = strings.TrimSpace(p.Media)
	if p.Sort == "" {
		p.Sort = "uploaded"
	}
	switch p.Sort {
	case "uploaded", "modified", "created", "size":
	default:
		return nil, &toolRPCError{rpcInvalidParams, "unknown sort"}
	}
	switch p.Media {
	case "", "video", "image", "audio", "document":
	default:
		return nil, &toolRPCError{rpcInvalidParams, "unknown media"}
	}
	if p.Limit < 0 {
		return nil, &toolRPCError{rpcInvalidParams, "limit must be >= 0"}
	}
	if p.Limit == 0 {
		p.Limit = diskDefaultLimit
	}
	if p.Limit > diskMaxLimit {
		p.Limit = diskMaxLimit
	}
	folder, err := diskFolderPath(p.Path)
	if err != nil {
		return nil, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	note := diskTrimNote(p.Path, folder)
	items, found, truncated, err := dc.findDisk(p.Sort, p.Media, folder, p.Limit)
	if err != nil {
		if err.Error() == "path is a file" {
			return nil, &toolRPCError{rpcInvalidParams, joinNote(note, err.Error())}
		}
		return toolText(joinNote(note, err.Error()), map[string]any{"status": "error"}, true), nil
	}
	if items == nil {
		items = []diskItem{}
	}
	return toolText(joinNote(note, diskLines(p.Sort, items)), map[string]any{
		"status": "ok", "sort": p.Sort, "found": found, "count": len(items), "truncated": truncated,
		"items": items,
	}, false), nil
}

func diskFolderPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if p == "/" || p == "disk:" || p == "disk:/" {
		return "disk:/", nil
	}
	return normalizeDiskPath(p)
}

func diskLines(sort string, items []diskItem) string {
	if len(items) == 0 {
		return "файлов нет"
	}
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s\t%d\t%s", it.Path, it.Size, diskWhen(sort, it))
	}
	return b.String()
}

func diskWhen(sort string, it diskItem) string {
	if sort == "uploaded" || sort == "created" {
		if it.Created != "" {
			return it.Created
		}
	}
	if it.Modified != "" {
		return it.Modified
	}
	return it.Created
}

func (d *DiskClient) findDisk(sort, media, path string, limit int) ([]diskItem, int, bool, error) {
	if path == "" {
		ep := "/v1/disk/resources/files"
		params := url.Values{
			"limit": {strconv.Itoa(limit + 1)},
			"sort":  {"-" + sort},
		}
		if sort == "uploaded" {
			ep = "/v1/disk/resources/last-uploaded"
			params.Del("sort")
		}
		if media != "" {
			params.Set("media_type", media)
		}
		page, err := d.diskGet(ep, params)
		if err != nil {
			return nil, 0, false, err
		}
		return cutDisk(keepDiskFiles(page.Items, media), limit)
	}
	apiSort := "-" + sort
	if sort == "uploaded" {
		apiSort = "-created"
	}
	var got []diskItem
	offset := 0
	for len(got) <= limit {
		params := url.Values{
			"path":   {path},
			"limit":  {strconv.Itoa(listPage)},
			"offset": {strconv.Itoa(offset)},
			"sort":   {apiSort},
		}
		page, err := d.diskGet("/v1/disk/resources", params)
		if err != nil {
			return nil, 0, false, err
		}
		if page.Type == "file" {
			return nil, 0, false, fmt.Errorf("path is a file")
		}
		if len(page.Embedded.Items) == 0 {
			break
		}
		for _, it := range keepDiskFiles(page.Embedded.Items, media) {
			got = append(got, it)
			if len(got) > limit {
				break
			}
		}
		if len(got) > limit || len(page.Embedded.Items) < listPage {
			break
		}
		offset += len(page.Embedded.Items)
		if offset > 20000 {
			return nil, 0, false, fmt.Errorf("list %s: pagination exceeded", path)
		}
	}
	return cutDisk(got, limit)
}

func (d *DiskClient) diskGet(ep string, params url.Values) (diskPage, error) {
	code, b, err := d.api("GET", ep, params, nil, "")
	if err != nil {
		return diskPage{}, err
	}
	if code != 200 {
		return diskPage{}, fmt.Errorf("disk http %d", code)
	}
	var page diskPage
	if err := json.Unmarshal(b, &page); err != nil {
		return diskPage{}, err
	}
	return page, nil
}

func keepDiskFiles(items []diskItem, media string) []diskItem {
	out := make([]diskItem, 0, len(items))
	for _, it := range items {
		if it.Type == "dir" || it.Path == "" {
			continue
		}
		if media != "" && it.MediaType != media {
			continue
		}
		out = append(out, it)
	}
	return out
}

func cutDisk(items []diskItem, limit int) ([]diskItem, int, bool, error) {
	found := len(items)
	if found > limit {
		return items[:limit], found, true, nil
	}
	return items, found, false, nil
}
