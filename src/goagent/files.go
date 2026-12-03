package main

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Перенос файла делает агент, а не отдельная рутина: ссылку на скачивание
// API Диска отдаёт только вместе с тем же OAuth-токеном. Токен в отчёт не пишется.
// Загрузка: GET /v1/disk/resources/upload, затем PUT по href без токена.
// Скачивание: GET /v1/disk/resources/download, затем GET по href с тем же токеном.
// Ответ 302 с Location на *.storage.yandex.net тоже нормальный: клиент идёт туда сам.

type fileArgError struct{ msg string }

func (e *fileArgError) Error() string { return e.msg }

func normalizeDiskPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "/") {
		p = "disk:" + p
	}
	if !strings.HasPrefix(p, "disk:/") || strings.Contains(p, "\\") {
		return "", &fileArgError{"remote path must start with disk:/"}
	}
	rest := strings.TrimPrefix(p, "disk:")
	if strings.Contains(rest, "//") {
		return "", &fileArgError{"remote path is invalid"}
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return "", &fileArgError{"remote path must name a file"}
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", &fileArgError{"remote path is invalid"}
		}
		if utf8.RuneCountInString(part) > 255 {
			return "", &fileArgError{"remote name is longer than 255 characters"}
		}
	}
	out := "disk:/" + strings.Join(parts, "/")
	if utf8.RuneCountInString(out) > 32760 {
		return "", &fileArgError{"remote path is longer than 32760 characters"}
	}
	return out, nil
}

// diskTrimNote говорит, что пробел по краям снят и поиск шёл уже по cleaned.
func diskTrimNote(raw, cleaned string) string {
	if cleaned == "" || strings.TrimSpace(raw) == raw {
		return ""
	}
	return "пробел по краям снят: искал " + cleaned
}

func joinNote(note, text string) string {
	if note == "" {
		return text
	}
	if text == "" {
		return note
	}
	return note + "\n" + text
}

func diskDirs(remote string) []string {
	rest := strings.Trim(strings.TrimPrefix(remote, "disk:"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return nil
	}
	var dirs []string
	cur := "disk:"
	for _, part := range parts[:len(parts)-1] {
		cur += "/" + part
		dirs = append(dirs, cur)
	}
	return dirs
}

func (d *DiskClient) ensureDiskDirs(remote string) error {
	for _, dir := range diskDirs(remote) {
		if err := d.Mkdir(dir); err != nil {
			return err
		}
	}
	return nil
}

func localFile(p string) (string, os.FileInfo, error) {
	p = expandPath(strings.TrimSpace(p))
	if p == "" {
		return "", nil, &fileArgError{"local path is required"}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", nil, err
	}
	if info.IsDir() {
		return "", nil, &fileArgError{"local path is a directory"}
	}
	return abs, info, nil
}

func downloadDest(local, remote string) (string, error) {
	local = expandPath(strings.TrimSpace(local))
	if local == "" {
		return "", &fileArgError{"local path is required"}
	}
	name := path.Base(strings.TrimPrefix(remote, "disk:"))
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", &fileArgError{"remote path must name a file"}
	}
	abs, err := filepath.Abs(local)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(local, "/") || strings.HasSuffix(local, string(os.PathSeparator)) {
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return "", err
		}
		return filepath.Join(abs, name), nil
	}
	info, err := os.Stat(abs)
	if err == nil && info.IsDir() {
		return filepath.Join(abs, name), nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	return abs, nil
}

func fileStatusMessage(done, total int64) string {
	if total > 0 {
		pct := done * 100 / total
		if pct > 100 {
			pct = 100
		}
		return fmt.Sprintf("%d%%", pct)
	}
	return fmt.Sprintf("%d bytes", done)
}

// bytePace хранит прошлую точку, чтобы скорость была текущей, а не средней с начала.
// На большом файле целый процент набирается долго, и без свежего интервала статус врёт.
// Если байты не растут дольше paceStaleAfter, скорость не показываем: старая цифра врёт.
type bytePace struct {
	at    time.Time
	moved time.Time
	done  int64
	bps   float64
	have  bool
}

var paceStaleAfter = 5 * time.Second

