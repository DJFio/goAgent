package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDisk — минимальный Яндекс Диск для проверок очереди заданий и плагинов.
type fakeDisk struct {
	mu            sync.Mutex
	files         map[string][]byte
	md5s          map[string]string
	shas          map[string]string
	failGet       map[string]bool
	failPut       map[string]bool
	deleted       []string
	puts          []string
	gets          map[string]int
	cutPut        int
	cutGet        int
	holdGet       chan struct{}
	getRanges     []string
	partial       map[string][]byte
	ranges        []string
	headTag       string
	headSum       string
	headLen       string
	holdPut       chan struct{}
	uploads       int
	stallOnce     bool
	rejectPut     int
	rejectKeep    int
	rejectEtag    bool
	rejectRange   string
	headNeedsHash bool
	dedupHead     bool
	dedupPut      bool
	dedupHits     int
	claimUA       string
	claimCode     int
	metas         map[string]diskItem
	hits          []string
}

func newFakeDisk() *fakeDisk {
	return &fakeDisk{
		files:   map[string][]byte{},
		md5s:    map[string]string{},
		shas:    map[string]string{},
		failGet: map[string]bool{},
		failPut: map[string]bool{},
		gets:    map[string]int{},
		partial: map[string][]byte{},
	}
}

func (f *fakeDisk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/file":
		f.serveFile(w, r)
	case strings.HasPrefix(r.URL.Path, "/webdav/") && r.Method == http.MethodHead:
		f.rewriteWebdav(r)
		f.serveHeadPut(w, r)
	case strings.HasPrefix(r.URL.Path, "/webdav/"):
		f.rewriteWebdav(r)
		f.servePut(w, r)
	case r.URL.Path == "/put" && r.Method == http.MethodHead:
		f.serveHeadPut(w, r)
	case r.URL.Path == "/put":
		f.servePut(w, r)
	case r.URL.Path == "/v1/disk/resources/upload" && r.Method == http.MethodPut:
		f.serveClaim(w, r)
	case r.URL.Path == "/v1/disk/resources/upload" && r.Method == http.MethodGet:
		f.mu.Lock()
		f.uploads++
		f.mu.Unlock()
		path := r.URL.Query().Get("path")
		href := "http://" + r.Host + "/put?path=" + url.QueryEscape(path)
		_ = json.NewEncoder(w).Encode(map[string]string{"href": href})
	case r.URL.Path == "/v1/disk/resources/download" && r.Method == http.MethodGet:
		f.serveDownloadLink(w, r)
	case r.URL.Path == "/redirect":
		target := "/file?path=" + url.QueryEscape(r.URL.Query().Get("path"))
		http.Redirect(w, r, target, http.StatusFound)
	case r.URL.Path == "/v1/disk/resources/last-uploaded" && r.Method == http.MethodGet:
		f.serveDiskItems(w, r)
	case r.URL.Path == "/v1/disk/resources/files" && r.Method == http.MethodGet:
		f.serveDiskItems(w, r)
	case r.URL.Path == "/v1/disk/resources" && r.Method == http.MethodGet:
		f.serveList(w, r)
	case r.URL.Path == "/v1/disk/resources" && r.Method == http.MethodPut:
		w.WriteHeader(http.StatusCreated)
	case r.URL.Path == "/v1/disk/resources" && r.Method == http.MethodDelete:
		f.serveDelete(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDisk) serveClaim(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	f.claimUA = r.Header.Get("User-Agent")
	if f.claimCode != 0 {
		code := f.claimCode
		f.mu.Unlock()
		http.Error(w, `{"error":"ForbiddenError"}`, code)
		return
	}
	hit := f.dedupPut && q.Get("md5") != "" && q.Get("sha256") != "" && q.Get("size") != ""
	if hit {
		f.dedupHits++
	}
	f.mu.Unlock()
	if hit {
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"href":   "http://" + r.Host + "/v1/disk/operations/dedup",
			"method": "GET",
		})
		return
	}
	http.Error(w, `{"error":"not stored"}`, http.StatusConflict)
}

