package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDigestDueAtNineOrByHours(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.Local)
	c := &Config{DigestAt: "09:00"}
	st := &State{}
	if !digestDue(c, st, now) {
		t.Fatal("09:00 already passed and there was no digest")
	}
	st.DigestLast = now.Add(-time.Minute).Format(time.RFC3339)
	if digestDue(c, st, now) {
		t.Fatal("digest repeated after today's slot")
	}
	early := time.Date(2026, 11, 30, 8, 0, 0, 0, time.Local)
	st.DigestLast = ""
	if digestDue(c, st, early) {
		t.Fatal("digest fired before 09:00")
	}

	c = &Config{DigestHours: 6}
	st = &State{}
	if !digestDue(c, st, now) {
		t.Fatal("first interval digest did not fire")
	}
	st.DigestLast = now.Add(-5 * time.Hour).Format(time.RFC3339)
	if digestDue(c, st, now) {
		t.Fatal("digest fired inside the 6 hour interval")
	}
	st.DigestLast = now.Add(-7 * time.Hour).Format(time.RFC3339)
	if !digestDue(c, st, now) {
		t.Fatal("digest did not fire after 6 hours")
	}
	if digestDue(&Config{}, st, now) {
		t.Fatal("digest fired with no schedule")
	}
}

func TestDigestCountsRecentLogErrors(t *testing.T) {
	dir := t.TempDir()
	recent := time.Now().Add(-time.Hour).Format("2006-01-02 15:04:05")
	old := time.Now().Add(-48 * time.Hour).Format("2006-01-02 15:04:05")
	body := old + " task done status=error\n" + recent + " poll error: disk\n" + recent + " task done status=ok\n"
	if err := os.WriteFile(filepath.Join(dir, "goagent.log"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := countLogErrors(filepath.Join(dir, "goagent.log"), time.Now().Add(-24*time.Hour)); n != 1 {
		t.Fatalf("errors %d", n)
	}
}

func TestDigestTextUsesStubbedDisk(t *testing.T) {
	prevDF, prevUp := dfRunner, uptimeRunner
	dfRunner = func(string) (string, error) {
		return "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/disk1 100 20 80 20% /Data\n", nil
	}
	uptimeRunner = func() string { return "10:00  up 2 days,  3:04, 2 users, load averages: 1 1 1\n" }
	t.Cleanup(func() { dfRunner, uptimeRunner = prevDF, prevUp })

	dir := t.TempDir()
	fresh := filepath.Join(dir, "new.txt")
	if err := os.WriteFile(fresh, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := buildDigest(&Config{WorkDir: dir, DigestDirs: []string{dir}})
	if !strings.Contains(text, "80 КБ свободно на /Data") || !strings.Contains(text, "2 days,  3:04") {
		t.Fatalf("%s", text)
	}
	if !strings.Contains(text, filepath.Base(dir)+" 1") || !strings.Contains(text, "лог: 0 ошибок") {
		t.Fatalf("%s", text)
	}
	if digestLevel("лог: 0 ошибок\n0 с ошибкой") != "ok" || digestLevel("лог: 2 ошибок") != "error" {
		t.Fatal("digest level")
	}
}

func TestTransferStatusListsLiveAndPartial(t *testing.T) {
	dir := t.TempDir()
	c := &Config{WorkDir: dir}
	part := filepath.Join(dir, "clip.mp4.part")
	if err := os.WriteFile(part, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "downloads", "watch-bundle.download"), 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(transferBundle{ID: "watch-bundle", Op: "download", Local: "/films/clip.mp4", Partial: part, Size: 100, Status: "paused"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "downloads", "watch-bundle.download", "meta.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	noteTransfer("watch-live", "upload", "/films/ep01.mov", "disk:/agent/out/ep01.mov", "working", "42% · 1.2 МБ/с", 42, 100)
	t.Cleanup(func() {
		transferMu.Lock()
		delete(transfers, "watch-live")
		transferMu.Unlock()
	})
	text := strings.Join(transferLines(c), "\n")
	if !strings.Contains(text, "working upload ep01.mov 42%") || !strings.Contains(text, "paused download clip.mp4") {
		t.Fatalf("%s", text)
	}
}

func TestRenderPathsSkipHiddenAndOutside(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "day")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	clip := filepath.Join(sub, "ep.mov")
	if err := os.WriteFile(clip, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "other.mov")
	if err := os.WriteFile(outside, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := resolveJob{Status: "Complete", Dir: sub, File: "ep.mov\n.DS_Store\nep.hb.mp4"}
	paths := jobOutputPaths(job)
	if len(paths) != 3 {
		t.Fatalf("paths %v", paths)
	}
	ready := renderReadyPaths(dir, []resolveJob{job, {Status: "Complete", Dir: filepath.Dir(outside), File: filepath.Base(outside)}}, time.Time{})
	if len(ready) != 1 || ready[0] != clip {
		t.Fatalf("ready %v", ready)
	}
}

func TestRenderAndMoreUsesFilesInTargetDir(t *testing.T) {
	dir := t.TempDir()
	since := time.Now().Add(-time.Minute)
	old := filepath.Join(dir, "old.mov")
	first := filepath.Join(dir, "V1-0102.mov")
	second := filepath.Join(dir, "V1-0103.mov")
	hidden := filepath.Join(dir, ".DS_Store")
	transcode := filepath.Join(dir, "V1-0102.hb.mp4")
	for _, path := range []string{old, first, second, hidden, transcode} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(old, since.Add(-time.Hour), since.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	job := resolveJob{Status: "Complete", Dir: dir, File: "V1-0102.mov and more"}
	ready := renderReadyPaths(dir, []resolveJob{job}, since)
	if strings.Join(ready, "\n") != first+"\n"+second {
		t.Fatalf("ready %v", ready)
	}
	for _, path := range ready {
		if strings.Contains(path, "and more") {
			t.Fatalf("placeholder stayed %s", path)
		}
	}
}

func TestRenderWatchOffDoesNotProbe(t *testing.T) {
	called := false
	prev := renderingProbe
	renderingProbe = func() resolveRender {
		called = true
		return resolveRender{Known: true}
	}
	t.Cleanup(func() { renderingProbe = prev })
	text := runRenderWatch(&Config{}, &State{}, "", false)
	if called || !strings.Contains(text, "выключено") {
		t.Fatalf("called %v %s", called, text)
	}
}

func TestRenderWatchBaselinesThenNotifiesOnce(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	c := &Config{WorkDir: work, RenderWatch: true, RenderDir: dir, RenderUpload: "disk:/agent/out"}
	st := &State{RenderSeen: map[string]string{}}
	prev := renderingProbe
	renderingProbe = func() resolveRender { return resolveRender{} }
	t.Cleanup(func() { renderingProbe = prev })
	var queued string
	prevPub := publishUpload
	publishUpload = func(_ *DiskClient, remote string, body []byte) error {
		queued = remote + "\n" + string(body)
		return nil
	}
	t.Cleanup(func() { publishUpload = prevPub })

	first := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	if !strings.Contains(first, "мост не ответил") || len(readNotifications(c)) != 0 {
		t.Fatalf("first %s notes %d", first, len(readNotifications(c)))
	}
	path := filepath.Join(dir, "ep01.mov")
	if err := os.WriteFile(path, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	third := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	if strings.Contains(second, "готово") || strings.Contains(third, "готово") || queued != "" || len(readNotifications(c)) != 0 {
		t.Fatalf("growth started a job %s %s %q", second, third, queued)
	}
	if path == "" {
		t.Fatal("missing file")
	}
}

func TestRenderFinishFromBridgeNotifiesOnce(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	path := filepath.Join(dir, "ep02.mov")
	if err := os.WriteFile(path, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: work, RenderWatch: true, RenderDir: dir}
	st := &State{RenderSeen: map[string]string{}, RenderReady: true, RenderWasOn: true, RenderJobs: map[string]string{"j1": "Rendering"}}
	prev := renderingProbe
	renderingProbe = func() resolveRender {
		return resolveRender{Known: true, Jobs: []resolveJob{{ID: "j1", Status: "Complete", Dir: dir, File: "ep02.mov"}}}
	}
	t.Cleanup(func() { renderingProbe = prev })
	first := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	notes := readNotifications(c)
	if !strings.Contains(first, "финиш ep02.mov") || !strings.Contains(first, "Complete") || len(notes) != 1 {
		t.Fatalf("%s %+v", first, notes)
	}
	if notes[0].Title != "рендер закончился" || notes[0].Widget != "encode" || len(notes[0].Files) != 1 || notes[0].Files[0] != path {
		t.Fatalf("%+v", notes[0])
	}
	if len(listChains(c)) != 0 {
		t.Fatal("finish started a chain")
	}
	if renderWatchCard(c).Outcome != "финиш: Complete" {
		t.Fatalf("outcome %q", renderWatchCard(c).Outcome)
	}
	second := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	if strings.Contains(second, "финиш") || len(readNotifications(c)) != 1 {
		t.Fatalf("second %s notes %d", second, len(readNotifications(c)))
	}
}

func TestRenderFailedStatusSkipsChain(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	path := filepath.Join(dir, "ep02.mov")
	if err := os.WriteFile(path, []byte("cut"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: work, RenderWatch: true, RenderDir: dir, RenderPreset: "Fast 1080p30", RenderUpload: "disk:/agent/out"}
	st := &State{RenderSeen: map[string]string{}, RenderWasOn: true, RenderJobs: map[string]string{"j1": "Rendering"}}
	prev := renderingProbe
	renderingProbe = func() resolveRender {
		return resolveRender{Known: true, Jobs: []resolveJob{{ID: "j1", Name: "ep02", Status: "Failed", Error: "crash"}}}
	}
	t.Cleanup(func() { renderingProbe = prev })
	first := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	if strings.Contains(first, "финиш") || !strings.Contains(first, "Failed") || !strings.Contains(first, "crash") {
		t.Fatalf("%s", first)
	}
	notes := readNotifications(c)
	if len(notes) != 1 || notes[0].Title != "ошибка рендера" || notes[0].Level != "error" || notes[0].Widget != "" {
		t.Fatalf("%+v", notes)
	}
	if _, err := os.Stat(filepath.Join(work, "state", "chains")); !os.IsNotExist(err) {
		t.Fatalf("chain dir: %v", err)
	}
	card := renderServiceView(c)
	if card.Description != "Слежение за рендером DaVinci." || card.Status != "стоп: ep02: Failed — crash · Fast 1080p30 · disk:/agent/out" {
		t.Fatalf("service %q status %q", card.Description, card.Status)
	}
	if !strings.Contains(webPageHTML, "actions.prepend(state)") || !strings.Contains(webPageHTML, "svc-status") {
		t.Fatal("status is not on the button row")
	}
	if !strings.Contains(webPageHTML, ".card .actions .svc-status") || !strings.Contains(webPageHTML, "color: var(--ink); font-size: 0.75rem; font-weight: 500;") {
		t.Fatal("status style differs from the card stats")
	}
	second := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	if strings.Contains(second, "стоп") || len(readNotifications(c)) != 1 {
		t.Fatalf("second %s notes %d", second, len(readNotifications(c)))
	}
}

func TestRenderEncodeStepsFollowTheDialog(t *testing.T) {
	file := "/Volumes/RENDER/ep.mov"
	raw := renderEncodeSteps([]string{file}, "", "disk:/agent/out")
	if len(raw) != 1 || raw[0].Action != "file" || raw[0].Op != "upload" || raw[0].Local != file || raw[0].Remote != "disk:/agent/out" {
		t.Fatalf("raw %+v", raw)
	}
	only := renderEncodeSteps([]string{file}, "Fast 1080p30", "")
	if len(only) != 1 || only[0].Action != "handbrake" || only[0].Preset != "Fast 1080p30" || only[0].Input != file {
		t.Fatalf("encode %+v", only)
	}
	both := renderEncodeSteps([]string{file}, "Fast 1080p30", "disk:/agent/out")
	if len(both) != 2 || both[0].Action != "handbrake" || both[1].Local != "" || both[1].Remote != "disk:/agent/out" {
		t.Fatalf("both %+v", both)
	}
	if len(renderEncodeSteps([]string{file}, "  ", " ")) != 0 {
		t.Fatal("blank dialog built steps")
	}
}

func TestRenderErrorKeepsCompleteFiles(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	c := &Config{WorkDir: work, RenderWatch: true, RenderDir: dir}
	st := &State{RenderSeen: map[string]string{}, RenderWasOn: true, RenderJobs: map[string]string{"j1": "Rendering", "j2": "Rendering"}}
	prev := renderingProbe
	renderingProbe = func() resolveRender {
		return resolveRender{Known: true, Jobs: []resolveJob{
			{ID: "j1", Status: "Complete", Dir: dir, File: "ok.mov"},
			{ID: "j2", Name: "bad", Status: "Failed", Error: "crash"},
		}}
	}
	t.Cleanup(func() { renderingProbe = prev })
	text := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	notes := readNotifications(c)
	if !strings.Contains(text, "стоп") || len(listChains(c)) != 0 || len(notes) != 1 {
		t.Fatalf("%s chains %d notes %d", text, len(listChains(c)), len(notes))
	}
	if notes[0].Title != "ошибка рендера" || notes[0].Widget != "encode" || len(notes[0].Files) != 1 || notes[0].Files[0] != filepath.Join(dir, "ok.mov") {
		t.Fatalf("%+v", notes[0])
	}
}

func TestRenderUnknownStatusSkipsChain(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	c := &Config{WorkDir: work, RenderWatch: true, RenderDir: dir, RenderPreset: "Fast 1080p30"}
	st := &State{RenderSeen: map[string]string{}, RenderWasOn: true}
	prev := renderingProbe
	renderingProbe = func() resolveRender { return resolveRender{Known: true} }
	t.Cleanup(func() { renderingProbe = prev })
	text := runRenderWatch(c, st, filepath.Join(work, "state.json"), false)
	if strings.Contains(text, "финиш") || !strings.Contains(text, "статус неизвестен") || len(readNotifications(c)) != 1 {
		t.Fatalf("%s notes %d", text, len(readNotifications(c)))
	}
}

func TestParseResolveRenderReadsJobStatus(t *testing.T) {
	got := parseResolveRender(`{"result":{"rendering":false,"jobs":[{"id":"j1","name":"ep","status":"Failed","percent":40,"error":"crash"}]}}`)
	if !got.Known || got.Rendering || len(got.Jobs) != 1 || got.Jobs[0].Status != "Failed" || got.Jobs[0].Percent != 40 || got.Jobs[0].Error != "crash" {
		t.Fatalf("%+v", got)
	}
	if parseResolveRender("мост не запущен").Known {
		t.Fatal("plain text looked like a status")
	}
	withFile := parseResolveRender(`{"result":{"rendering":true,"jobs":[{"id":"j2","status":"Rendering","dir":"/Volumes/RENDER/day","file":"a.mov\nb.mov"}]}}`)
	if len(withFile.Jobs) != 1 || withFile.Jobs[0].Dir != "/Volumes/RENDER/day" || withFile.Jobs[0].File != "a.mov\nb.mov" {
		t.Fatalf("%+v", withFile)
	}
}

func TestRenderBatchWaitsForTheQueue(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	sub := filepath.Join(root, "day")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(sub, "a.mov")
	second := filepath.Join(root, "b.mov")
	if err := os.WriteFile(first, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Config{WorkDir: work, RenderWatch: true, RenderDir: root, RenderPreset: "Fast 1080p30", RenderUpload: "disk:/agent/out"}
	st := &State{RenderSeen: map[string]string{}}
	jobs := []resolveJob{
		{ID: "j1", Status: "Complete", Dir: sub, File: "a.mov"},
		{ID: "j2", Status: "Ready", Dir: root, File: "b.mov"},
	}
	prev := renderingProbe
	renderingProbe = func() resolveRender { return resolveRender{Known: true, Rendering: true, Jobs: jobs} }
	t.Cleanup(func() { renderingProbe = prev; setRenderBusy(false) })
	if text := runRenderWatch(c, st, filepath.Join(work, "state.json"), false); !strings.Contains(text, "рендер идёт") || len(listChains(c)) != 0 {
		t.Fatalf("started early %s", text)
	}
	jobs[1].Status = "Complete"
	renderingProbe = func() resolveRender { return resolveRender{Known: true, Jobs: jobs} }
	if text := runRenderWatch(c, st, filepath.Join(work, "state.json"), false); !strings.Contains(text, "финиш 2") || len(listChains(c)) != 0 {
		t.Fatalf("finish %s chains %d", text, len(listChains(c)))
	}
	notes := readNotifications(c)
	if len(notes) != 1 || notes[0].Widget != "encode" || len(notes[0].Files) != 2 {
		t.Fatalf("%+v", notes)
	}
	id, err := startRenderBatch(c, nil, notes[0].Files, c.RenderPreset, c.RenderUpload)
	if err != nil {
		t.Fatal(err)
	}
	list := listChains(c)
	if len(list) != 1 || len(list[0].Steps) != 4 || list[0].Steps[0].Input != first || list[0].Steps[2].Input != second {
		t.Fatalf("%+v", list)
	}
	if text := runRenderWatch(c, st, filepath.Join(work, "state.json"), false); strings.Contains(text, "финиш") || len(listChains(c)) != 1 {
		t.Fatalf("repeated %s", text)
	}
	waitChainStatus(t, id, "failed")
}

func TestDigestOnlyKeepsAskedLines(t *testing.T) {
	text, err := filterDigest("диск: 1\nаптайм: 2\nновые за сутки: a 1\nпередачи: 0 едет, 0 с ошибкой\nлог: 0 ошибок за сутки", []string{"disk", "log"})
	if err != nil || text != "диск: 1\nлог: 0 ошибок за сутки" {
		t.Fatalf("%v %q", err, text)
	}
	if _, err := filterDigest("диск: 1", []string{"cpu"}); err == nil {
		t.Fatal("unknown part accepted")
	}
}

func TestTransferStatusSinceDropsOlder(t *testing.T) {
	c := &Config{WorkDir: t.TempDir()}
	noteTransfer("since-old", "upload", "/films/old.mp4", "disk:/old.mp4", "working", "1%", 1, 10)
	noteTransfer("since-new", "upload", "/films/new.mp4", "disk:/new.mp4", "working", "2%", 2, 10)
	t.Cleanup(func() {
		transferMu.Lock()
		delete(transfers, "since-old")
		delete(transfers, "since-new")
		transferMu.Unlock()
	})
	transferMu.Lock()
	transfers["since-old"].Updated = time.Now().Add(-time.Hour)
	transferMu.Unlock()
	text := strings.Join(transferLinesSince(c, time.Now().Add(-time.Minute)), "\n")
	if strings.Contains(text, "old.mp4") || !strings.Contains(text, "new.mp4") {
		t.Fatalf("%s", text)
	}
}
