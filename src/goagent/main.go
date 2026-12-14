// GoAgent опрашивает папку заданий на Яндекс Диске и выполняет их на этой машине.
// Слушает только localhost. Наружу уходит HTTPS к API Диска.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const version = "1.134.0"

type State struct {
	Processed       map[string]bool   `json:"processed"`
	Backups         map[string]string `json:"backups,omitempty"`
	AllowlistSeen   string            `json:"allowlist_seen,omitempty"`
	MCPInitialized  bool              `json:"mcp_initialized,omitempty"`
	MCPLogLevel     string            `json:"mcp_log_level,omitempty"`
	MCPSigReady     bool              `json:"mcp_sig_ready,omitempty"`
	MCPToolsSig     string            `json:"mcp_tools_sig,omitempty"`
	MCPResourcesSig string            `json:"mcp_resources_sig,omitempty"`
	MCPPromptsSig   string            `json:"mcp_prompts_sig,omitempty"`
	DigestLast      string            `json:"digest_last,omitempty"`
	RenderSeen      map[string]string `json:"render_seen,omitempty"`
	RenderWasOn     bool              `json:"render_was_on,omitempty"`
	RenderJobs      map[string]string `json:"render_jobs,omitempty"`
	RenderSig       map[string]string `json:"render_sig,omitempty"`
	RenderReady     bool              `json:"render_ready,omitempty"`
	RenderSince     string            `json:"render_since,omitempty"`
}

func loadState(path string) *State {
	stateMu.Lock()
	defer stateMu.Unlock()
	return loadStateUnlocked(path)
}

func loadStateUnlocked(path string) *State {
	empty := func() *State {
		return &State{Processed: map[string]bool{}, Backups: map[string]string{}}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("state read: %v", err)
		}
		return empty()
	}
	s := empty()
	if err := json.Unmarshal(b, s); err != nil {
		log.Printf("state parse, starting fresh: %v", err)
		return empty()
	}
	if s.Processed == nil {
		s.Processed = map[string]bool{}
	}
	if s.Backups == nil {
		s.Backups = map[string]string{}
	}
	return s
}

var stateMu sync.Mutex

func saveState(path string, s *State) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	if b, err := os.ReadFile(path); err == nil {
		var cur State
		if json.Unmarshal(b, &cur) == nil {
			if cur.MCPInitialized {
				s.MCPInitialized = true
			}
			if s.MCPLogLevel == "" {
				s.MCPLogLevel = cur.MCPLogLevel
			}
		}
	}
	out, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}

func logf(dir, format string, args ...any) {
	msg := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, args...)
	log.Print(msg)
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "goagent.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(msg + "\n")
}

type Heartbeat struct {
	MachineID        string         `json:"machine_id"`
	Host             string         `json:"host"`
	Version          string         `json:"version"`
	GOOS             string         `json:"goos"`
	GOARCH           string         `json:"goarch"`
	NumCPU           int            `json:"num_cpu"`
	LastSeen         string         `json:"last_seen"`
	Tasks            bool           `json:"tasks"`
	Slow             bool           `json:"slow"`
	Update           bool           `json:"update"`
	AllowlistPending *allowlistDiff `json:"allowlist_pending,omitempty"`
}

func writeHeartbeat(c *Config, dc *DiskClient) {
	if !serviceWanted(c, serviceSlow) && !serviceWanted(c, serviceTasks) {
		return
	}
	host, _ := os.Hostname()
	hb := Heartbeat{
		MachineID: c.MachineID,
		Host:      host,
		Version:   version,
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		NumCPU:    runtime.NumCPU(),
		LastSeen:  time.Now().Format(time.RFC3339),
		Tasks:     serviceWanted(c, serviceTasks),
		Slow:      serviceWanted(c, serviceSlow),
		Update:    serviceWanted(c, serviceUpdate),
	}
	if p, err := loadPending(c); err == nil {
		hb.AllowlistPending = &allowlistDiff{Description: p.Description, Add: p.Add, Remove: p.Remove}
	}
	b, err := json.MarshalIndent(hb, "", "  ")
	if err != nil {
		logf(c.WorkDir, "heartbeat: %v", err)
		return
	}
	if err := dc.Upload(c.ResultsDir()+"/_status.json", bytes.NewReader(b)); err != nil {
		logf(c.WorkDir, "heartbeat upload failed: %v", err)
	}
}