func (p *bytePace) sample(now time.Time, done int64) (float64, bool) {
	if !p.have {
		p.at = now
		p.done = done
		p.moved = now
		p.have = true
		return 0, false
	}
	if done > p.done {
		p.moved = now
	}
	if now.Sub(p.moved) >= paceStaleAfter {
		return 0, false
	}
	dt := now.Sub(p.at).Seconds()
	if dt < 0.2 {
		return p.bps, p.bps >= 1
	}
	inst := float64(done-p.done) / dt
	if inst < 0 {
		inst = 0
	}
	if p.bps == 0 {
		p.bps = inst
	} else {
		p.bps = 0.4*inst + 0.6*p.bps
	}
	p.at = now
	p.done = done
	return p.bps, p.bps >= 1
}

func newFileProgress() func(done, total int64) string {
	var pace bytePace
	return func(done, total int64) string {
		return fileProgressText(done, total, &pace, time.Now())
	}
}

// progressHint — строка вместо скорости, пока выгрузка ждёт или собирается повторить.
type progressHint struct {
	mu   sync.Mutex
	text string
}

type hintCtxKey struct{}

func withProgressHint(ctx context.Context) (context.Context, *progressHint) {
	if ctx == nil {
		ctx = context.Background()
	}
	h := &progressHint{}
	return context.WithValue(ctx, hintCtxKey{}, h), h
}

func progressHintFrom(ctx context.Context) *progressHint {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(hintCtxKey{}).(*progressHint)
	return h
}

func (h *progressHint) set(s string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.text = s
	h.mu.Unlock()
}

func (h *progressHint) get() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.text
}

func fileMoveMessage(pace func(int64, int64) string, hint *progressHint, done, total int64) string {
	if extra := hint.get(); extra != "" {
		return fileStatusMessage(done, total) + " · " + extra
	}
	return pace(done, total)
}

func fileProgressText(done, total int64, pace *bytePace, now time.Time) string {
	base := fileStatusMessage(done, total)
	bps, ok := pace.sample(now, done)
	if !ok {
		return base
	}
	text := base + " · " + formatRate(bps)
	if total <= done || total <= 0 {
		return text
	}
	left := time.Duration(float64(total-done) / bps * float64(time.Second))
	return text + " · осталось " + formatETA(left)
}

func formatRate(bps float64) string {
	switch {
	case bps < 1024:
		return fmt.Sprintf("%.0f Б/с", bps)
	case bps < 1024*1024:
		return fmt.Sprintf("%.0f КБ/с", bps/1024)
	default:
		return fmt.Sprintf("%.1f МБ/с", bps/(1024*1024))
	}
}

func formatETA(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int(d.Round(time.Second) / time.Second)
	if sec < 60 {
		return fmt.Sprintf("~%d с", sec)
	}
	min := sec / 60
	if min < 60 {
		return fmt.Sprintf("~%d мин", min)
	}
	hour := min / 60
	min = min % 60
	if hour < 48 {
		if min == 0 {
			return fmt.Sprintf("~%d ч", hour)
		}
		return fmt.Sprintf("~%d ч %d мин", hour, min)
	}
	return fmt.Sprintf("~%d д", hour/24)
}

// progressReader сообщает процент по мере чтения. Выгрузка на Диск читает
// локальный файл этим reader, поэтому доля известна до ответа сервера.
type progressReader struct {
	ctx      context.Context
	r        io.Reader
	done     atomic.Int64
	total    int64
	beat     atomic.Int64
	lastPct  int
	lastDone int64
	lastAt   time.Time
	report   func(done, total int64)
	hint     *progressHint
}

func (p *progressReader) Read(b []byte) (int, error) {
	if p.ctx != nil && p.ctx.Err() != nil {
		return 0, p.ctx.Err()
	}
	n, err := p.r.Read(b)
	if n > 0 {
		p.done.Add(int64(n))
		p.beat.Store(time.Now().UnixNano())
		if p.hint != nil {
			p.hint.set("")
		}
		p.emit(false)
	}
	if err == io.EOF {
		p.emit(true)
	}
	return n, err
}

func (p *progressReader) emit(final bool) {
	if p.report == nil {
		return
	}
	now := time.Now()
	done := p.done.Load()
	// Раз в секунду, а не только на целом проценте: у файла в десятки гигабайт
	// процент долго остаётся нулём, и скорость тогда не из чего считать.
	due := p.lastAt.IsZero() || now.Sub(p.lastAt) >= time.Second
	if p.total > 0 {
		pct := int(done * 100 / p.total)
		if pct > 100 {
			pct = 100
		}
		if !final && !due && pct == p.lastPct {
			return
		}
		p.lastPct = pct
	} else if !final && !due && done-p.lastDone < 1<<20 && p.lastDone > 0 {
		return
	}
	p.lastDone = done
	p.lastAt = now
	p.report(done, p.total)
}

