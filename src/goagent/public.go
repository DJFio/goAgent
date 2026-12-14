package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Публичная ссылка качается без токена: API отдаёт список и href, байты
// идут тем же куском, что file download. Каждый файл берёт один слот загрузки.

const (
	publicPage     = 100
	publicMaxFiles = 500
	publicMaxDepth = 20
)

func publicTool() mcpTool {
	return mcpTool{
		Name:  "public",
		Title: "Публичная ссылка",
		Description: "Скачивает файл или папку по публичной ссылке Диска. Токен не нужен. " +
			"url — disk.yandex.ru или yadi.sk. path — файл или папка внутри, пустое значит всю ссылку. " +
			"local — куда положить, как у file. Пустое local берёт download_dir, по умолчанию ~/Downloads. " +
			"Папка config, restricted и folder_allow проверяют и local, и download_dir. " +
			"Сначала читаются size, md5 и sha256, потом байты. Папка ставит цепочку: файл на шаг. " +
			"Каждый файл занимает слот download_parallel. Отмена одного файла не останавливает остальные. " +
			"Уже лежащий файл с тем же md5 или sha256 не качается. Долго: передай task. Стоп — tasks/cancel, продолжить — tasks/resume.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":         map[string]any{"type": "string", "description": "Публичная ссылка: https://disk.yandex.ru/d/…, https://yadi.sk/d/… или тот же адрес с /i/"},
				"path":        map[string]any{"type": "string", "description": "Файл или папка внутри ссылки. Пусто — корень."},
				"local":       map[string]any{"type": "string", "description": "Папка или путь нового файла. Пусто — download_dir, иначе ~/Downloads."},
				"timeout_sec": map[string]any{"type": "integer", "description": "Предел в секундах. 0 или поле не задано — без предела."},
			},
			"required":             []string{"url"},
			"additionalProperties": false,
		},
		Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": true},
		Execution:   toolExecution(),
	}
}

type publicArgs struct {
	URL     string
	Path    string
	Local   string
	Timeout int
	Note    string
}

type publicFile struct {
	Name string
	Path string
	Rel  string
	Size int64
	MD5  string
	SHA  string
}

type publicSaved struct {
	Local string
	Path  string
	Bytes int64
}

func parsePublicArgs(c *Config, args json.RawMessage) (publicArgs, *toolRPCError) {
	var p struct {
		URL        string `json:"url"`
		Path       string `json:"path"`
		Local      string `json:"local"`
		TimeoutSec int    `json:"timeout_sec"`
	}
	if err := unmarshalExact(args, &p); err != nil {
		return publicArgs{}, &toolRPCError{rpcInvalidParams, "arguments must match the tool schema"}
	}
	if p.TimeoutSec < 0 {
		return publicArgs{}, &toolRPCError{rpcInvalidParams, "timeout_sec must be >= 0"}
	}
	link, err := publicURL(p.URL)
	if err != nil {
		return publicArgs{}, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	inner, err := publicInnerPath(p.Path)
	if err != nil {
		return publicArgs{}, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	local := strings.TrimSpace(p.Local)
	if local == "" {
		local = downloadDir(c)
	} else {
		local = expandPath(local)
	}
	if local == "" {
		return publicArgs{}, &toolRPCError{rpcInvalidParams, "local path is required"}
	}
	if err := blockPublicLocal(c, local); err != nil {
		return publicArgs{}, &toolRPCError{rpcInvalidParams, err.Error()}
	}
	var notes []string
	if n := diskTrimNote(p.URL, link); n != "" {
		notes = append(notes, n)
	}
	if n := diskTrimNote(p.Path, inner); n != "" {
		notes = append(notes, n)
	}
	if strings.TrimSpace(p.Local) != "" {
		if n := diskTrimNote(p.Local, local); n != "" {
			notes = append(notes, n)
		}
	}
	return publicArgs{URL: link, Path: inner, Local: local, Timeout: p.TimeoutSec, Note: strings.Join(notes, "\n")}, nil
}

func blockPublicLocal(c *Config, local string) error {
	if msg := pathBlock(c, local); msg != "" {
		return &fileArgError{msg}
	}
	return nil
}

func downloadDir(c *Config) string {
	dir := ""
	if c != nil {
		dir = strings.TrimSpace(c.DownloadDir)
	}
	if dir == "" {
		dir = "~/Downloads"
	}
	return expandPath(dir)
}

func publicURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Port() != "" {
		return "", &fileArgError{"public url is invalid"}
	}
	switch strings.ToLower(u.Hostname()) {
	case "disk.yandex.ru", "disk.yandex.com", "disk.yandex.by", "disk.yandex.kz", "yadi.sk":
	default:
		return "", &fileArgError{"public url is invalid"}
	}
	if u.Path == "" || u.Path == "/" {
		return "", &fileArgError{"public url is invalid"}
	}
	u.Scheme = "https"
	u.Host = strings.ToLower(u.Hostname())
	u.Fragment = ""
	return u.String(), nil
}

func publicInnerPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "", nil
	}
	if strings.Contains(p, "\\") || strings.Contains(p, "//") {
		return "", &fileArgError{"public path is invalid"}
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	rel, err := cleanPublicRel(strings.Trim(p, "/"))
	if err != nil {
		return "", err
	}
	return "/" + rel, nil
}

