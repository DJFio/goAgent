package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Пакет лежит в рабочей папке downloads и переживает обрыв.
// Скачивание — <id>.download, выгрузка — <id>.upload.
// Успех удаляет пакет. Оставшийся .upload после старта — пауза или ошибка.
// Если файл качают в эту же папку, байты лежат внутри пакета, как у Safari.
// Если путь на другом диске, в пакете только описание, а байты — в «путь.part».
type transferBundle struct {
	ID         string `json:"id"`
	Op         string `json:"op"`
	Local      string `json:"local"`
	Remote     string `json:"remote"`
	Partial    string `json:"partial,omitempty"`
	Inside     bool   `json:"inside,omitempty"`
	Href       string `json:"href,omitempty"`
	MD5        string `json:"md5,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Size       int64  `json:"size,omitempty"`
	PublicURL  string `json:"public_url,omitempty"`
	PublicPath string `json:"public_path,omitempty"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	Updated    string `json:"updated,omitempty"`
}

var (
	bundleRoot     string
	bundleByRemote sync.Map // remote → id, чтобы ссылка выгрузки попала в пакет
	downloadParts  sync.Map // local+\n+remote → путь куска
	fileStopped    sync.Map
)

func downloadsRoot(c *Config) string {
	if c == nil {
		return bundleRoot
	}
	return filepath.Join(c.WorkDir, "downloads")
}

func bundlePaths(c *Config, id string) (upload, download string) {
	root := downloadsRoot(c)
	id = filepath.Base(id)
	return filepath.Join(root, id+".upload"), filepath.Join(root, id+".download")
}

func findBundleDir(c *Config, id string) string {
	up, down := bundlePaths(c, id)
	if st, err := os.Stat(up); err == nil && st.IsDir() {
		return up
	}
	if st, err := os.Stat(down); err == nil && st.IsDir() {
		return down
	}
	return ""
}

func bundleDirFor(c *Config, id, op string) string {
	up, down := bundlePaths(c, id)
	if op == "upload" {
		return up
	}
	if op == "download" {
		return down
	}
	if dir := findBundleDir(c, id); dir != "" {
		return dir
	}
	return down
}

func bundleDir(c *Config, id string) string {
	if dir := findBundleDir(c, id); dir != "" {
		return dir
	}
	_, down := bundlePaths(c, id)
	return down
}

func bundleMeta(c *Config, id string) string {
	return filepath.Join(bundleDir(c, id), "meta.json")
}

func inDownloads(c *Config, dest string) bool {
	root := filepath.Clean(downloadsRoot(c))
	dest = filepath.Clean(dest)
	return dest == root || filepath.Dir(dest) == root
}

func resolvePartial(c *Config, id, dest string, old *transferBundle) (string, bool) {
	if st, err := os.Stat(dest + ".part"); err == nil && !st.IsDir() {
		return dest + ".part", false
	}
	if old != nil && old.Partial != "" {
		if st, err := os.Stat(old.Partial); err == nil && !st.IsDir() {
			return old.Partial, old.Inside
		}
	}
	if inDownloads(c, dest) {
		name := filepath.Base(dest)
		if name == "" || name == "." || name == string(filepath.Separator) {
			name = "file"
		}
		return filepath.Join(bundleDir(c, id), name), true
	}
	return dest + ".part", false
}

func partialKey(local, remote string) string {
	return local + "\n" + remote
}

func partialFor(local, remote string) (string, bool) {
	v, ok := downloadParts.Load(partialKey(local, remote))
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return s, s != ""
}

