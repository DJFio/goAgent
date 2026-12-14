package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// Служба telegram живёт в процессе агента: ей нужны публичная ссылка,
// файл из сообщения, рендер и список уведомлений. Чужой чат молча отбрасывается.
// Уведомления уходят только новые: при старте текущий список помечается
// просмотренным и не отправляется.

const telegramMenuText = "<b>Меню</b>\nСсылка Диска и файл из сообщения скачиваются в папку загрузок."

// telegramFileMax — предел getFile у бота. Больше Telegram не отдаёт.
const telegramFileMax = 20 << 20

// telegramSeenMax — сколько id карточек помнить. Больше числа карточек в файле,
// иначе новая выталкивает ещё лежащую, и бот шлёт её снова.
const telegramSeenMax = 200

type telegramSettings struct {
	Token  string
	Chats  []string
	Users  []string
	Notify string
}

type tgAct struct {
	Kind string
	ID   string
	URLs []string
	Path string
}

type tgIn struct {
	ChatID   int64
	Username string
	Text     string
	Data     string
	Private  bool
}

type tgReply struct {
	Text   string
	Markup models.ReplyMarkup
}

type tgSender interface {
	Send(ctx context.Context, chatID int64, text string) error
}

type botSender struct {
	b *bot.Bot
}

func (s botSender) Send(ctx context.Context, chatID int64, text string) error {
	if s.b == nil {
		return fmt.Errorf("telegram bot is not configured")
	}
	_, err := s.b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: chatID, Text: text, ParseMode: models.ParseModeHTML,
	})
	return err
}

type telegramState struct {
	Primed bool              `json:"primed"`
	Seen   []string          `json:"seen,omitempty"`
	Peers  map[string]int64  `json:"peers,omitempty"`
	Pick   map[string]string `json:"pick,omitempty"`
}

type tgProc struct {
	token  string
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	err    string
}

func (p *tgProc) exited() bool {
	if p == nil || p.done == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *tgProc) setErr(msg string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.err = msg
	p.mu.Unlock()
}

func (p *tgProc) getErr() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

var (
	telegramMu      sync.Mutex
	telegramStateMu sync.Mutex
	launchPublicFn  = launchPublic
	runTelegramBot  = defaultRunTelegramBot
)

func telegramSnapshot(c *Config) telegramSettings {
	if c == nil {
		return telegramSettings{Notify: "off"}
	}
	telegramMu.Lock()
	defer telegramMu.Unlock()
	st := telegramSettings{
		Token:  strings.TrimSpace(c.TelegramToken),
		Chats:  append([]string(nil), c.TelegramChats...),
		Users:  normalizeUsers(c.TelegramUsers),
		Notify: c.TelegramNotify,
	}
	if cleaned, err := cleanTelegramNotify(st.Notify); err == nil {
		st.Notify = cleaned
	} else {
		st.Notify = "off"
	}
	if st.Chats == nil {
		st.Chats = []string{}
	}
	return st
}

func setTelegram(c *Config, st telegramSettings) {
	if c == nil {
		return
	}
	telegramMu.Lock()
	defer telegramMu.Unlock()
	c.TelegramToken = st.Token
	c.TelegramChats = append([]string(nil), st.Chats...)
	c.TelegramUsers = append([]string(nil), st.Users...)
	c.TelegramNotify = st.Notify
}

func normalizeUsers(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range in {
		name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func cleanTelegramToken(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if len(s) > 200 || strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("токен бота")
	}
	id, secret, ok := strings.Cut(s, ":")
	if !ok || id == "" || secret == "" {
		return "", fmt.Errorf("токен бота")
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return "", fmt.Errorf("токен бота")
		}
	}
	for _, r := range secret {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return "", fmt.Errorf("токен бота")
		}
	}
	return s, nil
}

func cleanTelegramChats(lines []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		id, err := strconv.ParseInt(line, 10, 64)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("id чата")
		}
		key := strconv.FormatInt(id, 10)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
		if len(out) > 64 {
			return nil, fmt.Errorf("слишком много")
		}
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func cleanTelegramUsers(lines []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "@")
		if line == "" {
			continue
		}
		if len(line) < 5 || len(line) > 32 {
			return nil, fmt.Errorf("имя пользователя")
		}
		for i, r := range line {
			ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_' || (i > 0 && r >= '0' && r <= '9')
			if !ok {
				return nil, fmt.Errorf("имя пользователя")
			}
		}
		key := strings.ToLower(line)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
		if len(out) > 64 {
			return nil, fmt.Errorf("слишком много")
		}
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func cleanTelegramNotify(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "off", "нет", "выкл":
		return "off", nil
	case "all", "все":
		return "all", nil
	}
	want := map[string]bool{}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	}) {
		if part == "" {
			continue
		}
		switch part {
		case "info", "сведения":
			want["info"] = true
		case "ok", "готово":
			want["ok"] = true
		case "error", "ошибка", "ошибки":
			want["error"] = true
		default:
			return "", fmt.Errorf("фильтр уведомлений")
		}
	}
	if len(want) == 0 {
		return "off", nil
	}
	if want["info"] && want["ok"] && want["error"] {
		return "all", nil
	}
	var out []string
	for _, level := range []string{"info", "ok", "error"} {
		if want[level] {
			out = append(out, level)
		}
	}
	return strings.Join(out, ","), nil
}

func cleanTelegramSettings(in telegramSettings) (telegramSettings, error) {
	token, err := cleanTelegramToken(in.Token)
	if err != nil {
		return telegramSettings{}, err
	}
	chats, err := cleanTelegramChats(in.Chats)
	if err != nil {
		return telegramSettings{}, err
	}
	users, err := cleanTelegramUsers(in.Users)
	if err != nil {
		return telegramSettings{}, err
	}
	notify, err := cleanTelegramNotify(in.Notify)
	if err != nil {
		return telegramSettings{}, err
	}
	return telegramSettings{Token: token, Chats: chats, Users: users, Notify: notify}, nil
}

func rawStringList(v any) ([]string, error) {
	if v == nil {
		return []string{}, nil
	}
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("id чата")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch n := item.(type) {
		case string:
			out = append(out, n)
		case float64:
			if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
				return nil, fmt.Errorf("id чата")
			}
			out = append(out, strconv.FormatInt(int64(n), 10))
		default:
			return nil, fmt.Errorf("id чата")
		}
	}
	return out, nil
}

