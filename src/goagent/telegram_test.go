package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

func TestParseTelegram(t *testing.T) {
	cases := []struct {
		in   string
		kind string
		id   string
		path string
		urls int
	}{
		{"https://disk.yandex.ru/d/abc", "public", "", "", 1},
		{"смотри https://yadi.sk/i/xyz.", "public", "", "", 1},
		{"https://disk.yandex.com/d/abc /clip.mp4", "public", "", "/clip.mp4", 1},
		{"https://disk.yandex.ru/d/a https://disk.yandex.ru/d/b", "public", "", "", 2},
		{"https://disk.yandex.ru/d/abc /../x", "public", "", "", 1},
		{"/render", "render-status", "", "", 0},
		{"/render@GoAgentBot", "render-status", "", "", 0},
		{"Рендер", "render-status", "", "", 0},
		{"/stop", "render-stop", "", "", 0},
		{"Стоп рендер", "render-stop", "", "", 0},
		{"Передачи", "transfers", "", "", 0},
		{"к списку", "transfers", "", "", 0},
		{"пауза", "pause", "", "", 0},
		{"стоп", "stop", "", "", 0},
		{"/digest", "digest", "", "", 0},
		{"Сводка", "digest", "", "", 0},
		{"/start", "menu", "", "", 0},
		{"render status", "menu", "", "", 0},
		{"stop public-12", "menu", "", "", 0},
		{"пауза public-12", "menu", "", "", 0},
		{"просто текст", "menu", "", "", 0},
		{"https://example.com/d/abc", "menu", "", "", 0},
	}
	for _, tc := range cases {
		got := parseTelegram(nil, tc.in)
		if got.Kind != tc.kind || got.ID != tc.id || got.Path != tc.path || len(got.URLs) != tc.urls {
			t.Fatalf("%q -> %+v", tc.in, got)
		}
	}
	if telegramMessageText("", "https://disk.yandex.ru/d/abc") != "https://disk.yandex.ru/d/abc" {
		t.Fatal("caption")
	}
	if telegramMessageText("Рендер", "https://disk.yandex.ru/d/abc") != "Рендер" {
		t.Fatal("text wins")
	}
	if parseTelegramData("p:public-12").Kind != "pause" || parseTelegramData("p:public-12").ID != "public-12" {
		t.Fatal("pause data")
	}
	if parseTelegramData("t:public-12").Kind != "transfer" || parseTelegramData("t:public-12").ID != "public-12" {
		t.Fatal("transfer data")
	}
	if parseTelegramData("s:"+strings.Repeat("a", 70)).Kind != "menu" {
		t.Fatal("long callback")
	}
	if got := telegramHTML(`a<b>&`); got != "a&lt;b&gt;&amp;" {
		t.Fatalf("html %q", got)
	}
	kb := telegramHideKeyboard()
	if kb == nil || !kb.RemoveKeyboard {
		t.Fatal("keyboard stays")
	}
	items := []transferView{{ID: "public-12", Local: "/tmp/clip.mp4", Status: "working", Message: "1%"}}
	if telegramTransferLabel(items[0], false) != "working · clip.mp4" {
		t.Fatalf("label %q", telegramTransferLabel(items[0], false))
	}
	list := telegramTransferListKeyboard(items)
	if list == nil || list.InlineKeyboard[0][0].Text != "working · clip.mp4" || list.InlineKeyboard[0][0].CallbackData != "t:public-12" {
		t.Fatalf("list %+v", list)
	}
	same := []transferView{
		{ID: "public-12", Local: "/tmp/clip.mp4", Status: "working"},
		{ID: "public-13", Local: "/tmp/clip.mp4", Status: "working"},
	}
	order, labels := telegramTransferLabels(same)
	if len(order) != 2 || labels[order[0]] == labels[order[1]] || !strings.Contains(order[0], "public-12") || !strings.Contains(order[1], "public-13") {
		t.Fatalf("duplicates %v %v", order, labels)
	}
	controls := telegramTransferControls("public-12")
	var words []string
	var data []string
	for _, row := range controls.InlineKeyboard {
		for _, button := range row {
			words = append(words, button.Text)
			data = append(data, button.CallbackData)
		}
	}
	if strings.Join(words, " ") != "пауза продолжить стоп к списку" || strings.Join(data, " ") != "p:public-12 r:public-12 s:public-12 transfers" {
		t.Fatalf("controls %v %v", words, data)
	}
	bundleID := "0bundle"
	bundleDir := filepath.Join(t.TempDir(), "downloads", bundleID+".download")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bundleMeta := `{"id":"0bundle","op":"download","local":"/tmp/only-disk.mp4","status":"working"}`
	if err := os.WriteFile(filepath.Join(bundleDir, "meta.json"), []byte(bundleMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	var seenBundle bool
	for _, v := range telegramTransferItems(&Config{WorkDir: filepath.Dir(filepath.Dir(bundleDir))}) {
		if v.ID == bundleID {
			seenBundle = true
		}
	}
	if !seenBundle {
		t.Fatal("bundle missing from transfer buttons")
	}
	waitDir := t.TempDir()
	upDir := filepath.Join(waitDir, "uploads")
	if err := os.MkdirAll(upDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionName := strings.Repeat("ab", 32) + ".json"
	sessionBody := []byte(`{"remote":"disk:/agent/out/clip.mp4","href":"https://uploader.example/x","size":10}`)
	sessionPath := filepath.Join(upDir, sessionName)
	if err := os.WriteFile(sessionPath, sessionBody, 0o600); err != nil {
		t.Fatal(err)
	}
	waitCfg := &Config{WorkDir: waitDir, TelegramChats: []string{"42"}}
	waitReply := telegramTransferListReply(waitCfg, "")
	waitKB, _ := waitReply.Markup.(*models.InlineKeyboardMarkup)
	buttonData := ""
	if waitKB != nil {
		for _, row := range waitKB.InlineKeyboard {
			for _, button := range row {
				if strings.HasPrefix(button.CallbackData, "t:up.") && strings.Contains(button.Text, "clip.mp4") {
					buttonData = button.CallbackData
				}
			}
		}
	}
	if buttonData == "" || len(buttonData) > 64 || parseTelegramData(buttonData).Kind != "transfer" {
		t.Fatalf("waiting upload reply %q button %q", waitReply.Text, buttonData)
	}
	stopped, ok := answerTelegram(waitCfg, nil, "", tgIn{ChatID: 42, Data: "s:" + parseTelegramData(buttonData).ID})
	if !ok || !strings.Contains(stopped.Text, "остановка") {
		t.Fatalf("stop waiting upload %q", stopped.Text)
	}
	if _, err := os.Stat(sessionPath); !os.IsNotExist(err) {
		t.Fatalf("session file %v", err)
	}
	var empty *models.InlineKeyboardMarkup
	reply := (tgReply{Markup: empty}).withKeyboard()
	raw, err := json.Marshal(reply.Markup)
	if err != nil || string(raw) == "null" || !strings.Contains(string(raw), `"remove_keyboard":true`) {
		t.Fatalf("empty transfers markup %s %v", raw, err)
	}
	cmds := telegramCommands()
	if len(cmds) != 5 || cmds[0].Command != "render" || cmds[4].Command != "start" {
		t.Fatalf("commands %+v", cmds)
	}
}

func waitPublicLaunch(t *testing.T, mu *sync.Mutex, links *[]string, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := len(*links)
		mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	got := len(*links)
	mu.Unlock()
	t.Fatalf("public launches %d, want %d", got, n)
}

func TestTelegramAllowAndCommands(t *testing.T) {
	c := &Config{
		WorkDir:        t.TempDir(),
		MachineID:      "mac",
		TelegramChats:  []string{"42", "-100"},
		TelegramUsers:  []string{"Alice"},
		TelegramNotify: "all",
		RenderWatch:    true,
		RenderDir:      "/Volumes/RENDER",
	}
	var mu sync.Mutex
	var links []string
	var paths []string
	prev := launchPublicFn
	launchPublicFn = func(_ *Config, _ *DiskClient, link, path, _ string) (string, error) {
		mu.Lock()
		links = append(links, link)
		paths = append(paths, path)
		n := len(links)
		mu.Unlock()
		id := "public-" + strconv.Itoa(n)
		noteTransfer(id, "download", "", link, "completed", "100%", 1, 1)
		return id, nil
	}
	t.Cleanup(func() { launchPublicFn = prev })

	if _, ok := answerTelegram(c, nil, "", tgIn{ChatID: 7, Username: "bob", Text: "https://disk.yandex.ru/d/abc"}); ok || len(links) != 0 {
		t.Fatal("stranger was served")
	}
	reply, ok := answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "https://disk.yandex.ru/d/abc /clip.mp4"})
	if !ok || !strings.Contains(reply.Text, "скачивание") || !strings.Contains(reply.Text, "chain-") || !strings.Contains(reply.Text, "/clip.mp4") {
		t.Fatalf("download %q", reply.Text)
	}
	waitPublicLaunch(t, &mu, &links, 1)
	mu.Lock()
	gotLink, gotPath := links[0], paths[0]
	mu.Unlock()
	if gotLink != "https://disk.yandex.ru/d/abc" || gotPath != "/clip.mp4" {
		t.Fatalf("launch %s %s", gotLink, gotPath)
	}
	two, ok := answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "https://disk.yandex.ru/d/abc https://disk.yandex.ru/d/two"})
	if !ok || !strings.Contains(two.Text, "chain-") || strings.Count(two.Text, "<b>скачивание</b>") != 1 {
		t.Fatalf("two links %q", two.Text)
	}
	waitPublicLaunch(t, &mu, &links, 3)
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 1, Username: "alice", Text: "/start", Private: true})
	if !ok || !strings.Contains(reply.Text, "Ссылка Диска") {
		t.Fatalf("menu %q", reply.Text)
	}
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "/render"})
	if !ok || !strings.Contains(reply.Text, "<b>Рендер</b>") || !strings.Contains(reply.Text, "/Volumes/RENDER") {
		t.Fatalf("status %q", reply.Text)
	}
	cfg := filepath.Join(c.WorkDir, "config.json")
	if err := os.WriteFile(cfg, []byte("{\"token\":\"disk-token\",\"render_watch\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply, ok = answerTelegram(c, nil, cfg, tgIn{ChatID: -100, Text: "Стоп рендер"})
	if !ok || !strings.Contains(reply.Text, "наблюдение остановлено") || c.RenderWatch {
		t.Fatalf("stop %q watch %v", reply.Text, c.RenderWatch)
	}
	raw := map[string]any{}
	if err := json.Unmarshal(mustRead(t, cfg), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["token"] != "disk-token" || raw["render_watch"] != false {
		t.Fatalf("config %#v", raw)
	}
	c.RenderWatch = true
	reply, ok = answerTelegram(c, nil, cfg, tgIn{ChatID: 42, Data: "s:missing"})
	if !ok || !strings.Contains(reply.Text, "нет такой передачи") || !c.RenderWatch {
		t.Fatalf("missing transfer %q watch %v", reply.Text, c.RenderWatch)
	}
	reply, ok = answerTelegram(c, nil, cfg, tgIn{ChatID: 42, Text: "stop пожалуйста"})
	if !ok || !strings.Contains(reply.Text, "Меню") || !c.RenderWatch {
		t.Fatalf("unknown stop %q watch %v", reply.Text, c.RenderWatch)
	}
	id := "tg-pause-test"
	_, pause := context.WithCancelCause(context.Background())
	filePauses.Store(id, pause)
	noteTransfer(id, "download", "/tmp/a", "disk:/a", "working", "1%", 1, 10)
	t.Cleanup(func() {
		filePauses.Delete(id)
		filePaused.Delete(id)
		transferMu.Lock()
		delete(transfers, id)
		transferMu.Unlock()
	})
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 42, Data: "p:" + id})
	if !ok || !strings.Contains(reply.Text, "<b>пауза</b>") || !strings.Contains(reply.Text, id) {
		t.Fatalf("pause %q", reply.Text)
	}
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "Передачи"})
	list, _ := reply.Markup.(*models.InlineKeyboardMarkup)
	var listed bool
	if list != nil {
		for _, row := range list.InlineKeyboard {
			for _, button := range row {
				if button.CallbackData == "t:"+id {
					listed = true
				}
			}
		}
	}
	if !ok || !strings.Contains(reply.Text, "<b>Передачи</b>") || !listed {
		t.Fatalf("transfers %q %#v", reply.Text, reply.Markup)
	}
	setTelegramPick(c, 42, id)
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "пауза"})
	controls, _ := reply.Markup.(*models.InlineKeyboardMarkup)
	if !ok || !strings.Contains(reply.Text, "<b>пауза</b>") || !strings.Contains(reply.Text, id) || controls == nil || controls.InlineKeyboard[1][1].Text != "к списку" || controls.InlineKeyboard[1][1].CallbackData != "transfers" {
		t.Fatalf("picked pause %q %#v", reply.Text, reply.Markup)
	}
	c.RenderWatch = true
	reply, ok = answerTelegram(c, nil, cfg, tgIn{ChatID: 42, Text: "стоп"})
	if !ok || !strings.Contains(reply.Text, "остановка") || !c.RenderWatch {
		t.Fatalf("picked stop %q watch %v", reply.Text, c.RenderWatch)
	}
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "к списку"})
	if !ok || telegramPick(c, 42) != "" || !strings.Contains(reply.Text, "<b>Передачи</b>") {
		t.Fatalf("back %q pick %q", reply.Text, telegramPick(c, 42))
	}
	reply, ok = answerTelegram(c, nil, cfg, tgIn{ChatID: 42, Text: "стоп"})
	if !ok || !c.RenderWatch || !strings.Contains(reply.Text, "выберите передачу") {
		t.Fatalf("stop without pick %q watch %v", reply.Text, c.RenderWatch)
	}
	reply, ok = answerTelegram(c, nil, "", tgIn{ChatID: 42, Text: "Сводка"})
	if !ok || !strings.Contains(reply.Text, "<b>Сводка</b>") || !strings.Contains(reply.Text, "<b>диск</b>") {
		t.Fatalf("digest %q", reply.Text)
	}
}

