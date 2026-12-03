package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestLookIsMacOnly(t *testing.T) {
	if lookOS("linux") != "look is only available on macOS" || lookOS("darwin") != "" {
		t.Fatalf("linux %q darwin %q", lookOS("linux"), lookOS("darwin"))
	}
}

func TestVisionSourceIsEmbedded(t *testing.T) {
	for _, part := range []string{"VNRecognizeTextRequest", "VNClassifyImageRequest", "ssim", "shadow_clip"} {
		if !strings.Contains(visionSource, part) {
			t.Fatalf("helper source missing %s", part)
		}
	}
}

func TestBadRequestDoesNotOpenTheFrame(t *testing.T) {
	file := touch(t, "shot.png")
	dir := t.TempDir()
	vision := func(context.Context, visionReq) (Result, error) {
		t.Fatal("vision was called")
		return Result{}, nil
	}
	cases := []Args{
		{},
		{Path: filepath.Join(t.TempDir(), "missing.png")},
		{Path: dir},
		{Path: file, Parts: []string{"nope"}},
		{Path: file, Parts: []string{"compare"}},
		{Path: file, Reference: filepath.Join(t.TempDir(), "gone.png"), Parts: []string{"compare"}},
		{Path: file, Reference: dir, Parts: []string{"compare"}},
		{Path: file, At: ptrFloat(-0.1)},
		{Path: file, Samples: ptrInt(1)},
		{Path: file, Span: "movie"},
		{Path: "~/no-such-look-file"},
	}
	for _, args := range cases {
		res := lookWith(context.Background(), args, vision, nil)
		if res.Status != "error" || res.Error == "" {
			t.Fatalf("%+v -> %+v", args, res)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	tilde := lookWith(context.Background(), Args{Path: "~/no-such-look-file"}, vision, nil)
	if !strings.Contains(tilde.Error, "no such file") || strings.Contains(tilde.Error, "~") || !strings.Contains(tilde.Error, home) {
		t.Fatalf("tilde %q", tilde.Error)
	}
	missingRef := lookWith(context.Background(), Args{Path: file, Reference: filepath.Join(t.TempDir(), "gone.png")}, vision, nil)
	if !strings.HasPrefix(missingRef.Error, "reference:") || !strings.Contains(missingRef.Error, "no such file") {
		t.Fatalf("reference %q", missingRef.Error)
	}
}

func TestDefaultPartsAndSampleClamp(t *testing.T) {
	file := touch(t, "shot.png")
	ref := touch(t, "ref.png")
	var got visionReq
	vision := func(_ context.Context, req visionReq) (Result, error) {
		got = req
		return Result{Kind: "image", Width: 2, Height: 2}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Reference: ref}, vision, ffmpegMissing)
	if res.Status != "ok" || strings.Join(res.Parts, ",") != "scene,text,faces,color,quality,compare" {
		t.Fatalf("%+v", res)
	}
	if strings.Join(got.Parts, ",") != "scene,text,faces,color,quality,compare" || got.Samples != 0 {
		t.Fatalf("req %+v", got)
	}
	nine := 9
	res = lookWith(context.Background(), Args{Path: file, Samples: &nine, Parts: []string{"color"}}, vision, nil)
	if res.Status != "ok" || got.Samples != 8 {
		t.Fatalf("samples %d %+v", got.Samples, res)
	}
	res = lookWith(context.Background(), Args{Path: file, Reference: ref, Parts: []string{"color"}}, vision, nil)
	if res.Status != "ok" || strings.Join(res.Parts, ",") != "color" || res.Compare != nil {
		t.Fatalf("explicit %+v", res)
	}
}

func TestZeroFacesStayInTheReport(t *testing.T) {
	file := touch(t, "shot.png")
	zero := 0
	changed := false
	vision := func(context.Context, visionReq) (Result, error) {
		return Result{Kind: "image", Width: 8, Height: 8, Faces: &zero, People: &zero, Motion: &zero, Changed: &changed}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Parts: []string{"faces"}}, vision, nil)
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, part := range []string{`"faces":0`, `"people":0`, `"motion":0`, `"changed":false`} {
		if !strings.Contains(text, part) {
			t.Fatalf("missing %s in %s", part, text)
		}
	}
}

