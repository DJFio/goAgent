// gitbackup снимает репозиторий в один файл: git bundle или tar.gz, если git нет.
// Агент забирает файл из GOAGENT_ARTIFACTS_DIR и увозит его на Диск.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Args struct {
	RepoPath string `json:"repo_path"`
}

type Result struct {
	Status        string `json:"status"`
	Mode          string `json:"mode"`
	Repo          string `json:"repo,omitempty"`
	Commit        string `json:"commit,omitempty"`
	ChangeSummary string `json:"change_summary,omitempty"`
	Artifact      string `json:"artifact_path,omitempty"`
	Error         string `json:"error,omitempty"`
}

func main() {
	args, err := readArgs()
	if err != nil {
		emit(Result{Status: "error", Error: err.Error()})
	}
	emit(runSnapshot(args.RepoPath, artifactDir()))
}

func artifactDir() string {
	if d := os.Getenv("GOAGENT_ARTIFACTS_DIR"); d != "" {
		return d
	}
	return "/tmp/goagent-artifacts"
}

func readArgs() (Args, error) {
	var args Args
	if len(os.Args) > 1 {
		err := json.Unmarshal([]byte(os.Args[1]), &args)
		return args, err
	}
	err := json.NewDecoder(os.Stdin).Decode(&args)
	if err == io.EOF {
		return args, nil
	}
	return args, err
}

// expandPath совпадает с агентом: «~/a» режется до «a», не до «/a».
func expandPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	if home := os.Getenv("HOME"); home != "" {
		p = strings.ReplaceAll(p, "$HOME", home)
	}
	return p
}

func emit(r Result) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(b))
	if r.Status != "ok" {
		os.Exit(1)
	}
}

// runSnapshot делает снимок и возвращает отчёт. os.Exit остаётся только в main,
// чтобы то же поведение можно было проверить тестом.
func runSnapshot(repo, artDir string) Result {
	repo = expandPath(strings.TrimSpace(repo))
	if repo == "" {
		return Result{Status: "error", Error: "repo_path required"}
	}
	st, err := os.Stat(repo)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	if !st.IsDir() {
		return Result{Status: "error", Error: "repo path is not a directory"}
	}
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		return Result{Status: "error", Error: err.Error()}
	}

	name := filepath.Base(repo)
	if name == "." || name == string(filepath.Separator) {
		return Result{Status: "error", Error: "repo path must be a named directory"}
	}
	out := filepath.Join(artDir, name+"-"+time.Now().Format("20060102-150405"))

	git, err := exec.LookPath("git")
	if err != nil {
		return tarSnapshot(repo, name, out)
	}
	return gitSnapshot(git, repo, name, out)
}

func tarSnapshot(repo, name, out string) Result {
	tarPath, err := exec.LookPath("tar")
	if err != nil {
		return Result{Status: "error", Error: "neither git nor tar found"}
	}
	out += ".tar.gz"
	cmd := exec.Command(tarPath, "-czf", out, "-C", filepath.Dir(repo), name)
	if b, e := cmd.CombinedOutput(); e != nil {
		msg := strings.TrimSpace(string(b))
		if msg == "" {
			msg = e.Error()
		}
		return Result{Status: "error", Error: msg}
	}
	return Result{
		Status:        "ok",
		Mode:          "tar",
		Repo:          name,
		Artifact:      out,
		ChangeSummary: "tar snapshot (git unavailable)",
	}
}

func gitSnapshot(git, repo, name, out string) Result {
	run := func(args ...string) (string, error) {
		cmd := exec.Command(git, args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=GoAgent",
			"GIT_AUTHOR_EMAIL=goagent@local",
			"GIT_COMMITTER_NAME=GoAgent",
			"GIT_COMMITTER_EMAIL=goagent@local",
			"GIT_TERMINAL_PROMPT=0",
		)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}

	// Каталог без .git становится репозиторием. Уже существующий git не трогаем init-ом.
	if _, err := run("rev-parse", "--is-inside-work-tree"); err != nil {
		if o, e := run("init"); e != nil {
			return Result{Status: "error", Error: strings.TrimSpace(o + e.Error())}
		}
	}

	status, err := run("status", "--porcelain")
	if err != nil {
		return Result{Status: "error", Error: strings.TrimSpace(status + err.Error())}
	}
	commit := ""
	// Чистое дерево не коммитим: «nothing to commit» — не ошибка снимка.
	if strings.TrimSpace(status) != "" {
		if o, e := run("add", "-A"); e != nil {
			return Result{Status: "error", Error: strings.TrimSpace(o + e.Error())}
		}
		// --no-verify: хук проекта не должен срывать резервную копию.
		msg := "goagent auto-snapshot " + time.Now().Format(time.RFC3339)
		o, e := run("commit", "--no-verify", "-m", msg)
		if e != nil {
			return Result{Status: "error", Error: strings.TrimSpace(o + e.Error())}
		}
		if line, _, _ := strings.Cut(strings.TrimSpace(o), "\n"); line != "" {
			commit = line
		}
	}

	if _, err := run("rev-parse", "--verify", "HEAD"); err != nil {
		return Result{Status: "error", Error: "nothing to snapshot"}
	}

	summary, _ := run("show", "--stat", "--oneline", "HEAD")
	changeSummary := strings.TrimSpace(summary)
	if len(changeSummary) > 2000 {
		changeSummary = changeSummary[:2000]
	}

	out += ".bundle"
	if o, e := run("bundle", "create", out, "--all"); e != nil {
		return Result{Status: "error", Error: strings.TrimSpace(o + e.Error())}
	}
	return Result{
		Status:        "ok",
		Mode:          "git-bundle",
		Repo:          name,
		Commit:        commit,
		ChangeSummary: changeSummary,
		Artifact:      out,
	}
}