func cleanPublicRel(rel string) (string, error) {
	rel = strings.Trim(rel, "/")
	if rel == "" || strings.Contains(rel, `\`) || strings.Contains(rel, "//") {
		return "", &fileArgError{"public path is invalid"}
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\`) {
			return "", &fileArgError{"public path is invalid"}
		}
		if utf8.RuneCountInString(part) > 255 {
			return "", &fileArgError{"public path is invalid"}
		}
	}
	return strings.Join(parts, "/"), nil
}

func publicRel(root, itemPath, name string) (string, error) {
	root = strings.Trim(root, "/")
	item := strings.Trim(itemPath, "/")
	rel := item
	switch {
	case item == "" || item == root:
		rel = name
	case root != "":
		rest, ok := strings.CutPrefix(item, root+"/")
		if !ok {
			return "", &fileArgError{"public path is invalid"}
		}
		rel = rest
	}
	if rel == "" {
		rel = name
	}
	return cleanPublicRel(rel)
}

func runPublicTool(ctx context.Context, c *Config, dc *DiskClient, args json.RawMessage) (map[string]any, *toolRPCError) {
	job, callErr := parsePublicArgs(c, args)
	if callErr != nil {
		return nil, callErr
	}
	if dc == nil {
		return nil, &toolRPCError{rpcInternal, "disk client is not configured"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := fileContext(job.Timeout)
	defer cancel()
	id := "public-" + fmt.Sprint(time.Now().UnixNano())
	fileCancels.Store(id, cancel)
	defer fileCancels.Delete(id)
	saved, err := downloadPublic(ctx, c, dc, id, job, false, nil)
	settlePublicCard(id, job, saved, err)
	return publicToolResult(job, saved, err)
}

func settlePublicCard(id string, job publicArgs, saved []publicSaved, err error) {
	if err == nil && len(saved) == 0 {
		if _, ok := transferByID(id); !ok {
			return
		}
	}
	var n int64
	local := job.Local
	for _, s := range saved {
		n += s.Bytes
		if s.Local != "" {
			local = s.Local
		}
	}
	if err != nil {
		status := "failed"
		if errors.Is(err, context.Canceled) {
			status = "cancelled"
		}
		noteTransfer(id, "download", local, job.URL, status, err.Error(), n, n)
		return
	}
	noteTransfer(id, "download", local, job.URL, "completed", fileStatusMessage(n, n), n, n)
}

func publicToolResult(job publicArgs, saved []publicSaved, err error) (map[string]any, *toolRPCError) {
	if err != nil {
		var arg *fileArgError
		if errors.As(err, &arg) {
			return nil, &toolRPCError{rpcInvalidParams, joinNote(job.Note, err.Error())}
		}
		status := "error"
		if errors.Is(err, context.Canceled) {
			status = "cancelled"
		}
		return toolText(joinNote(job.Note, err.Error()), map[string]any{"status": status}, true), nil
	}
	return toolText(publicResultText(job.Note, saved), publicStructured(job, saved), false), nil
}

func publicResultText(note string, saved []publicSaved) string {
	if len(saved) == 0 {
		return joinNote(note, "файлов нет")
	}
	var b strings.Builder
	for i, s := range saved {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s\t%d", s.Local, s.Bytes)
	}
	return joinNote(note, b.String())
}

func publicStructured(job publicArgs, saved []publicSaved) map[string]any {
	items := make([]any, 0, len(saved))
	var n int64
	for _, s := range saved {
		n += s.Bytes
		items = append(items, map[string]any{"local": s.Local, "path": s.Path, "bytes": s.Bytes})
	}
	return map[string]any{
		"status": "ok", "count": len(saved), "bytes": n, "local": job.Local, "items": items,
	}
}

func downloadPublic(ctx context.Context, c *Config, dc *DiskClient, id string, job publicArgs, fromStart bool, token json.RawMessage) ([]publicSaved, error) {
	if err := blockPublicLocal(c, job.Local); err != nil {
		return nil, err
	}
	files, oneFile, err := dc.publicFiles(ctx, job.URL, job.Path)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return []publicSaved{}, nil
	}
	if err := dc.fillPublicMeta(ctx, job.URL, files); err != nil {
		return nil, err
	}
	if title := publicChainTitle(files, oneFile); title != "" {
		namePublicChain(id, title)
	}
	_, dests, err := publicDestinations(job, files, oneFile)
	if err != nil {
		return nil, err
	}
	if len(files) == 1 {
		n, err := downloadOnePublic(ctx, c, dc, id, job.URL, files[0], dests[0], fromStart, token)
		if err != nil {
			return nil, err
		}
		return []publicSaved{{Local: dests[0], Path: files[0].Path, Bytes: n}}, nil
	}
	return downloadPublicParallel(ctx, c, dc, id, job, files, dests, fromStart, token)
}

func downloadPublicParallel(ctx context.Context, c *Config, dc *DiskClient, id string, job publicArgs, files []publicFile, dests []string, fromStart bool, token json.RawMessage) ([]publicSaved, error) {
	var wg sync.WaitGroup
	saved := make([]publicSaved, len(files))
	errs := make([]error, len(files))
	for i := range files {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			fid := fmt.Sprintf("%s-%d", id, i+1)
			err := runPausableTransfer(fid, ctx, func(runCtx context.Context) error {
				n, err := downloadOnePublic(runCtx, c, dc, fid, job.URL, files[i], dests[i], fromStart, token)
				if err != nil {
					return err
				}
				saved[i] = publicSaved{Local: dests[i], Path: files[i].Path, Bytes: n}
				return nil
			})
			if err != nil {
				if _, stopped := fileStopped.Load(fid); !stopped {
					status := "failed"
					msg := err.Error()
					if errors.Is(err, context.Canceled) {
						status = "cancelled"
						msg = "cancelled"
					}
					noteTransfer(fid, "download", dests[i], job.URL, status, msg, 0, files[i].Size)
				}
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return collected(saved), err
	}
	out := collected(saved)
	var hard error
	for _, err := range errs {
		if err == nil || errors.Is(err, context.Canceled) {
			continue
		}
		if hard == nil {
			hard = err
		}
	}
	if hard == nil && len(out) == 0 {
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
	}
	return out, hard
}

func collected(saved []publicSaved) []publicSaved {
	out := make([]publicSaved, 0, len(saved))
	for _, s := range saved {
		if s.Local != "" {
			out = append(out, s)
		}
	}
	return out
}

func downloadOnePublic(ctx context.Context, c *Config, dc *DiskClient, id, url string, file publicFile, dest string, fromStart bool, token json.RawMessage) (int64, error) {
	part := dest + ".part"
	if c != nil && id != "" {
		part, _ = resolvePartial(c, id, dest, nil)
		downloadParts.Store(partialKey(dest, url+"\n"+file.Path), part)
	}
	if fromStart {
		_ = os.Remove(dest)
		_ = os.Remove(part)
		_ = os.Remove(dest + ".part")
	} else if publicReady(dest, part, file) {
		noteTransfer(id, "download", dest, url, "completed", "уже есть", file.Size, file.Size)
		return file.Size, nil
	}
	noteTransfer(id, "download", dest, url, "working", "0%", 0, file.Size)
	acquireTransfer(c, "download", id)
	defer releaseTransfer("download")
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	progress := newFileProgress()
	n, err := dc.pullPublic(ctx, url, file, dest, part, func(done, total int64) {
		if file.Size > 0 {
			total = file.Size
		}
		msg := file.Name + " · " + fileMoveMessage(progress, nil, done, total)
		noteTransfer(id, "download", dest, url, "working", msg, done, total)
		rememberFileProgress(c, id, done, total, msg)
		if !chainOwnsTransfer(id) {
			noteFileProgress(c, dc, token, done, total, msg)
		}
	})
	if err != nil {
		return 0, err
	}
	downloadParts.Delete(partialKey(dest, url+"\n"+file.Path))
	total := file.Size
	if total <= 0 {
		total = n
	}
	noteTransfer(id, "download", dest, url, "completed", fileStatusMessage(n, total), n, total)
	return n, nil
}

func publicChainTitle(files []publicFile, oneFile bool) string {
	if len(files) == 0 {
		return ""
	}
	if oneFile {
		if files[0].Name != "" {
			return files[0].Name
		}
		return filepath.Base(files[0].Path)
	}
	rel := strings.Trim(files[0].Rel, "/")
	if i := strings.Index(rel, "/"); i > 0 {
		return rel[:i]
	}
	return ""
}

func publicReady(dest, part string, file publicFile) bool {
	if st, err := os.Stat(part); err == nil && !st.IsDir() && st.Size() > 0 {
		return false
	}
	if file.MD5 == "" && file.SHA == "" {
		return false
	}
	return checkDownloadSums(dest, file.Path, file.Size, file.MD5, file.SHA) == nil
}

func publicDestinations(job publicArgs, files []publicFile, oneFile bool) (string, []string, error) {
	base := job.Local
	if !oneFile {
		dir, err := publicDestDir(job.Local)
		if err != nil {
			return "", nil, err
		}
		base = dir
	}
	dests := make([]string, len(files))
	for i, file := range files {
		if oneFile {
			got, err := downloadDest(job.Local, "disk:/"+file.Name)
			if err != nil {
				return "", nil, err
			}
			dests[i] = got
			continue
		}
		got, err := publicJoin(base, file.Rel)
		if err != nil {
			return "", nil, err
		}
		dests[i] = got
	}
	return base, dests, nil
}

func publicDestDir(local string) (string, error) {
	local = expandPath(strings.TrimSpace(local))
	if local == "" {
		return "", &fileArgError{"local path is required"}
	}
	abs, err := filepath.Abs(local)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err == nil && !info.IsDir() {
		return "", &fileArgError{"local path must be a directory"}
	}
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	return abs, nil
}

func publicJoin(dir, rel string) (string, error) {
	rel, err := cleanPublicRel(rel)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(dir, filepath.FromSlash(rel))
	back, err := filepath.Rel(dir, dest)
	if err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) {
		return "", &fileArgError{"public path is invalid"}
	}
	return dest, nil
}

func (d *DiskClient) pullPublic(ctx context.Context, key string, file publicFile, dest, part string, onProgress func(int64, int64)) (int64, error) {
	n, err := d.saveDownload(ctx, dest, part, file.Path, func(ctx context.Context, offset int64) (io.ReadCloser, int, int64, error) {
		return d.openPublic(ctx, key, file.Path, offset)
	}, onProgress)
	if err != nil {
		return 0, err
	}
	if err := checkDownloadSums(dest, file.Path, file.Size, file.MD5, file.SHA); err != nil {
		_ = os.Remove(dest)
		return 0, err
	}
	return n, nil
}

type publicNode struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	MD5      string `json:"md5"`
	SHA      string `json:"sha256"`
	Embedded struct {
		Items []publicNode `json:"items"`
		Total int          `json:"total"`
	} `json:"_embedded"`
}

func (d *DiskClient) publicFiles(ctx context.Context, key, path string) ([]publicFile, bool, error) {
	var n int
	return d.walkPublic(ctx, key, path, path, 0, &n)
}

func (d *DiskClient) walkPublic(ctx context.Context, key, path, root string, depth int, n *int) ([]publicFile, bool, error) {
	if depth > publicMaxDepth {
		return nil, false, fmt.Errorf("public folder is too large")
	}
	offset := 0
	var out []publicFile
	var folder string
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		node, err := d.publicPage(ctx, key, path, offset)
		if err != nil {
			return nil, false, err
		}
		if offset == 0 && node.Type == "file" {
			rel, err := publicRel(root, node.Path, node.Name)
			if err != nil {
				return nil, false, err
			}
			*n++
			if *n > publicMaxFiles {
				return nil, false, fmt.Errorf("public folder is too large")
			}
			return []publicFile{{Name: node.Name, Path: node.Path, Rel: rel, Size: node.Size, MD5: node.MD5, SHA: node.SHA}}, true, nil
		}
		if offset == 0 && node.Type != "" && node.Type != "dir" {
			return nil, false, &fileArgError{"public path is invalid"}
		}
		if offset == 0 && depth == 0 {
			folder = node.Name
		}
		if len(node.Embedded.Items) == 0 {
			break
		}
		for _, item := range node.Embedded.Items {
			switch item.Type {
			case "dir":
				nested, _, err := d.walkPublic(ctx, key, item.Path, root, depth+1, n)
				if err != nil {
					return nil, false, err
				}
				out = append(out, nested...)
			case "file":
				rel, err := publicRel(root, item.Path, item.Name)
				if err != nil {
					return nil, false, err
				}
				*n++
				if *n > publicMaxFiles {
					return nil, false, fmt.Errorf("public folder is too large")
				}
				out = append(out, publicFile{Name: item.Name, Path: item.Path, Rel: rel, Size: item.Size, MD5: item.MD5, SHA: item.SHA})
			default:
				return nil, false, &fileArgError{"public path is invalid"}
			}
		}
		if len(node.Embedded.Items) < publicPage {
			break
		}
		offset += len(node.Embedded.Items)
		if offset > 20000 {
			return nil, false, fmt.Errorf("public folder is too large")
		}
	}
	if depth == 0 {
		if err := prefixPublicFolder(out, folder); err != nil {
			return nil, false, err
		}
	}
	return out, false, nil
}

// prefixPublicFolder кладёт файлы папки в каталог с её именем. Имя берётся у самой папки, не у ключа ссылки.
func prefixPublicFolder(files []publicFile, name string) error {
	if strings.TrimSpace(name) == "" || len(files) == 0 {
		return nil
	}
	top, err := cleanPublicRel(name)
	if err != nil || strings.Contains(top, "/") {
		return &fileArgError{"public path is invalid"}
	}
	for i := range files {
		rel, err := cleanPublicRel(top + "/" + files[i].Rel)
		if err != nil {
			return err
		}
		files[i].Rel = rel
	}
	return nil
}

func (d *DiskClient) publicPage(ctx context.Context, key, path string, offset int) (publicNode, error) {
	params := url.Values{
		"public_key": {key},
		"limit":      {fmt.Sprint(publicPage)},
		"offset":     {fmt.Sprint(offset)},
		"fields":     {"name,type,path,size,md5,sha256,_embedded.items.name,_embedded.items.type,_embedded.items.path,_embedded.items.size,_embedded.items.md5,_embedded.items.sha256,_embedded.total,_embedded.limit,_embedded.offset"},
	}
	if p := publicQueryPath(path); p != "" {
		params.Set("path", p)
	}
	code, b, err := d.publicAPI(ctx, "/v1/disk/public/resources", params)
	if err != nil {
		return publicNode{}, err
	}
	if code != http.StatusOK {
		return publicNode{}, fmt.Errorf("public http %d", code)
	}
	var node publicNode
	if err := json.Unmarshal(b, &node); err != nil {
		return publicNode{}, err
	}
	return node, nil
}

func publicQueryPath(p string) string {
	// Пробел в конце имени — часть пути. Срезанный пробел Диск не находит и отвечает 404.
	if strings.TrimSpace(p) == "" || p == "/" {
		return ""
	}
	return p
}

func (d *DiskClient) publicAPI(ctx context.Context, ep string, params url.Values) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u := strings.TrimRight(d.APIBase, "/") + ep
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	client := d.API
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<22))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

func (d *DiskClient) openPublic(ctx context.Context, key, itemPath string, offset int64) (io.ReadCloser, int, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	params := url.Values{"public_key": {key}}
	if p := publicQueryPath(itemPath); p != "" {
		params.Set("path", p)
	}
	code, b, err := d.publicAPI(ctx, "/v1/disk/public/resources/download", params)
	if err != nil {
		return nil, 0, 0, err
	}
	if code != http.StatusOK {
		return nil, 0, 0, fmt.Errorf("public http %d", code)
	}
	var link struct {
		Href      string `json:"href"`
		Method    string `json:"method"`
		Templated bool   `json:"templated"`
	}
	if err := json.Unmarshal(b, &link); err != nil {
		return nil, 0, 0, err
	}
	if link.Href == "" || link.Templated || (link.Method != "" && link.Method != http.MethodGet) {
		return nil, 0, 0, fmt.Errorf("download %s: unexpected response", itemPath)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.Href, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := d.xfer().Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		return nil, 0, 0, fmt.Errorf("download %s: http %d: %s", itemPath, resp.StatusCode, string(msg))
	}
	total := int64(0)
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndex(cr, "/"); i >= 0 {
			fmt.Sscan(cr[i+1:], &total)
		}
	} else if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	return resp.Body, resp.StatusCode, total, nil
}

func (d *DiskClient) fillPublicMeta(ctx context.Context, key string, files []publicFile) error {
	for i := range files {
		if files[i].Size > 0 && (files[i].MD5 != "" || files[i].SHA != "") {
			continue
		}
		node, err := d.publicPage(ctx, key, files[i].Path, 0)
		if err != nil {
			return err
		}
		if node.Size > 0 {
			files[i].Size = node.Size
		}
		if node.MD5 != "" {
			files[i].MD5 = node.MD5
		}
		if node.SHA != "" {
			files[i].SHA = node.SHA
		}
		if files[i].Name == "" {
			files[i].Name = node.Name
		}
	}
	return nil
}

func startPublicChain(c *Config, dc *DiskClient, link, path, local string) (string, error) {
	raw, err := json.Marshal(map[string]string{"url": link, "path": path, "local": local})
	if err != nil {
		return "", err
	}
	job, callErr := parsePublicArgs(c, raw)
	if callErr != nil {
		return "", errors.New(callErr.Message)
	}
	if c == nil || dc == nil {
		return "", fmt.Errorf("disk client is not configured")
	}
	ctx, cancel := fileContext(0)
	defer cancel()
	files, oneFile, err := dc.publicFiles(ctx, job.URL, job.Path)
	if err != nil {
		return "", err
	}
	if err := dc.fillPublicMeta(ctx, job.URL, files); err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", errors.New("файлов нет")
	}
	_, dests, err := publicDestinations(job, files, oneFile)
	if err != nil {
		return "", err
	}
	steps := make([]chainStep, len(files))
	stamp := time.Now().UnixNano()
	for i, file := range files {
		steps[i] = chainStep{
			Action: "public-file", URL: job.URL, Path: file.Path, Local: dests[i],
			Size: file.Size, MD5: file.MD5, SHA: file.SHA,
			Ref: fmt.Sprintf("public-%d-%d", stamp, i+1),
		}
	}
	desc := publicChainTitle(files, oneFile)
	if desc == "" {
		desc = "загрузка"
	}
	return startChain(c, dc, "", desc, steps)
}

func launchPublicFile(c *Config, dc *DiskClient, step chainStep) (string, error) {
	if c == nil || dc == nil {
		return "", fmt.Errorf("disk client is not configured")
	}
	link, err := publicURL(step.URL)
	if err != nil {
		return "", err
	}
	dest := expandPath(strings.TrimSpace(step.Local))
	if dest == "" {
		return "", fmt.Errorf("local path is required")
	}
	file := publicFile{
		Name: filepath.Base(dest), Path: step.Path, Size: step.Size, MD5: step.MD5, SHA: step.SHA,
	}
	if file.Size == 0 || (file.MD5 == "" && file.SHA == "") {
		ctx, cancel := fileContext(0)
		files, _, listErr := dc.publicFiles(ctx, link, step.Path)
		if listErr == nil {
			listErr = dc.fillPublicMeta(ctx, link, files)
		}
		cancel()
		if listErr != nil {
			return "", listErr
		}
		if len(files) != 1 {
			return "", fmt.Errorf("public path is invalid")
		}
		file = files[0]
	}
	id := strings.TrimSpace(step.Ref)
	if id == "" {
		id = "public-" + fmt.Sprint(time.Now().UnixNano())
	}
	if publicReady(dest, dest+".part", file) {
		noteTransfer(id, "download", dest, link, "completed", "уже есть", file.Size, file.Size)
		return id, nil
	}
	noteTransfer(id, "download", dest, link, "working", "0%", 0, file.Size)
	_ = writeBundle(c, &transferBundle{
		ID: id, Op: "download", Local: dest, Remote: link,
		PublicURL: link, PublicPath: file.Path, Status: "working",
		Size: file.Size, MD5: file.MD5, SHA256: file.SHA,
	})
	go func() {
		err := runPausableTransfer(id, context.Background(), func(ctx context.Context) error {
			_, err := downloadOnePublic(ctx, c, dc, id, link, file, dest, false, nil)
			return err
		})
		if err == nil {
			return
		}
		if _, stopped := fileStopped.Load(id); stopped {
			return
		}
		status := "failed"
		msg := err.Error()
		if errors.Is(err, context.Canceled) {
			status = "cancelled"
			msg = "cancelled"
		}
		noteTransfer(id, "download", dest, link, status, msg, 0, file.Size)
	}()
	return id, nil
}

func launchPublic(c *Config, dc *DiskClient, link, path, local string) (string, error) {
	raw, err := json.Marshal(map[string]string{"url": link, "path": path, "local": local})
	if err != nil {
		return "", err
	}
	job, callErr := parsePublicArgs(c, raw)
	if callErr != nil {
		return "", errors.New(callErr.Message)
	}
	if c == nil || dc == nil {
		return "", fmt.Errorf("disk client is not configured")
	}
	id := "public-" + fmt.Sprint(time.Now().UnixNano())
	now := time.Now().Format(time.RFC3339)
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working", StatusMessage: "0%",
		CreatedAt: now, LastUpdatedAt: now,
		TTL:          int64((24 * time.Hour) / time.Millisecond),
		PollInterval: c.PollIntervalSec * 1000,
	}}
	if err := saveMCPTask(c, rec); err != nil {
		return "", err
	}
	openPublicBundle(c, id, job)
	noteTransfer(id, "download", job.Local, job.URL, "working", "0%", 0, 0)
	ctx, cancel := fileContext(0)
	go func() {
		defer cancel()
		runPublicTask(c, dc, id, job, nil, ctx, false)
	}()
	return id, nil
}

func openPublicBundle(c *Config, id string, job publicArgs) {
	if c == nil || id == "" {
		return
	}
	meta := &transferBundle{
		ID: id, Op: "download", Local: job.Local, Remote: job.URL,
		PublicURL: job.URL, PublicPath: job.Path, Status: "working",
	}
	_ = writeBundle(c, meta)
}

func startPublicTask(c *Config, dc *DiskClient, inc mcpIncoming, args, token, taskMeta json.RawMessage) ([]byte, error) {
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	job, callErr := parsePublicArgs(c, args)
	if callErr != nil {
		return rpcFail(inc.Msg.ID, callErr.Code, callErr.Message)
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
	id := fileTaskID(inc)
	rec := storedTask{Task: mcpTaskState{
		TaskID: id, Status: "working", StatusMessage: "0%",
		CreatedAt: now, LastUpdatedAt: now, TTL: ttl,
		PollInterval: c.PollIntervalSec * 1000,
	}}
	if err := saveMCPTask(c, rec); err != nil {
		return nil, err
	}
	openPublicBundle(c, id, job)
	noteTransfer(id, "download", job.Local, job.URL, "working", "0%", 0, 0)
	ctx, cancel := fileContext(job.Timeout)
	go func() {
		defer cancel()
		runPublicTask(c, dc, id, job, token, ctx, false)
	}()
	noteFileProgress(c, dc, token, 0, 0, "")
	_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", rec.Task))
	return rpcOK(inc.Msg.ID, map[string]any{"task": rec.Task})
}

func runPublicTask(c *Config, dc *DiskClient, id string, job publicArgs, token json.RawMessage, ctx context.Context, fromStart bool) {
	first := fromStart
	err := runPausableTransfer(id, ctx, func(runCtx context.Context) error {
		wipe := first
		first = false
		saved, runErr := downloadPublic(runCtx, c, dc, id, job, wipe, token)
		if runErr != nil {
			return runErr
		}
		finishPublicTask(c, dc, id, job, saved, token, nil)
		return nil
	})
	if err == nil {
		return
	}
	settleBundle(c, id, err)
	finishPublicTask(c, dc, id, job, nil, token, err)
}

func finishPublicTask(c *Config, dc *DiskClient, id string, job publicArgs, saved []publicSaved, token json.RawMessage, runErr error) {
	var status string
	_ = updateMCPTask(c, id, func(rec *storedTask) error {
		if taskTerminal(rec.Task.Status) {
			status = rec.Task.Status
			return nil
		}
		now := time.Now().Format(time.RFC3339)
		rec.Task.LastUpdatedAt = now
		if runErr != nil {
			if errors.Is(runErr, context.Canceled) {
				rec.Task.Status = "cancelled"
				rec.Task.StatusMessage = "cancelled"
				status = rec.Task.Status
				return nil
			}
			rec.Task.Status = "failed"
			rec.Task.StatusMessage = runErr.Error()
			raw, _ := json.Marshal(toolText(joinNote(job.Note, runErr.Error()), map[string]any{"status": "error"}, true))
			rec.Result = raw
			status = rec.Task.Status
			return nil
		}
		rec.Task.Status = "completed"
		rec.Task.StatusMessage = "100%"
		raw, _ := json.Marshal(toolText(publicResultText(job.Note, saved), publicStructured(job, saved), false))
		rec.Result = raw
		status = rec.Task.Status
		return nil
	})
	if status == "cancelled" || status == "" {
		return
	}
	if status == "completed" {
		settleBundle(c, id, nil)
		noteProgress(c, dc, token, 1)
	}
	var n int64
	for _, s := range saved {
		n += s.Bytes
	}
	message := "100%"
	if runErr != nil {
		message = runErr.Error()
	}
	noteTransfer(id, "download", job.Local, job.URL, status, message, n, n)
	rec, err := loadMCPTask(c, id)
	if err != nil || dc == nil {
		return
	}
	_ = writeMCPNote(c, dc, "task-status", mustNote("notifications/tasks/status", rec.Task))
}

func resumePublicBundle(c *Config, dc *DiskClient, meta *transferBundle) bool {
	if c == nil || dc == nil || meta == nil || meta.PublicURL == "" {
		return false
	}
	if meta.Status == "completed" {
		return false
	}
	if _, running := fileCancels.Load(meta.ID); running {
		noteTransfer(meta.ID, "download", meta.Local, meta.PublicURL, "working", "продолжение", 0, 0)
		return true
	}
	job := publicArgs{URL: meta.PublicURL, Path: meta.PublicPath, Local: meta.Local}
	fileStopped.Delete(meta.ID)
	openPublicBundle(c, meta.ID, job)
	reopenFileTask(c, meta.ID, "продолжение")
	noteTransfer(meta.ID, "download", meta.Local, meta.PublicURL, "working", "продолжение", 0, meta.Size)
	go func() {
		ctx, cancel := fileContext(0)
		defer cancel()
		runPublicTask(c, dc, meta.ID, job, nil, ctx, false)
	}()
	return true
}

func restartPublicBundle(c *Config, dc *DiskClient, meta *transferBundle) bool {
	if c == nil || dc == nil || meta == nil || meta.PublicURL == "" {
		return false
	}
	if _, running := fileCancels.Load(meta.ID); running {
		noteTransfer(meta.ID, "download", meta.Local, meta.PublicURL, "working", "продолжение", 0, 0)
		return true
	}
	if meta.Status != "failed" && meta.Status != "cancelled" && meta.Status != "paused" {
		return false
	}
	if meta.Partial != "" {
		_ = os.Remove(meta.Partial)
	}
	job := publicArgs{URL: meta.PublicURL, Path: meta.PublicPath, Local: meta.Local}
	fileStopped.Delete(meta.ID)
	filePaused.Delete(meta.ID)
	openPublicBundle(c, meta.ID, job)
	reopenFileTask(c, meta.ID, "заново")
	noteTransfer(meta.ID, "download", meta.Local, meta.PublicURL, "working", "заново", 0, 0)
	go func() {
		ctx, cancel := fileContext(0)
		defer cancel()
		runPublicTask(c, dc, meta.ID, job, nil, ctx, true)
	}()
	return true
}