func publishDiskFile(dc *DiskClient, remote string) (string, string, error) {
	remote, err := normalizeDiskPath(remote)
	if err != nil {
		return "", "", &fileArgError{err.Error()}
	}
	if dc == nil {
		return "", "", fmt.Errorf("no disk client")
	}
	link, err := dc.Publish(remote)
	if err != nil {
		return "", "", err
	}
	return remote, link, nil
}

func transferFile(ctx context.Context, dc *DiskClient, op, local, remote string, onProgress func(done, total int64)) (int64, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if dc == nil {
		return 0, "", "", fmt.Errorf("no disk client")
	}
	remote, err := normalizeDiskPath(remote)
	if err != nil {
		return 0, "", "", err
	}
	switch op {
	case "upload":
		abs, info, err := localFile(local)
		if err != nil {
			return 0, "", "", err
		}
		if err := dc.ensureDiskDirs(remote); err != nil {
			return 0, "", "", err
		}
		if err := dc.resumableUpload(ctx, remote, abs, info.Size(), onProgress); err != nil {
			return 0, "", "", err
		}
		return info.Size(), abs, remote, nil
	case "download":
		dest, err := downloadDest(local, remote)
		if err != nil {
			return 0, "", "", err
		}
		part := dest + ".part"
		if p, ok := partialFor(dest, remote); ok {
			part = p
		}
		n, err := dc.resumableDownload(ctx, remote, dest, part, onProgress)
		if err != nil {
			return 0, "", "", err
		}
		if err := dc.verifyDownload(remote, dest); err != nil {
			os.Remove(dest)
			return 0, "", "", err
		}
		return n, dest, remote, nil
	default:
		return 0, "", "", &fileArgError{"op must be upload, download or publish"}
	}
}

func (d *DiskClient) xfer() *http.Client {
	if d.Long != nil {
		return d.Long
	}
	if d.Files != nil {
		return d.Files
	}
	return http.DefaultClient
}

// uploadLinkLife — срок ссылки из описания API. Дальше её нужно запросить заново.
const uploadLinkLife = 30 * time.Minute

type uploadHTTPError struct {
	code  int
	text  string
	next  int64
	known bool
}

func (e *uploadHTTPError) Error() string {
	if e == nil {
		return "upload PUT"
	}
	if e.text == "" {
		return fmt.Sprintf("upload PUT: http %d", e.code)
	}
	return fmt.Sprintf("upload PUT: http %d: %s", e.code, e.text)
}

var byteRange = regexp.MustCompile(`(\d+)\s*-\s*(\d+)`)

func rangeNext(s string) (int64, bool) {
	m := byteRange.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	end, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return 0, false
	}
	return end + 1, true
}

func retryableTransfer(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var arg *fileArgError
	if errors.As(err, &arg) {
		return false
	}
	if strings.Contains(err.Error(), "http 4") {
		return false
	}
	return true
}

type uploadSession struct {
	Remote string    `json:"remote"`
	Href   string    `json:"href"`
	Size   int64     `json:"size"`
	MD5    string    `json:"md5,omitempty"`
	SHA256 string    `json:"sha256,omitempty"`
	At     time.Time `json:"at,omitempty"`
}

func (d *DiskClient) sessionPath(remote string) string {
	if d == nil || d.Sessions == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(remote))
	return filepath.Join(d.Sessions, hex.EncodeToString(sum[:])+".json")
}

func (d *DiskClient) loadUploadSession(remote string, size int64) *uploadSession {
	p := d.sessionPath(remote)
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var s uploadSession
	if json.Unmarshal(b, &s) != nil || s.Href == "" || s.Remote != remote || s.Size != size {
		return nil
	}
	if !s.At.IsZero() && time.Since(s.At) < uploadLinkLife {
		return &s
	}
	return nil
}

func (d *DiskClient) saveUploadSession(remote, href string, size int64, md5hex, shahex string) {
	p := d.sessionPath(remote)
	if p == "" || href == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	b, err := json.Marshal(uploadSession{Remote: remote, Href: href, Size: size, MD5: md5hex, SHA256: shahex, At: time.Now()})
	if err != nil {
		return
	}
	_ = os.WriteFile(p, append(b, '\n'), 0o600)
	updateBundleLink(remote, href, md5hex, shahex, size)
}

func (d *DiskClient) clearUploadSession(remote string) {
	if p := d.sessionPath(remote); p != "" {
		_ = os.Remove(p)
	}
}

