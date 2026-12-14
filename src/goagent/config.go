package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Config struct {
	Token           string   `json:"token"`
	OAuthClientID   string   `json:"oauth_client_id,omitempty"`
	APIBase         string   `json:"api_base"`
	BaseFolder      string   `json:"base_folder"`
	MachineID       string   `json:"machine_id"`
	PollIntervalSec int      `json:"poll_interval_sec"`
	WorkDir         string   `json:"work_dir"`
	Allowlist       []string `json:"allowlist"`

	WebAddr string `json:"web_addr,omitempty"`
	MCPAddr string `json:"mcp_addr,omitempty"`

	AutoBackupRepos []string `json:"auto_backup_repos,omitempty"`
	AutoBackupHours int      `json:"auto_backup_hours"`

	// DigestAt — «09:00», раз в сутки. Иначе DigestHours, если больше нуля.
	DigestAt    string   `json:"digest_at,omitempty"`
	DigestHours int      `json:"digest_hours,omitempty"`
	DigestDirs  []string `json:"digest_dirs,omitempty"`

	// RenderWatch включает уведомление, когда рендер кончился.
	// RenderPreset — пресет HandBrake. Вместе с RenderUpload это цепочка:
	// кодирование, затем выгрузка. Без пресета RenderUpload кладёт сырой файл.
	RenderWatch  bool   `json:"render_watch,omitempty"`
	RenderDir    string `json:"render_dir,omitempty"`
	RenderPreset string `json:"render_handbrake_preset,omitempty"`
	RenderUpload string `json:"render_upload_remote,omitempty"`

	// Пустое или меньше 1 — значение по умолчанию: 2, 2 и 128.
	UploadParallel   int `json:"upload_parallel,omitempty"`
	DownloadParallel int `json:"download_parallel,omitempty"`
	MaxChainSteps    int `json:"max_chain_steps,omitempty"`
	// DownloadDir — куда класть публичную ссылку, если в вызове нет local.
	// Пустое поле значит ~/Downloads.
	DownloadDir string `json:"download_dir,omitempty"`

	// ReverseKey — файл закрытого ключа. ReversePort слушает на ReverseHost.
	ReverseKey  string `json:"reverse_key,omitempty"`
	ReverseUser string `json:"reverse_user,omitempty"`
	ReverseHost string `json:"reverse_host,omitempty"`
	ReversePort int    `json:"reverse_port,omitempty"`

	// MCPLog — писать в консоль команду, прошедшую через любой MCP.
	// Нет поля — выключено.
	MCPLog bool `json:"mcp_log,omitempty"`
	// ShellOff убирает инструмент shell. Поля нет — shell включён.
	ShellOff bool `json:"shell_off,omitempty"`
	// MCPLogSkipRender — не писать вызов моста, которым render-watch смотрит очередь.
	MCPLogSkipRender bool `json:"mcp_log_skip_render,omitempty"`
	// Restricted — папки, которые инструменты не открывают и не выгружают.
	// Каталог config рядом с этим файлом закрыт всегда и в список не входит.
	Restricted []string `json:"restricted,omitempty"`
	// FolderAllow — инструменты открывают только AllowDirs.
	// Поля нет или false — открыт весь компьютер, кроме config и Restricted.
	FolderAllow bool     `json:"folder_allow,omitempty"`
	AllowDirs   []string `json:"allow_dirs,omitempty"`

	// TelegramToken — токен бота. Чаты и имена пустые — бот никого не слушает.
	// TelegramNotify: off, all или уровни info, ok, error через запятую.
	TelegramToken  string   `json:"telegram_token,omitempty"`
	TelegramChats  []string `json:"telegram_chats,omitempty"`
	TelegramUsers  []string `json:"telegram_users,omitempty"`
	TelegramNotify string   `json:"telegram_notify,omitempty"`
}

var defaultAllowlist = []string{
	"xcodebuild", "xcrun", "swiftlint", "swift", "git",
	"plutil", "xattr", "ls", "sw_vers", "sysctl", "uname",
	"file", "head", "tail", "wc", "grep", "find", "du", "df",
}