func readTelegramSettings(path string) (telegramSettings, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return telegramSettings{}, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return telegramSettings{}, err
	}
	token, _ := raw["telegram_token"].(string)
	chats, err := rawStringList(raw["telegram_chats"])
	if err != nil {
		return telegramSettings{}, err
	}
	users, err := rawStringList(raw["telegram_users"])
	if err != nil {
		return telegramSettings{}, fmt.Errorf("имя пользователя")
	}
	notify, _ := raw["telegram_notify"].(string)
	return cleanTelegramSettings(telegramSettings{Token: token, Chats: chats, Users: users, Notify: notify})
}

func saveTelegramSettings(path string, st telegramSettings) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	putOrDelete(raw, "telegram_token", st.Token)
	if len(st.Chats) == 0 {
		delete(raw, "telegram_chats")
	} else {
		raw["telegram_chats"] = append([]string(nil), st.Chats...)
	}
	if len(st.Users) == 0 {
		delete(raw, "telegram_users")
	} else {
		raw["telegram_users"] = append([]string(nil), st.Users...)
	}
	if st.Notify == "" || st.Notify == "off" {
		delete(raw, "telegram_notify")
	} else {
		raw["telegram_notify"] = st.Notify
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func telegramUserAllowed(st telegramSettings, username string) bool {
	username = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	if username == "" {
		return false
	}
	for _, name := range st.Users {
		if name == username {
			return true
		}
	}
	return false
}

func telegramAllowed(st telegramSettings, chatID int64, username string) bool {
	if chatID != 0 {
		key := strconv.FormatInt(chatID, 10)
		for _, id := range st.Chats {
			if id == key {
				return true
			}
		}
	}
	return telegramUserAllowed(st, username)
}

func telegramNotifyOn(filter, level string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" || filter == "off" {
		return false
	}
	if level == "" {
		level = "info"
	}
	if filter == "all" {
		return true
	}
	for _, part := range strings.Split(filter, ",") {
		if strings.TrimSpace(part) == level {
			return true
		}
	}
	return false
}

func trimTelegram(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= 4000 {
		return s
	}
	return string(r[:3999]) + "…"
}

func telegramPublicErr(token, msg string) string {
	token = strings.TrimSpace(token)
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "…")
	}
	return oneLine(strings.TrimSpace(msg))
}

func logTelegram(c *Config, err error) {
	if c == nil || err == nil {
		return
	}
	logf(c.WorkDir, "telegram: %s", telegramPublicErr(telegramSnapshot(c).Token, err.Error()))
}

func telegramID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func telegramCommands() []models.BotCommand {
	return []models.BotCommand{
		{Command: "render", Description: "статус рендера"},
		{Command: "stop", Description: "остановить наблюдение"},
		{Command: "transfers", Description: "передачи"},
		{Command: "digest", Description: "сводка"},
		{Command: "start", Description: "меню"},
	}
}

func telegramHideKeyboard() *models.ReplyKeyboardRemove {
	return &models.ReplyKeyboardRemove{RemoveKeyboard: true}
}

func telegramMarkupEmpty(m models.ReplyMarkup) bool {
	if m == nil {
		return true
	}
	v := reflect.ValueOf(m)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
		return v.IsNil()
	default:
		return false
	}
}

func (r tgReply) withKeyboard() tgReply {
	// Nil-указатель внутри интерфейса не равен nil. В форму он уходит как null,
	// и Telegram отвечает «object expected as reply markup».
	if telegramMarkupEmpty(r.Markup) {
		r.Markup = telegramHideKeyboard()
	}
	return r
}

func parseTelegram(c *Config, text string) tgAct {
	raw := strings.TrimSpace(text)
	if raw == "" {
		return tgAct{Kind: "menu"}
	}
	switch raw {
	case "Рендер":
		return tgAct{Kind: "render-status"}
	case "Стоп рендер":
		return tgAct{Kind: "render-stop"}
	case "Передачи", "к списку":
		return tgAct{Kind: "transfers"}
	case "Сводка":
		return tgAct{Kind: "digest"}
	case "пауза":
		return tgAct{Kind: "pause"}
	case "продолжить":
		return tgAct{Kind: "resume"}
	case "стоп":
		return tgAct{Kind: "stop"}
	}
	if id, ok := telegramTransferByLabel(c, raw); ok {
		return tgAct{Kind: "transfer", ID: id}
	}
	fields := strings.Fields(strings.ReplaceAll(raw, "\n", " "))
	head := fields[0]
	if strings.HasPrefix(head, "/") {
		cmd := strings.ToLower(strings.TrimPrefix(head, "/"))
		if i := strings.IndexByte(cmd, '@'); i >= 0 {
			cmd = cmd[:i]
		}
		if len(fields) == 1 {
			switch cmd {
			case "start", "help", "menu":
				return tgAct{Kind: "menu"}
			case "render":
				return tgAct{Kind: "render-status"}
			case "stop":
				return tgAct{Kind: "render-stop"}
			case "transfers":
				return tgAct{Kind: "transfers"}
			case "digest":
				return tgAct{Kind: "digest"}
			}
		}
		return tgAct{Kind: "menu"}
	}
	urls := telegramPublicURLs(raw)
	if len(urls) == 0 {
		return tgAct{Kind: "menu"}
	}
	act := tgAct{Kind: "public", URLs: urls}
	if len(urls) == 1 {
		act.Path = telegramPublicPath(raw, urls[0])
	}
	return act
}

func parseTelegramData(data string) tgAct {
	switch data {
	case "render":
		return tgAct{Kind: "render-status"}
	case "stop":
		return tgAct{Kind: "render-stop"}
	case "transfers":
		return tgAct{Kind: "transfers"}
	case "digest":
		return tgAct{Kind: "digest"}
	}
	op, id, ok := strings.Cut(data, ":")
	if !ok || len(data) > 64 || !telegramID(id) {
		return tgAct{Kind: "menu"}
	}
	switch op {
	case "t":
		return tgAct{Kind: "transfer", ID: id}
	case "p":
		return tgAct{Kind: "pause", ID: id}
	case "r":
		return tgAct{Kind: "resume", ID: id}
	case "s":
		return tgAct{Kind: "stop", ID: id}
	default:
		return tgAct{Kind: "menu"}
	}
}

