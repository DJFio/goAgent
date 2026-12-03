package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestContextOmitsTokenAndListsThisMachine(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Token = "secret-token-value"
	c.Allowlist = []string{"git", "uname"}
	c.AutoBackupRepos = []string{"/tmp/app"}
	c.AutoBackupHours = 6
	own := "hello-" + runtime.GOOS + "-" + runtime.GOARCH
	foreign := "skip-linux-amd64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		foreign = "skip-darwin-arm64"
	}
	if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", "hello.plugin.json"), []byte(`{"description":"проверка связи"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{own, "gitbackup", "note.sha256", foreign} {
		if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := savePending(c, allowlistPending{
		Description: "Разрешить ffmpeg",
		Add:         []string{"ffmpeg"},
		Next:        []string{"git", "uname", "ffmpeg"},
		Hash:        "abc",
	}); err != nil {
		t.Fatal(err)
	}

	path := c.TasksDir() + "/who.json"
	f.files[path] = []byte(`{"id":"who","description":"  Кто ты  ","action":"context"}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	raw := f.files[c.ResultsDir()+"/who.result.json"]
	if strings.Contains(string(raw), "secret-token-value") {
		t.Fatal("token leaked into context result")
	}
	var res Result
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Description != "Кто ты" || res.Status != "ok" || res.Context == nil {
		t.Fatalf("%+v", res)
	}
	ctx := res.Context
	if ctx.Agent != "goagent" || ctx.Version != version || ctx.MachineID != "mac" || ctx.PollIntervalSec != 30 {
		t.Fatalf("%+v", ctx)
	}
	if strings.Join(ctx.Allowlist, ",") != "git,uname" {
		t.Fatalf("allowlist %v", ctx.Allowlist)
	}
	if ctx.AllowlistPending == nil || ctx.AllowlistPending.Description != "Разрешить ffmpeg" || strings.Join(ctx.AllowlistPending.Add, ",") != "ffmpeg" {
		t.Fatalf("pending %+v", ctx.AllowlistPending)
	}
	if strings.Join(ctx.AutoBackupRepos, ",") != "/tmp/app" || ctx.AutoBackupHours != 6 {
		t.Fatalf("backup %+v %d", ctx.AutoBackupRepos, ctx.AutoBackupHours)
	}
	got := map[string]string{}
	for _, r := range ctx.Routines {
		got[r.Name] = r.Description
	}
	if got["hello"] != "проверка связи" || got["gitbackup"] != "" {
		t.Fatalf("routines %+v", ctx.Routines)
	}
	if _, ok := got["skip"]; ok {
		t.Fatal("foreign platform binary listed as a routine")
	}
	if _, ok := got["note"]; ok {
		t.Fatal("sha256 file listed as a routine")
	}
	var names []string
	for _, a := range ctx.Actions {
		names = append(names, a.Name)
	}
	if strings.Join(names, ",") != "context,shell,routine,file" {
		t.Fatalf("actions %v", names)
	}
	if !strings.Contains(ctx.Reply, "4000") || !strings.Contains(ctx.Reply, "8000") || !strings.Contains(ctx.Reply, "invalid task json") || !strings.Contains(ctx.Reply, "command not in allowlist") || !strings.Contains(ctx.Reply, "agents/") || !strings.Contains(ctx.Reply, "Доступ по порядку: MCP, обратный SSH, файловый MCP через Яндекс Диск, задания") {
		t.Fatalf("reply %s", ctx.Reply)
	}
}