// expandPath разворачивает «~» и «$HOME».
// «~/a» надо резать до «a»: filepath.Join отбрасывает всё слева от абсолютного «/a».
func expandPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	if home := os.Getenv("HOME"); home != "" {
		p = strings.ReplaceAll(p, "$HOME", home)
	}
	return p
}

func sanitizeID(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "machine"
	}
	return out
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{
		APIBase:         "https://cloud-api.yandex.net",
		BaseFolder:      "disk:/agent",
		PollIntervalSec: 30,
		WorkDir:         "~/goagent",
		Allowlist:       append([]string(nil), defaultAllowlist...),
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	c.WorkDir = expandPath(c.WorkDir)
	if c.MachineID == "" {
		h, _ := os.Hostname()
		c.MachineID = sanitizeID(h)
	} else {
		c.MachineID = sanitizeID(c.MachineID)
	}
	if c.PollIntervalSec < 5 {
		c.PollIntervalSec = 5
	}
	if c.AutoBackupHours <= 0 {
		c.AutoBackupHours = 24
	}
	// Пути бэкапа разворачиваем один раз здесь, ими же ключуется state.json.
	for i, repo := range c.AutoBackupRepos {
		c.AutoBackupRepos[i] = expandPath(repo)
	}
	for i, dir := range c.DigestDirs {
		c.DigestDirs[i] = expandPath(dir)
	}
	c.RenderDir = expandPath(c.RenderDir)
	c.ReverseKey = expandPath(c.ReverseKey)
	for i, dir := range c.Restricted {
		c.Restricted[i] = expandPath(dir)
	}
	for i, dir := range c.AllowDirs {
		c.AllowDirs[i] = expandPath(dir)
	}
	return c, nil
}

func configDir(c *Config) string {
	if c == nil || strings.TrimSpace(c.WorkDir) == "" {
		return ""
	}
	return realPath(filepath.Join(c.WorkDir, "config"))
}

func restrictedRoots(c *Config) []string {
	if c == nil {
		return nil
	}
	var roots []string
	if dir := configDir(c); dir != "" {
		roots = append(roots, dir)
	}
	for _, dir := range c.Restricted {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		roots = append(roots, realPath(expandPath(dir)))
	}
	return roots
}

func pathRestricted(c *Config, path string) bool {
	path = strings.TrimSpace(path)
	if c == nil || path == "" {
		return false
	}
	given := filepath.Clean(expandPath(path))
	resolved := realPath(given)
	for _, root := range restrictedRoots(c) {
		if root == "" || root == "/" || root == "." {
			continue
		}
		if pathInside(given, root) || pathInside(resolved, root) {
			return true
		}
	}
	return false
}

func allowRoots(c *Config) []string {
	if c == nil {
		return nil
	}
	var roots []string
	for _, dir := range c.AllowDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		roots = append(roots, realPath(expandPath(dir)))
	}
	return roots
}

func pathInRoots(path string, roots []string) bool {
	for _, root := range roots {
		if root == "" || root == "/" || root == "." {
			continue
		}
		if pathInside(path, root) {
			return true
		}
	}
	return false
}

func pathBlock(c *Config, path string) string {
	path = strings.TrimSpace(path)
	if c == nil || path == "" {
		return ""
	}
	if pathRestricted(c, path) {
		return "path is restricted"
	}
	if !c.FolderAllow {
		return ""
	}
	resolved := realPath(filepath.Clean(expandPath(path)))
	if pathInRoots(resolved, allowRoots(c)) {
		return ""
	}
	return notAllowed(c)
}

func notAllowed(c *Config) string {
	if c == nil || len(c.AllowDirs) == 0 {
		return "path is not allowed"
	}
	return "path is not allowed: " + strings.Join(c.AllowDirs, ", ")
}

func cleanAllowDirs(dirs []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		abs := filepath.Clean(expandPath(dir))
		if abs == "/" || abs == "." {
			return nil, fmt.Errorf("слишком широко: %s", dir)
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, dir)
	}
	return out, nil
}