func trimURLToken(s string) string {
	return strings.Trim(s, "<>()[]\"'`“”«»,.;")
}

func telegramPublicURLs(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, field := range strings.Fields(text) {
		link, err := publicURL(trimURLToken(field))
		if err != nil || seen[link] {
			continue
		}
		seen[link] = true
		out = append(out, link)
	}
	return out
}

func telegramPublicPath(text, link string) string {
	fields := strings.Fields(text)
	for i, field := range fields {
		got, err := publicURL(trimURLToken(field))
		if err != nil || got != link || i+1 >= len(fields) {
			continue
		}
		next := trimURLToken(fields[i+1])
		if _, err := publicURL(next); err == nil {
			return ""
		}
		inner, err := publicInnerPath(next)
		if err != nil || inner == "" {
			return ""
		}
		return inner
	}
	return ""
}

func telegramMessageText(text, caption string) string {
	if strings.TrimSpace(text) != "" {
		return text
	}
	return caption
}

// telegramFile — вложение, которое можно забрать через getFile.
type telegramFile struct {
	ID   string
	Name string
	MIME string
}

func telegramMessageFile(msg *models.Message) (telegramFile, bool) {
	if msg == nil {
		return telegramFile{}, false
	}
	switch {
	case msg.Document != nil && msg.Document.FileID != "":
		return telegramFile{msg.Document.FileID, msg.Document.FileName, msg.Document.MimeType}, true
	case msg.Video != nil && msg.Video.FileID != "":
		return telegramFile{msg.Video.FileID, msg.Video.FileName, msg.Video.MimeType}, true
	case msg.Animation != nil && msg.Animation.FileID != "":
		return telegramFile{msg.Animation.FileID, msg.Animation.FileName, msg.Animation.MimeType}, true
	case msg.Audio != nil && msg.Audio.FileID != "":
		return telegramFile{msg.Audio.FileID, msg.Audio.FileName, msg.Audio.MimeType}, true
	case msg.Voice != nil && msg.Voice.FileID != "":
		return telegramFile{msg.Voice.FileID, "", msg.Voice.MimeType}, true
	case msg.VideoNote != nil && msg.VideoNote.FileID != "":
		return telegramFile{msg.VideoNote.FileID, "", "video/mp4"}, true
	default:
		var best models.PhotoSize
		for _, photo := range msg.Photo {
			if photo.FileID == "" {
				continue
			}
			if best.FileID == "" || photo.FileSize >= best.FileSize {
				best = photo
			}
		}
		if best.FileID == "" {
			return telegramFile{}, false
		}
		return telegramFile{best.FileID, "", "image/jpeg"}, true
	}
}

func telegramWantsMenu(text string) bool {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	if i := strings.IndexByte(cmd, '@'); i >= 0 {
		cmd = cmd[:i]
	}
	switch cmd {
	case "start", "help", "menu":
		return true
	default:
		return false
	}
}

func telegramIncoming(ctx context.Context, c *Config, dc *DiskClient, configPath string, msg *models.Message, fetch func(context.Context, string) (io.ReadCloser, string, error)) []tgReply {
	if c == nil || msg == nil {
		return nil
	}
	in := tgIn{ChatID: msg.Chat.ID, Text: telegramMessageText(msg.Text, msg.Caption), Private: msg.Chat.Type == models.ChatTypePrivate}
	if msg.From != nil {
		in.Username = msg.From.Username
	}
	st := telegramSnapshot(c)
	if !telegramAllowed(st, in.ChatID, in.Username) {
		return nil
	}
	if in.Private && telegramUserAllowed(st, in.Username) {
		rememberTelegramPeer(c, in.Username, in.ChatID)
	}
	var replies []tgReply
	file, hasFile := telegramMessageFile(msg)
	if hasFile {
		replies = append(replies, telegramTakeFile(ctx, c, file, fetch))
	}
	if strings.TrimSpace(in.Text) == "" {
		return replies
	}
	if hasFile {
		act := parseTelegram(c, in.Text)
		if act.Kind == "menu" && !telegramWantsMenu(in.Text) {
			return replies
		}
	}
	reply, ok := answerTelegram(c, dc, configPath, in)
	if !ok {
		return replies
	}
	return append(replies, reply)
}

func telegramFail(c *Config, err error) tgReply {
	msg := "ошибка"
	if err != nil {
		if cleaned := telegramPublicErr(telegramSnapshot(c).Token, err.Error()); cleaned != "" {
			msg = cleaned
		}
	}
	return tgReply{Text: "<b>ошибка</b>\n" + telegramHTML(msg)}.withKeyboard()
}

func telegramTakeFile(ctx context.Context, c *Config, file telegramFile, fetch func(context.Context, string) (io.ReadCloser, string, error)) tgReply {
	dir := downloadDir(c)
	if msg := pathBlock(c, dir); msg != "" {
		return telegramFail(c, fmt.Errorf("%s", msg))
	}
	if fetch == nil {
		return telegramFail(c, fmt.Errorf("telegram file is unavailable"))
	}
	body, remote, err := fetch(ctx, file.ID)
	if err != nil || body == nil {
		if err == nil {
			err = fmt.Errorf("telegram file is unavailable")
		}
		return telegramFail(c, err)
	}
	defer body.Close()
	dest, err := saveTelegramFile(dir, telegramFileName(file.Name, remote, file.MIME), body)
	if err != nil {
		return telegramFail(c, err)
	}
	return tgReply{Text: "<b>файл</b>\n<code>" + telegramHTML(dest) + "</code>"}.withKeyboard()
}

func telegramFileName(preferred, remote, mimeType string) string {
	name := cleanTelegramName(preferred)
	if name == "" {
		name = cleanTelegramName(remote)
	}
	if name == "" {
		name = "file"
	}
	if filepath.Ext(name) == "" {
		if ext := telegramMIMEExt(mimeType); ext != "" {
			name += ext
		}
	}
	return limitTelegramName(name, 200)
}

func cleanTelegramName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	var b strings.Builder
	for _, r := range name {
		if r < 32 || r == '/' || r == '\\' || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimSpace(b.String())
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return ""
	}
	return name
}

func telegramMIMEExt(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	switch mimeType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/heic":
		return ".heic"
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "video/webm":
		return ".webm"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4":
		return ".m4a"
	case "audio/ogg":
		return ".ogg"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "application/pdf":
		return ".pdf"
	case "application/zip":
		return ".zip"
	default:
		return ""
	}
}