func (f *fakeDisk) serveDownloadLink(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	f.mu.Lock()
	_, ok := f.files[path]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	href := "http://" + r.Host + "/redirect?path=" + url.QueryEscape(path)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"href": href, "method": "GET", "templated": false,
	})
}

func (f *fakeDisk) serveList(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if r.URL.Query().Get("sort") != "" {
		f.mu.Lock()
		hasMeta := f.metas != nil
		f.mu.Unlock()
		if hasMeta {
			f.serveMetaFolder(w, r, path)
			return
		}
	}
	f.mu.Lock()
	body, isFile := f.files[path]
	md := f.md5s[path]
	sum := f.shas[path]
	f.mu.Unlock()
	if isFile {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path": path, "type": "file", "size": len(body),
			"md5": md, "sha256": sum,
		})
		return
	}
	dir := strings.TrimRight(path, "/") + "/"
	f.mu.Lock()
	defer f.mu.Unlock()
	var lr listResp
	for path := range f.files {
		name, ok := strings.CutPrefix(path, dir)
		if !ok || name == "" || strings.Contains(name, "/") {
			continue
		}
		lr.Embedded.Items = append(lr.Embedded.Items, Item{
			Name: name,
			Path: path,
			Type: "file",
			Size: int64(len(f.files[path])),
			File: "http://" + r.Host + "/file?path=" + url.QueryEscape(path),
		})
	}
	lr.Embedded.Total = len(lr.Embedded.Items)
	_ = json.NewEncoder(w).Encode(lr)
}

func (f *fakeDisk) noteHit(r *http.Request) {
	f.mu.Lock()
	f.hits = append(f.hits, r.URL.RequestURI())
	f.mu.Unlock()
}

func (f *fakeDisk) serveDiskItems(w http.ResponseWriter, r *http.Request) {
	f.noteHit(r)
	media := r.URL.Query().Get("media_type")
	sortKey := r.URL.Query().Get("sort")
	if r.URL.Path == "/v1/disk/resources/last-uploaded" {
		sortKey = "-created"
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	f.mu.Lock()
	defer f.mu.Unlock()
	var items []diskItem
	for _, it := range f.metas {
		if it.Type == "dir" {
			continue
		}
		if media != "" && it.MediaType != media {
			continue
		}
		items = append(items, it)
	}
	sortDiskItems(items, sortKey)
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "limit": limit})
}

func (f *fakeDisk) serveMetaFolder(w http.ResponseWriter, r *http.Request, path string) {
	f.noteHit(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	if it, ok := f.metas[path]; ok && it.Type != "dir" {
		_ = json.NewEncoder(w).Encode(it)
		return
	}
	if path != "disk:/" && !metaFolder(f.metas, path) {
		http.Error(w, `{"error":"DiskNotFoundError"}`, http.StatusNotFound)
		return
	}
	dir := strings.TrimRight(path, "/") + "/"
	var items []diskItem
	for p, it := range f.metas {
		name, ok := strings.CutPrefix(p, dir)
		if !ok || name == "" || strings.Contains(name, "/") {
			continue
		}
		if it.Path == "" {
			it.Path = p
		}
		if it.Name == "" {
			it.Name = name
		}
		if it.Type == "" {
			it.Type = "file"
		}
		items = append(items, it)
	}
	sortDiskItems(items, r.URL.Query().Get("sort"))
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":      "dir",
		"path":      path,
		"_embedded": map[string]any{"items": items},
	})
}

func metaFolder(metas map[string]diskItem, path string) bool {
	if it, ok := metas[path]; ok && it.Type == "dir" {
		return true
	}
	prefix := strings.TrimRight(path, "/") + "/"
	for p := range metas {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func sortDiskItems(items []diskItem, key string) {
	field := strings.TrimPrefix(key, "-")
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		switch field {
		case "size":
			if a.Size != b.Size {
				return a.Size > b.Size
			}
		case "modified":
			if a.Modified != b.Modified {
				return a.Modified > b.Modified
			}
		default:
			if a.Created != b.Created {
				return a.Created > b.Created
			}
		}
		return a.Path < b.Path
	})
}