func fileDigest(path string) (md5hex, shahex string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	sumMD5 := md5.New()
	sumSHA := sha256.New()
	if _, err := io.Copy(io.MultiWriter(sumMD5, sumSHA), f); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(sumMD5.Sum(nil)), hex.EncodeToString(sumSHA.Sum(nil)), nil
}

func (d *DiskClient) uploadHref(remote string) (string, error) {
	params := url.Values{"path": {remote}, "overwrite": {"true"}}
	code, b, err := d.api("GET", "/v1/disk/resources/upload", params, nil, "")
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("upload link %s: http %d: %s", remote, code, string(b))
	}
	var lr struct {
		Href      string `json:"href"`
		Method    string `json:"method"`
		Templated bool   `json:"templated"`
	}
	if err := json.Unmarshal(b, &lr); err != nil {
		return "", err
	}
	if lr.Href == "" || lr.Templated || (lr.Method != "" && lr.Method != http.MethodPut) {
		return "", fmt.Errorf("upload link %s: unexpected response", remote)
	}
	return lr.Href, nil
}

// uploadedOffset спрашивает загрузчик, сколько байтов он уже принял.
// Так делает официальный REST-клиент Диска: HEAD с Etag, Sha256 и Size,
// в ответе Content-Length — смещение для Content-Range.
var errUploadGone = errors.New("upload link is gone")

func (d *DiskClient) uploadedOffset(ctx context.Context, href, md5hex, shahex string, size int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, href, nil)
	if err != nil {
		return 0, err
	}
	if strings.Contains(href, "webdav") && d.Token != "" {
		req.Header.Set("Authorization", "OAuth "+d.Token)
	}
	// Пустые хеши не отправляем: Диск и без них отвечает, сколько байтов уже принял.
	// Повторный PUT с нуля на такую ссылку он отвергает кодом 400.
	if md5hex != "" {
		req.Header.Set("Etag", md5hex)
	}
	if shahex != "" {
		req.Header.Set("Sha256", shahex)
	}
	if size > 0 {
		req.Header.Set("Size", strconv.FormatInt(size, 10))
	}
	resp, err := d.xfer().Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	// 404 и 410 — ссылка забыта. Любой другой ответ не повод начинать файл заново.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		// На WebDAV 404 значит, что пути ещё нет. Дубликат всё равно узнаётся по PUT.
		if strings.Contains(href, "webdav") {
			return 0, nil
		}
		return 0, errUploadGone
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength < 0 {
		return 0, nil
	}
	return resp.ContentLength, nil
}

// Долгое молчание загрузчика — не ошибка сокета: PUT просто перестаёт принимать байты.
// Через uploadIdleAfter обрываем его и после uploadRetryAfter шлём остаток снова.
var (
	errUploadStalled = errors.New("upload stalled")
	uploadIdleAfter  = 30 * time.Second
	uploadRetryAfter = 60 * time.Second
)

func (d *DiskClient) putPartial(ctx context.Context, href, local string, offset, size int64, md5hex, shahex string, onProgress func(int64, int64)) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	section := io.NewSectionReader(f, offset, size-offset)
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	body := &progressReader{ctx: reqCtx, r: section, total: size, lastPct: -1, report: onProgress, hint: progressHintFrom(ctx)}
	body.done.Store(offset)
	body.beat.Store(time.Now().UnixNano())
	go watchUploadIdle(reqCtx, body, cancel, onProgress)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, href, body)
	if err != nil {
		return err
	}
	req.ContentLength = size - offset
	if offset > 0 {
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size))
	}
	// Etag, Sha256, Size и Expect на href загрузчика — условия. Загрузчик
	// отвечает 412 с пустым телом. Хеш остаётся на HEAD и на PUT без тела.
	if strings.Contains(href, "webdav") {
		req.Header.Set("Authorization", "OAuth "+d.Token)
		req.Header.Set("Content-Type", "application/binary")
		req.Header.Set("Accept", "*/*")
		if md5hex != "" {
			req.Header.Set("Etag", md5hex)
		}
		if shahex != "" {
			req.Header.Set("Sha256", shahex)
		}
		if size > 0 {
			req.Header.Set("Size", strconv.FormatInt(size, 10))
		}
		if size > offset {
			req.Header.Set("Expect", "100-continue")
		}
	}
	resp, err := uploadHTTP(uploadIdleAfter).Do(req)
	if err != nil {
		if context.Cause(reqCtx) == errUploadStalled || netTimeout(err) {
			return errUploadStalled
		}
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusAccepted {
		return nil
	}
	text := strings.TrimSpace(string(msg))
	out := &uploadHTTPError{code: resp.StatusCode, text: text}
	for _, raw := range []string{resp.Header.Get("Content-Range"), resp.Header.Get("Range"), text} {
		if next, ok := rangeNext(raw); ok {
			out.next, out.known = next, true
			break
		}
	}
	return out
}

