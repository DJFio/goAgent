package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// Метаданные API быстрые. Отдельный длинный таймаут — у скачивания плагина
	// и выгрузки bundle: 30 секунд обрывали снимок репозитория.
	apiTimeout      = 30 * time.Second
	transferTimeout = 30 * time.Minute
	maxDownload     = 64 << 20 // задания и плагины; сами bundle уходят потоком через Upload
	listPage        = 200
	// Так представляется установленное приложение Диска. Без этого заголовка
	// PUT с md5 и sha256 отвечает 403: «у приложения недостаточно прав».
	diskUserAgent = `Yandex.Disk {"os":"mac","dtype":"ydisk3","vsn":"3.2.53.3373"}`
)

type DiskClient struct {
	Token   string
	APIBase string
	API     *http.Client
	Files   *http.Client
	// Long без своего предела: срок передачи задаёт контекст запроса.
	// Ноль в timeout_sec значит, что запрос живёт, пока его не остановят.
	Long *http.Client
	// Sessions — каталог, где лежит ссылка незавершённой выгрузки.
	// Без неё новый запуск берёт другую ссылку и начинает файл с нуля.
	Sessions string
}

func NewDiskClient(c *Config) *DiskClient {
	return &DiskClient{
		Token:    c.Token,
		APIBase:  strings.TrimRight(c.APIBase, "/"),
		API:      &http.Client{Timeout: apiTimeout},
		Files:    &http.Client{Timeout: transferTimeout},
		Long:     &http.Client{},
		Sessions: filepath.Join(c.WorkDir, "uploads"),
	}
}

type Item struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	File string `json:"file"`
	Size int64  `json:"size"`
}

type listResp struct {
	Embedded struct {
		Items []Item `json:"items"`
		Total int    `json:"total"`
	} `json:"_embedded"`
}

func (d *DiskClient) api(method, ep string, params url.Values, body io.Reader, ct string) (int, []byte, error) {
	u := d.APIBase + ep
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return 0, nil, err
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	req.Header.Set("Authorization", "OAuth "+d.Token)
	req.Header.Set("User-Agent", diskUserAgent)
	resp, err := d.API.Do(req)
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

func (d *DiskClient) List(path string) ([]Item, error) {
	var all []Item
	offset := 0
	for {
		params := url.Values{
			"path":   {path},
			"limit":  {strconv.Itoa(listPage)},
			"offset": {strconv.Itoa(offset)},
		}
		code, b, err := d.api("GET", "/v1/disk/resources", params, nil, "")
		if err != nil {
			return nil, err
		}
		if code != 200 {
			return nil, fmt.Errorf("list %s: http %d: %s", path, code, string(b))
		}
		var lr listResp
		if err := json.Unmarshal(b, &lr); err != nil {
			return nil, err
		}
		all = append(all, lr.Embedded.Items...)
		if len(lr.Embedded.Items) < listPage {
			break
		}
		offset += len(lr.Embedded.Items)
		// Страховка, если API игнорирует offset и отдаёт одну и ту же страницу.
		if offset > 20000 {
			return nil, fmt.Errorf("list %s: pagination exceeded", path)
		}
	}
	return all, nil
}

func (d *DiskClient) Mkdir(path string) error {
	params := url.Values{"path": {path}}
	code, b, err := d.api("PUT", "/v1/disk/resources", params, nil, "")
	if err != nil {
		return err
	}
	// 201 — каталог создан, 409 — уже был. Для опроса это один и тот же успех.
	if code == 201 || code == 409 {
		return nil
	}
	return fmt.Errorf("mkdir %s: http %d: %s", path, code, string(b))
}

func (d *DiskClient) Publish(path string) (string, error) {
	path, err := normalizeDiskPath(path)
	if err != nil {
		return "", err
	}
	params := url.Values{"path": {path}}
	code, b, err := d.api(http.MethodPut, "/v1/disk/resources/publish", params, nil, "")
	if err != nil {
		return "", err
	}
	if code != http.StatusOK && code != http.StatusConflict {
		return "", fmt.Errorf("publish %s: http %d: %s", path, code, clipBody(b))
	}
	if link := publicURLOf(b); link != "" {
		return link, nil
	}
	code, b, err = d.api(http.MethodGet, "/v1/disk/resources", url.Values{
		"path": {path}, "fields": {"public_url"},
	}, nil, "")
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("publish %s: http %d: %s", path, code, clipBody(b))
	}
	link := publicURLOf(b)
	if link == "" {
		return "", fmt.Errorf("publish %s: no public_url", path)
	}
	return link, nil
}

func publicURLOf(body []byte) string {
	var meta struct {
		PublicURL string `json:"public_url"`
	}
	if json.Unmarshal(body, &meta) != nil {
		return ""
	}
	return strings.TrimSpace(meta.PublicURL)
}

func clipBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

func readLimited(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxDownload+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxDownload {
		return nil, fmt.Errorf("download exceeds %d bytes", maxDownload)
	}
	return b, nil
}

func (d *DiskClient) Download(href string) ([]byte, error) {
	resp, err := d.Files.Get(href)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return nil, fmt.Errorf("download: http %d: %s", resp.StatusCode, string(b))
	}
	return readLimited(resp.Body)
}

func (d *DiskClient) Upload(path string, r io.Reader) error {
	return d.upload(context.Background(), path, r)
}

func (d *DiskClient) upload(ctx context.Context, path string, r io.Reader) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Без «/» родителя нет. Срез path[:LastIndex] при -1 паникует, поэтому проверяем i > 0.
	if i := strings.LastIndex(path, "/"); i > 0 {
		if err := d.Mkdir(path[:i]); err != nil {
			return err
		}
	}
	params := url.Values{"path": {path}, "overwrite": {"true"}}
	code, b, err := d.api("GET", "/v1/disk/resources/upload", params, nil, "")
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("upload link %s: http %d: %s", path, code, string(b))
	}
	var lr struct {
		Href string `json:"href"`
	}
	if err := json.Unmarshal(b, &lr); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "PUT", lr.Href, r)
	if err != nil {
		return err
	}
	resp, err := d.Files.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("upload PUT %s: http %d", path, resp.StatusCode)
	}
	return nil
}

func (d *DiskClient) Delete(path string) error {
	params := url.Values{"path": {path}, "permanently": {"true"}}
	code, b, err := d.api("DELETE", "/v1/disk/resources", params, nil, "")
	if err != nil {
		return err
	}
	if code >= 200 && code <= 299 {
		return nil
	}
	return fmt.Errorf("delete %s: http %d: %s", path, code, string(b))
}
