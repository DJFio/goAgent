package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const serviceSSH = "ssh"

// Локальный конец туннеля — MCP. На VPS слушает порт из карточки.
const reverseLocalDefault = 8756

type reverseBin struct {
	Path string
	Auto bool
}

var lookupReverse = func() (reverseBin, error) {
	if p, err := exec.LookPath("autossh"); err == nil {
		return reverseBin{Path: p, Auto: true}, nil
	}
	if p, err := exec.LookPath("ssh"); err == nil {
		return reverseBin{Path: p, Auto: false}, nil
	}
	return reverseBin{}, fmt.Errorf("нет ssh")
}

var reverseMu sync.Mutex

func setReverse(c *Config, key, user, host string, port int) {
	if c == nil {
		return
	}
	reverseMu.Lock()
	c.ReverseKey = key
	c.ReverseUser = user
	c.ReverseHost = host
	c.ReversePort = port
	reverseMu.Unlock()
}

func reverseSnapshot(c *Config) (string, string, string, int) {
	if c == nil {
		return "", "", "", 0
	}
	reverseMu.Lock()
	defer reverseMu.Unlock()
	return c.ReverseKey, c.ReverseUser, c.ReverseHost, c.ReversePort
}

func reverseLocalPort(c *Config) int {
	addr := "127.0.0.1:8756"
	if c != nil {
		addr = c.mcpListen()
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return reverseLocalDefault
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return reverseLocalDefault
	}
	return n
}

