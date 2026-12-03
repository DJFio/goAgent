package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyAllowlist(t *testing.T) {
	next, added, removed, err := applyAllowlist([]string{"git", "find"}, []string{"ffmpeg"}, []string{"find"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(next, ",") != "git,ffmpeg" || strings.Join(added, ",") != "ffmpeg" || strings.Join(removed, ",") != "find" {
		t.Fatalf("next %v added %v removed %v", next, added, removed)
	}
	if _, _, _, err := applyAllowlist([]string{"git"}, []string{"../git"}, nil); err == nil {
		t.Fatal("path accepted")
	}
	if _, _, _, err := applyAllowlist([]string{"git"}, []string{"git"}, []string{"git"}); err == nil {
		t.Fatal("add and remove of the same name accepted")
	}
}

func TestAllowlistProposalWaitsUntilAnswer(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"git", "find"}
	body := []byte(`{"description":"Разрешить ffmpeg для сжатия записи","add":["ffmpeg"],"remove":["find"]}`)
	remote := c.ProposalsDir() + "/allowlist.json"
	f.files[remote] = body
	statePath := agentStatePath(c)
	st := loadState(statePath)

	syncAllowlistProposal(c, dc, st, statePath)
	first, err := os.ReadFile(pendingPath(c))
	if err != nil {
		t.Fatal(err)
	}
	syncAllowlistProposal(c, dc, st, statePath)
	second, err := os.ReadFile(pendingPath(c))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("same proposal was rewritten")
	}
	if c.allowed("ffmpeg") {
		t.Fatal("ffmpeg allowed before confirmation")
	}

	writeHeartbeat(c, dc)
	var hb Heartbeat
	if err := json.Unmarshal(f.files[c.ResultsDir()+"/_status.json"], &hb); err != nil {
		t.Fatal(err)
	}
	if hb.AllowlistPending == nil || hb.AllowlistPending.Description != "Разрешить ffmpeg для сжатия записи" || strings.Join(hb.AllowlistPending.Add, ",") != "ffmpeg" || strings.Join(hb.AllowlistPending.Remove, ",") != "find" {
		t.Fatalf("status %+v", hb.AllowlistPending)
	}

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	raw := []byte("{\n  \"token\": \"t\",\n  \"work_dir\": \"" + c.WorkDir + "\",\n  \"machine_id\": \"mac\",\n  \"allowlist\": [\"git\", \"find\"]\n}\n")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var no bytes.Buffer
	if err := confirmAllowlist(cfgPath, strings.NewReader("нет\n"), &no); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(no.String(), "отклонено") {
		t.Fatalf("output %q", no.String())
	}
	got, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "ffmpeg") {
		t.Fatalf("config changed on no: %s", got)
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending remains after no")
	}

	st = loadState(statePath)
	syncAllowlistProposal(c, dc, st, statePath)
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("declined proposal came back")
	}
}

func TestAllowlistConfirmYes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\n  \"token\": \"t\",\n  \"work_dir\": \"" + work + "\",\n  \"allowlist\": [\"git\"]\n}\n")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: work, Allowlist: []string{"git"}}
	next, added, removed, err := applyAllowlist(c.Allowlist, []string{"ffmpeg"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := savePending(c, allowlistPending{Add: added, Remove: removed, Next: next, Hash: "abc"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := confirmAllowlist(cfgPath, strings.NewReader("да\n"), &out); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.allowed("ffmpeg") || !loaded.allowed("git") {
		t.Fatalf("allowlist %#v", loaded.Allowlist)
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending remains")
	}
	if loadState(agentStatePath(&Config{WorkDir: work})).AllowlistSeen != "abc" {
		t.Fatal("seen hash was not saved")
	}
}

func TestRunningAgentAsksInConsole(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	raw := []byte("{\n  \"token\": \"t\",\n  \"work_dir\": \"" + c.WorkDir + "\",\n  \"machine_id\": \"mac\",\n  \"allowlist\": [\"git\"]\n}\n")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c.Allowlist = []string{"git"}
	c.MachineID = "mac"
	f.files[c.ProposalsDir()+"/allowlist.json"] = []byte(`{"description":"Разрешить ffmpeg для сжатия записи","add":["ffmpeg"]}`)
	var out bytes.Buffer
	ask := &allowlistAsk{path: cfgPath, in: strings.NewReader("1\n"), out: &out}
	if err := pollAsk(c, dc, ask); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1) Разрешить ffmpeg для сжатия записи") || !strings.Contains(out.String(), "2) оставить как есть") || !c.allowed("ffmpeg") {
		t.Fatalf("asked %q allow %v", out.String(), c.Allowlist)
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending remains after the console answer")
	}
}

