package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := expandPath("~/Projects/App"); got != filepath.Join(home, "Projects/App") {
		t.Fatalf("tilde: got %q", got)
	}
	if got := expandPath("~"); got != home {
		t.Fatalf("~ : got %q", got)
	}
	if got := expandPath("/tmp/x"); got != "/tmp/x" {
		t.Fatalf("absolute: got %q", got)
	}
}

func TestLoadConfigExpandsPaths(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	raw := []byte("{\n  \"token\": \"t\",\n  \"work_dir\": \"~/goagent-test\",\n  \"machine_id\": \"Mac Book\",\n  \"auto_backup_repos\": [\"~/Projects/App\"]\n}\n")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if c.WorkDir != filepath.Join(home, "goagent-test") {
		t.Fatalf("work_dir %q", c.WorkDir)
	}
	if len(c.AutoBackupRepos) != 1 || c.AutoBackupRepos[0] != filepath.Join(home, "Projects/App") {
		t.Fatalf("repos %#v", c.AutoBackupRepos)
	}
	if c.MachineID != "mac-book" {
		t.Fatalf("machine_id %q", c.MachineID)
	}
}

func TestSetupConfigAsksMachineBeforeWeb(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	var out bytes.Buffer
	web, err := askSetup(path, strings.NewReader("my-mac\n1\n"), &out, false, "", "")
	if err != nil || !web {
		t.Fatalf("web %v %v", web, err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "" || c.MachineID != "my-mac" {
		t.Fatalf("token %q machine %q", c.Token, c.MachineID)
	}
	if c.APIBase != "https://cloud-api.yandex.net" || c.WorkDir != filepath.Join(mustHome(t), "goagent") {
		t.Fatalf("defaults %+v", c)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}
	text := out.String()
	idAt := strings.Index(text, "Идентификатор")
	choiceAt := strings.Index(text, "1 — получить")
	if idAt < 0 || choiceAt < 0 || idAt > choiceAt {
		t.Fatalf("prompts %q", text)
	}
	if !strings.Contains(text, "http://127.0.0.1:8755/#digest") {
		t.Fatalf("setup page %q", text)
	}
}

func TestSetupConfigManualInstructions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.json")
	var out bytes.Buffer
	web, err := askSetup(path, strings.NewReader("\n2\n"), &out, false, "", "")
	if web || !errors.Is(err, errSetupManual) {
		t.Fatalf("manual %v %v", web, err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.MachineID != defaultMachineID() || c.Token != "" {
		t.Fatalf("machine %q token %q", c.MachineID, c.Token)
	}
	text := out.String()
	for _, part := range []string{path, "https://oauth.yandex.ru", "cloud_api:disk.read", "cloud_api:disk.write", "\"token\"", "https://oauth.yandex.ru/verification_code"} {
		if !strings.Contains(text, part) {
			t.Fatalf("instructions missing %q in %q", part, text)
		}
	}
	missing := filepath.Join(t.TempDir(), "no.json")
	if _, err := askSetup(missing, strings.NewReader("my-mac\n9\n"), &bytes.Buffer{}, false, "", ""); err == nil {
		t.Fatal("bad choice accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("config written on bad choice")
	}
}

func TestAskSetupKeepsOtherFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := []byte("{\n  \"extra\": true\n}\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	web, err := askSetup(path, strings.NewReader("box\n1\n"), &bytes.Buffer{}, true, "", "127.0.0.1:9000")
	if err != nil || !web {
		t.Fatal(err)
	}
	text := string(mustRead(t, path))
	if !strings.Contains(text, `"extra": true`) || !strings.Contains(text, `"machine_id": "box"`) || !strings.Contains(text, `"token": ""`) {
		t.Fatalf("config %s", text)
	}
}

func TestPrepareConfigKeepsExistingToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := []byte("{\"token\":\"t\",\"work_dir\":\"" + dir + "\"}\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	web, err := prepareConfig(path)
	if err != nil || web {
		t.Fatalf("web %v %v", web, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Fatalf("config changed: %s", got)
	}
}

func TestPollWithoutTokenDoesNotCallDisk(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), Token: "  "}
	if err := pollAsk(c, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func mustHome(t *testing.T) string {
	t.Helper()
	h, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSanitizeID(t *testing.T) {
	if got := sanitizeID("MacBook-Pro"); got != "macbook-pro" {
		t.Fatalf("got %q", got)
	}
	if got := sanitizeID("..."); got != "machine" {
		t.Fatalf("got %q", got)
	}
}
