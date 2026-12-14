// finder показывает локальный файл или папку в Finder.
// Файл выделяется через open -R, как «Показать в Finder» в Safari и Chrome.
// Папка открывается окном, чтобы был виден её состав.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type Args struct {
	Path string `json:"path"`
}

type Result struct {
	Status string `json:"status"`
	Path   string `json:"path,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Error  string `json:"error,omitempty"`
}

type runner func(args ...string) error

func main() {
	var args Args
	var err error
	if len(os.Args) > 1 {
		err = json.Unmarshal([]byte(os.Args[1]), &args)
	} else {
		err = json.NewDecoder(os.Stdin).Decode(&args)
		if err == io.EOF {
			err = nil
		}
	}
	if err != nil {
		emit(Result{Status: "error", Error: err.Error()})
	}
	emit(show(args.Path))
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

func show(path string) Result {
	if runtime.GOOS != "darwin" {
		return Result{Status: "error", Error: "show in finder is only available on macOS"}
	}
	return showWith(path, func(args ...string) error {
		return exec.Command(args[0], args[1:]...).Run()
	})
}

func showWith(path string, run runner) Result {
	path = expandPath(strings.TrimSpace(path))
	if path == "" {
		return Result{Status: "error", Error: "path is required"}
	}
	st, err := os.Stat(path)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	kind := "file"
	args := []string{"open", "-R", path}
	if st.IsDir() {
		kind = "dir"
		args = []string{"open", path}
	}
	if err := run(args...); err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	return Result{Status: "ok", Path: path, Kind: kind}
}

func expandPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