func limitTelegramName(name string, max int) string {
	if max < 1 || len(name) <= max {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > 16 || len(ext) >= max {
		ext = ""
	}
	stem := trimTelegramBytes(strings.TrimSuffix(name, ext), max-len(ext))
	if stem == "" {
		stem = "file"
		if len(stem)+len(ext) > max {
			return trimTelegramBytes(name, max)
		}
	}
	return stem + ext
}

func trimTelegramBytes(s string, n int) string {
	if n < 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func saveTelegramFile(dir, name string, r io.Reader) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	part, err := os.CreateTemp(dir, ".tg-*.part")
	if err != nil {
		return "", err
	}
	partName := part.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(partName)
		}
	}()
	n, err := io.Copy(part, io.LimitReader(r, telegramFileMax+1))
	if err != nil {
		part.Close()
		return "", err
	}
	if n > telegramFileMax {
		part.Close()
		return "", fmt.Errorf("telegram file is too big")
	}
	if err := part.Chmod(0o644); err != nil {
		part.Close()
		return "", err
	}
	if err := part.Close(); err != nil {
		return "", err
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		candidate := name
		if i > 1 {
			candidate = stem + "-" + strconv.Itoa(i) + ext
		}
		final := filepath.Join(dir, candidate)
		if err := os.Link(partName, final); err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		ok = true
		_ = os.Remove(partName)
		return final, nil
	}
	return "", fmt.Errorf("имя занято")
}

var telegramFileClient = &http.Client{
	Timeout: 2 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return nil
		}
		if len(via) >= 3 || req.URL.Host != via[0].URL.Host {
			return fmt.Errorf("telegram file redirect")
		}
		return nil
	},
}

func fetchTelegramFile(ctx context.Context, b *bot.Bot, fileID string) (io.ReadCloser, string, error) {
	if b == nil || strings.TrimSpace(fileID) == "" {
		return nil, "", fmt.Errorf("telegram file is unavailable")
	}
	f, err := b.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		return nil, "", err
	}
	if f == nil || strings.TrimSpace(f.FilePath) == "" {
		return nil, "", fmt.Errorf("telegram file path is empty")
	}
	link, err := telegramFileLink(b, f.FilePath)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, "", fmt.Errorf("telegram file is unavailable")
	}
	resp, err := telegramFileClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("telegram file http %d", resp.StatusCode)
	}
	if resp.Body == nil {
		return nil, "", fmt.Errorf("telegram file is unavailable")
	}
	return resp.Body, f.FilePath, nil
}

func telegramFileLink(b *bot.Bot, filePath string) (string, error) {
	filePath = strings.TrimSpace(filePath)
	if b == nil || filePath == "" || strings.HasPrefix(filePath, "/") || strings.Contains(filePath, "\\") {
		return "", fmt.Errorf("telegram file path is invalid")
	}
	var parts []string
	for _, part := range strings.Split(filePath, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "?#") {
			return "", fmt.Errorf("telegram file path is invalid")
		}
		parts = append(parts, url.PathEscape(part))
	}
	return b.FileDownloadLink(&models.File{FilePath: strings.Join(parts, "/")}), nil
}

func answerTelegram(c *Config, dc *DiskClient, configPath string, in tgIn) (tgReply, bool) {
	if c == nil {
		return tgReply{}, false
	}
	st := telegramSnapshot(c)
	if !telegramAllowed(st, in.ChatID, in.Username) {
		return tgReply{}, false
	}
	if in.Private && telegramUserAllowed(st, in.Username) {
		rememberTelegramPeer(c, in.Username, in.ChatID)
	}
	act := parseTelegram(c, in.Text)
	if in.Data != "" {
		act = parseTelegramData(in.Data)
	}
	switch act.Kind {
	case "pause", "resume", "stop":
		if act.ID == "" {
			act.ID = telegramPick(c, in.ChatID)
		}
		if act.ID == "" {
			return telegramTransferListReply(c, "выберите передачу"), true
		}
	}
	switch act.Kind {
	case "menu":
		setTelegramPick(c, in.ChatID, "")
		return tgReply{Text: telegramMenuText}.withKeyboard(), true
	case "render-status":
		setTelegramPick(c, in.ChatID, "")
		return tgReply{Text: trimTelegram(telegramRenderHTML(c))}.withKeyboard(), true
	case "render-stop":
		setTelegramPick(c, in.ChatID, "")
		if err := stopRenderWatch(c, configPath); err != nil {
			return tgReply{Text: "<b>ошибка</b>\n" + telegramHTML(err.Error())}.withKeyboard(), true
		}
		return tgReply{Text: "<b>наблюдение остановлено</b>"}.withKeyboard(), true
	case "transfers":
		setTelegramPick(c, in.ChatID, "")
		return telegramTransferListReply(c, ""), true
	case "transfer":
		setTelegramPick(c, in.ChatID, act.ID)
		return tgReply{Text: trimTelegram(telegramOneTransferHTML(c, act.ID)), Markup: telegramTransferControls(act.ID)}.withKeyboard(), true
	case "digest":
		setTelegramPick(c, in.ChatID, "")
		return tgReply{Text: trimTelegram(telegramDigestHTML(c))}.withKeyboard(), true
	case "pause":
		if pauseChain(act.ID) || pauseTransfer(act.ID) {
			return tgReply{Text: "<b>пауза</b> <code>" + telegramHTML(act.ID) + "</code>", Markup: telegramTransferControls(act.ID)}.withKeyboard(), true
		}
		if _, ok := telegramWaitingUpload(c, act.ID); ok {
			return tgReply{Text: "<b>не идёт</b>\n" + telegramOneTransferHTML(c, act.ID), Markup: telegramTransferControls(act.ID)}.withKeyboard(), true
		}
		setTelegramPick(c, in.ChatID, "")
		return telegramTransferListReply(c, "<b>нет такой передачи</b>"), true
	case "resume":
		if resumeChain(act.ID) || resumeTransfer(act.ID) {
			return tgReply{Text: "<b>продолжить</b> <code>" + telegramHTML(act.ID) + "</code>", Markup: telegramTransferControls(act.ID)}.withKeyboard(), true
		}
		if _, ok := telegramWaitingUpload(c, act.ID); ok {
			return tgReply{Text: "<b>не идёт</b>\n" + telegramOneTransferHTML(c, act.ID), Markup: telegramTransferControls(act.ID)}.withKeyboard(), true
		}
		setTelegramPick(c, in.ChatID, "")
		return telegramTransferListReply(c, "<b>нет такой передачи</b>"), true
	case "stop":
		if cancelChain(act.ID) || stopTransfer(c, act.ID) {
			return tgReply{Text: "<b>остановка</b> <code>" + telegramHTML(act.ID) + "</code>", Markup: telegramTransferControls(act.ID)}.withKeyboard(), true
		}
		if stopTelegramUpload(c, act.ID) {
			setTelegramPick(c, in.ChatID, "")
			return telegramTransferListReply(c, "<b>остановка</b>"), true
		}
		setTelegramPick(c, in.ChatID, "")
		return telegramTransferListReply(c, "<b>нет такой передачи</b>"), true
	case "public":
		setTelegramPick(c, in.ChatID, "")
		return tgReply{Text: trimTelegram(telegramDownload(c, dc, act))}.withKeyboard(), true
	default:
		setTelegramPick(c, in.ChatID, "")
		return tgReply{Text: telegramMenuText}.withKeyboard(), true
	}
}

