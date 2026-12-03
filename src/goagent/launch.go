package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Последние параметры цепочки, кодирования и наблюдения. Их присылает MCP
// или задание на Диске. Страница подставляет их в форму и даёт поправить
// файл, папку, пресет и куда выгружать.

type launchJob struct {
	Input  string `json:"input,omitempty"`
	Preset string `json:"preset,omitempty"`
	Remote string `json:"remote,omitempty"`
	Dir    string `json:"dir,omitempty"`
	File   string `json:"file,omitempty"`
	URL    string `json:"url,omitempty"`
	Path   string `json:"path,omitempty"`
}

type launchFile struct {
	Upload    launchJob `json:"upload,omitempty"`
	Handbrake launchJob `json:"handbrake,omitempty"`
	Chain     launchJob `json:"chain,omitempty"`
	Render    launchJob `json:"render,omitempty"`
	Public    launchJob `json:"public,omitempty"`
}

func (j launchJob) empty() bool {
	return j.Input == "" && j.Preset == "" && j.Remote == "" && j.Dir == "" && j.File == "" && j.URL == "" && j.Path == ""
}

func launchPath(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "launch.json")
}

var launchMu sync.Mutex

func updateLaunch(c *Config, fn func(*launchFile)) {
	if c == nil || c.WorkDir == "" {
		return
	}
	launchMu.Lock()
	defer launchMu.Unlock()
	path := launchPath(c)
	cur := readLaunch(path)
	fn(&cur)
	raw, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, append(raw, '\n'), 0o600)
}

func readLaunch(path string) launchFile {
	var cur launchFile
	b, err := os.ReadFile(path)
	if err != nil {
		return cur
	}
	_ = json.Unmarshal(b, &cur)
	return cur
}

func loadLaunch(c *Config) launchFile {
	if c == nil || c.WorkDir == "" {
		return launchFile{}
	}
	launchMu.Lock()
	defer launchMu.Unlock()
	return readLaunch(launchPath(c))
}

func rememberUpload(c *Config, input, remote string) {
	job := launchJob{Input: strings.TrimSpace(input), Remote: strings.TrimSpace(remote)}
	if job.empty() {
		return
	}
	updateLaunch(c, func(f *launchFile) { f.Upload = job })
}

func rememberHandbrake(c *Config, input, preset, remote string) {
	job := launchJob{
		Input:  strings.TrimSpace(input),
		Preset: strings.TrimSpace(preset),
		Remote: strings.TrimSpace(remote),
	}
	if job.empty() {
		return
	}
	updateLaunch(c, func(f *launchFile) { f.Handbrake = job })
}

func rememberChain(c *Config, steps []chainStep) {
	job := flattenChain(steps)
	if job.empty() {
		return
	}
	updateLaunch(c, func(f *launchFile) { f.Chain = job })
}

func rememberPublic(c *Config, link, path, dir string) {
	job := launchJob{
		URL:  strings.TrimSpace(link),
		Path: strings.TrimSpace(path),
		Dir:  strings.TrimSpace(dir),
	}
	if job.empty() {
		return
	}
	updateLaunch(c, func(f *launchFile) { f.Public = job })
}

func rememberRender(c *Config, dir, preset, remote, file string) {
	job := launchJob{
		Dir:    strings.TrimSpace(dir),
		Preset: strings.TrimSpace(preset),
		Remote: strings.TrimSpace(remote),
		File:   strings.TrimSpace(file),
	}
	if job.empty() {
		return
	}
	updateLaunch(c, func(f *launchFile) { f.Render = job })
}

func flattenChain(steps []chainStep) launchJob {
	var job launchJob
	for _, s := range steps {
		if s.Action == "handbrake" && job.Input == "" && job.Preset == "" {
			job.Input = strings.TrimSpace(s.Input)
			job.Preset = strings.TrimSpace(s.Preset)
		}
		if s.Action == "file" && s.Op == "upload" && job.Remote == "" {
			job.Remote = strings.TrimSpace(s.Remote)
		}
	}
	return job
}

func launchView(c *Config) launchFile {
	view := loadLaunch(c)
	if view.Chain.empty() {
		view.Chain = newestChainLaunch(c)
	}
	if view.Render.empty() {
		dir, preset, remote, _ := renderSnapshot(c)
		view.Render = launchJob{Dir: dir, Preset: preset, Remote: remote}
	}
	return view
}

func newestChainLaunch(c *Config) launchJob {
	if c == nil || c.WorkDir == "" {
		return launchJob{}
	}
	entries, err := os.ReadDir(chainDir(c))
	if err != nil {
		return launchJob{}
	}
	var best string
	var bestMod int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().UnixNano() >= bestMod {
			bestMod = info.ModTime().UnixNano()
			best = e.Name()
		}
	}
	if best == "" {
		return launchJob{}
	}
	b, err := os.ReadFile(filepath.Join(chainDir(c), best))
	if err != nil {
		return launchJob{}
	}
	var job chainJob
	if json.Unmarshal(b, &job) != nil {
		return launchJob{}
	}
	return flattenChain(job.Steps)
}

func chainFromForm(c *Config, input, preset, remote string) ([]chainStep, error) {
	input = strings.TrimSpace(input)
	preset = strings.TrimSpace(preset)
	remote = strings.TrimSpace(remote)
	if input == "" || preset == "" || strings.HasPrefix(preset, "-") {
		return nil, fmt.Errorf("нужны файл и пресет")
	}
	path := expandPath(input)
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil, fmt.Errorf("файла нет")
	}
	steps := []chainStep{{Action: "handbrake", Input: input, Preset: preset}}
	if remote != "" {
		steps = append(steps, chainStep{Action: "file", Op: "upload", Remote: remote})
	}
	if err := normalizeChain(c, steps); err != nil {
		return nil, err
	}
	return steps, nil
}