func TestTelegramNotesFilter(t *testing.T) {
	c := &Config{
		WorkDir:        t.TempDir(),
		TelegramChats:  []string{"42", "-100"},
		TelegramUsers:  []string{"alice"},
		TelegramNotify: "all",
	}
	if err := appendNotification(c, "старое", "уже было", "error", ""); err != nil {
		t.Fatal(err)
	}
	send := &memSend{}
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatalf("old note sent: %v", send.got)
	}
	if err := appendNotification(c, "сбой", "диск недоступен", "error", "/tmp/a"); err != nil {
		t.Fatal(err)
	}
	if err := appendNotification(c, "сведения", "просто так", "info", ""); err != nil {
		t.Fatal(err)
	}
	c.TelegramNotify = "error"
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 2 {
		t.Fatalf("filter %v", send.got)
	}
	for _, line := range send.got {
		if strings.Contains(line, "просто так") || !strings.Contains(line, "диск недоступен") || !strings.Contains(line, "/tmp/a") {
			t.Fatalf("body %q", line)
		}
	}
	if !strings.HasPrefix(send.got[0], "42\n") || !strings.HasPrefix(send.got[1], "-100\n") {
		t.Fatalf("chats %v", send.got)
	}
	send.got = nil
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatalf("resent %v", send.got)
	}
	c.TelegramNotify = "off"
	if err := appendNotification(c, "тише", "не слать", "error", ""); err != nil {
		t.Fatal(err)
	}
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatalf("off sent %v", send.got)
	}
	c.TelegramNotify = "all"
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatalf("turned on later %v", send.got)
	}
}

