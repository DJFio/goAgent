package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := expandPath("~/Projects/App"); got != filepath.Join(home, "Projects/App") {
		t.Fatalf("got %q", got)
	}
}

func TestSearchRejectsBadRequest(t *testing.T) {
	run := func(context.Context, string, ...string) (string, bool, error) {
		t.Fatal("spotlight was called")
		return "", false, nil
	}
	cases := []Args{
		{},
		{Query: "a", Name: "b"},
		{Query: "-live"},
		{Name: "clip", Interpret: true},
		{Query: "a", Limit: -1},
		{Path: "x", OnlyIn: "y"},
	}
	for _, args := range cases {
		res := searchWith(args, run)
		if res.Status != "error" || res.Error == "" {
			t.Fatalf("%+v -> %+v", args, res)
		}
	}
}

func TestNameSearchStaysInsideDirectory(t *testing.T) {
	dir := t.TempDir()
	var got []string
	run := func(_ context.Context, name string, args ...string) (string, bool, error) {
		if name != "mdfind" {
			t.Fatalf("command %s", name)
		}
		got = append([]string{}, args...)
		return "", false, nil
	}
	res := searchWith(Args{Name: "clip", OnlyIn: dir}, run)
	if res.Status != "ok" || res.Count != 0 || res.Found != 0 {
		t.Fatalf("%+v", res)
	}
	want := "-onlyin " + dir + " -name clip"
	if strings.Join(got, " ") != want {
		t.Fatalf("args %q", strings.Join(got, " "))
	}
}

func TestSearchReturnsMetadataAndStopsAtLimit(t *testing.T) {
	run := func(_ context.Context, name string, args ...string) (string, bool, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "-live") {
			t.Fatal("live search")
		}
		if name == "mdfind" {
			return "/a/one.mp4\n/a/two.mp4\n/a/three.mp4\n", false, nil
		}
		base := filepath.Base(args[len(args)-1])
		return fmt.Sprintf("kMDItemDisplayName = \"%s\"\nkMDItemFSSize = 12\nkMDItemKind = \"Movie\"\nkMDItemDurationSeconds = 3.5\nkMDItemAuthors = (\n    \"Ann\",\n    \"Bob\"\n)\nkMDItemTextContent = (null)\n", base), false, nil
	}
	res := searchWith(Args{Query: "kind:movie", Limit: 2}, run)
	if res.Status != "ok" || res.Found != 3 || res.Count != 2 || !res.Truncated {
		t.Fatalf("%+v", res)
	}
	if res.Items[0].Name != "one.mp4" || res.Items[0].Size != 12 || res.Items[0].Kind != "Movie" || res.Items[0].DurationSec != 3.5 {
		t.Fatalf("%+v", res.Items[0])
	}
	if len(res.Items[0].Authors) != 2 || res.Items[0].Authors[0] != "Ann" {
		t.Fatalf("authors %+v", res.Items[0].Authors)
	}
}

func TestFieldsDropUnaskedMetadata(t *testing.T) {
	run := func(_ context.Context, name string, args ...string) (string, bool, error) {
		if name == "mdfind" {
			return "/a/one.mp4\n", false, nil
		}
		return "kMDItemDisplayName = \"one.mp4\"\nkMDItemKind = \"Movie\"\nkMDItemFSSize = 12\n", false, nil
	}
	res := searchWith(Args{Query: "kind:movie", Fields: []string{"name"}}, run)
	if res.Status != "ok" || res.Items[0].Name != "one.mp4" || res.Items[0].Kind != "" || res.Items[0].Path != "" || res.Items[0].Size != 0 {
		t.Fatalf("%+v", res.Items[0])
	}
	b, err := json.Marshal(res.Items[0])
	if err != nil || strings.Contains(string(b), "kind") || strings.Contains(string(b), "path") || strings.Contains(string(b), "size") {
		t.Fatalf("%s", b)
	}
	bad := searchWith(Args{Query: "kind:movie", Fields: []string{"nope"}}, func(context.Context, string, ...string) (string, bool, error) {
		t.Fatal("spotlight was called")
		return "", false, nil
	})
	if bad.Status != "error" || !strings.Contains(bad.Error, "unknown field") {
		t.Fatalf("%+v", bad)
	}
}

func TestPathMetadataDoesNotSearch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(path, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(_ context.Context, name string, args ...string) (string, bool, error) {
		if name == "mdfind" {
			t.Fatal("searched instead of reading metadata")
		}
		if args[len(args)-1] != path {
			t.Fatalf("mdls path %s", args[len(args)-1])
		}
		return "kMDItemKind = \"text\"\nkMDItemFSSize = 2\n", false, nil
	}
	res := searchWith(Args{Path: path}, run)
	if res.Status != "ok" || res.Count != 1 || res.Items[0].Kind != "text" || res.Items[0].Size != 2 {
		t.Fatalf("%+v", res)
	}
}

func TestMissingDirectoryIsNotSearched(t *testing.T) {
	run := func(context.Context, string, ...string) (string, bool, error) {
		t.Fatal("spotlight was called")
		return "", false, nil
	}
	res := searchWith(Args{Query: "a", OnlyIn: filepath.Join(t.TempDir(), "nope")}, run)
	if res.Status != "error" {
		t.Fatal(res)
	}
}

func TestSpotlightFailureIsAnError(t *testing.T) {
	res := searchWith(Args{Query: "kind:movie"}, func(context.Context, string, ...string) (string, bool, error) {
		return "", false, fmt.Errorf("mdfind failed")
	})
	if res.Status != "error" || !strings.Contains(res.Error, "mdfind failed") {
		t.Fatalf("%+v", res)
	}
}

func TestLongResultIsCutBeforeAgentTail(t *testing.T) {
	items := make([]Item, 0, 10)
	for i := 0; i < 10; i++ {
		items = append(items, Item{Path: strings.Repeat("x", 2000) + "/" + fmt.Sprint(i), Name: "n"})
	}
	res := fitResult(Result{Status: "ok", Found: 10, Count: 10, Items: items})
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxResultBytes || !res.Truncated || res.Count != len(res.Items) || res.Count >= 10 {
		t.Fatalf("bytes %d count %d truncated %v", len(b), res.Count, res.Truncated)
	}
}

func TestParseMdlsPadsEquals(t *testing.T) {
	text := "kMDItemDisplayName = \"README.md\"\nkMDItemFSSize      = 32790\nkMDItemKind        = \"Markdown Document\"\n"
	item := itemFromFields("/a/README.md", parseMdls(text))
	if item.Name != "README.md" || item.Size != 32790 || item.Kind != "Markdown Document" {
		t.Fatalf("%+v", item)
	}
}

func TestRunLimitedStopsEarly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lines.txt")
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "/tmp/file-%d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	text, cut, err := runLimited(context.Background(), "cat", []string{path}, 1000)
	if err != nil || !cut || len(text) != 1000 {
		t.Fatalf("cut %v len %d err %v", cut, len(text), err)
	}
}