func TestAllowlistProposeWaitsForPerson(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"git"}
	s := testSupervisor(t, c, dc)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	raw, err := json.MarshalIndent(map[string]any{
		"token": "t", "work_dir": c.WorkDir, "machine_id": "mac", "allowlist": []string{"git"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = cfgPath
	s.reconcile()

	inc := mcpIncoming{Msg: rpcMessage{ID: json.RawMessage(`"1"`)}, Item: Item{Name: "http.json"}}
	body, err := startAllowlistProposal(c, inc, []byte(`{"action":"propose","description":"Разрешить ffmpeg","add":["ffmpeg"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.allowed("ffmpeg") {
		t.Fatal("ffmpeg allowed before confirmation")
	}
	var opened struct {
		Result struct {
			Task mcpTaskState `json:"task"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Result.Task.TaskID != "allowlist-1" || opened.Result.Task.Status != "working" {
		t.Fatalf("task %#v", opened.Result.Task)
	}
	again, err := startAllowlistProposal(c, inc, []byte(`{"action":"propose","add":["ls"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(again), "подтверждение уже ждёт ответа") {
		t.Fatalf("second propose %s", again)
	}

	page, err := http.Get("http://" + s.webAddr + "/api/plugins")
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if !strings.Contains(string(listed), "Разрешить ffmpeg") || !strings.Contains(string(listed), "ffmpeg") {
		t.Fatalf("page list %s", listed)
	}
	no, err := http.Post("http://"+s.webAddr+"/api/allowlist", "application/json", strings.NewReader(`{"action":"reject"}`))
	if err != nil {
		t.Fatal(err)
	}
	noBody, _ := io.ReadAll(no.Body)
	no.Body.Close()
	if no.StatusCode != http.StatusOK || c.allowed("ffmpeg") {
		t.Fatalf("reject %s %s allow %v", no.Status, noBody, c.Allowlist)
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending remains after reject")
	}
	got, err := mcpTaskResult(c, rpcMessage{ID: json.RawMessage(`"r"`), Params: json.RawMessage(`{"taskId":"allowlist-1"}`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "предложение отклонено") {
		t.Fatalf("result %s", got)
	}

	body, err = startAllowlistProposal(c, inc, []byte(`{"action":"propose","description":"Разрешить ffmpeg","add":["ffmpeg"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &opened); err != nil || opened.Result.Task.Status != "working" {
		t.Fatalf("reopen %s %v", body, err)
	}
	yes, err := http.Post("http://"+s.webAddr+"/api/allowlist", "application/json", strings.NewReader(`{"action":"approve"}`))
	if err != nil {
		t.Fatal(err)
	}
	yes.Body.Close()
	if yes.StatusCode != http.StatusOK || !c.allowed("ffmpeg") || !c.allowed("git") {
		t.Fatalf("approve %s allow %v", yes.Status, c.Allowlist)
	}
	saved, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(saved), "ffmpeg") {
		t.Fatalf("config %s %v", saved, err)
	}
	got, err = mcpTaskResult(c, rpcMessage{ID: json.RawMessage(`"r2"`), Params: json.RawMessage(`{"taskId":"allowlist-1"}`)}, false)
	if err != nil || !strings.Contains(string(got), "белый список обновлён") || !strings.Contains(string(got), "ffmpeg") {
		t.Fatalf("approved result %s %v", got, err)
	}
}

func TestAllowlistProposeDoesNotAcceptPathOrNoop(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"git"}
	s := testSupervisor(t, c, dc)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	raw, err := json.MarshalIndent(map[string]any{
		"token": "t", "work_dir": c.WorkDir, "machine_id": "mac", "allowlist": []string{"git"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = cfgPath
	inc := mcpIncoming{Msg: rpcMessage{ID: json.RawMessage(`"9"`)}, Item: Item{Name: "http.json"}}
	bad, err := startAllowlistProposal(c, inc, []byte(`{"action":"propose","add":["../git"]}`))
	if err != nil || !strings.Contains(string(bad), "недопустимое имя") {
		t.Fatalf("path %s %v", bad, err)
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending after a bad name")
	}
	same, err := startAllowlistProposal(c, inc, []byte(`{"action":"propose","add":["git"]}`))
	if err != nil || !strings.Contains(string(same), "список не меняется") {
		t.Fatalf("noop %s %v", same, err)
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending after a noop")
	}
}

func TestAllowlistCancelDropsQuestion(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"git"}
	s := testSupervisor(t, c, dc)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	raw, err := json.MarshalIndent(map[string]any{
		"token": "t", "work_dir": c.WorkDir, "machine_id": "mac", "allowlist": []string{"git"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = cfgPath
	inc := mcpIncoming{Msg: rpcMessage{ID: json.RawMessage(`"3"`)}, Item: Item{Name: "http.json"}}
	if _, err := startAllowlistProposal(c, inc, []byte(`{"action":"propose","add":["ffmpeg"]}`)); err != nil {
		t.Fatal(err)
	}
	out, err := mcpCancelTask(c, rpcMessage{ID: json.RawMessage(`"c"`), Params: json.RawMessage(`{"taskId":"allowlist-3"}`)})
	if err != nil || !strings.Contains(string(out), "cancelled") {
		t.Fatalf("cancel %s %v", out, err)
	}
	if c.allowed("ffmpeg") {
		t.Fatal("cancel changed the allowlist")
	}
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending remains after cancel")
	}
}

func TestMCPAllowlistPendingStaysWithoutDiskFile(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	if err := savePending(c, allowlistPending{Source: "mcp", TaskID: "allowlist-1", Add: []string{"ffmpeg"}, Next: []string{"uname", "ffmpeg"}, Hash: "h"}); err != nil {
		t.Fatal(err)
	}
	st := loadState(agentStatePath(c))
	syncAllowlistProposal(c, dc, st, agentStatePath(c))
	p, err := loadPending(c)
	if err != nil || p.TaskID != "allowlist-1" {
		t.Fatalf("pending lost %+v %v", p, err)
	}
	f.files[c.ProposalsDir()+"/allowlist.json"] = []byte(`{"add":["ls"]}`)
	syncAllowlistProposal(c, dc, st, agentStatePath(c))
	p, err = loadPending(c)
	if err != nil || p.TaskID != "allowlist-1" || strings.Join(p.Add, ",") != "ffmpeg" {
		t.Fatalf("disk proposal replaced mcp %+v %v", p, err)
	}
}

func TestAllowlistProposalWithdrawn(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	if err := savePending(c, allowlistPending{Add: []string{"ffmpeg"}, Next: []string{"ffmpeg"}, Hash: "abc"}); err != nil {
		t.Fatal(err)
	}
	syncAllowlistProposal(c, dc, loadState(agentStatePath(c)), agentStatePath(c))
	if _, err := os.Stat(pendingPath(c)); !os.IsNotExist(err) {
		t.Fatal("pending kept after the disk file disappeared")
	}
}