func telegramTransferListReply(c *Config, head string) tgReply {
	text := trimTelegram(telegramTransfersHTML(c))
	if head != "" {
		text = head + "\n" + text
	}
	return tgReply{Text: text, Markup: telegramTransferListKeyboard(telegramTransferItems(c))}.withKeyboard()
}

func telegramHTML(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func telegramAttr(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

func telegramRenderHTML(c *Config) string {
	dir, preset, remote, _ := renderSnapshot(c)
	var b strings.Builder
	b.WriteString("<b>Рендер</b>\n")
	b.WriteString(telegramHTML(renderResourceText()))
	for _, part := range []string{dir, preset, remote} {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		b.WriteString("\n<code>")
		b.WriteString(telegramHTML(part))
		b.WriteString("</code>")
	}
	return b.String()
}

func telegramDigestHTML(c *Config) string {
	var b strings.Builder
	b.WriteString("<b>Сводка</b>")
	for _, line := range strings.Split(buildDigest(c), "\n") {
		label, rest, ok := strings.Cut(line, ":")
		b.WriteByte('\n')
		if !ok {
			b.WriteString(telegramHTML(line))
			continue
		}
		b.WriteString("<b>")
		b.WriteString(telegramHTML(strings.TrimSpace(label)))
		b.WriteString("</b>: ")
		b.WriteString(telegramHTML(strings.TrimSpace(rest)))
	}
	return b.String()
}

func telegramTransfersHTML(c *Config) string {
	var b strings.Builder
	b.WriteString("<b>Передачи</b>")
	for _, line := range strings.Split(buildTransferStatus(c, time.Time{}), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		status, rest, ok := strings.Cut(line, " ")
		b.WriteByte('\n')
		if !ok {
			b.WriteString(telegramHTML(line))
			continue
		}
		b.WriteString("<b>")
		b.WriteString(telegramHTML(status))
		b.WriteString("</b> ")
		b.WriteString(telegramHTML(rest))
	}
	return b.String()
}

func telegramShort(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func telegramTransferName(v transferView) string {
	name := filepath.Base(v.Local)
	if name == "" || name == "." {
		name = filepath.Base(v.Remote)
	}
	if name == "" || name == "." {
		name = v.ID
	}
	return name
}

func telegramTransferLabel(v transferView, withID bool) string {
	status := strings.TrimSpace(v.Status)
	if status == "" {
		status = "передача"
	}
	label := status + " · " + telegramShort(telegramTransferName(v), 32)
	if withID {
		label += " · " + telegramShort(v.ID, 24)
	}
	return telegramShort(label, 64)
}

func telegramTransferItems(c *Config) []transferView {
	items := listTransfers()
	seen := map[string]bool{}
	for _, v := range items {
		if v.ID != "" {
			seen[v.ID] = true
		}
	}
	if c != nil {
		for _, meta := range listBundles(c) {
			if meta.ID == "" || seen[meta.ID] {
				continue
			}
			seen[meta.ID] = true
			updated, _ := time.Parse(time.RFC3339, meta.Updated)
			items = append(items, transferView{
				ID: meta.ID, Op: meta.Op, Local: meta.Local, Remote: meta.Remote,
				Status: meta.Status, Message: meta.Error, Total: meta.Size, Updated: updated,
			})
		}
		for _, v := range telegramWaitingUploads(c) {
			if v.ID == "" || seen[v.ID] {
				continue
			}
			seen[v.ID] = true
			items = append(items, v)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		ai, aj := taskTerminal(items[i].Status), taskTerminal(items[j].Status)
		if ai != aj {
			return !ai
		}
		return items[i].ID < items[j].ID
	})
	if len(items) > 20 {
		items = items[:20]
	}
	return items
}

func telegramTransferLabels(items []transferView) ([]string, map[string]string) {
	plain := map[string]int{}
	draft := make([]string, len(items))
	for i, v := range items {
		if v.ID == "" {
			continue
		}
		draft[i] = telegramTransferLabel(v, false)
		plain[draft[i]]++
	}
	labels := map[string]string{}
	var order []string
	for i, v := range items {
		if v.ID == "" {
			continue
		}
		label := draft[i]
		if plain[label] > 1 {
			label = telegramTransferLabel(v, true)
		}
		if _, exists := labels[label]; exists {
			label = telegramTransferLabel(v, true)
		}
		labels[label] = v.ID
		order = append(order, label)
	}
	return order, labels
}

func telegramTransferByLabel(c *Config, text string) (string, bool) {
	_, labels := telegramTransferLabels(telegramTransferItems(c))
	id, ok := labels[text]
	return id, ok && id != ""
}

func telegramTransferListKeyboard(items []transferView) *models.InlineKeyboardMarkup {
	order, labels := telegramTransferLabels(items)
	var rows [][]models.InlineKeyboardButton
	for _, label := range order {
		id := labels[label]
		data := "t:" + id
		if len(data) > 64 {
			continue
		}
		rows = append(rows, []models.InlineKeyboardButton{{Text: label, CallbackData: data}})
	}
	if len(rows) == 0 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func telegramTransferControls(id string) *models.InlineKeyboardMarkup {
	if id == "" || len("p:"+id) > 64 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{
			{Text: "пауза", CallbackData: "p:" + id},
			{Text: "продолжить", CallbackData: "r:" + id},
		},
		{
			{Text: "стоп", CallbackData: "s:" + id},
			{Text: "к списку", CallbackData: "transfers"},
		},
	}}
}

func telegramUploadButtonID(filename string) string {
	base := strings.TrimSuffix(filename, ".json")
	if base == filename || len(base) < 8 {
		return ""
	}
	for _, r := range base {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return ""
		}
	}
	if len(base) > 59 {
		base = base[:59]
	}
	return "up." + base
}

func telegramWaitingUploads(c *Config) []transferView {
	if c == nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(c.WorkDir, "uploads"))
	if err != nil {
		return nil
	}
	var out []transferView
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		id := telegramUploadButtonID(e.Name())
		if id == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(c.WorkDir, "uploads", e.Name()))
		if err != nil {
			continue
		}
		var s uploadSession
		if json.Unmarshal(b, &s) != nil || s.Remote == "" {
			continue
		}
		var at time.Time
		if info, err := e.Info(); err == nil {
			at = info.ModTime()
		}
		out = append(out, transferView{
			ID: id, Op: "upload", Remote: s.Remote, Status: "ждёт", Total: s.Size, Updated: at,
		})
	}
	return out
}