// idleConn обрывает чтение и запись, если загрузчик молчит дольше idle.
// Отмена контекста сама соединение не закрывает, пока запись блокируется в ядре.
type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c *idleConn) Read(p []byte) (int, error) {
	if c.idle > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle))
	}
	n, err := c.Conn.Read(p)
	if netTimeout(err) {
		_ = c.Conn.Close()
	}
	return n, err
}

func (c *idleConn) Write(p []byte) (int, error) {
	if c.idle > 0 {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(c.idle))
	}
	n, err := c.Conn.Write(p)
	if netTimeout(err) {
		_ = c.Conn.Close()
	}
	return n, err
}

func uploadHTTP(idle time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &idleConn{Conn: conn, idle: idle}, nil
	}
	return &http.Client{Transport: tr}
}

func netTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func watchUploadIdle(ctx context.Context, body *progressReader, cancel context.CancelCauseFunc, onProgress func(int64, int64)) {
	tick := time.NewTicker(uploadTick())
	defer tick.Stop()
	hinted := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			last := body.beat.Load()
			if last == 0 {
				continue
			}
			since := time.Since(time.Unix(0, last))
			if since >= uploadIdleAfter {
				if body.hint != nil {
					body.hint.set("повтор через " + formatWait(uploadRetryAfter))
				}
				if onProgress != nil {
					onProgress(body.done.Load(), body.total)
				}
				cancel(errUploadStalled)
				return
			}
			if !hinted && since >= paceStaleAfter {
				hinted = true
				if body.hint != nil {
					body.hint.set("ждёт")
				}
				if onProgress != nil {
					onProgress(body.done.Load(), body.total)
				}
			}
		}
	}
}