func readBundle(c *Config, id string) (*transferBundle, error) {
	dir := findBundleDir(c, id)
	if dir == "" {
		return nil, os.ErrNotExist
	}
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var meta transferBundle
	if err := json.Unmarshal(b, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func writeBundle(c *Config, meta *transferBundle) error {
	if c == nil || meta == nil || meta.ID == "" {
		return nil
	}
	bundleRoot = downloadsRoot(c)
	dir := bundleDirFor(c, meta.ID, meta.Op)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	meta.Updated = time.Now().Format(time.RFC3339)
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if meta.Op == "upload" {
		_, down := bundlePaths(c, meta.ID)
		if down != dir {
			_ = os.RemoveAll(down)
		}
	}
	return nil
}

// openBundle заводит пакет до передачи. Кусок на чужом диске не копируется в пакет.
func openBundle(c *Config, id, op, local, remote string) {
	if c == nil || id == "" {
		return
	}
	old, _ := readBundle(c, id)
	meta := transferBundle{ID: id, Op: op, Local: local, Remote: remote, Status: "working"}
	if old != nil {
		meta.Href, meta.MD5, meta.SHA256, meta.Size = old.Href, old.MD5, old.SHA256, old.Size
	}
	if op == "download" && local != "" {
		if dest, err := downloadDest(local, remote); err == nil {
			local = dest
			meta.Local = dest
		}
		part, inside := resolvePartial(c, id, local, old)
		meta.Partial, meta.Inside = part, inside
		downloadParts.Store(partialKey(local, remote), part)
	}
	if op == "upload" && remote != "" {
		bundleByRemote.Store(remote, id)
	}
	_ = writeBundle(c, &meta)
}

func updateBundleLink(remote, href, md5hex, shahex string, size int64) {
	v, ok := bundleByRemote.Load(remote)
	if !ok || bundleRoot == "" || href == "" {
		return
	}
	id, _ := v.(string)
	c := &Config{WorkDir: filepath.Dir(bundleRoot)}
	meta, err := readBundle(c, id)
	if err != nil || meta == nil {
		return
	}
	meta.Href, meta.MD5, meta.SHA256 = href, md5hex, shahex
	if size > 0 {
		meta.Size = size
	}
	_ = writeBundle(c, meta)
}

func markBundle(c *Config, id, status string) {
	if c == nil || id == "" {
		return
	}
	meta, err := readBundle(c, id)
	if err != nil || meta == nil {
		return
	}
	meta.Status = status
	_ = writeBundle(c, meta)
}

func settleBundle(c *Config, id string, err error) {
	if err == nil {
		removeBundle(c, id)
		return
	}
	if errors.Is(err, context.Canceled) {
		markBundle(c, id, "cancelled")
		return
	}
	markBundle(c, id, "failed")
	if err != nil {
		noteBundleError(c, id, err.Error())
	}
}

func noteBundleError(c *Config, id, text string) {
	meta, err := readBundle(c, id)
	if err != nil || meta == nil {
		return
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	if len(text) > 240 {
		text = text[:240]
	}
	meta.Error = text
	_ = writeBundle(c, meta)
}

func removeBundle(c *Config, id string) {
	if c == nil || id == "" {
		return
	}
	meta, err := readBundle(c, id)
	if err == nil && meta != nil {
		downloadParts.Delete(partialKey(meta.Local, meta.Remote))
		if meta.Remote != "" {
			bundleByRemote.Delete(meta.Remote)
		}
	}
	up, down := bundlePaths(c, id)
	_ = os.RemoveAll(up)
	_ = os.RemoveAll(down)
}

func listBundles(c *Config) []transferBundle {
	root := downloadsRoot(c)
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	chosen := map[string]string{}
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if !e.IsDir() || (ext != ".upload" && ext != ".download") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ext)
		prev, seen := chosen[id]
		if seen && prev == ".upload" {
			continue
		}
		if ext == ".upload" || !seen {
			chosen[id] = ext
		}
	}
	var ids []string
	for id := range chosen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []transferBundle
	for _, id := range ids {
		meta, err := readBundle(c, id)
		if err != nil || meta == nil {
			continue
		}
		out = append(out, *meta)
	}
	return out
}

func recallBundles() {
	if bundleRoot == "" {
		return
	}
	c := &Config{WorkDir: filepath.Dir(bundleRoot)}
	for _, meta := range listBundles(c) {
		if _, running := fileCancels.Load(meta.ID); running {
			continue
		}
		transferMu.Lock()
		cur := transfers[meta.ID]
		transferMu.Unlock()
		if cur != nil && (cur.Status == "working" || cur.Status == "completed" || taskTerminal(cur.Status)) {
			continue
		}
		status := meta.Status
		// Успех удаляет .upload. Оставшийся working — агент умер посреди выгрузки.
		if meta.Op == "upload" && status == "working" {
			status = "paused"
			markBundle(c, meta.ID, "paused")
		}
		if status != "cancelled" && status != "paused" && status != "failed" {
			continue
		}
		meta.Status = status
		label := "отменено"
		if meta.Status == "paused" {
			label = "пауза"
		}
		if meta.Status == "failed" {
			label = "ошибка"
			if meta.Error != "" {
				label = meta.Error
			}
		}
		noteTransfer(meta.ID, meta.Op, meta.Local, meta.Remote, meta.Status, label, 0, meta.Size)
	}
}

// resumeBundle снова запускает отменённую или оборванную передачу по пакету.
func resumeBundle(c *Config, dc *DiskClient, id string) bool {
	if c == nil || dc == nil || id == "" {
		return false
	}
	if _, running := fileCancels.Load(id); running {
		noteTransfer(id, "", "", "", "working", "продолжение", 0, 0)
		return true
	}
	meta, err := readBundle(c, id)
	if err != nil || meta == nil {
		return false
	}
	if meta.PublicURL != "" {
		return resumePublicBundle(c, dc, meta)
	}
	if meta.Op == "" || meta.Remote == "" {
		return false
	}
	if meta.Status == "completed" {
		return false
	}
	fileStopped.Delete(id)
	openBundle(c, meta.ID, meta.Op, meta.Local, meta.Remote)
	reopenFileTask(c, id, "продолжение")
	noteTransfer(meta.ID, meta.Op, meta.Local, meta.Remote, "working", "продолжение", 0, meta.Size)
	local, remote := meta.Local, meta.Remote
	op := meta.Op
	go func() {
		ctx, cancel := fileContext(0)
		defer cancel()
		runFileTask(c, dc, id, op, local, remote, meta.Size, nil, ctx)
	}()
	return true
}

// restartTransfer начинает ту же передачу с первого байта.
// Старая ссылка выгрузки и кусок скачивания не используются.
func restartTransfer(c *Config, dc *DiskClient, id string) bool {
	if c == nil || dc == nil || id == "" {
		return false
	}
	if _, running := fileCancels.Load(id); running {
		noteTransfer(id, "", "", "", "working", "продолжение", 0, 0)
		return true
	}
	meta, err := readBundle(c, id)
	if err != nil || meta == nil {
		return false
	}
	if meta.PublicURL != "" {
		return restartPublicBundle(c, dc, meta)
	}
	if meta.Op == "" || meta.Remote == "" {
		return false
	}
	if meta.Status != "failed" && meta.Status != "cancelled" && meta.Status != "paused" {
		return false
	}
	if meta.Op == "upload" {
		dc.clearUploadSession(meta.Remote)
		if norm, nerr := normalizeDiskPath(meta.Remote); nerr == nil {
			dc.clearUploadSession(norm)
		}
	}
	if meta.Op == "download" {
		if meta.Partial != "" {
			_ = os.Remove(meta.Partial)
		}
		if meta.Local != "" {
			_ = os.Remove(meta.Local + ".part")
		}
	}
	meta.Href, meta.MD5, meta.SHA256, meta.Error = "", "", "", ""
	meta.Status = "working"
	_ = writeBundle(c, meta)
	fileStopped.Delete(id)
	filePaused.Delete(id)
	openBundle(c, meta.ID, meta.Op, meta.Local, meta.Remote)
	reopenFileTask(c, id, "заново")
	noteTransfer(meta.ID, meta.Op, meta.Local, meta.Remote, "working", "заново", 0, meta.Size)
	local, remote, op := meta.Local, meta.Remote, meta.Op
	go func() {
		ctx, cancel := fileContext(0)
		defer cancel()
		runFileTask(c, dc, id, op, local, remote, 0, nil, ctx)
	}()
	return true
}