func telegramWaitingUpload(c *Config, id string) (transferView, bool) {
	if !strings.HasPrefix(id, "up.") {
		return transferView{}, false
	}
	for _, v := range telegramWaitingUploads(c) {
		if v.ID == id {
			return v, true
		}
	}
	return transferView{}, false
}

func stopTelegramUpload(c *Config, id string) bool {
	if c == nil || !strings.HasPrefix(id, "up.") {
		return false
	}
	prefix := strings.TrimPrefix(id, "up.")
	dir := filepath.Join(c.WorkDir, "uploads")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		return os.Remove(filepath.Join(dir, e.Name())) == nil
	}
	return false
}

func telegramOneTransferHTML(c *Config, id string) string {
	var found *transferView
	for _, v := range telegramTransferItems(c) {
		if v.ID == id {
			item := v
			found = &item
			break
		}
	}
	if found == nil {
		return "<b>нет такой передачи</b>"
	}
	var b strings.Builder
	b.WriteString("<b>")
	b.WriteString(telegramHTML(strings.TrimSpace(found.Status)))
	b.WriteString("</b> ")
	b.WriteString(telegramHTML(telegramTransferName(*found)))
	b.WriteString("\n<code>")
	shown := found.ID
	if strings.HasPrefix(found.ID, "up.") && found.Remote != "" {
		shown = found.Remote
	}
	b.WriteString(telegramHTML(shown))
	b.WriteString("</code>")
	if msg := strings.TrimSpace(found.Message); msg != "" {
		b.WriteByte('\n')
		b.WriteString(telegramHTML(msg))
	}
	return b.String()
}

func telegramDownload(c *Config, dc *DiskClient, act tgAct) string {
	var steps []chainStep
	var lines []string
	for _, link := range act.URLs {
		path := ""
		if len(act.URLs) == 1 {
			path = act.Path
		}
		steps = append(steps, chainStep{Action: "public", URL: link, Path: path})
		lines = append(lines, "<a href=\""+telegramAttr(link)+"\">"+telegramHTML(link)+"</a>")
	}
	id, err := startChain(c, dc, "", "загрузка", steps)
	if err != nil {
		return strings.Join(lines, "\n") + "\n" + telegramHTML(err.Error())
	}
	head := "<b>скачивание</b> <code>" + telegramHTML(id) + "</code>"
	if len(act.URLs) == 1 && act.Path != "" {
		lines = append(lines, "<code>"+telegramHTML(act.Path)+"</code>")
	}
	return head + "\n" + strings.Join(lines, "\n")
}

func telegramNoteText(n storedNote) string {
	head := "сведения"
	switch n.Level {
	case "ok":
		head = "готово"
	case "error":
		head = "ошибка"
	}
	var b strings.Builder
	b.WriteString("<b>")
	b.WriteString(head)
	b.WriteString("</b>")
	if title := strings.TrimSpace(n.Title); title != "" {
		b.WriteByte('\n')
		b.WriteString(telegramHTML(title))
	}
	if text := strings.TrimSpace(n.Text); text != "" {
		b.WriteByte('\n')
		b.WriteString(telegramHTML(text))
	}
	if path := strings.TrimSpace(n.Path); path != "" {
		b.WriteString("\n<code>")
		b.WriteString(telegramHTML(path))
		b.WriteString("</code>")
	}
	return trimTelegram(b.String())
}

func telegramDestinations(st telegramSettings, peers map[string]int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	add := func(id int64) {
		if id == 0 || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, raw := range st.Chats {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err == nil {
			add(id)
		}
	}
	allowed := map[string]bool{}
	for _, name := range st.Users {
		allowed[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))] = true
	}
	names := make([]string, 0, len(peers))
	for name := range peers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if allowed[name] {
			add(peers[name])
		}
	}
	return out
}

func (st *telegramState) has(id string) bool {
	for _, seen := range st.Seen {
		if seen == id {
			return true
		}
	}
	return false
}

func (st *telegramState) mark(id string) {
	if id == "" || st.has(id) {
		return
	}
	st.Seen = append(st.Seen, id)
}

// prune оставляет id, которые ещё лежат в карточках. Чужие id не держат место:
// иначе кольцо забывает живую карточку и следующий опрос шлёт её заново.
func (st *telegramState) prune(notes []storedNote) {
	live := make(map[string]struct{}, len(notes))
	for _, n := range notes {
		if n.ID != "" {
			live[n.ID] = struct{}{}
		}
	}
	var kept []string
	have := make(map[string]struct{}, len(st.Seen))
	for _, id := range st.Seen {
		if _, ok := live[id]; !ok {
			continue
		}
		if _, ok := have[id]; ok {
			continue
		}
		have[id] = struct{}{}
		kept = append(kept, id)
	}
	if len(kept) > telegramSeenMax {
		sort.Strings(kept)
		kept = kept[len(kept)-telegramSeenMax:]
	}
	st.Seen = kept
}