func TestVMAFFrameUsesWrittenFrames(t *testing.T) {
	file := touch(t, "clip.mp4")
	ref := touch(t, "ref.mp4")
	run := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "-filters") {
			return "libvmaf VV->V Calculate the VMAF", nil
		}
		if !strings.Contains(joined, "a.png") || !strings.Contains(joined, "b.png") || strings.Contains(joined, "clip.mp4") {
			t.Fatalf("args %s", joined)
		}
		scorePath := logPathFrom(args)
		if scorePath == "" {
			t.Fatal("no log path")
		}
		if err := os.WriteFile(scorePath, []byte(`{"pooled_metrics":{"vmaf":{"mean":87.44}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return "", nil
	}
	vision := func(_ context.Context, req visionReq) (Result, error) {
		if err := os.WriteFile(filepath.Join(req.Work, "a.png"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(req.Work, "b.png"), []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
		return Result{Kind: "video", Width: 16, Height: 16, Compare: &Compare{PSNR: 32.5, SSIM: 0.91}}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Reference: ref, Parts: []string{"compare"}}, vision, run)
	if res.Status != "ok" || res.Span != "frame" || res.Compare == nil || res.Compare.VMAF == nil || *res.Compare.VMAF != 87.4 || res.Compare.PSNR != 32.5 {
		t.Fatalf("%+v", res.Compare)
	}
}

func TestVMAFClipUsesTheWholeFile(t *testing.T) {
	file := touch(t, "clip.mp4")
	ref := touch(t, "ref.mp4")
	run := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "-filters") {
			return "libvmaf", nil
		}
		if strings.Contains(joined, "a.png") || !strings.Contains(joined, file) || !strings.Contains(joined, ref) {
			t.Fatalf("args %s", joined)
		}
		if err := os.WriteFile(logPathFrom(args), []byte(`{"pooled_metrics":{"vmaf":{"mean":70}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return "", nil
	}
	vision := func(context.Context, visionReq) (Result, error) {
		return Result{Kind: "video", Compare: &Compare{PSNR: 10, SSIM: 0.2}}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Reference: ref, Span: "clip", Parts: []string{"compare"}}, vision, run)
	if res.Status != "ok" || res.Span != "clip" || res.Compare.VMAF == nil || *res.Compare.VMAF != 70 {
		t.Fatalf("%+v span %s", res.Compare, res.Span)
	}
}

func TestVMAFMissingKeepsFrameScores(t *testing.T) {
	file := touch(t, "a.png")
	ref := touch(t, "b.png")
	vision := func(_ context.Context, req visionReq) (Result, error) {
		if err := os.WriteFile(filepath.Join(req.Work, "a.png"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(req.Work, "b.png"), []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
		return Result{Kind: "image", Compare: &Compare{PSNR: 40, SSIM: 0.95}}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Reference: ref, Parts: []string{"compare"}, Span: "clip"}, vision, ffmpegMissing)
	if res.Status != "ok" || res.Span != "frame" || res.Compare.VMAFError != vmafMissing || res.Compare.PSNR != 40 || res.Compare.VMAF != nil {
		t.Fatalf("%+v span %s", res.Compare, res.Span)
	}
}

func TestVMAFFailureAndMissingFrame(t *testing.T) {
	file := touch(t, "clip.mp4")
	ref := touch(t, "ref.mp4")
	run := func(_ context.Context, _ string, args ...string) (string, error) {
		if strings.Contains(strings.Join(args, " "), "-filters") {
			return "libvmaf", nil
		}
		return "Error while filtering", os.ErrClosed
	}
	vision := func(_ context.Context, req visionReq) (Result, error) {
		_ = os.WriteFile(filepath.Join(req.Work, "a.png"), []byte("a"), 0o644)
		_ = os.WriteFile(filepath.Join(req.Work, "b.png"), []byte("b"), 0o644)
		return Result{Kind: "video", Compare: &Compare{PSNR: 1}}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Reference: ref, Parts: []string{"compare"}}, vision, run)
	if res.Compare == nil || !strings.HasPrefix(res.Compare.VMAFError, "vmaf failed:") || res.Compare.PSNR != 1 {
		t.Fatalf("%+v", res.Compare)
	}
	quiet := func(context.Context, string, ...string) (string, error) {
		t.Fatal("ffmpeg was called")
		return "", nil
	}
	res = lookWith(context.Background(), Args{Path: file, Reference: ref, Parts: []string{"compare"}}, func(context.Context, visionReq) (Result, error) {
		return Result{Kind: "video", Compare: &Compare{PSNR: 2}}, nil
	}, quiet)
	if res.Compare.VMAFError != "frame was not written" || res.Compare.PSNR != 2 {
		t.Fatalf("%+v", res.Compare)
	}
}

func TestVMAFTimeoutKeepsTheReport(t *testing.T) {
	old := vmafFrameLimit
	vmafFrameLimit = 20 * time.Millisecond
	t.Cleanup(func() { vmafFrameLimit = old })
	file := touch(t, "clip.mp4")
	ref := touch(t, "ref.mp4")
	run := func(ctx context.Context, _ string, args ...string) (string, error) {
		if strings.Contains(strings.Join(args, " "), "-filters") {
			return "libvmaf", nil
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	vision := func(_ context.Context, req visionReq) (Result, error) {
		_ = os.WriteFile(filepath.Join(req.Work, "a.png"), []byte("a"), 0o644)
		_ = os.WriteFile(filepath.Join(req.Work, "b.png"), []byte("b"), 0o644)
		return Result{Kind: "video", Compare: &Compare{PSNR: 3, SSIM: 0.1}}, nil
	}
	res := lookWith(context.Background(), Args{Path: file, Reference: ref, Parts: []string{"compare"}}, vision, run)
	if res.Status != "ok" || res.Compare.VMAFError != "vmaf timed out" || res.Compare.PSNR != 3 {
		t.Fatalf("%+v", res.Compare)
	}
}

func TestLongTextIsCutBeforeAgentTail(t *testing.T) {
	lines := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		lines = append(lines, strings.Repeat("x", 500))
	}
	res := fitResult(Result{Status: "ok", Text: lines, Width: 8, Height: 8})
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxResultBytes || !res.Truncated || len(res.Text) >= 20 {
		t.Fatalf("bytes %d lines %d truncated %v", len(b), len(res.Text), res.Truncated)
	}
}

func TestVisionReadsColorBarsAndCompare(t *testing.T) {
	bin := visionBinary(t)
	dir := t.TempDir()
	red := filepath.Join(dir, "red.png")
	blue := filepath.Join(dir, "blue.png")
	barsPath := filepath.Join(dir, "bars.png")
	writeSolid(t, red, 64, 64, color.NRGBA{R: 255, A: 255})
	writeSolid(t, blue, 64, 64, color.NRGBA{B: 255, A: 255})
	writeBars(t, barsPath)

	got := callVision(t, bin, map[string]any{"path": red, "parts": []string{"faces", "color", "quality"}})
	if got.Error != "" || got.Kind != "image" || got.Width != 64 || got.AnalyzedWidth != 64 {
		t.Fatalf("%+v", got)
	}
	if got.Faces == nil || *got.Faces != 0 || got.People == nil || *got.People != 0 {
		t.Fatalf("faces %+v people %+v", got.Faces, got.People)
	}
	if got.Color == nil || len(got.Color.MeanRGB) != 3 || got.Color.MeanRGB[0] < 250 || got.Color.MeanRGB[2] > 5 || got.Color.Warmth < 200 || got.Color.Saturation < 0.9 {
		t.Fatalf("color %+v", got.Color)
	}
	if got.Quality == nil || got.Quality.Black || got.Quality.Sharpness > 1 || got.Quality.Bars.Top != 0 || got.Quality.Bars.Bottom != 0 {
		t.Fatalf("quality %+v", got.Quality)
	}

	letter := callVision(t, bin, map[string]any{"path": barsPath, "parts": []string{"color", "quality"}})
	if letter.Quality == nil || letter.Quality.Black || letter.Quality.Bars.Top < 18 || letter.Quality.Bars.Bottom > 6 || letter.Quality.Bars.Bottom < 2 || letter.Quality.Bars.Top < letter.Quality.Bars.Bottom {
		t.Fatalf("bars %+v", letter.Quality)
	}

	same := callVision(t, bin, map[string]any{
		"path": red, "reference": red, "parts": []string{"compare"}, "work": dir,
	})
	if same.Compare == nil || same.Compare.PSNR < 99 || same.Compare.SSIM < 0.99 || !gradeNearIdentity(same.Compare.Grade) {
		t.Fatalf("same %+v", same.Compare)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.png")); err != nil {
		t.Fatal(err)
	}
	other := callVision(t, bin, map[string]any{"path": red, "reference": blue, "parts": []string{"compare"}})
	if other.Compare == nil || other.Compare.PSNR >= 25 || other.Compare.SSIM >= 0.9 || !gradeIsOffset(other.Compare.Grade) {
		t.Fatalf("other %+v", other.Compare)
	}

	still := callVision(t, bin, map[string]any{"path": red, "parts": []string{"color"}, "samples": 4})
	if still.Changed != nil || len(still.Samples) != 0 {
		t.Fatalf("still samples %+v changed %v", still.Samples, still.Changed)
	}

	garbage := filepath.Join(dir, "bad.png")
	if err := os.WriteFile(garbage, []byte("not a picture"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := callVision(t, bin, map[string]any{"path": garbage, "parts": []string{"color"}})
	if !strings.Contains(bad.Error, "cannot read frame") {
		t.Fatalf("garbage %q", bad.Error)
	}
}

func TestGradeSeparatesPrimaryFromCurve(t *testing.T) {
	bin := visionBinary(t)
	dir := t.TempDir()
	ref := filepath.Join(dir, "ref.png")
	primary := filepath.Join(dir, "primary.png")
	curve := filepath.Join(dir, "curve.png")
	writeGrayRamp(t, ref, func(v int) int { return v })
	writeGrayRamp(t, primary, func(v int) int { return v/2 + 30 })
	writeGrayRamp(t, curve, func(v int) int {
		return int(math.Round(255 * math.Pow(float64(v)/255, 0.4)))
	})
	fit := callVision(t, bin, map[string]any{"path": primary, "reference": ref, "parts": []string{"compare"}})
	if fit.Compare == nil || fit.Compare.Grade == nil || !fit.Compare.Grade.Linear || fit.Compare.Grade.SkinDeltaE != nil {
		t.Fatalf("primary %+v", fit.Compare)
	}
	for i, offset := range fit.Compare.Grade.Offset {
		if offset < -36 || offset > -24 || fit.Compare.Grade.Gain[i] < 0.45 || fit.Compare.Grade.Gain[i] > 0.55 {
			t.Fatalf("fit %+v", fit.Compare.Grade)
		}
	}
	bent := callVision(t, bin, map[string]any{"path": curve, "reference": ref, "parts": []string{"compare"}})
	if bent.Compare == nil || bent.Compare.Grade == nil || bent.Compare.Grade.Linear || bent.Compare.Grade.Residual <= 3 {
		t.Fatalf("curve %+v", bent.Compare)
	}
}

func TestVideoSamplesNoticeACut(t *testing.T) {
	bin := visionBinary(t)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not available")
	}
	path := filepath.Join(t.TempDir(), "cut.mp4")
	cmd := exec.Command(ffmpeg, "-y", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:r=1:d=1",
		"-f", "lavfi", "-i", "color=c=white:s=64x64:r=1:d=1",
		"-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0",
		"-pix_fmt", "yuv420p", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skip("ffmpeg lavfi: " + string(out))
	}
	got := callVision(t, bin, map[string]any{"path": path, "parts": []string{"color"}, "samples": 2})
	if got.Error != "" || got.Kind != "video" || got.Duration == nil || *got.Duration < 1.5 {
		t.Fatalf("%+v", got)
	}
	motion := -1
	if got.Motion != nil {
		motion = *got.Motion
	}
	changed := false
	if got.Changed != nil {
		changed = *got.Changed
	}
	if !changed || motion < 8 || len(got.Samples) != 2 {
		t.Fatalf("samples %+v motion %d changed %v", got.Samples, motion, changed)
	}
	if got.Samples[0].Luma >= got.Samples[1].Luma {
		t.Fatalf("luma did not rise %+v", got.Samples)
	}
}

var (
	visionOnce sync.Once
	visionBin  string
	visionErr  error
)

func visionBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("look vision is macOS")
	}
	visionOnce.Do(func() {
		dir, err := os.MkdirTemp("", "look-cache-")
		if err != nil {
			visionErr = err
			return
		}
		if err := os.Setenv("GOAGENT_WORKDIR", dir); err != nil {
			visionErr = err
			return
		}
		visionBin, visionErr = helperBinary()
	})
	if visionErr != nil {
		t.Fatal(visionErr)
	}
	return visionBin
}

func callVision(t *testing.T, bin string, req map[string]any) Result {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Stdin = bytes.NewReader(body)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	runErr := cmd.Run()
	var res Result
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res) != nil {
		t.Fatalf("stdout %s stderr %s", out.String(), errb.String())
	}
	if res.Error == "" && runErr != nil {
		t.Fatalf("exit %v stderr %s stdout %s", runErr, errb.String(), out.String())
	}
	return res
}