func waitUploadRetry(ctx context.Context, hint *progressHint, onProgress func(int64, int64), done, total int64) error {
	deadline := time.Now().Add(uploadRetryAfter)
	tick := time.NewTicker(uploadTick())
	defer tick.Stop()
	for {
		left := time.Until(deadline)
		if left < 0 {
			left = 0
		}
		if hint != nil {
			hint.set("повтор через " + formatWait(left))
		}
		if onProgress != nil {
			onProgress(done, total)
		}
		if left <= 0 {
			if hint != nil {
				hint.set("")
			}
			if onProgress != nil {
				onProgress(done, total)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func uploadTick() time.Duration {
	step := time.Second
	if uploadIdleAfter < step {
		step = uploadIdleAfter / 2
	}
	if uploadRetryAfter < step {
		step = uploadRetryAfter / 2
	}
	if step < 10*time.Millisecond {
		step = 10 * time.Millisecond
	}
	return step
}

func formatWait(d time.Duration) string {
	sec := int(d.Round(time.Second) / time.Second)
	if sec < 0 {
		sec = 0
	}
	return fmt.Sprintf("%d с", sec)
}

func (d *DiskClient) webdavFileURL(remote string) (string, error) {
	remote, err := normalizeDiskPath(remote)
	if err != nil {
		return "", err
	}
	webPath := strings.TrimPrefix(remote, "disk:")
	var b strings.Builder
	for _, seg := range strings.Split(strings.Trim(webPath, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(seg))
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("empty webdav path")
	}
	base := "https://webdav.yandex.ru"
	if d.APIBase != "" && !strings.Contains(d.APIBase, "cloud-api.yandex.net") {
		base = strings.TrimRight(d.APIBase, "/") + "/webdav"
	}
	return base + b.String(), nil
}

// claimStored повторяет приложение Диска: PUT /v1/disk/resources/upload
// с md5, sha256 и размером, без тела. 2xx — такие байты уже в хранилище,
// путь на них ссылается. 409 — байтов нет, дальше обычная ссылка и тело.
func (d *DiskClient) claimStored(remote, md5hex, shahex string, size int64) (bool, error) {
	params := url.Values{
		"path":      {remote},
		"overwrite": {"true"},
		"md5":       {md5hex},
		"sha256":    {shahex},
		"size":      {strconv.FormatInt(size, 10)},
	}
	code, b, err := d.api(http.MethodPut, "/v1/disk/resources/upload", params, http.NoBody, "")
	if err != nil {
		return false, err
	}
	// 409 — таких байтов в хранилище нет. 403 — этот токен не может привязать
	// хеш: так Диск пускает только своё приложение. В обоих случаях тело
	// уходит обычной ссылкой, задание из-за отказа не кончается.
	if code == http.StatusConflict || code == http.StatusForbidden {
		return false, nil
	}
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		return false, fmt.Errorf("upload claim %s: http %d: %s", remote, code, strings.TrimSpace(string(b)))
	}
	var lr struct {
		Href   string `json:"href"`
		Method string `json:"method"`
	}
	_ = json.Unmarshal(b, &lr)
	if lr.Href != "" && !strings.Contains(lr.Href, "/operations/") && !strings.EqualFold(lr.Method, http.MethodGet) {
		return false, nil
	}
	return true, nil
}

func (d *DiskClient) freshUploadLink(ctx context.Context, remote, md5hex, shahex string, size int64, onProgress func(int64, int64)) (string, int64, bool, error) {
	href, err := d.uploadHref(remote)
	if err != nil {
		return "", 0, false, err
	}
	d.saveUploadSession(remote, href, size, md5hex, shahex)
	got, herr := d.uploadedOffset(ctx, href, md5hex, shahex, size)
	if herr == nil && uploadAlreadyThere(got, size) {
		d.clearUploadSession(remote)
		if onProgress != nil {
			onProgress(size, size)
		}
		return href, size, true, nil
	}
	if herr == nil && got > 0 {
		return href, got, false, nil
	}
	return href, 0, false, nil
}

func uploadAlreadyThere(got, size int64) bool {
	return size > 0 && got >= size
}

func (d *DiskClient) resumableUpload(ctx context.Context, remote, local string, size int64, onProgress func(int64, int64)) error {
	sess := d.loadUploadSession(remote, size)
	var href, md5hex, shahex string
	offset := int64(0)
	if sess != nil {
		md5hex, shahex = sess.MD5, sess.SHA256
		// Сохранённый адрес webdav.yandex.ru этот токен не принимает: 401.
		if sess.Href != "" && !strings.Contains(sess.Href, "webdav") {
			href = sess.Href
		}
	}
	if md5hex == "" && size > 0 {
		if h := progressHintFrom(ctx); h != nil {
			h.set("хеш")
		}
		var err error
		md5hex, shahex, err = fileDigest(local)
		if err != nil {
			return err
		}
		if h := progressHintFrom(ctx); h != nil {
			h.set("")
		}
		d.saveUploadSession(remote, href, size, md5hex, shahex)
	}
	// Приложение Диска так узнаёт дубликат: один PUT без тела.
	if md5hex != "" && shahex != "" && size > 0 {
		done, err := d.claimStored(remote, md5hex, shahex, size)
		if err != nil {
			return err
		}
		if done {
			d.clearUploadSession(remote)
			if onProgress != nil {
				onProgress(size, size)
			}
			return nil
		}
	}
	if href == "" {
		var err error
		href, err = d.uploadHref(remote)
		if err != nil {
			return err
		}
	}
	d.saveUploadSession(remote, href, size, md5hex, shahex)
	got, herr := d.uploadedOffset(ctx, href, md5hex, shahex, size)
	if errors.Is(herr, errUploadGone) {
		var err error
		href, err = d.uploadHref(remote)
		if err != nil {
			return err
		}
		d.saveUploadSession(remote, href, size, md5hex, shahex)
		got, herr = d.uploadedOffset(ctx, href, md5hex, shahex, size)
	}
	if herr == nil && uploadAlreadyThere(got, size) {
		d.clearUploadSession(remote)
		if onProgress != nil {
			onProgress(size, size)
		}
		return nil
	}
	if herr == nil && got > 0 {
		offset = got
	}
	replaced := false
	freshHref := false
	stalled := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Пустой файл всё равно нужно отправить одним PUT.
		if size > 0 && offset >= size {
			d.clearUploadSession(remote)
			return nil
		}
		if offset > 0 && onProgress != nil {
			onProgress(offset, size)
		}
		putErr := d.putPartial(ctx, href, local, offset, size, md5hex, shahex, onProgress)
		if putErr == nil {
			d.clearUploadSession(remote)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(putErr, errUploadStalled) {
			if err := waitUploadRetry(ctx, progressHintFrom(ctx), onProgress, offset, size); err != nil {
				return err
			}
		}
		// 412 — Content-Range не совпал с уже принятыми байтами. Каждый такой
		// ответ снова спрашивает HEAD: пока смещение растёт, остаёмся на той
		// же ссылке. Новая ссылка — только если смещение не сдвинулось.
		var httpErr *uploadHTTPError
		if errors.As(putErr, &httpErr) && httpErr.code == http.StatusPreconditionFailed {
			next := int64(-1)
			if httpErr.known && httpErr.next != offset {
				next = httpErr.next
			} else {
				if md5hex == "" {
					var err error
					md5hex, shahex, err = fileDigest(local)
					if err != nil {
						return err
					}
					d.saveUploadSession(remote, href, size, md5hex, shahex)
				}
				got, herr := d.uploadedOffset(ctx, href, md5hex, shahex, size)
				if herr == nil && uploadAlreadyThere(got, size) {
					d.clearUploadSession(remote)
					if onProgress != nil {
						onProgress(size, size)
					}
					return nil
				}
				if herr == nil && got > 0 && (size == 0 || got < size) {
					next = got
				}
			}
			if next >= 0 && next != offset && (size == 0 || next < size) {
				offset = next
				continue
			}
			if !freshHref {
				link, next, done, err := d.freshUploadLink(ctx, remote, md5hex, shahex, size, onProgress)
				if err != nil || done {
					return err
				}
				href, offset = link, next
				freshHref = true
				continue
			}
		}
		// 400 на PUT с нуля значит, что ссылка уже приняла байты. Спрашиваем HEAD
		// и шлём остаток, а не закрываем задание.
		if offset == 0 && strings.Contains(putErr.Error(), "http 400") && !replaced {
			got, herr := d.uploadedOffset(ctx, href, md5hex, shahex, size)
			if herr == nil && uploadAlreadyThere(got, size) {
				d.clearUploadSession(remote)
				if onProgress != nil {
					onProgress(size, size)
				}
				return nil
			}
			if herr == nil && got > 0 && (size == 0 || got < size) {
				offset = got
				continue
			}
			if errors.Is(herr, errUploadGone) || got == 0 {
				link, next, done, err := d.freshUploadLink(ctx, remote, md5hex, shahex, size, onProgress)
				if err != nil || done {
					return err
				}
				href, offset = link, next
				replaced = true
				continue
			}
		}
		if !retryableTransfer(putErr) {
			return putErr
		}
		if md5hex == "" {
			var err error
			md5hex, shahex, err = fileDigest(local)
			if err != nil {
				return err
			}
			d.saveUploadSession(remote, href, size, md5hex, shahex)
		}
		headCtx, headCancel := context.WithTimeout(ctx, 30*time.Second)
		got, herr := d.uploadedOffset(headCtx, href, md5hex, shahex, size)
		headCancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if herr == nil && uploadAlreadyThere(got, size) {
			d.clearUploadSession(remote)
			if onProgress != nil {
				onProgress(size, size)
			}
			return nil
		}
		if errors.Is(herr, errUploadGone) {
			link, next, done, err := d.freshUploadLink(ctx, remote, md5hex, shahex, size, onProgress)
			if err != nil || done {
				return err
			}
			href, offset = link, next
			stalled = 0
			continue
		}
		if headCtx.Err() != nil {
			continue
		}
		// Та же ссылка жива. Ноль новых байтов — повтор, а не новая загрузка с нуля.
		// Молчание загрузчика не копится в этот предел: ждём минуту и пробуем снова.
		if herr != nil || got <= offset {
			if errors.Is(putErr, errUploadStalled) {
				continue
			}
			stalled++
			if stalled >= 3 {
				return putErr
			}
			continue
		}
		stalled = 0
		offset = got
	}
}

func (d *DiskClient) resumableDownload(ctx context.Context, remote, dest, part string, onProgress func(int64, int64)) (int64, error) {
	return d.saveDownload(ctx, dest, part, remote, func(ctx context.Context, offset int64) (io.ReadCloser, int, int64, error) {
		return d.openDownload(ctx, remote, offset)
	}, onProgress)
}

// saveDownload дописывает кусок с offset. open заново берёт ссылку на каждый заход:
// оборванная передача продолжается тем же файлом, а не с нуля.
func (d *DiskClient) saveDownload(ctx context.Context, dest, part, label string, open func(context.Context, int64) (io.ReadCloser, int, int64, error), onProgress func(int64, int64)) (int64, error) {
	// Кусок не стирается ни при паузе, ни при отмене: отменённую передачу
	// можно продолжить. part пустой — кусок рядом с итоговым файлом.
	if part == "" {
		part = dest + ".part"
	}
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return 0, err
	}
	info, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		return 0, err
	}
	offset := info.Size()
	if offset > 0 {
		if _, err := tmp.Seek(offset, io.SeekStart); err != nil {
			tmp.Close()
			return 0, err
		}
	}
	defer tmp.Close()
	if offset > 0 && onProgress != nil {
		onProgress(offset, 0)
	}
	var total int64
	stalled := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		body, status, gotTotal, err := open(ctx, offset)
		if err != nil {
			if !retryableTransfer(err) || stalled >= 3 {
				return 0, err
			}
			stalled++
			continue
		}
		if gotTotal > 0 {
			total = gotTotal
		}
		if status == http.StatusOK && offset > 0 {
			if err := tmp.Truncate(0); err != nil {
				body.Close()
				return 0, err
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				body.Close()
				return 0, err
			}
			offset = 0
		}
		src := &progressReader{ctx: ctx, r: body, total: total, lastPct: -1, report: onProgress}
		src.done.Store(offset)
		n, copyErr := io.Copy(tmp, src)
		body.Close()
		offset += n
		if copyErr == nil && (total == 0 || offset >= total) {
			if err := tmp.Close(); err != nil {
				return 0, err
			}
			if err := os.Rename(part, dest); err != nil {
				return 0, err
			}
			return offset, nil
		}
		if err := ctx.Err(); err != nil {
			if copyErr != nil && context.Cause(ctx) != errPaused {
				return 0, copyErr
			}
			return 0, err
		}
		if copyErr != nil && !retryableTransfer(copyErr) {
			return 0, copyErr
		}
		if n > 0 {
			stalled = 0
			continue
		}
		stalled++
		if stalled >= 3 {
			if copyErr != nil {
				return 0, copyErr
			}
			return 0, fmt.Errorf("download %s: interrupted", label)
		}
	}
}