func sshUserOK(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func sshHostOK(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r > 126 || r == '@' || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// cleanReverse проверяет карточку. Пустые поля стирают настройку.
// key в ответе — как ввели, без раскрытия «~».
func cleanReverse(key, user, host string, port int) (string, string, string, int, error) {
	key = strings.TrimSpace(key)
	user = strings.TrimSpace(user)
	host = strings.TrimSpace(host)
	if key == "" && user == "" && host == "" && port == 0 {
		return "", "", "", 0, nil
	}
	if key == "" || user == "" || host == "" || port == 0 {
		return "", "", "", 0, fmt.Errorf("нужны ключ, пользователь, хост и порт")
	}
	if port < 1 || port > 65535 {
		return "", "", "", 0, fmt.Errorf("порт от 1 до 65535")
	}
	if !sshUserOK(user) || !sshHostOK(host) {
		return "", "", "", 0, fmt.Errorf("пользователь или хост")
	}
	expanded := expandPath(key)
	st, err := os.Stat(expanded)
	if err != nil || !st.Mode().IsRegular() {
		return "", "", "", 0, fmt.Errorf("ключа нет")
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", "", "", 0, fmt.Errorf("ключ доступен не только владельцу")
	}
	return key, user, host, port, nil
}

func readReverseSettings(path string) (string, string, string, int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", 0, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return "", "", "", 0, err
	}
	key, _ := raw["reverse_key"].(string)
	user, _ := raw["reverse_user"].(string)
	host, _ := raw["reverse_host"].(string)
	port := 0
	switch n := raw["reverse_port"].(type) {
	case float64:
		port = int(n)
	}
	return strings.TrimSpace(key), strings.TrimSpace(user), strings.TrimSpace(host), port, nil
}

// saveReverseSettings пишет только поля туннеля. Токен и остальные ключи остаются.
func saveReverseSettings(path, key, user, host string, port int) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	putOrDelete(raw, "reverse_key", key)
	putOrDelete(raw, "reverse_user", user)
	putOrDelete(raw, "reverse_host", host)
	if port <= 0 {
		delete(raw, "reverse_port")
	} else {
		raw["reverse_port"] = port
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

func reverseKnownHosts(c *Config) string {
	dir := ""
	if c != nil {
		dir = c.WorkDir
	}
	return filepath.Join(dir, "state", "ssh_known_hosts")
}

// reverseArgs собирает команду. remotePort слушает VPS, localPort — MCP на этой машине.
func reverseArgs(bin string, auto bool, key, user, host string, remotePort, localPort int, knownHosts string) []string {
	args := []string{bin}
	if auto {
		args = append(args, "-M", "0")
	}
	return append(args,
		"-N",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile="+knownHosts,
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-i", key,
		"-R", fmt.Sprintf("%d:127.0.0.1:%d", remotePort, localPort),
		user+"@"+host,
	)
}

func reverseCommand(c *Config) ([]string, error) {
	key, user, host, port := reverseSnapshot(c)
	if key == "" || user == "" || host == "" || port <= 0 {
		return nil, fmt.Errorf("нужны ключ, пользователь, хост и порт")
	}
	if _, _, _, _, err := cleanReverse(key, user, host, port); err != nil {
		return nil, err
	}
	bin, err := lookupReverse()
	if err != nil {
		return nil, err
	}
	return reverseArgs(bin.Path, bin.Auto, key, user, host, port, reverseLocalPort(c), reverseKnownHosts(c)), nil
}

func reverseServiceView(c *Config) pluginView {
	key, user, host, port := reverseSnapshot(c)
	on := serviceWanted(c, serviceSSH)
	desc := "Обратный SSH к тому же MCP. Второй способ, если прямой MCP недоступен."
	addr := ""
	if key == "" || user == "" || host == "" || port <= 0 {
		if on {
			desc = "Нет ключа, пользователя, хоста или порта"
		}
	} else {
		addr = fmt.Sprintf("127.0.0.1:%d → %s:%d", reverseLocalPort(c), host, port)
	}
	return pluginView{
		Name: serviceSSH, Kind: "service", Builtin: true,
		Allowed: pluginAllowed(c, serviceSSH), Enabled: on,
		Running:     sup.running(serviceSSH),
		Description: desc, Addr: addr,
	}
}

func (s *supervisor) clearWarn(key string) {
	s.warnMu.Lock()
	delete(s.warned, key)
	s.warnMu.Unlock()
}

// syncReverse забирает туннель, оставшийся после выхода агента.
// Своя группа процессов не умирает вместе с ним и держит порт на VPS.
// Та же команда подхватывается. Другая гасится, затем поднимается новая.
func (s *supervisor) syncReverse(on bool) {
	owned, err := ownedReverse(s.c)
	if err != nil {
		s.warnOnce("reverse-ps", "ssh: %v", err)
	}
	if !on {
		s.haltReverse(owned)
		return
	}
	args, err := reverseCommand(s.c)
	if err != nil {
		s.haltReverse(owned)
		s.warnOnce("reverse", "ssh: %v", err)
		return
	}
	spec := strings.Join(args, "\x00")
	if p := s.ext[serviceSSH]; p != nil && !p.exited() && p.spec == spec && s.reverseHeld(p, owned) {
		s.dropReverse(owned, p.processID())
		s.clearWarn("reverse")
		return
	}
	if leader, ok := matchingReverse(owned, args); ok {
		if cur := s.ext[serviceSSH]; cur != nil && cur.processID() != leader.pid {
			s.stopTrackedReverse(owned)
		}
		s.dropReverse(owned, leader.pid)
		if cur := s.ext[serviceSSH]; cur == nil || cur.exited() || cur.processID() != leader.pid {
			s.ext[serviceSSH] = &liveProc{spec: spec, adoptedPID: leader.pid}
			logf(s.c.WorkDir, "ssh: adopted %d", leader.pid)
		} else {
			cur.spec = spec
		}
		s.clearWarn("reverse")
		return
	}
	s.haltReverse(owned)
	s.startReverse(spec, args)
	s.clearWarn("reverse")
}

func (s *supervisor) reverseHeld(p *liveProc, owned []osProc) bool {
	if p.adoptedPID == 0 {
		return true
	}
	return stillOwned(owned, p.adoptedPID)
}

func (s *supervisor) stopTrackedReverse(owned []osProc) {
	p := s.ext[serviceSSH]
	if p == nil {
		return
	}
	if p.adoptedPID != 0 && !stillOwned(owned, p.adoptedPID) {
		delete(s.ext, serviceSSH)
		return
	}
	s.stopExt(serviceSSH)
}

func (s *supervisor) haltReverse(owned []osProc) {
	s.stopTrackedReverse(owned)
	s.dropReverse(owned, 0)
}

func (s *supervisor) dropReverse(owned []osProc, keep int) {
	for _, p := range reverseLeaders(owned) {
		if keep > 0 && (p.pid == keep || p.pgid == keep) {
			continue
		}
		if !signalOwned(p) {
			continue
		}
		logf(s.c.WorkDir, "ssh: dropped %d", p.pid)
	}
}

type osProc struct {
	pid     int
	pgid    int
	command string
}

func listProcesses() ([]osProc, error) {
	out, err := exec.Command("ps", "-ww", "-ax", "-o", "pid=,pgid=,command=").Output()
	if err != nil {
		return nil, err
	}
	return parseProcessList(string(out)), nil
}

func parseProcessList(out string) []osProc {
	var list []osProc
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pidStr, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		pgidStr, command, ok := strings.Cut(rest, " ")
		if !ok {
			continue
		}
		pid, err1 := strconv.Atoi(pidStr)
		pgid, err2 := strconv.Atoi(pgidStr)
		if err1 != nil || err2 != nil || pid <= 1 {
			continue
		}
		if pgid <= 0 {
			pgid = pid
		}
		list = append(list, osProc{pid: pid, pgid: pgid, command: strings.TrimSpace(command)})
	}
	return list
}

func ownedReverse(c *Config) ([]osProc, error) {
	list, err := listProcesses()
	if err != nil {
		return nil, err
	}
	mark := "UserKnownHostsFile=" + reverseKnownHosts(c)
	var out []osProc
	for _, p := range list {
		if strings.Contains(p.command, mark) {
			out = append(out, p)
		}
	}
	return out, nil
}

func stillOwned(owned []osProc, pid int) bool {
	for _, p := range owned {
		if p.pid == pid || p.pgid == pid {
			return true
		}
	}
	return false
}

func reverseLeaders(procs []osProc) []osProc {
	best := map[int]osProc{}
	for _, p := range procs {
		cur, ok := best[p.pgid]
		if !ok || betterLeader(p, cur) {
			best[p.pgid] = p
		}
	}
	out := make([]osProc, 0, len(best))
	for _, p := range best {
		out = append(out, p)
	}
	return out
}

func betterLeader(p, cur osProc) bool {
	pLead := p.pid == p.pgid
	curLead := cur.pid == cur.pgid
	if pLead != curLead {
		return pLead
	}
	return p.pid < cur.pid
}

func matchingReverse(procs []osProc, args []string) (osProc, bool) {
	var found osProc
	ok := false
	for _, p := range reverseLeaders(procs) {
		if !tunnelCommand(p.command, args) {
			continue
		}
		if !ok || p.pid < found.pid {
			found = p
			ok = true
		}
	}
	return found, ok
}

func tunnelCommand(command string, args []string) bool {
	remote, key, dest := "", "", ""
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "-R":
			remote = args[i+1]
		case "-i":
			key = args[i+1]
		}
	}
	if len(args) > 0 {
		dest = args[len(args)-1]
	}
	return remote != "" && key != "" && dest != "" &&
		strings.Contains(command, remote) &&
		strings.Contains(command, key) &&
		strings.Contains(command, dest)
}

func signalOwned(p osProc) bool {
	if p.pid <= 1 || syscall.Kill(p.pid, 0) != nil {
		return false
	}
	_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
	_ = syscall.Kill(p.pid, syscall.SIGTERM)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(p.pid, 0) != nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	_ = syscall.Kill(p.pid, syscall.SIGKILL)
	return true
}

func (s *supervisor) startReverse(spec string, args []string) {
	if err := os.MkdirAll(filepath.Join(s.c.WorkDir, "services"), 0o755); err != nil {
		logf(s.c.WorkDir, "ssh: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(reverseKnownHosts(s.c)), 0o700); err != nil {
		logf(s.c.WorkDir, "ssh: %v", err)
		return
	}
	logPath := filepath.Join(s.c.WorkDir, "services", serviceSSH+".log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		logf(s.c.WorkDir, "ssh: %v", err)
		return
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		lf.Close()
		logf(s.c.WorkDir, "ssh: %v", err)
		return
	}
	done := make(chan struct{})
	s.ext[serviceSSH] = &liveProc{cmd: cmd, log: lf, done: done, spec: spec}
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	logf(s.c.WorkDir, "ssh: started")
}