func TestTelegramSeenKeepsLiveNotes(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), TelegramChats: []string{"1"}, TelegramNotify: "all"}
	send := &memSend{}
	telegramPushNotes(context.Background(), send, c)
	for i := 0; i < 3; i++ {
		if err := appendNotification(c, "статус", fmt.Sprintf("карточка %d", i), "info", ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 3 {
		t.Fatalf("first send %v", send.got)
	}
	notes, err := loadNotifications(c)
	if err != nil || len(notes) != 3 {
		t.Fatalf("notes %d %v", len(notes), err)
	}
	oldest := notes[len(notes)-1].ID
	var seen []string
	for i := 0; i < telegramSeenMax; i++ {
		seen = append(seen, fmt.Sprintf("19990101-000000.%09d", i))
	}
	for _, n := range notes {
		if n.ID != oldest {
			seen = append(seen, n.ID)
		}
	}
	st, err := loadTelegramState(c)
	if err != nil {
		t.Fatal(err)
	}
	st.Seen = seen
	if err := saveTelegramState(c, st); err != nil {
		t.Fatal(err)
	}
	send.got = nil
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatalf("replayed %v", send.got)
	}
	if err := appendNotification(c, "статус", "новая", "info", ""); err != nil {
		t.Fatal(err)
	}
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 1 || !strings.Contains(send.got[0], "новая") {
		t.Fatalf("new %v", send.got)
	}
	send.got = nil
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatalf("loop %v", send.got)
	}
}