func (f *fakeDisk) serveFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	f.mu.Lock()
	if f.gets == nil {
		f.gets = map[string]int{}
	}
	f.gets[path]++
	body, ok := f.files[path]
	fail := f.failGet[path]
	cut := 0
	if f.cutGet > 0 && r.Header.Get("Range") == "" {
		cut = f.cutGet
		f.cutGet = 0
	}
	f.mu.Unlock()
	if fail {
		http.Error(w, "fail", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	hold := f.holdGet
	if hold != nil {
		f.holdGet = nil
	}
	f.mu.Unlock()
	if hold != nil && r.Header.Get("Range") == "" {
		n := 4
		if n > len(body) {
			n = len(body)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body[:n])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(body[n:])
		return
	}
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		f.mu.Lock()
		f.getRanges = append(f.getRanges, rng)
		f.mu.Unlock()
		start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
		if start < 0 || start > len(body) {
			http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[start:])
		return
	}
	if cut > 0 && cut < len(body) && cutResponse(w, body, cut) {
		return
	}
	_, _ = w.Write(body)
}

func (f *fakeDisk) rewriteWebdav(r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/webdav")
	if dec, err := url.PathUnescape(rel); err == nil {
		rel = dec
	}
	q := r.URL.Query()
	q.Set("path", "disk:"+rel)
	r.URL.RawQuery = q.Encode()
}