func (st *telegramState) newest() string {
	max := ""
	for _, id := range st.Seen {
		if id > max {
			max = id
		}
	}
	return max
}

func (st *telegramState) prime(notes []storedNote) {
	st.Primed = true
	st.Seen = nil
	for _, n := range notes {
		st.mark(n.ID)
	}
}

func telegramStatePath(c *Config) string {
	if c == nil {
		return ""
	}
	return filepath.Join(c.WorkDir, "state", "telegram.json")
}

func loadTelegramState(c *Config) (telegramState, error) {
	path := telegramStatePath(c)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return telegramState{}, nil
		}
		return telegramState{}, err
	}
	if strings.TrimSpace(string(b)) == "" {
		return telegramState{}, nil
	}
	var st telegramState
	if err := json.Unmarshal(b, &st); err != nil {
		return telegramState{}, err
	}
	return st, nil
}

func saveTelegramState(c *Config, st telegramState) error {
	if c == nil || strings.TrimSpace(c.WorkDir) == "" {
		return fmt.Errorf("no config")
	}
	if len(st.Peers) == 0 {
		st.Peers = nil
	}
	if len(st.Seen) == 0 {
		st.Seen = nil
	}
	if len(st.Pick) == 0 {
		st.Pick = nil
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := telegramStatePath(c)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func updateTelegramState(c *Config, fn func(*telegramState) bool) error {
	if c == nil || strings.TrimSpace(c.WorkDir) == "" {
		return fmt.Errorf("no config")
	}
	telegramStateMu.Lock()
	defer telegramStateMu.Unlock()
	st, err := loadTelegramState(c)
	if err != nil {
		return err
	}
	if !fn(&st) {
		return nil
	}
	return saveTelegramState(c, st)
}

func rememberTelegramPeer(c *Config, username string, chatID int64) {
	if c == nil || strings.TrimSpace(c.WorkDir) == "" || chatID == 0 {
		return
	}
	username = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	if username == "" {
		return
	}
	_ = updateTelegramState(c, func(st *telegramState) bool {
		if st.Peers != nil && st.Peers[username] == chatID {
			return false
		}
		if st.Peers == nil {
			st.Peers = map[string]int64{}
		}
		st.Peers[username] = chatID
		return true
	})
}

func telegramChatKey(chatID int64) string {
	return strconv.FormatInt(chatID, 10)
}

func telegramPick(c *Config, chatID int64) string {
	if c == nil || chatID == 0 || strings.TrimSpace(c.WorkDir) == "" {
		return ""
	}
	telegramStateMu.Lock()
	defer telegramStateMu.Unlock()
	st, err := loadTelegramState(c)
	if err != nil || len(st.Pick) == 0 {
		return ""
	}
	return st.Pick[telegramChatKey(chatID)]
}

func setTelegramPick(c *Config, chatID int64, id string) {
	if c == nil || chatID == 0 || strings.TrimSpace(c.WorkDir) == "" {
		return
	}
	key := telegramChatKey(chatID)
	_ = updateTelegramState(c, func(st *telegramState) bool {
		if id == "" {
			if st.Pick == nil || st.Pick[key] == "" {
				return false
			}
			delete(st.Pick, key)
			return true
		}
		if st.Pick != nil && st.Pick[key] == id {
			return false
		}
		if st.Pick == nil {
			st.Pick = map[string]string{}
		}
		st.Pick[key] = id
		return true
	})
}

func telegramPeers(c *Config) map[string]int64 {
	telegramStateMu.Lock()
	defer telegramStateMu.Unlock()
	st, err := loadTelegramState(c)
	if err != nil || len(st.Peers) == 0 {
		return nil
	}
	out := make(map[string]int64, len(st.Peers))
	for name, id := range st.Peers {
		out[name] = id
	}
	return out
}

func telegramPushNotes(ctx context.Context, send tgSender, c *Config) {
	if c == nil || send == nil || ctx.Err() != nil {
		return
	}
	notes, err := loadNotifications(c)
	if err != nil {
		logTelegram(c, err)
		return
	}
	stg := telegramSnapshot(c)
	var pending []storedNote
	err = updateTelegramState(c, func(st *telegramState) bool {
		if !st.Primed {
			st.prime(notes)
			st.prune(notes)
			return true
		}
		st.prune(notes)
		// Кольцо уже выкинуло карточку старше последней отправленной. Повторять её не нужно.
		newest := st.newest()
		changed := false
		for i := len(notes) - 1; i >= 0; i-- {
			n := notes[i]
			if n.ID == "" || st.has(n.ID) {
				continue
			}
			if newest != "" && n.ID <= newest || !telegramNotifyOn(stg.Notify, n.Level) {
				st.mark(n.ID)
				changed = true
				continue
			}
			pending = append(pending, n)
		}
		return changed
	})
	if err != nil {
		logTelegram(c, err)
		return
	}
	if len(pending) == 0 {
		return
	}
	dests := telegramDestinations(stg, telegramPeers(c))
	if len(dests) == 0 {
		_ = updateTelegramState(c, func(st *telegramState) bool {
			changed := false
			for _, n := range pending {
				if !st.has(n.ID) {
					st.mark(n.ID)
					changed = true
				}
			}
			return changed
		})
		return
	}
	for _, n := range pending {
		if ctx.Err() != nil {
			return
		}
		if err := sendTelegram(ctx, send, dests, telegramNoteText(n)); err != nil {
			logTelegram(c, err)
			return
		}
		_ = updateTelegramState(c, func(st *telegramState) bool {
			if st.has(n.ID) {
				return false
			}
			st.mark(n.ID)
			return true
		})
	}
}

func sendTelegram(ctx context.Context, send tgSender, dests []int64, text string) error {
	text = trimTelegram(text)
	if text == "" {
		return nil
	}
	for _, id := range dests {
		if err := send.Send(ctx, id, text); err != nil {
			return err
		}
	}
	return nil
}

func telegramNotesLoop(ctx context.Context, send tgSender, c *Config) {
	telegramPushNotes(ctx, send, c)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			telegramPushNotes(ctx, send, c)
		}
	}
}