type allowlistAsk struct {
	path string
	in   io.Reader
	out  io.Writer
}

func poll(c *Config, dc *DiskClient) error {
	return pollAsk(c, dc, nil)
}

func pollAsk(c *Config, dc *DiskClient, ask *allowlistAsk) error {
	if c == nil || strings.TrimSpace(c.Token) == "" {
		return nil
	}
	if err := ensureRemoteDirs(c, dc); err != nil {
		return err
	}
	if serviceWanted(c, serviceUpdate) {
		if err := processPlugins(c, dc); err != nil {
			logf(c.WorkDir, "plugins: %v", err)
		}
	}
	migrateWorkJSON(c.WorkDir)
	statePath := agentStatePath(c)
	st := loadState(statePath)
	if serviceWanted(c, serviceTasks) {
		pollTasks(c, dc, st, statePath)
	}
	if serviceWanted(c, serviceSlow) {
		processMCP(c, dc, st, statePath)
	}
	runAutoBackup(c, dc, st, statePath)
	runScheduledDigest(c, st, statePath, time.Now())
	runRenderWatch(c, st, statePath, false)
	syncAllowlistProposal(c, dc, st, statePath)
	if ask != nil {
		if err := promptPendingAllowlist(ask.path, c, ask.in, ask.out); err != nil {
			logf(c.WorkDir, "allowlist: %v", err)
		}
	}
	writeHeartbeat(c, dc)
	if sup != nil {
		sup.reconcile()
	}
	return nil
}

func pollTasks(c *Config, dc *DiskClient, st *State, statePath string) {
	// Сначала догрузить отчёты прошлого цикла. Команды при этом не повторяются.
	flushOutbox(c, dc, st, statePath)
	for _, tdir := range []string{c.TasksDir(), c.AllTasksDir()} {
		items, err := dc.List(tdir)
		if err != nil {
			logf(c.WorkDir, "list %s: %v", tdir, err)
			continue
		}
		for _, it := range items {
			if it.Type != "file" || filepath.Ext(it.Name) != ".json" {
				continue
			}
			// processed — отчёт уже на Диске. Для tasks/_all файл там остаётся,
			// поэтому эта запись и есть память «машина задание уже сделала».
			if st.Processed[it.Path] {
				continue
			}
			if _, err := os.Stat(outboxFile(c, it.Path)); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				logf(c.WorkDir, "outbox %s: %v", it.Name, err)
				continue
			}
			if diskTaskRunning(it.Path) {
				continue
			}
			if err := processTask(c, dc, it); err != nil {
				logf(c.WorkDir, "task %s will retry: %v", it.Name, err)
			}
		}
	}
	flushOutbox(c, dc, st, statePath)
}

func runAutoBackup(c *Config, dc *DiskClient, st *State, statePath string) {
	if len(c.AutoBackupRepos) == 0 {
		return
	}
	rp := c.routinePath("gitbackup")
	if _, err := os.Stat(rp); err != nil || !pluginAllowed(c, "gitbackup") {
		return
	}
	interval := time.Duration(c.AutoBackupHours) * time.Hour
	now := time.Now()
	for _, repo := range c.AutoBackupRepos {
		if lastStr, ok := st.Backups[repo]; ok {
			if last, err := time.Parse(time.RFC3339, lastStr); err == nil && now.Sub(last) < interval {
				continue
			}
		}
		if _, err := os.Stat(repo); err != nil {
			logf(c.WorkDir, "auto-backup: repo not found: %s", repo)
			st.Backups[repo] = now.Format(time.RFC3339)
			if err := saveState(statePath, st); err != nil {
				logf(c.WorkDir, "state save: %v", err)
			}
			continue
		}
		args, err := json.Marshal(map[string]string{"repo_path": repo})
		if err != nil {
			logf(c.WorkDir, "auto-backup %s: %v", repo, err)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
		cmd := exec.CommandContext(ctx, rp)
		cmd.Stdin = bytes.NewReader(args)
		cmd.Env = artifactEnv(filepath.Join(c.WorkDir, "artifacts"))
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err = cmd.Run()
		cancel()
		uploadArtifacts(c, dc)
		if err != nil {
			logf(c.WorkDir, "auto-backup %s: failed: %v %s", repo, err, tail(errb.String(), 500))
		} else {
			logf(c.WorkDir, "auto-backup %s: ok", repo)
		}
		// Отметку ставим и после ошибки, чтобы не запускать git на каждом опросе.
		st.Backups[repo] = now.Format(time.RFC3339)
		if err := saveState(statePath, st); err != nil {
			logf(c.WorkDir, "state save: %v", err)
		}
	}
}

func selftest(c *Config, dc *DiskClient) error {
	if err := ensureRemoteDirs(c, dc); err != nil {
		return err
	}
	code, b, err := dc.api("GET", "/v1/disk/resources", url.Values{"path": {c.BaseFolder}}, nil, "")
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("base folder check: http %d: %s", code, string(b))
	}
	fmt.Printf("selftest OK: token works, machine_id=%s, folders ready at %s\n", c.MachineID, c.BaseFolder)
	return nil
}

