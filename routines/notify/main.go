// notify пишет одно сообщение в state/notifications.json рабочей папки.
// Страница агента читает этот файл. Больше 150 сообщений не хранится:
// новое вытесняет самое старое. Отдельной памяти у рутины нет.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxNotes     = 150
	maxTextRunes = 2000
	maxTitle     = 200
)

type Args struct {
	Text   string `json:"text"`
	Title  string `json:"title"`
	Level  string `json:"level"`
	Path   string `json:"path"`
	Widget string `json:"widget"`
}

type Note struct {
	ID     string `json:"id"`
	At     string `json:"at"`
	Title  string `json:"title,omitempty"`
	Text   string `json:"text"`
	Level  string `json:"level"`
	Widget string `json:"widget,omitempty"`
	Path   string `json:"path,omitempty"`
}

type Result struct {
	Status string `json:"status"`
	ID     string `json:"id,omitempty"`
	Count  int    `json:"count,omitempty"`
	Error  string `json:"error,omitempty"`
}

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
	emit(addNote(args))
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

func notesFile() string {
	dir := strings.TrimSpace(os.Getenv("GOAGENT_WORKDIR"))
	if dir == "" {
		dir = expandPath("~/goagent")
	}
	next := filepath.Join(dir, "state", "notifications.json")
	old := filepath.Join(dir, "notifications.json")
	if _, err := os.Stat(next); os.IsNotExist(err) {
		if _, err := os.Stat(old); err == nil {
			if os.MkdirAll(filepath.Dir(next), 0o700) == nil {
				_ = os.Rename(old, next)
			}
		}
	}
	return next
}

func addNote(args Args) Result {
	args.Text = strings.TrimSpace(args.Text)
	args.Title = strings.TrimSpace(args.Title)
	args.Level = strings.TrimSpace(args.Level)
	args.Path = strings.TrimSpace(args.Path)
	args.Widget = strings.TrimSpace(args.Widget)
	if args.Text == "" {
		return Result{Status: "error", Error: "text is required"}
	}
	if len([]rune(args.Text)) > maxTextRunes {
		return Result{Status: "error", Error: "text is too long"}
	}
	if len([]rune(args.Title)) > maxTitle {
		return Result{Status: "error", Error: "title is too long"}
	}
	if args.Level == "" {
		args.Level = "info"
	}
	if args.Level != "info" && args.Level != "ok" && args.Level != "error" {
		return Result{Status: "error", Error: "level must be info, ok or error"}
	}
	if args.Path != "" && args.Widget == "" {
		args.Widget = "finder"
	}
	if args.Widget != "" && args.Widget != "finder" {
		return Result{Status: "error", Error: "unknown widget " + args.Widget}
	}
	if args.Widget == "finder" && args.Path == "" {
		return Result{Status: "error", Error: "finder widget needs a path"}
	}
	if args.Path != "" {
		args.Path = expandPath(args.Path)
		if _, err := os.Stat(args.Path); err != nil {
			return Result{Status: "error", Error: err.Error()}
		}
	}
	path := notesFile()
	unlock, err := lockNotes(path)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	defer unlock()
	notes, err := readNotes(path)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	note := Note{
		ID:     time.Now().Format("20060102-150405.000000000"),
		At:     time.Now().Format(time.RFC3339),
		Title:  args.Title,
		Text:   args.Text,
		Level:  args.Level,
		Widget: args.Widget,
		Path:   args.Path,
	}
	notes = append([]Note{note}, notes...)
	if len(notes) > maxNotes {
		notes = notes[:maxNotes]
	}
	if err := writeNotes(path, notes); err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	return Result{Status: "ok", ID: note.ID, Count: len(notes)}
}

func readNotes(path string) ([]Note, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []Note{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return []Note{}, nil
	}
	var notes []Note
	if err := json.Unmarshal(b, &notes); err != nil {
		return nil, fmt.Errorf("notifications file is invalid")
	}
	return notes, nil
}

func writeNotes(path string, notes []Note) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func lockNotes(path string) (func(), error) {
	lock := path + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lock) }, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("notifications busy")
		}
		time.Sleep(20 * time.Millisecond)
	}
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