func TestTelegramNoteRetriesAndPeer(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), TelegramChats: []string{"9"}, TelegramNotify: "all"}
	send := &memSend{err: errors.New("network")}
	telegramPushNotes(context.Background(), send, c)
	if err := appendNotification(c, "", "повтор", "ok", ""); err != nil {
		t.Fatal(err)
	}
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 0 {
		t.Fatal("failed send was kept")
	}
	send.err = nil
	telegramPushNotes(context.Background(), send, c)
	if len(send.got) != 1 || !strings.Contains(send.got[0], "готово") || !strings.Contains(send.got[0], "повтор") {
		t.Fatalf("retry %v", send.got)
	}

	peer := &Config{WorkDir: t.TempDir(), TelegramUsers: []string{"alice"}, TelegramNotify: "all"}
	out := &memSend{}
	telegramPushNotes(context.Background(), out, peer)
	reply, ok := answerTelegram(peer, nil, "", tgIn{ChatID: 77, Username: "Alice", Text: "/start", Private: true})
	if !ok || !strings.Contains(reply.Text, "Меню") {
		t.Fatalf("peer menu %q", reply.Text)
	}
	if err := appendNotification(peer, "", "личное", "info", ""); err != nil {
		t.Fatal(err)
	}
	telegramPushNotes(context.Background(), out, peer)
	if len(out.got) != 1 || !strings.HasPrefix(out.got[0], "77\n") || !strings.Contains(out.got[0], "личное") {
		t.Fatalf("peer note %v", out.got)
	}
}