func telegramCallbackChat(q *models.CallbackQuery) (int64, bool) {
	if q == nil {
		return 0, false
	}
	if q.Message.Message != nil {
		msg := q.Message.Message
		return msg.Chat.ID, msg.Chat.Type == models.ChatTypePrivate
	}
	if q.Message.InaccessibleMessage != nil {
		chat := q.Message.InaccessibleMessage.Chat
		return chat.ID, chat.Type == models.ChatTypePrivate
	}
	return 0, false
}

func sendTelegramHTML(ctx context.Context, b *bot.Bot, c *Config, chatID int64, reply tgReply) {
	text := trimTelegram(reply.Text)
	if b == nil || chatID == 0 || text == "" {
		return
	}
	markup := reply.Markup
	if telegramMarkupEmpty(markup) {
		markup = telegramHideKeyboard()
	}
	if _, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: chatID, Text: text, ParseMode: models.ParseModeHTML, ReplyMarkup: markup,
	}); err != nil {
		logTelegram(c, err)
	}
}

func telegramOnUpdate(ctx context.Context, b *bot.Bot, c *Config, dc *DiskClient, configPath string, update *models.Update) {
	if update == nil {
		return
	}
	if update.CallbackQuery != nil {
		q := update.CallbackQuery
		if b != nil {
			_, _ = b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: q.ID})
		}
		chatID, private := telegramCallbackChat(q)
		in := tgIn{ChatID: chatID, Username: q.From.Username, Data: q.Data, Private: private}
		reply, ok := answerTelegram(c, dc, configPath, in)
		if !ok {
			return
		}
		sendTelegramHTML(ctx, b, c, chatID, reply)
		return
	}
	if update.Message == nil {
		return
	}
	msg := update.Message
	replies := telegramIncoming(ctx, c, dc, configPath, msg, func(ctx context.Context, fileID string) (io.ReadCloser, string, error) {
		return fetchTelegramFile(ctx, b, fileID)
	})
	for _, reply := range replies {
		sendTelegramHTML(ctx, b, c, msg.Chat.ID, reply)
	}
}

func defaultRunTelegramBot(ctx context.Context, c *Config, dc *DiskClient, configPath, token string) error {
	b, err := bot.New(token,
		bot.WithDefaultHandler(func(ctx context.Context, b *bot.Bot, update *models.Update) {
			telegramOnUpdate(ctx, b, c, dc, configPath, update)
		}),
		bot.WithErrorsHandler(func(err error) {
			if err == nil || ctx.Err() != nil {
				return
			}
			logTelegram(c, err)
		}),
	)
	if err != nil {
		return err
	}
	if _, err := b.SetMyCommands(ctx, &bot.SetMyCommandsParams{Commands: telegramCommands()}); err != nil && ctx.Err() == nil {
		logTelegram(c, err)
	}
	logf(workDirOf(c), "telegram: started")
	go telegramNotesLoop(ctx, botSender{b}, c)
	b.Start(ctx)
	logf(workDirOf(c), "telegram: stopped")
	return nil
}

func workDirOf(c *Config) string {
	if c == nil {
		return ""
	}
	return c.WorkDir
}

func (s *supervisor) syncTelegram(token string) {
	if s == nil {
		return
	}
	token = strings.TrimSpace(token)
	if token == "" {
		s.stopTelegram()
		return
	}
	if s.tg != nil && s.tg.token == token {
		if !s.tg.exited() || s.tg.getErr() != "" {
			return
		}
	}
	prev := s.tg
	if prev != nil {
		prev.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &tgProc{token: token, cancel: cancel, done: make(chan struct{})}
	s.tg = p
	c, dc, path := s.c, s.dc, s.configPath
	go func() {
		defer close(p.done)
		if prev != nil {
			select {
			case <-prev.done:
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		if ctx.Err() != nil {
			return
		}
		err := runTelegramBot(ctx, c, dc, path, token)
		if err != nil && ctx.Err() == nil {
			msg := telegramPublicErr(token, err.Error())
			p.setErr(msg)
			logf(workDirOf(c), "telegram: %s", msg)
		}
	}()
}

func (s *supervisor) stopTelegram() {
	if s == nil || s.tg == nil {
		return
	}
	s.tg.cancel()
	s.tg = nil
}

func (s *supervisor) telegramCard() (bool, string) {
	if s == nil {
		return false, ""
	}
	s.mu.Lock()
	p := s.tg
	s.mu.Unlock()
	if p == nil {
		return false, ""
	}
	if !p.exited() {
		return true, ""
	}
	return false, p.getErr()
}

func telegramServiceView(c *Config) pluginView {
	on := serviceWanted(c, serviceTelegram)
	token := ""
	if c != nil {
		token = strings.TrimSpace(telegramSnapshot(c).Token)
	}
	running, status := false, ""
	if sup != nil {
		running, status = sup.telegramCard()
	}
	if on && token == "" {
		status = "нет токена"
	} else if on && running && status == "" {
		status = "опрос"
	}
	return pluginView{
		Name: serviceTelegram, Kind: "service", Builtin: true,
		Allowed: pluginAllowed(c, serviceTelegram), Enabled: on,
		Running: running, Status: status,
		Description: "Бот Telegram.",
	}
}

func (s *supervisor) apiTelegram(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		st := telegramSettings{Notify: "off", Chats: []string{}, Users: []string{}}
		if s.configPath != "" {
			got, err := readTelegramSettings(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
			st = got
		} else if s.c != nil {
			st = telegramSnapshot(s.c)
		}
		if st.Chats == nil {
			st.Chats = []string{}
		}
		if st.Users == nil {
			st.Users = []string{}
		}
		if st.Notify == "" {
			st.Notify = "off"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": st.Token, "chats": st.Chats, "users": st.Users, "notify": st.Notify,
		})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Token  string   `json:"token"`
		Chats  []string `json:"chats"`
		Users  []string `json:"users"`
		Notify string   `json:"notify"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeAPIError(w, "bad json")
		return
	}
	st, err := cleanTelegramSettings(telegramSettings{Token: p.Token, Chats: p.Chats, Users: p.Users, Notify: p.Notify})
	if err != nil {
		writeAPIError(w, err.Error())
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveTelegramSettings(s.configPath, st); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	setTelegram(s.c, st)
	s.kick()
	if st.Chats == nil {
		st.Chats = []string{}
	}
	if st.Users == nil {
		st.Users = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token": st.Token, "chats": st.Chats, "users": st.Users, "notify": st.Notify,
	})
}