func ffmpegMissing(context.Context, string, ...string) (string, error) {
	return "scale crop overlay", nil
}

func logPathFrom(args []string) string {
	for _, arg := range args {
		i := strings.Index(arg, "log_path=")
		if i < 0 {
			continue
		}
		rest := arg[i+len("log_path="):]
		if j := strings.Index(rest, ":"); j >= 0 {
			return rest[:j]
		}
		return rest
	}
	return ""
}

func touch(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeSolid(t *testing.T, path string, w, h int, c color.NRGBA) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	writePNGFile(t, path, img)
}

func writeBars(t *testing.T, path string) {
	t.Helper()
	const w, h = 80, 80
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBA{R: 255, A: 255}
			if y < 20 || y >= h-4 {
				c = color.NRGBA{A: 255}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	writePNGFile(t, path, img)
}

func writePNGFile(t *testing.T, path string, img image.Image) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func gradeNearIdentity(g *Grade) bool {
	if g == nil || !g.Linear || g.DeltaE > 1 || g.Residual > 1 || g.SkinDeltaE != nil || len(g.Offset) != 3 || len(g.Gain) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if g.Offset[i] < -1 || g.Offset[i] > 1 || g.Gain[i] < 0.95 || g.Gain[i] > 1.05 {
			return false
		}
	}
	return true
}

func gradeIsOffset(g *Grade) bool {
	if g == nil || !g.Linear || g.DeltaE < 40 || len(g.Offset) != 3 || len(g.Gain) != 3 {
		return false
	}
	if g.Offset[0] < 200 || g.Offset[2] > -200 {
		return false
	}
	for _, gain := range g.Gain {
		if gain < 0.95 || gain > 1.05 {
			return false
		}
	}
	return true
}

func writeGrayRamp(t *testing.T, path string, mapv func(int) int) {
	t.Helper()
	const w, h = 128, 16
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := 40 + x*160/(w-1)
			out := mapv(v)
			if out < 0 {
				out = 0
			}
			if out > 255 {
				out = 255
			}
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(out), G: uint8(out), B: uint8(out), A: 255})
		}
	}
	writePNGFile(t, path, img)
}

func ptrFloat(v float64) *float64 { return &v }
func ptrInt(v int) *int           { return &v }