// verifyDownload сверяет скачанный файл с md5 и sha256 из метаданных Диска.
// Если Диск сумму ещё не посчитал, поля пустые и проверка пропускается.
func (d *DiskClient) verifyDownload(remote, local string) error {
	code, b, err := d.api("GET", "/v1/disk/resources", url.Values{
		"path":   {remote},
		"fields": {"md5,sha256,size"},
	}, nil, "")
	if err != nil || code != http.StatusOK {
		return nil
	}
	var meta struct {
		MD5  string `json:"md5"`
		SHA  string `json:"sha256"`
		Size int64  `json:"size"`
	}
	if json.Unmarshal(b, &meta) != nil {
		return nil
	}
	return checkDownloadSums(local, remote, meta.Size, meta.MD5, meta.SHA)
}

// checkDownloadSums сверяет уже лежащий файл. Пустые суммы пропускаются.
// Несовпадение оставляет решение об удалении вызывающему.
func checkDownloadSums(local, label string, size int64, md5hex, shahex string) error {
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	if size > 0 && st.Size() != size {
		return fmt.Errorf("download %s: size %d != %d", label, st.Size(), size)
	}
	if md5hex == "" && shahex == "" {
		return nil
	}
	gotMD5, gotSHA, err := fileDigest(local)
	if err != nil {
		return err
	}
	if md5hex != "" && !strings.EqualFold(gotMD5, md5hex) {
		return fmt.Errorf("download %s: md5 mismatch", label)
	}
	if shahex != "" && !strings.EqualFold(gotSHA, shahex) {
		return fmt.Errorf("download %s: sha256 mismatch", label)
	}
	return nil
}

func (d *DiskClient) openDownload(ctx context.Context, diskPath string, offset int64) (io.ReadCloser, int, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	code, b, err := d.api("GET", "/v1/disk/resources/download", url.Values{"path": {diskPath}}, nil, "")
	if err != nil {
		return nil, 0, 0, err
	}
	if code != 200 {
		return nil, 0, 0, fmt.Errorf("download link %s: http %d: %s", diskPath, code, string(b))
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
		return nil, 0, 0, fmt.Errorf("download link %s: unexpected response", diskPath)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.Href, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Authorization", "OAuth "+d.Token)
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
		return nil, 0, 0, fmt.Errorf("download %s: http %d: %s", diskPath, resp.StatusCode, string(msg))
	}
	total := int64(0)
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndex(cr, "/"); i >= 0 {
			total, _ = strconv.ParseInt(cr[i+1:], 10, 64)
		}
	} else if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	return resp.Body, resp.StatusCode, total, nil
}