func TestTelegramSettingsAPI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{\"token\":\"disk-token\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: dir, MachineID: "mac", Token: "disk-token"}
	s := testSupervisor(t, c, nil)
	s.configPath = path
	body := `{"token":"123456:ABC_def","chats":["42","42","-100"],"users":["@Alice","alice"],"notify":"ok, error"}`
	rr := httptest.NewRecorder()
	s.webMux().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/telegram", strings.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatal(rr.Body.String())
	}
	raw := map[string]any{}
	if err := json.Unmarshal(mustRead(t, path), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["token"] != "disk-token" || raw["telegram_token"] != "123456:ABC_def" || raw["telegram_notify"] != "ok,error" {
		t.Fatalf("saved %#v", raw)
	}
	chats, _ := raw["telegram_chats"].([]any)
	users, _ := raw["telegram_users"].([]any)
	if len(chats) != 2 || chats[0] != "42" || chats[1] != "-100" || len(users) != 1 || users[0] != "alice" {
		t.Fatalf("lists %#v", raw)
	}
	rr = httptest.NewRecorder()
	s.webMux().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/telegram", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"notify":"ok,error"`) {
		t.Fatal(rr.Body.String())
	}
	rr = httptest.NewRecorder()
	s.webMux().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/telegram", strings.NewReader(`{"token":"nope","chats":[],"users":[],"notify":"off"}`)))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "токен бота") {
		t.Fatal(rr.Body.String())
	}
	if err := json.Unmarshal(mustRead(t, path), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["telegram_token"] != "123456:ABC_def" || raw["token"] != "disk-token" {
		t.Fatalf("bad post changed config %#v", raw)
	}
	page := httptest.NewRecorder()
	s.webMux().ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/", nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `id="tg-form"`) || !strings.Contains(page.Body.String(), "/api/telegram") {
		t.Fatal("page has no telegram form")
	}
	if telegramPublicErr("123456:ABC", "getMe https://api.telegram.org/bot123456:ABC/getMe") != "getMe https://api.telegram.org/bot…/getMe" {
		t.Fatalf("redact %q", telegramPublicErr("123456:ABC", "getMe https://api.telegram.org/bot123456:ABC/getMe"))
	}
}