func cleanRestricted(dirs []string) ([]string, error) {
	home, _ := os.UserHomeDir()
	home = filepath.Clean(home)
	var out []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		abs := filepath.Clean(expandPath(dir))
		if abs == "/" || abs == "." || (home != "" && home != "." && abs == home) {
			return nil, fmt.Errorf("слишком широко: %s", dir)
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, dir)
	}
	return out, nil
}

func saveFolderAccess(path string, dirs *[]string, allow *bool, allowDirs *[]string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if dirs != nil {
		if len(*dirs) == 0 {
			delete(raw, "restricted")
		} else {
			raw["restricted"] = *dirs
		}
	}
	if allow != nil {
		if *allow {
			raw["folder_allow"] = true
		} else {
			delete(raw, "folder_allow")
		}
	}
	if allowDirs != nil {
		if len(*allowDirs) == 0 {
			delete(raw, "allow_dirs")
		} else {
			raw["allow_dirs"] = *allowDirs
		}
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func readFolderAccess(path string) (dirs []string, allow bool, allowDirs []string, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false, nil, err
	}
	var raw struct {
		Dirs      []string `json:"restricted"`
		Allow     bool     `json:"folder_allow"`
		AllowDirs []string `json:"allow_dirs"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, false, nil, err
	}
	dirs, err = cleanRestricted(raw.Dirs)
	if err != nil {
		return nil, false, nil, err
	}
	allowDirs, err = cleanAllowDirs(raw.AllowDirs)
	if err != nil {
		return nil, false, nil, err
	}
	return dirs, raw.Allow, allowDirs, nil
}

func setFolderAccess(c *Config, dirs []string, allow bool, allowDirs []string) {
	if c == nil {
		return
	}
	setRestricted(c, dirs)
	c.FolderAllow = allow
	expanded := make([]string, len(allowDirs))
	for i, dir := range allowDirs {
		expanded[i] = expandPath(dir)
	}
	c.AllowDirs = expanded
}

func saveRestricted(path string, dirs []string) error {
	return saveFolderAccess(path, &dirs, nil, nil)
}

func readRestricted(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Dirs []string `json:"restricted"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	return cleanRestricted(raw.Dirs)
}

func setRestricted(c *Config, dirs []string) {
	if c == nil {
		return
	}
	expanded := make([]string, len(dirs))
	for i, dir := range dirs {
		expanded[i] = expandPath(dir)
	}
	c.Restricted = expanded
}

func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func defaultMachineID() string {
	h, err := os.Hostname()
	if err != nil || strings.TrimSpace(h) == "" {
		return "machine"
	}
	return sanitizeID(h)
}

func readLine(r *bufio.Reader) (string, error) {
	s, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimSpace(s), nil
}

// errSetupManual — токен человек впишет в файл сам. Процесс после инструкции останавливается.
var errSetupManual = errors.New("токен вписывается в config.json")

func webPageURL(webAddr string) string {
	return "http://" + loopbackAddr(webAddr, "127.0.0.1:8755") + "/"
}

// prepareConfig спрашивает machine_id, если файла нет или в нём нет токена.
// true — токен забирают на странице, агент остаётся запущенным.
func prepareConfig(path string) (bool, error) {
	b, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	token, machine, web := "", "", ""
	if exists {
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			return false, err
		}
		token, _ = raw["token"].(string)
		machine, _ = raw["machine_id"].(string)
		web, _ = raw["web_addr"].(string)
		token = strings.TrimSpace(token)
	}
	if exists && token != "" {
		return false, nil
	}
	if !stdinIsTerminal() {
		if !exists {
			return false, fmt.Errorf("нет файла конфигурации %s; запустите агент в терминале или укажите --config", path)
		}
		return false, fmt.Errorf("нет токена Яндекс Диска в %s; запустите агент в терминале", path)
	}
	return askSetup(path, os.Stdin, os.Stdout, exists, strings.TrimSpace(machine), strings.TrimSpace(web))
}

// askSetup сначала спрашивает машину, потом страницу или файл.
func askSetup(path string, in io.Reader, out io.Writer, exists bool, machine, web string) (bool, error) {
	br := bufio.NewReader(in)
	if !exists {
		fmt.Fprintf(out, "Конфиг не найден: %s\n", path)
	} else {
		fmt.Fprintf(out, "В %s нет токена Яндекс Диска.\n", path)
	}
	def := machine
	if def == "" {
		def = defaultMachineID()
	}
	fmt.Fprintf(out, "Идентификатор машины [%s]: ", def)
	id, err := readLine(br)
	if err != nil {
		return false, err
	}
	if id == "" {
		id = def
	}
	page := webPageURL(web) + "#digest"
	fmt.Fprintf(out, "Токен:\n  1 — получить на странице %s\n  2 — вписать в %s\nВыбор [1]: ", page, path)
	choice, err := readLine(br)
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(choice) {
	case "", "1":
		if err := writeSetup(path, id, exists); err != nil {
			return false, err
		}
		return true, nil
	case "2":
		if err := writeSetup(path, id, exists); err != nil {
			return false, err
		}
		fmt.Fprintf(out, "\nПоле \"token\" в %s.\n", path)
		fmt.Fprintf(out, "1. https://oauth.yandex.ru — «Зарегистрировать новое приложение».\n")
		fmt.Fprintf(out, "2. Доступ Яндекс Диска: cloud_api:disk.read и cloud_api:disk.write.\n")
		fmt.Fprintf(out, "3. Платформа «Веб-сервисы». Callback URL фиксирован: https://oauth.yandex.ru/verification_code\n")
		fmt.Fprintf(out, "4. Открыть https://oauth.yandex.ru/authorize?response_type=token&client_id=<ClientID>&redirect_uri=https://oauth.yandex.ru/verification_code\n")
		fmt.Fprintf(out, "5. Токен со страницы Яндекса вставить в поле token и запустить агент снова.\n")
		return false, errSetupManual
	default:
		return false, fmt.Errorf("выбор 1 или 2")
	}
}

func writeSetup(path, id string, exists bool) error {
	if exists {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			return err
		}
		raw["machine_id"] = id
		if _, ok := raw["token"]; !ok {
			raw["token"] = ""
		}
		out, err := json.MarshalIndent(raw, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(path, append(out, '\n'), 0o600)
	}
	c := Config{
		APIBase:         "https://cloud-api.yandex.net",
		BaseFolder:      "disk:/agent",
		MachineID:       id,
		PollIntervalSec: 30,
		WorkDir:         "~/goagent",
		AutoBackupHours: 24,
		Allowlist:       append([]string(nil), defaultAllowlist...),
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func normalizeClock(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	for _, layout := range []string{"15:04", "3:04"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("15:04"), nil
		}
	}
	return "", fmt.Errorf("время в формате ЧЧ:ММ")
}

func cleanDigestDirs(dirs []string) []string {
	var out []string
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		out = append(out, dir)
	}
	return out
}

func readDigestSettings(path string) (string, int, []string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", 0, nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return "", 0, nil, err
	}
	at, _ := raw["digest_at"].(string)
	hours := 0
	switch n := raw["digest_hours"].(type) {
	case float64:
		hours = int(n)
	}
	var dirs []string
	if list, ok := raw["digest_dirs"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok {
				dirs = append(dirs, s)
			}
		}
	}
	return at, hours, cleanDigestDirs(dirs), nil
}