func (f *fakeDisk) servePut(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	stall := f.stallOnce
	if stall {
		f.stallOnce = false
	}
	dedup := f.dedupPut && r.Header.Get("Etag") != "" && r.Header.Get("Sha256") != ""
	f.mu.Unlock()
	if dedup {
		f.mu.Lock()
		f.dedupHits++
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		return
	}
	if !stall && strings.Contains(strings.ToLower(r.Header.Get("Expect")), "100-continue") {
		w.WriteHeader(http.StatusContinue)
	}
	if stall {
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-r.Context().Done():
		case <-timer.C:
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
		return
	}
	if f.holdPut != nil {
		select {
		case <-f.holdPut:
		case <-r.Context().Done():
			return
		}
	}
	path := r.URL.Query().Get("path")
	f.mu.Lock()
	cut := f.cutPut
	if cut > 0 {
		f.cutPut = 0
	}
	f.mu.Unlock()
	if cut > 0 {
		buf := make([]byte, cut)
		n, _ := io.ReadFull(r.Body, buf)
		f.mu.Lock()
		if f.partial == nil {
			f.partial = map[string][]byte{}
		}
		f.partial[path] = append([]byte(nil), buf[:n]...)
		f.mu.Unlock()
		if cutConn(w) {
			return
		}
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	if f.rejectEtag && (r.Header.Get("Etag") != "" || r.Header.Get("Sha256") != "" || strings.Contains(strings.ToLower(r.Header.Get("Expect")), "100-continue")) {
		f.mu.Unlock()
		http.Error(w, "etag", http.StatusPreconditionFailed)
		return
	}
	if f.rejectPut > 0 {
		f.rejectPut--
		hint := f.rejectRange
		if cr := r.Header.Get("Content-Range"); cr != "" {
			f.ranges = append(f.ranges, cr)
		}
		if f.rejectKeep > 0 && len(body) > 0 {
			n := f.rejectKeep
			if n > len(body) {
				n = len(body)
			}
			f.partial[path] = append(f.partial[path], body[:n]...)
		} else if f.headNeedsHash && len(body) > 4 {
			f.partial[path] = append([]byte(nil), body[:4]...)
		}
		f.mu.Unlock()
		if hint != "" {
			w.Header().Set("Content-Range", hint)
		}
		http.Error(w, "precondition", http.StatusPreconditionFailed)
		return
	}
	defer f.mu.Unlock()
	if f.failPut[path] {
		http.Error(w, "fail", http.StatusInternalServerError)
		return
	}
	if cr := r.Header.Get("Content-Range"); cr != "" {
		f.ranges = append(f.ranges, cr)
		body = append(append([]byte(nil), f.partial[path]...), body...)
	} else if len(f.partial[path]) > 0 {
		// Уже принятый кусок нельзя начать заново: живой Диск отвечает 400.
		http.Error(w, "already started", http.StatusBadRequest)
		return
	}
	f.files[path] = append([]byte(nil), body...)
	f.puts = append(f.puts, path)
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeDisk) serveHeadPut(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	f.mu.Lock()
	f.headTag = r.Header.Get("Etag")
	f.headSum = r.Header.Get("Sha256")
	f.headLen = r.Header.Get("Size")
	n := len(f.partial[path])
	dedup := f.dedupHead && f.headTag != "" && f.headSum != "" && f.headLen != ""
	sizeHdr := f.headLen
	f.mu.Unlock()
	if dedup {
		w.Header().Set("Content-Length", sizeHdr)
		w.WriteHeader(http.StatusOK)
		return
	}
	// Принятые байты видны и без хеша. Так же отвечает загрузчик Диска.
	if n > 0 && (!f.headNeedsHash || (f.headTag != "" && f.headSum != "" && f.headLen != "")) {
		w.Header().Set("Content-Length", strconv.Itoa(n))
		w.WriteHeader(http.StatusOK)
		return
	}
	if f.headTag == "" || f.headSum == "" || f.headLen == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

func cutConn(w http.ResponseWriter) bool {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return false
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func cutResponse(w http.ResponseWriter, body []byte, n int) bool {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return false
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return false
	}
	defer conn.Close()
	_, _ = io.WriteString(buf, "HTTP/1.1 200 OK\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\nConnection: close\r\n\r\n")
	_, _ = buf.Write(body[:n])
	_ = buf.Flush()
	return true
}

func (f *fakeDisk) serveDelete(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	f.mu.Lock()
	delete(f.files, path)
	f.deleted = append(f.deleted, path)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func newTestClient(t *testing.T, f *fakeDisk) (*Config, *DiskClient) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Config{
		Token:           "test",
		APIBase:         srv.URL,
		BaseFolder:      "disk:/agent",
		MachineID:       "mac",
		PollIntervalSec: 30,
		WorkDir:         dir,
		Allowlist:       []string{"uname"},
		AutoBackupHours: 24,
	}
	return c, NewDiskClient(c)
}

func TestPollRetriesWhenTaskDownloadFails(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	task := c.TasksDir() + "/job.json"
	f.files[task] = []byte(`{"id":"job","action":"nope"}`)
	f.failGet[task] = true

	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if loadState(agentStatePath(c)).Processed[task] {
		t.Fatal("failed download was marked processed")
	}
	if _, ok := f.files[task]; !ok {
		t.Fatal("task was deleted after a failed download")
	}
}

func TestPollRetriesWhenResultUploadFails(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	task := c.TasksDir() + "/job.json"
	f.files[task] = []byte(`{"id":"job","action":"nope"}`)
	f.failPut[c.ResultsDir()+"/job.result.json"] = true

	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if loadState(agentStatePath(c)).Processed[task] {
		t.Fatal("failed upload was marked processed")
	}
	for _, path := range f.deleted {
		if path == task {
			t.Fatal("task was deleted before the result was uploaded")
		}
	}
}

func TestAddressedTaskRemovedBroadcastKept(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	own := c.TasksDir() + "/own.json"
	all := c.AllTasksDir() + "/all.json"
	f.files[own] = []byte(`{"id":"own","action":"nope"}`)
	f.files[all] = []byte(`{"id":"all","action":"nope"}`)

	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	st := loadState(agentStatePath(c))
	if !st.Processed[own] || !st.Processed[all] {
		t.Fatalf("processed: %#v", st.Processed)
	}
	if _, ok := f.files[own]; ok {
		t.Fatal("addressed task still on disk")
	}
	if _, ok := f.files[all]; !ok {
		t.Fatal("broadcast task was deleted")
	}
	if _, ok := f.files[c.ResultsDir()+"/own.result.json"]; !ok {
		t.Fatal("missing own result")
	}
	if _, ok := f.files[c.ResultsDir()+"/all.result.json"]; !ok {
		t.Fatal("missing broadcast result")
	}

	puts := len(f.puts)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if len(f.puts) != puts+1 {
		t.Fatalf("second poll re-ran tasks: puts %d -> %d", puts, len(f.puts))
	}
}

func TestPluginRejectsEmptyAndMismatchedSHA(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	dir := c.BaseFolder + "/plugins/"
	f.files[dir+"empty.sha256"] = []byte(" \n")
	f.files[dir+"empty"] = []byte("bin")
	f.files[dir+"bad.sha256"] = []byte(strings.Repeat("ab", 32))
	f.files[dir+"bad"] = []byte("nope")
	body := []byte("plugin-bytes")
	f.files[dir+"ok.sha256"] = []byte(sha256sum(body))
	f.files[dir+"ok"] = body

	if err := processPlugins(c, dc); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"empty", "bad"} {
		if _, err := os.Stat(filepath.Join(c.WorkDir, "plugins", name)); !os.IsNotExist(err) {
			t.Fatalf("%s was installed: %v", name, err)
		}
	}
	got, err := os.ReadFile(filepath.Join(c.WorkDir, "plugins", "ok"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("good plugin: %v %q", err, got)
	}
}

func TestPluginSkipsOtherArchitectures(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	dir := c.BaseFolder + "/plugins/"
	own := "hello-" + runtime.GOOS + "-" + runtime.GOARCH
	foreign := "hello-linux-amd64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		foreign = "hello-darwin-arm64"
	}
	body := []byte("own-bytes")
	other := []byte("other-bytes")
	f.files[dir+own] = body
	f.files[dir+own+".sha256"] = []byte(sha256sum(body))
	f.files[dir+foreign] = other
	f.files[dir+foreign+".sha256"] = []byte(sha256sum(other))
	f.files[dir+"hello.plugin.json"] = []byte(`{"description":"привет"}`)
	stale := filepath.Join(c.WorkDir, "plugins", foreign)
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, other, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := processPlugins(c, dc); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(c.WorkDir, "plugins", own))
	if err != nil || string(got) != string(body) {
		t.Fatalf("own plugin: %v %q", err, got)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("foreign plugin stayed on disk")
	}
	manifest, err := os.ReadFile(filepath.Join(c.WorkDir, "plugins", "hello.plugin.json"))
	if err != nil || string(manifest) != `{"description":"привет"}` {
		t.Fatalf("manifest: %v %q", err, manifest)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gets[dir+foreign] != 0 || f.gets[dir+foreign+".sha256"] != 0 {
		t.Fatalf("foreign plugin was downloaded: %#v", f.gets)
	}
}

func TestDownloadRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxDownload+1))
	}))
	defer srv.Close()
	dc := &DiskClient{Files: srv.Client()}
	_, err := dc.Download(srv.URL)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatal(err)
	}
}