func TestTelegramService(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), MachineID: "mac"}
	found := false
	for _, p := range describePlugins(c) {
		if p.Name != serviceTelegram {
			continue
		}
		found = true
		if p.Enabled || p.Running || !p.Builtin {
			t.Fatalf("default %+v", p)
		}
	}
	if !found {
		t.Fatal("service missing")
	}

	s := testSupervisor(t, c, nil)
	if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[serviceTelegram] = true }); err != nil {
		t.Fatal(err)
	}
	s.reconcile()
	view := telegramView(t, c)
	if !view.Enabled || view.Running || view.Status != "нет токена" {
		t.Fatalf("no token %+v", view)
	}

	var mu sync.Mutex
	calls := 0
	prev := runTelegramBot
	runTelegramBot = func(ctx context.Context, _ *Config, _ *DiskClient, _, token string) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return errors.New("getMe https://api.telegram.org/bot" + token + "/getMe")
		}
		<-ctx.Done()
		return nil
	}
	t.Cleanup(func() { runTelegramBot = prev })

	setTelegram(c, telegramSettings{Token: "123456:ABC", Notify: "off"})
	s.reconcile()
	waitTelegram(t, s, func(running bool, status string) bool {
		return !running && strings.Contains(status, "…") && !strings.Contains(status, "123456:ABC")
	})
	mu.Lock()
	once := calls
	mu.Unlock()
	if once != 1 {
		t.Fatalf("calls %d", once)
	}
	s.reconcile()
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	again := calls
	mu.Unlock()
	if again != 1 {
		t.Fatalf("retried %d", again)
	}

	if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[serviceTelegram] = false }); err != nil {
		t.Fatal(err)
	}
	s.reconcile()
	if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[serviceTelegram] = true }); err != nil {
		t.Fatal(err)
	}
	s.reconcile()
	waitTelegram(t, s, func(running bool, _ string) bool { return running })
	if !s.running(serviceTelegram) {
		t.Fatal("not running")
	}
	setTelegram(c, telegramSettings{Token: "654321:XYZ", Notify: "off"})
	s.reconcile()
	waitTelegram(t, s, func(running bool, _ string) bool { return running && s.tg != nil && s.tg.token == "654321:XYZ" })
	if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[serviceTelegram] = false }); err != nil {
		t.Fatal(err)
	}
	s.reconcile()
	if s.running(serviceTelegram) {
		t.Fatal("still running")
	}
}

func telegramView(t *testing.T, c *Config) pluginView {
	t.Helper()
	for _, p := range describePlugins(c) {
		if p.Name == serviceTelegram {
			return p
		}
	}
	t.Fatal("no telegram service")
	return pluginView{}
}