// saveDigestSettings пишет только поля сводки. Токен и остальные ключи остаются.
func saveDigestSettings(path, at string, hours int, dirs []string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if at == "" {
		delete(raw, "digest_at")
	} else {
		raw["digest_at"] = at
	}
	if hours <= 0 {
		delete(raw, "digest_hours")
	} else {
		raw["digest_hours"] = hours
	}
	if len(dirs) == 0 {
		delete(raw, "digest_dirs")
	} else {
		raw["digest_dirs"] = dirs
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

// saveRenderSettings пишет папку, пресет и куда выгружать рендер.
// enable включает наблюдение. Токен и остальные ключи остаются.
func saveRenderSettings(path, dir, preset, remote string, enable bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	putOrDelete(raw, "render_dir", strings.TrimSpace(dir))
	putOrDelete(raw, "render_handbrake_preset", strings.TrimSpace(preset))
	putOrDelete(raw, "render_upload_remote", strings.TrimSpace(remote))
	if enable {
		raw["render_watch"] = true
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func readMCPLog(path string) (bool, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, false, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return false, false, err
	}
	on, _ := raw["mcp_log"].(bool)
	skip, _ := raw["mcp_log_skip_render"].(bool)
	return on, skip, nil
}

func readShellOff(path string) (bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return false, err
	}
	off, _ := raw["shell_off"].(bool)
	return off, nil
}

// saveShellOff пишет только shell_off. Токен и остальные ключи остаются.
// false тоже пишется: отсутствие поля и false оба оставляют shell включённым.
func saveShellOff(path string, off bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	raw["shell_off"] = off
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

// saveMCPLog пишет только mcp_log. Токен и остальные ключи остаются.
func saveMCPLog(path string, on bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	raw["mcp_log"] = on
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

// saveMCPLogSkipRender пишет только mcp_log_skip_render. Остальные ключи остаются.
func saveMCPLogSkipRender(path string, skip bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	raw["mcp_log_skip_render"] = skip
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

// enableMCPLog включает запись и сохраняет это в config.json.
func enableMCPLog(path string, c *Config) error {
	if err := saveMCPLog(path, true); err != nil {
		return err
	}
	if c != nil {
		c.MCPLog = true
	}
	return nil
}

func saveRenderWatch(path string, on bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	raw["render_watch"] = on
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func saveQueueSettings(path string, upload, download, steps int, dir *string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	putIntOrDelete(raw, "upload_parallel", upload)
	putIntOrDelete(raw, "download_parallel", download)
	putIntOrDelete(raw, "max_chain_steps", steps)
	if dir != nil {
		putOrDelete(raw, "download_dir", strings.TrimSpace(*dir))
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func saveDownloadDir(path, dir string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	putOrDelete(raw, "download_dir", strings.TrimSpace(dir))
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func setQueue(c *Config, upload, download, steps int, dir *string) {
	if c == nil {
		return
	}
	c.UploadParallel = upload
	c.DownloadParallel = download
	c.MaxChainSteps = steps
	if dir != nil {
		c.DownloadDir = strings.TrimSpace(*dir)
	}
}

func putIntOrDelete(raw map[string]any, key string, n int) {
	if n < 1 {
		delete(raw, key)
		return
	}
	raw[key] = n
}

func putOrDelete(raw map[string]any, key, value string) {
	if value == "" {
		delete(raw, key)
		return
	}
	raw[key] = value
}

func cleanOAuthToken(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("токен пустой")
	}
	if len(s) > 4096 || strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("токен")
	}
	return s, nil
}

func cleanClientID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if len(s) > 100 || strings.ContainsAny(s, " \t\r\n/?#") {
		return "", fmt.Errorf("идентификатор приложения")
	}
	return s, nil
}

func readYandexSettings(path string) (string, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return "", "", err
	}
	token, _ := raw["token"].(string)
	id, _ := raw["oauth_client_id"].(string)
	return strings.TrimSpace(token), strings.TrimSpace(id), nil
}

// saveYandexSettings пишет только переданные поля. nil не трогает ключ.
func saveYandexSettings(path string, token, clientID *string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if token != nil {
		raw["token"] = *token
	}
	if clientID != nil {
		putOrDelete(raw, "oauth_client_id", *clientID)
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func setYandex(c *Config, dc *DiskClient, token, clientID *string) {
	if c != nil {
		if token != nil {
			c.Token = *token
		}
		if clientID != nil {
			c.OAuthClientID = *clientID
		}
	}
	if dc != nil && token != nil {
		dc.Token = *token
	}
}

func (c *Config) TasksDir() string    { return c.BaseFolder + "/tasks/" + c.MachineID }
func (c *Config) AllTasksDir() string { return c.BaseFolder + "/tasks/_all" }
func (c *Config) ResultsDir() string  { return c.BaseFolder + "/results/" + c.MachineID }
func (c *Config) LogsDir() string     { return c.BaseFolder + "/logs/" + c.MachineID }