func main() {
	log.SetFlags(0)
	cfgPath := flag.String("config", defaultConfigPath(), "path to config file")
	once := flag.Bool("once", false, "run one poll cycle and exit")
	self := flag.Bool("selftest", false, "check config, token and remote folders")
	showVersion := flag.Bool("version", false, "print version")
	confirm := flag.Bool("confirm-allowlist", false, "подтвердить предложение белого списка в терминале")
	mcpLog := flag.Bool("mcplog", false, "писать команды MCP в консоль и сохранить это в config.json")
	flag.Parse()

	if *showVersion {
		fmt.Println("goagent", version)
		return
	}

	*cfgPath = adoptConfig(*cfgPath)
	web, err := prepareConfig(*cfgPath)
	if errors.Is(err, errSetupManual) {
		os.Exit(0)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(2)
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(2)
	}
	if *mcpLog {
		if err := enableMCPLog(*cfgPath, cfg); err != nil {
			fmt.Fprintln(os.Stderr, "config error:", err)
			os.Exit(2)
		}
	}
	migrateWorkJSON(cfg.WorkDir)
	recallChains(cfg)
	for _, sub := range []string{"plugins", "artifacts", "outbox", "mcp-outbox", "mcp-tasks", "services", "config", "state"} {
		if err := os.MkdirAll(filepath.Join(cfg.WorkDir, sub), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "workdir error:", err)
			os.Exit(2)
		}
	}
	dc := NewDiskClient(cfg)

	if *confirm {
		if !stdinIsTerminal() {
			fmt.Fprintln(os.Stderr, "подтверждение белого списка только в терминале")
			os.Exit(2)
		}
		if err := confirmAllowlist(*cfgPath, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "allowlist:", err)
			os.Exit(1)
		}
		return
	}

	if *self {
		if err := selftest(cfg, dc); err != nil {
			fmt.Fprintln(os.Stderr, "selftest FAILED:", err)
			os.Exit(1)
		}
		return
	}

	sup = newSupervisor(cfg, dc)
	sup.configPath = *cfgPath
	bundleRoot = filepath.Join(cfg.WorkDir, "downloads")
	// Страница поднимается до очереди. Иначе передача, найденная при старте,
	// не дала бы ей открыться, и статус было бы негде смотреть.
	sup.reconcile()
	logf(cfg.WorkDir, "goagent %s started, machine=%s, base=%s", version, cfg.MachineID, cfg.BaseFolder)
	if web {
		page := webPageURL(cfg.WebAddr)
		if sup.webAddr != "" {
			page = "http://" + sup.webAddr + "/"
		}
		page += "#digest"
		fmt.Printf("Страница: %s\n", page)
		fmt.Printf("Вкладка «настройки», карточка «Яндекс Диск», кнопка «Получить».\n")
		fmt.Printf("Токен Яндекс покажет на своей странице, его вставляют в поле.\n")
		if runtime.GOOS == "darwin" {
			_ = exec.Command("open", page).Start()
		}
	}
	var ask *allowlistAsk
	if stdinIsTerminal() {
		ask = &allowlistAsk{path: *cfgPath, in: os.Stdin, out: os.Stdout}
	}
	for {
		if err := pollAsk(cfg, dc, ask); err != nil {
			logf(cfg.WorkDir, "poll error: %v", err)
		}
		if *once {
			return
		}
		time.Sleep(time.Duration(cfg.PollIntervalSec) * time.Second)
	}
}