func waitTelegram(t *testing.T, s *supervisor, ok func(bool, string) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var running bool
	var status string
	for time.Now().Before(deadline) {
		running, status = s.telegramCard()
		if ok(running, status) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout running %v status %q", running, status)
}

type memSend struct {
	mu  sync.Mutex
	got []string
	err error
}

func TestTelegramMessageFile(t *testing.T) {
	dir := t.TempDir()
	down := filepath.Join(dir, "in")
	c := &Config{WorkDir: dir, DownloadDir: down, TelegramChats: []string{"42"}, TelegramToken: "123456:SECRET"}
	ctx := context.Background()

	var fetched []string
	fetch := func(body, remote string) func(context.Context, string) (io.ReadCloser, string, error) {
		return func(_ context.Context, id string) (io.ReadCloser, string, error) {
			fetched = append(fetched, id)
			return io.NopCloser(strings.NewReader(body)), remote, nil
		}
	}

	stranger := &models.Message{
		Chat:     models.Chat{ID: 7, Type: models.ChatTypePrivate},
		Document: &models.Document{FileID: "secret", FileName: "clip.mp4"},
		From:     &models.User{Username: "bob"},
	}
	if replies := telegramIncoming(ctx, c, nil, "", stranger, fetch("nope", "")); len(replies) != 0 || len(fetched) != 0 {
		t.Fatalf("stranger replies %d fetches %v", len(replies), fetched)
	}
	if _, err := os.Stat(down); !os.IsNotExist(err) {
		t.Fatal("stranger wrote a file")
	}

	msg := &models.Message{
		Chat:     models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Document: &models.Document{FileID: "doc", FileName: `..\..\clip.mp4`},
		From:     &models.User{Username: "alice"},
	}
	replies := telegramIncoming(ctx, c, nil, "", msg, fetch("hello", "documents/ignored.bin"))
	if len(replies) != 1 || !strings.Contains(replies[0].Text, "<b>файл</b>") || strings.Contains(replies[0].Text, "Меню") {
		t.Fatalf("file reply %+v", replies)
	}
	got := filepath.Join(down, "clip.mp4")
	if !strings.Contains(replies[0].Text, got) {
		t.Fatalf("path %q", replies[0].Text)
	}
	b, err := os.ReadFile(got)
	if err != nil || string(b) != "hello" {
		t.Fatalf("body %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "clip.mp4")); !os.IsNotExist(err) {
		t.Fatal("file escaped the downloads folder")
	}
	parent, _ := os.ReadDir(down)
	for _, e := range parent {
		if strings.HasPrefix(e.Name(), ".tg-") || strings.HasSuffix(e.Name(), ".part") {
			t.Fatalf("leftover %s", e.Name())
		}
	}

	again := telegramIncoming(ctx, c, nil, "", msg, fetch("second", ""))
	second := filepath.Join(down, "clip-2.mp4")
	if len(again) != 1 || !strings.Contains(again[0].Text, second) {
		t.Fatalf("second %q", again)
	}
	first, err := os.ReadFile(got)
	if err != nil || string(first) != "hello" {
		t.Fatal("first file was overwritten")
	}

	caption := &models.Message{
		Chat:     models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Caption:  "смотри договор",
		Document: &models.Document{FileID: "note", FileName: "note.pdf"},
	}
	capReplies := telegramIncoming(ctx, c, nil, "", caption, fetch("pdf", ""))
	if len(capReplies) != 1 || strings.Contains(capReplies[0].Text, "Меню") || !strings.Contains(capReplies[0].Text, "note.pdf") {
		t.Fatalf("caption %+v", capReplies)
	}

	menu := &models.Message{
		Chat:     models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Caption:  "/start",
		Document: &models.Document{FileID: "with-menu", FileName: "a.txt"},
	}
	menuReplies := telegramIncoming(ctx, c, nil, "", menu, fetch("a", ""))
	if len(menuReplies) != 2 || !strings.Contains(menuReplies[0].Text, "a.txt") || !strings.Contains(menuReplies[1].Text, "Ссылка Диска") {
		t.Fatalf("menu with file %+v", menuReplies)
	}

	var mu sync.Mutex
	var links []string
	prev := launchPublicFn
	launchPublicFn = func(_ *Config, _ *DiskClient, link, _, _ string) (string, error) {
		mu.Lock()
		links = append(links, link)
		mu.Unlock()
		noteTransfer("public-1", "download", "", link, "completed", "100%", 1, 1)
		return "public-1", nil
	}
	t.Cleanup(func() { launchPublicFn = prev })
	linked := &models.Message{
		Chat:     models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Caption:  "https://disk.yandex.ru/d/abc",
		Document: &models.Document{FileID: "with-link", FileName: "b.txt"},
	}
	linkReplies := telegramIncoming(ctx, c, nil, "", linked, fetch("b", ""))
	if len(linkReplies) != 2 || !strings.Contains(linkReplies[0].Text, "b.txt") || !strings.Contains(linkReplies[1].Text, "скачивание") {
		t.Fatalf("link %+v", linkReplies)
	}
	waitPublicLaunch(t, &mu, &links, 1)

	render := &models.Message{
		Chat:    models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Caption: "/render",
		Video:   &models.Video{FileID: "vid", FileName: "clip.mov"},
	}
	renderReplies := telegramIncoming(ctx, c, nil, "", render, fetch("mov", ""))
	if len(renderReplies) != 2 || !strings.Contains(renderReplies[0].Text, "clip.mov") || !strings.Contains(renderReplies[1].Text, "<b>Рендер</b>") {
		t.Fatalf("render %+v", renderReplies)
	}

	var photoID string
	photo := &models.Message{
		Chat: models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Photo: []models.PhotoSize{
			{FileID: "small", FileSize: 10},
			{FileID: "large", FileSize: 90},
		},
	}
	photoReplies := telegramIncoming(ctx, c, nil, "", photo, func(_ context.Context, id string) (io.ReadCloser, string, error) {
		photoID = id
		return io.NopCloser(strings.NewReader("jpg")), "photos/file_1.jpg", nil
	})
	photoPath := filepath.Join(down, "file_1.jpg")
	if photoID != "large" || len(photoReplies) != 1 || !strings.Contains(photoReplies[0].Text, photoPath) {
		t.Fatalf("photo id %q %+v", photoID, photoReplies)
	}

	voice := &models.Message{
		Chat:  models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Voice: &models.Voice{FileID: "voice", MimeType: "audio/ogg"},
	}
	voiceReplies := telegramIncoming(ctx, c, nil, "", voice, func(_ context.Context, id string) (io.ReadCloser, string, error) {
		if id != "voice" {
			t.Fatalf("voice id %s", id)
		}
		return io.NopCloser(strings.NewReader("ogg")), "voice/file_2.ogg", nil
	})
	if len(voiceReplies) != 1 || !strings.Contains(voiceReplies[0].Text, filepath.Join(down, "file_2.ogg")) {
		t.Fatalf("voice %+v", voiceReplies)
	}

	sticker := &models.Message{
		Chat:    models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Sticker: &models.Sticker{FileID: "st"},
	}
	before := len(fetched)
	if replies := telegramIncoming(ctx, c, nil, "", sticker, fetch("sticker", "")); len(replies) != 0 || len(fetched) != before {
		t.Fatalf("sticker %+v fetches %d", replies, len(fetched)-before)
	}

	plain := &models.Message{Chat: models.Chat{ID: 42, Type: models.ChatTypePrivate}, Text: "/start"}
	plainReplies := telegramIncoming(ctx, c, nil, "", plain, nil)
	if len(plainReplies) != 1 || !strings.Contains(plainReplies[0].Text, "Ссылка Диска") {
		t.Fatalf("plain %+v", plainReplies)
	}

	blocked := &Config{WorkDir: dir, DownloadDir: filepath.Join(dir, "config"), TelegramChats: []string{"42"}}
	var blockedFetches int
	blockedReplies := telegramIncoming(ctx, blocked, nil, "", msg, func(context.Context, string) (io.ReadCloser, string, error) {
		blockedFetches++
		return io.NopCloser(strings.NewReader("x")), "", nil
	})
	if blockedFetches != 0 || len(blockedReplies) != 1 || !strings.Contains(blockedReplies[0].Text, "path is restricted") {
		t.Fatalf("restricted fetches %d %+v", blockedFetches, blockedReplies)
	}

	closed := &Config{
		WorkDir: dir, DownloadDir: filepath.Join(dir, "no"), FolderAllow: true,
		AllowDirs: []string{filepath.Join(dir, "ok")}, TelegramChats: []string{"42"},
	}
	closedReplies := telegramIncoming(ctx, closed, nil, "", msg, func(context.Context, string) (io.ReadCloser, string, error) {
		t.Fatal("closed folder fetched")
		return nil, "", nil
	})
	if len(closedReplies) != 1 || !strings.Contains(closedReplies[0].Text, "path is not allowed") {
		t.Fatalf("allow %+v", closedReplies)
	}

	leaky := telegramIncoming(ctx, c, nil, "", msg, func(context.Context, string) (io.ReadCloser, string, error) {
		return nil, "", fmt.Errorf("get https://api.telegram.org/file/bot%s/x", c.TelegramToken)
	})
	if len(leaky) != 1 || strings.Contains(leaky[0].Text, "SECRET") || !strings.Contains(leaky[0].Text, "…") {
		t.Fatalf("token leak %+v", leaky)
	}

	bigDir := filepath.Join(dir, "big")
	_, err = saveTelegramFile(bigDir, "big.bin", &countReader{n: telegramFileMax + 1})
	if err == nil || !strings.Contains(err.Error(), "too big") {
		t.Fatal(err)
	}
	left, err := os.ReadDir(bigDir)
	if err != nil || len(left) != 0 {
		t.Fatalf("big leftover %v %v", left, err)
	}

	token := "123456:SECRET"
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		switch {
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true,"result":{"file_id":"fid","file_path":"documents/from api.mp4"}}`)
		case strings.Contains(r.URL.Path, "/file/bot"):
			if !strings.Contains(r.URL.EscapedPath(), "/documents/from%20api.mp4") {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("api-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tb, err := bot.New(token, bot.WithSkipGetMe(), bot.WithServerURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	apiReplies := telegramIncoming(ctx, c, nil, "", &models.Message{
		Chat:     models.Chat{ID: 42, Type: models.ChatTypePrivate},
		Document: &models.Document{FileID: "fid", FileName: "from api.mp4"},
	}, func(ctx context.Context, id string) (io.ReadCloser, string, error) {
		return fetchTelegramFile(ctx, tb, id)
	})
	apiPath := filepath.Join(down, "from api.mp4")
	body, err := os.ReadFile(apiPath)
	if err != nil || string(body) != "api-bytes" || len(apiReplies) != 1 || !strings.Contains(apiReplies[0].Text, apiPath) {
		t.Fatalf("api %q %v %+v path %s", body, err, apiReplies, gotPath)
	}
	if _, err := telegramFileLink(tb, "../etc/passwd"); err == nil {
		t.Fatal("escaped file path")
	}
	if _, _, err := fetchTelegramFile(ctx, tb, ""); err == nil {
		t.Fatal("empty file id")
	}
}

type countReader struct{ n int64 }

func (c *countReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	for i := range p {
		p[i] = 'x'
	}
	c.n -= int64(len(p))
	return len(p), nil
}

func (m *memSend) Send(_ context.Context, chatID int64, text string) error {
	if m.err != nil {
		return m.err
	}
	m.mu.Lock()
	m.got = append(m.got, fmt.Sprintf("%d\n%s", chatID, text))
	m.mu.Unlock()
	return nil
}
