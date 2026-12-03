package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func sha256sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Сборки рутин публикуются пачкой. На этой машине запускается только своя,
// поэтому чужой -os-arch даже не скачивается.
var pluginPlatforms = []string{"darwin-arm64", "darwin-amd64", "linux-amd64"}

func pluginPlatform(name string) (string, bool) {
	for _, plat := range pluginPlatforms {
		if strings.HasSuffix(name, "-"+plat) {
			return plat, true
		}
	}
	return "", false
}

func pluginForThisMachine(name string) bool {
	plat, ok := pluginPlatform(name)
	if !ok {
		return true
	}
	return plat == runtime.GOOS+"-"+runtime.GOARCH
}

func pruneForeignPlugins(c *Config) {
	dir := filepath.Join(c.WorkDir, "plugins")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if pluginForThisMachine(name) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			logf(c.WorkDir, "plugin %s: %v", name, err)
			continue
		}
		logf(c.WorkDir, "plugin %s: чужая архитектура, удалён", name)
	}
}

func processPlugins(c *Config, dc *DiskClient) error {
	pruneForeignPlugins(c)
	items, err := dc.List(c.BaseFolder + "/plugins")
	if err != nil {
		return err
	}
	byName := map[string]Item{}
	for _, it := range items {
		byName[it.Name] = it
	}
	for name, it := range byName {
		if !strings.HasSuffix(name, ".sha256") {
			continue
		}
		base := strings.TrimSuffix(name, ".sha256")
		if !pluginForThisMachine(base) {
			continue
		}
		binItem, ok := byName[base]
		if !ok {
			continue
		}
		shaRaw, err := dc.Download(it.File)
		if err != nil {
			logf(c.WorkDir, "plugin %s: sha download: %v", base, err)
			continue
		}
		// Пустой .sha256 нельзя брать как Fields()[0]: это паника, и агент падает целиком.
		fields := strings.Fields(string(shaRaw))
		if len(fields) == 0 || len(fields[0]) != 64 {
			logf(c.WorkDir, "plugin %s: bad sha256 file", base)
			continue
		}
		want := strings.ToLower(fields[0])
		localPath := filepath.Join(c.WorkDir, "plugins", base)
		if b, err := os.ReadFile(localPath); err == nil && sha256sum(b) == want {
			continue
		}
		logf(c.WorkDir, "plugin %s: downloading (hash %s...)", base, want[:12])
		bin, err := dc.Download(binItem.File)
		if err != nil {
			logf(c.WorkDir, "plugin %s: download: %v", base, err)
			continue
		}
		if got := sha256sum(bin); got != want {
			logf(c.WorkDir, "plugin %s: HASH MISMATCH (want %s, got %s) — rejected", base, want, got)
			continue
		}
		if err := os.WriteFile(localPath, bin, 0o755); err != nil {
			logf(c.WorkDir, "plugin %s: write: %v", base, err)
			continue
		}
		if err := os.Chmod(localPath, 0o755); err != nil {
			logf(c.WorkDir, "plugin %s: chmod: %v", base, err)
		}
		if runtime.GOOS == "darwin" {
			_ = exec.Command("xattr", "-c", localPath).Run()
		}
		logf(c.WorkDir, "plugin %s: installed ok", base)
	}
	for name, it := range byName {
		if it.Type != "file" || !strings.HasSuffix(name, ".plugin.json") {
			continue
		}
		body, err := dc.Download(it.File)
		if err != nil {
			logf(c.WorkDir, "plugin %s: download: %v", name, err)
			continue
		}
		local := filepath.Join(c.WorkDir, "plugins", name)
		if old, err := os.ReadFile(local); err == nil && bytes.Equal(old, body) {
			continue
		}
		if err := os.WriteFile(local, body, 0o644); err != nil {
			logf(c.WorkDir, "plugin %s: write: %v", name, err)
			continue
		}
		logf(c.WorkDir, "plugin %s: manifest installed", name)
	}
	return nil
}

func ensureRemoteDirs(c *Config, dc *DiskClient) error {
	dirs := []string{
		c.BaseFolder + "/tasks",
		c.BaseFolder + "/results",
		c.BaseFolder + "/logs",
		c.BaseFolder + "/plugins",
		c.BaseFolder + "/proposals",
		c.BaseFolder + "/mcp",
		c.BaseFolder + "/mcp/_all",
		c.BaseFolder + "/mcp/_all/requests",
		c.ProposalsDir(),
		c.MCPDir(),
		c.MCPRequests(),
		c.MCPResponses(),
		c.MCPNotes(),
		c.TasksDir(),
		c.AllTasksDir(),
		c.ResultsDir(),
		c.LogsDir(),
	}
	for _, d := range dirs {
		if err := dc.Mkdir(d); err != nil {
			return fmt.Errorf("ensure dir %s: %w", d, err)
		}
	}
	return nil
}