func TestFailedUploadDoesNotRerun(t *testing.T) {
	for _, broadcast := range []bool{false, true} {
		name := "addressed"
		if broadcast {
			name = "broadcast"
		}
		t.Run(name, func(t *testing.T) {
			allowShellForTest(t)
			f := newFakeDisk()
			c, dc := newTestClient(t, f)
			c.Allowlist = []string{"sh"}
			counter := filepath.Join(t.TempDir(), "n")
			task := Task{
				ID:      "job",
				Action:  "shell",
				Command: []string{"sh", "-c", "printf x >> " + strconv.Quote(counter)},
			}
			raw, err := json.Marshal(task)
			if err != nil {
				t.Fatal(err)
			}
			dir := c.TasksDir()
			if broadcast {
				dir = c.AllTasksDir()
			}
			path := dir + "/job.json"
			f.files[path] = raw
			result := c.ResultsDir() + "/job.result.json"
			f.failPut[result] = true

			if err := poll(c, dc); err != nil {
				t.Fatal(err)
			}
			if got := len(mustRead(t, counter)); got != 1 {
				t.Fatalf("runs after first poll: %d", got)
			}
			if loadState(agentStatePath(c)).Processed[path] {
				t.Fatal("marked processed before upload")
			}
			if _, err := os.Stat(outboxFile(c, path)); err != nil {
				t.Fatal(err)
			}

			f.failPut[result] = false
			if err := poll(c, dc); err != nil {
				t.Fatal(err)
			}
			if got := len(mustRead(t, counter)); got != 1 {
				t.Fatalf("runs after second poll: %d", got)
			}
			if !loadState(agentStatePath(c)).Processed[path] {
				t.Fatal("not remembered after upload")
			}
			_, still := f.files[path]
			if broadcast && !still {
				t.Fatal("broadcast task was deleted")
			}
			if !broadcast && still {
				t.Fatal("addressed task still on disk")
			}
			if _, err := os.Stat(outboxFile(c, path)); !os.IsNotExist(err) {
				t.Fatal("outbox file remains")
			}
		})
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTaskDescriptionReachesResult(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	path := c.TasksDir() + "/job.json"
	f.files[path] = []byte(`{"id":"job","description":"  Проверить связь  ","action":"nope"}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	var res Result
	if err := json.Unmarshal(f.files[c.ResultsDir()+"/job.result.json"], &res); err != nil {
		t.Fatal(err)
	}
	if res.Description != "Проверить связь" || res.ID != "job" {
		t.Fatalf("%+v", res)
	}
}

func TestFileTaskLeavesPollAndWebUp(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.WebAddr = "127.0.0.1:0"
	src := filepath.Join(t.TempDir(), "clip.bin")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	up := c.TasksDir() + "/up.json"
	raw, err := json.Marshal(Task{
		ID: "up", Action: "file", Op: "upload", Local: src, Remote: "disk:/agent/out/clip.bin",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.files[up] = raw
	other := c.TasksDir() + "/other.json"
	f.files[other] = []byte(`{"id":"other","action":"nope"}`)

	release := make(chan struct{})
	var stop sync.Once
	var calls atomic.Int32
	fileRunHook = func() {
		calls.Add(1)
		<-release
	}
	sup = newSupervisor(c, dc)
	t.Cleanup(func() {
		stop.Do(func() { close(release) })
		fileRunHook = nil
		if sup != nil {
			sup.mu.Lock()
			sup.closeServer(&sup.web)
			sup.closeServer(&sup.mcp)
			sup.mu.Unlock()
			sup = nil
		}
	})
	sup.reconcile()
	if sup.webAddr == "" {
		t.Fatal("web did not start")
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("file starts: %d", calls.Load())
	}
	if _, ok := f.files[c.ResultsDir()+"/other.result.json"]; !ok {
		t.Fatal("other task waited for the upload")
	}
	if _, ok := f.files[c.ResultsDir()+"/_status.json"]; !ok {
		t.Fatal("heartbeat was not written")
	}
	if loadState(agentStatePath(c)).Processed[up] {
		t.Fatal("upload marked done while still running")
	}
	resp, err := http.Get("http://" + sup.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("web %d", resp.StatusCode)
	}
	var seen bool
	for _, v := range listTransfers() {
		if v.ID == "up" && v.Status == "working" {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("transfers %#v", listTransfers())
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("second poll started another upload: %d", calls.Load())
	}
	stop.Do(func() { close(release) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(outboxFile(c, up)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("result was not saved")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[c.ResultsDir()+"/up.result.json"]; !ok {
		t.Fatal("missing upload result")
	}
	if _, ok := f.files[up]; ok {
		t.Fatal("task file still on disk")
	}
}

func TestUploadWithoutSlash(t *testing.T) {
	f := newFakeDisk()
	_, dc := newTestClient(t, f)
	if err := dc.Upload("noslash", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	if string(f.files["noslash"]) != "hi" {
		t.Fatalf("got %q", f.files["noslash"])
	}
}
