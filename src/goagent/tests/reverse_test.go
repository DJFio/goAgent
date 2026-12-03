package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeTunnelKey(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, []byte("test-key\n"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func useHeldSSH(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	pidPath := filepath.Join(dir, "pids")
	script := filepath.Join(dir, "ssh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$$\" >> " + strconv.Quote(pidPath) + "\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(argsPath) + "\nsleep 60\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := lookupReverse
	lookupReverse = func() (reverseBin, error) {
		return reverseBin{Path: script, Auto: false}, nil
	}
	t.Cleanup(func() { lookupReverse = prev })
	return argsPath, pidPath
}

func useFakeSSH(t *testing.T, auto bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	pidPath := filepath.Join(dir, "pids")
	script := filepath.Join(dir, "ssh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$$\" >> " + strconv.Quote(pidPath) + "\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(argsPath) + "\nexec sleep 60\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := lookupReverse
	lookupReverse = func() (reverseBin, error) {
		return reverseBin{Path: script, Auto: auto}, nil
	}
	t.Cleanup(func() { lookupReverse = prev })
	return argsPath, pidPath
}

func TestReverseArgsKeepLocalMCP(t *testing.T) {
	args := reverseArgs("/usr/bin/ssh", false, "/keys/id_ed25519", "tunnel", "vps.example", 22022, 8756, "/state/known")
	line := strings.Join(args, " ")
	if !strings.Contains(line, "-N") || !strings.Contains(line, "-R 22022:127.0.0.1:8756") || !strings.Contains(line, "-i /keys/id_ed25519") || !strings.Contains(line, "tunnel@vps.example") {
		t.Fatalf("%v", args)
	}
	if strings.Contains(line, "8756:127.0.0.1:22022") || strings.Contains(line, "-M") {
		t.Fatalf("ssh command %v", args)
	}
	auto := reverseArgs("/usr/bin/autossh", true, "/keys/id_ed25519", "tunnel", "vps.example", 22022, 8756, "/state/known")
	if auto[1] != "-M" || auto[2] != "0" {
		t.Fatalf("autossh %v", auto)
	}
	if strings.Join(auto, " ") == "" || !strings.Contains(strings.Join(auto, " "), "-R 22022:127.0.0.1:8756") {
		t.Fatalf("autossh forward %v", auto)
	}
}

func TestReverseLocalPortFollowsMCP(t *testing.T) {
	c := &Config{MCPAddr: "127.0.0.1:9999"}
	if reverseLocalPort(c) != 9999 {
		t.Fatalf("custom %d", reverseLocalPort(c))
	}
	c.MCPAddr = "127.0.0.1:0"
	if reverseLocalPort(c) != 8756 {
		t.Fatalf("ephemeral %d", reverseLocalPort(c))
	}
	if reverseLocalPort(nil) != 8756 {
		t.Fatal("nil")
	}
}

func TestReverseRejectsOpenKeyAndPartialCard(t *testing.T) {
	if _, _, _, _, err := cleanReverse("", "", "", 0); err != nil {
		t.Fatal(err)
	}
	key := writeTunnelKey(t, 0o644)
	if _, _, _, _, err := cleanReverse(key, "tunnel", "vps.example", 22022); err == nil || !strings.Contains(err.Error(), "только владельцу") {
		t.Fatal(err)
	}
	key = writeTunnelKey(t, 0o600)
	if _, _, _, _, err := cleanReverse(key, "tun nel", "vps.example", 22022); err == nil {
		t.Fatal("user with space accepted")
	}
	if _, _, _, _, err := cleanReverse(key, "tunnel", "vps.example", 0); err == nil {
		t.Fatal("partial card accepted")
	}
	if _, _, _, _, err := cleanReverse(key, "tunnel", "vps.example", 70000); err == nil {
		t.Fatal("port accepted")
	}
	gotKey, user, host, port, err := cleanReverse(key, "tunnel", "vps.example", 22022)
	if err != nil || gotKey != key || user != "tunnel" || host != "vps.example" || port != 22022 {
		t.Fatalf("%q %q %q %d %v", gotKey, user, host, port, err)
	}
}

func TestReverseTunnelRestartsOnNewPort(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	argsPath, pidPath := useFakeSSH(t, true)
	key := writeTunnelKey(t, 0o600)
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte("{\n  \"token\": \"secret\",\n  \"extra\": true\n}\n")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path

	openKey := writeTunnelKey(t, 0o644)
	bad, err := http.Post("http://"+s.webAddr+"/api/reverse", "application/json", strings.NewReader(`{"key":`+strconv.Quote(openKey)+`,"user":"tunnel","host":"vps.example","port":22022}`))
	if err != nil {
		t.Fatal(err)
	}
	badBody, _ := io.ReadAll(bad.Body)
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest || !strings.Contains(string(badBody), "только владельцу") {
		t.Fatalf("%s %s", bad.Status, badBody)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(raw) {
		t.Fatalf("open key rewrote config: %s", got)
	}

	res, err := http.Post("http://"+s.webAddr+"/api/reverse", "application/json", strings.NewReader(`{"key":`+strconv.Quote(key)+`,"user":"tunnel","host":"vps.example","port":22022}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s", res.Status, body)
	}
	text := string(mustRead(t, path))
	if !strings.Contains(text, `"token": "secret"`) || !strings.Contains(text, `"extra": true`) || !strings.Contains(text, key) || !strings.Contains(text, `"reverse_port": 22022`) {
		t.Fatalf("config %s", text)
	}
	if _, user, host, port := reverseSnapshot(c); user != "tunnel" || host != "vps.example" || port != 22022 {
		t.Fatalf("memory %s %s %d", user, host, port)
	}
	if s.running(serviceSSH) {
		t.Fatal("tunnel started before the service")
	}

	start, err := http.Post("http://"+s.webAddr+"/api/plugins", "application/json", strings.NewReader(`{"action":"start","name":"ssh"}`))
	if err != nil {
		t.Fatal(err)
	}
	start.Body.Close()
	if start.StatusCode != http.StatusOK {
		t.Fatalf("start %s", start.Status)
	}
	first := waitFile(t, argsPath)
	line := string(first)
	for _, part := range []string{"-M 0", "-N", "-R 22022:127.0.0.1:8756", "-i " + key, "tunnel@vps.example"} {
		if !strings.Contains(line, part) {
			t.Fatalf("missing %q in %s", part, line)
		}
	}
	if strings.Contains(line, "8756:127.0.0.1:22022") {
		t.Fatalf("forward is backwards: %s", line)
	}
	firstPID := pidOf(t, strings.Split(strings.TrimSpace(string(mustRead(t, pidPath))), "\n")[0])
	if syscall.Kill(firstPID, 0) != nil {
		t.Fatal("tunnel is not alive")
	}
	view := pluginNamed(t, s.webAddr, serviceSSH)
	if !view.Builtin || !view.Enabled || !view.Running || view.Addr != "127.0.0.1:8756 → vps.example:22022" {
		t.Fatalf("%+v", view)
	}

	again, err := http.Post("http://"+s.webAddr+"/api/reverse", "application/json", strings.NewReader(`{"key":`+strconv.Quote(key)+`,"user":"tunnel","host":"vps.example","port":22023}`))
	if err != nil {
		t.Fatal(err)
	}
	again.Body.Close()
	if again.StatusCode != http.StatusOK {
		t.Fatalf("again %s", again.Status)
	}
	var second string
	for i := 0; i < 50; i++ {
		second = string(mustRead(t, argsPath))
		if strings.Contains(second, "22023:127.0.0.1:8756") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(second, "-R 22023:127.0.0.1:8756") || strings.Contains(second, "8756:127.0.0.1:22023") {
		t.Fatalf("restart %s", second)
	}
	if syscall.Kill(firstPID, 0) == nil {
		t.Fatal("old tunnel still alive")
	}
	pids := strings.Split(strings.TrimSpace(string(mustRead(t, pidPath))), "\n")
	if len(pids) < 2 {
		t.Fatalf("pids %v", pids)
	}
	secondPID := pidOf(t, pids[len(pids)-1])
	if syscall.Kill(secondPID, 0) != nil {
		t.Fatal("new tunnel is dead")
	}

	stop, err := http.Post("http://"+s.webAddr+"/api/plugins", "application/json", strings.NewReader(`{"action":"stop","name":"ssh"}`))
	if err != nil {
		t.Fatal(err)
	}
	stop.Body.Close()
	dead := false
	for i := 0; i < 50; i++ {
		if !s.running(serviceSSH) && syscall.Kill(secondPID, 0) != nil {
			dead = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !dead {
		t.Fatal("stop left the tunnel running")
	}
	if pluginNamed(t, s.webAddr, serviceSSH).Enabled {
		t.Fatal("service stayed on")
	}

	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{`data-tab="digest"`, ">настройки<", "ssh-key", "ssh-user", "ssh-host", "ssh-port", "Порт на VPS"} {
		if !strings.Contains(string(html), part) {
			t.Fatalf("page missing %s", part)
		}
	}
	if strings.Contains(string(html), `data-tab="digest">сводка`) {
		t.Fatal("tab is still сводка")
	}
}

func TestReverseOrphanIsTakenNotStartedAgain(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	firstSup := testSupervisor(t, c, dc)
	_, pidPath := useHeldSSH(t)
	key := writeTunnelKey(t, 0o600)
	setReverse(c, key, "tunnel", "vps.example", 22022)
	if err := withSwitches(c, func(sw *pluginSwitches) {
		delete(sw.Off, serviceSSH)
		sw.On[serviceSSH] = true
	}); err != nil {
		t.Fatal(err)
	}
	firstSup.reconcile()
	original := pidOf(t, strings.TrimSpace(string(waitFile(t, pidPath))))
	if syscall.Kill(original, 0) != nil {
		t.Fatal("tunnel is not alive")
	}

	next := testSupervisor(t, c, dc)
	next.reconcile()
	pids := strings.Split(strings.TrimSpace(string(mustRead(t, pidPath))), "\n")
	if len(pids) != 1 {
		t.Fatalf("second tunnel %v", pids)
	}
	next.mu.Lock()
	held := next.ext[serviceSSH].processID()
	next.mu.Unlock()
	if held != original || !next.running(serviceSSH) || syscall.Kill(original, 0) != nil {
		t.Fatalf("orphan not taken, held %d alive %v", held, syscall.Kill(original, 0))
	}

	setReverse(c, key, "tunnel", "vps.example", 22023)
	next.reconcile()
	if syscall.Kill(original, 0) == nil {
		t.Fatal("old orphan still alive")
	}
	var replaced int
	for i := 0; i < 50; i++ {
		lines := strings.Split(strings.TrimSpace(string(mustRead(t, pidPath))), "\n")
		if len(lines) >= 2 {
			replaced = pidOf(t, lines[len(lines)-1])
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if replaced == 0 || syscall.Kill(replaced, 0) != nil {
		t.Fatal("replacement tunnel was not started")
	}

	if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[serviceSSH] = false }); err != nil {
		t.Fatal(err)
	}
	gone := testSupervisor(t, c, dc)
	gone.reconcile()
	if syscall.Kill(replaced, 0) == nil {
		t.Fatal("turning ssh off left the orphan")
	}
	if gone.running(serviceSSH) {
		t.Fatal("ssh still running")
	}
}

func TestReverseProcessListFindsOurTunnel(t *testing.T) {
	command := "/usr/bin/ssh -N -o ExitOnForwardFailure=yes -o UserKnownHostsFile=/work/state/ssh_known_hosts -i /keys/id_ed25519 -R 8756:127.0.0.1:8756 goagent@djfio.com"
	list := parseProcessList("    10 10 " + command + "\n  11 10 /usr/bin/ssh -R 1:127.0.0.1:1 goagent@djfio.com\n")
	if len(list) != 2 || list[0].pid != 10 || list[0].pgid != 10 || !strings.Contains(list[0].command, "UserKnownHostsFile=/work/state/ssh_known_hosts") {
		t.Fatalf("%+v", list)
	}
	args := reverseArgs("/usr/bin/ssh", false, "/keys/id_ed25519", "goagent", "djfio.com", 8756, 8756, "/work/state/ssh_known_hosts")
	leader, ok := matchingReverse(list, args)
	if !ok || leader.pid != 10 {
		t.Fatalf("match %+v %v", leader, ok)
	}
	other := reverseArgs("/usr/bin/ssh", false, "/keys/id_ed25519", "goagent", "djfio.com", 22022, 8756, "/work/state/ssh_known_hosts")
	if _, ok := matchingReverse(list, other); ok {
		t.Fatal("other port matched")
	}
}
