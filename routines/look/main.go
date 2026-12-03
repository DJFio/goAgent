// look разбирает один локальный кадр: сцена, текст, люди, цвет и качество.
// Сравнение с эталоном — PSNR и SSIM по яркости, VMAF через ffmpeg libvmaf.
// Ответ печатается в stdout. Пиксели и файл рутина не сохраняет.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed vision.swift
var visionSource string

const (
	maxResultBytes = 7000
	vmafMissing    = "ffmpeg libvmaf is not available"
	helperTag      = "look-vision-1-"
)

var (
	vmafFrameLimit = 60 * time.Second
	vmafClipLimit  = 180 * time.Second
)

type Args struct {
	Path      string   `json:"path"`
	Reference string   `json:"reference"`
	Parts     []string `json:"parts"`
	At        *float64 `json:"at"`
	Samples   *int     `json:"samples"`
	Span      string   `json:"span"`
}

type Label struct {
	Label      string  `json:"label"`
	Confidence float64 `json:"confidence"`
}

type Box struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

type Color struct {
	MeanRGB       []int   `json:"mean_rgb"`
	Luma          int     `json:"luma"`
	ShadowClip    float64 `json:"shadow_clip"`
	HighlightClip float64 `json:"highlight_clip"`
	Saturation    float64 `json:"saturation"`
	Warmth        int     `json:"warmth"`
}

type Bars struct {
	Top    int `json:"top"`
	Bottom int `json:"bottom"`
	Left   int `json:"left"`
	Right  int `json:"right"`
}

type Quality struct {
	Sharpness   float64          `json:"sharpness"`
	Noise       float64          `json:"noise"`
	Contrast    float64          `json:"contrast"`
	Black       bool             `json:"black"`
	Percentiles map[string][]int `json:"percentiles"`
	Bars        Bars             `json:"bars"`
}

type Sample struct {
	At   float64 `json:"at"`
	Luma int     `json:"luma"`
}

type Grade struct {
	Offset     []float64 `json:"offset"`
	Gain       []float64 `json:"gain"`
	DeltaE     float64   `json:"delta_e"`
	SkinDeltaE *float64  `json:"skin_delta_e,omitempty"`
	Residual   float64   `json:"residual"`
	Linear     bool      `json:"linear"`
}

type Compare struct {
	PSNR      float64  `json:"psnr"`
	SSIM      float64  `json:"ssim"`
	VMAF      *float64 `json:"vmaf,omitempty"`
	VMAFError string   `json:"vmaf_error,omitempty"`
	Grade     *Grade   `json:"grade,omitempty"`
}

type Result struct {
	Status         string   `json:"status"`
	Error          string   `json:"error,omitempty"`
	Path           string   `json:"path,omitempty"`
	Reference      string   `json:"reference,omitempty"`
	At             *float64 `json:"at,omitempty"`
	Duration       *float64 `json:"duration,omitempty"`
	Width          int      `json:"width,omitempty"`
	Height         int      `json:"height,omitempty"`
	AnalyzedWidth  int      `json:"analyzed_width,omitempty"`
	AnalyzedHeight int      `json:"analyzed_height,omitempty"`
	Kind           string   `json:"kind,omitempty"`
	Ext            string   `json:"ext,omitempty"`
	Parts          []string `json:"parts,omitempty"`
	Span           string   `json:"span,omitempty"`
	Scene          []Label  `json:"scene,omitempty"`
	Text           []string `json:"text,omitempty"`
	Faces          *int     `json:"faces,omitempty"`
	People         *int     `json:"people,omitempty"`
	FaceBoxes      []Box    `json:"face_boxes,omitempty"`
	Codes          []string `json:"codes,omitempty"`
	SkinRGB        []int    `json:"skin_rgb,omitempty"`
	Color          *Color   `json:"color,omitempty"`
	Quality        *Quality `json:"quality,omitempty"`
	Samples        []Sample `json:"samples,omitempty"`
	Motion         *int     `json:"motion,omitempty"`
	Changed        *bool    `json:"changed,omitempty"`
	Compare        *Compare `json:"compare,omitempty"`
	VisionError    string   `json:"vision_error,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
}

type visionReq struct {
	Path      string   `json:"path"`
	Reference string   `json:"reference,omitempty"`
	At        *float64 `json:"at,omitempty"`
	Parts     []string `json:"parts"`
	Samples   int      `json:"samples,omitempty"`
	Work      string   `json:"work,omitempty"`
}

type visionFunc func(context.Context, visionReq) (Result, error)
type cmdFunc func(context.Context, string, ...string) (string, error)

func main() {
	args, err := readArgs()
	if err != nil {
		emit(Result{Status: "error", Error: err.Error()})
	}
	emit(look(args))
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

func lookOS(goos string) string {
	if goos != "darwin" {
		return "look is only available on macOS"
	}
	return ""
}

func look(args Args) Result {
	if msg := lookOS(runtime.GOOS); msg != "" {
		return Result{Status: "error", Error: msg}
	}
	return lookWith(context.Background(), args, runVision, execCmd)
}

func lookWith(ctx context.Context, args Args, vision visionFunc, run cmdFunc) Result {
	path := strings.TrimSpace(args.Path)
	ref := strings.TrimSpace(args.Reference)
	if path == "" {
		return Result{Status: "error", Error: "path is required"}
	}
	path = expandPath(path)
	if ref != "" {
		ref = expandPath(ref)
	}
	parts, err := normalizeParts(args.Parts, ref != "")
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	if hasPart(parts, "compare") && ref == "" {
		return Result{Status: "error", Error: "reference is required"}
	}
	span, err := normalizeSpan(args.Span)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	if args.At != nil && *args.At < 0 {
		return Result{Status: "error", Error: "at is negative"}
	}
	samples, err := normalizeSamples(args.Samples)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	info, err := os.Stat(path)
	if err != nil {
		return Result{Status: "error", Error: err.Error()}
	}
	if info.IsDir() {
		return Result{Status: "error", Error: "path is a directory"}
	}
	if ref != "" {
		info, err = os.Stat(ref)
		if err != nil {
			return Result{Status: "error", Error: "reference: " + err.Error()}
		}
		if info.IsDir() {
			return Result{Status: "error", Error: "reference is a directory"}
		}
	}
	work := ""
	if hasPart(parts, "compare") {
		work, err = os.MkdirTemp("", "look-")
		if err != nil {
			return Result{Status: "error", Error: err.Error()}
		}
		defer os.RemoveAll(work)
	}
	req := visionReq{Path: path, Reference: ref, At: args.At, Parts: parts, Samples: samples, Work: work}
	got, err := vision(ctx, req)
	if err != nil {
		msg := got.Error
		if msg == "" {
			msg = err.Error()
		}
		return Result{Status: "error", Error: msg}
	}
	got.Status = "ok"
	got.Error = ""
	got.Path = path
	got.Reference = ref
	got.Parts = parts
	got.Span = "frame"
	if span == "clip" && got.Kind == "video" {
		got.Span = "clip"
	}
	if hasPart(parts, "compare") {
		if got.Compare == nil {
			got.Compare = &Compare{}
		}
		applyVMAF(ctx, &got, span, path, ref, work, run)
	}
	return fitResult(got)
}

func normalizeParts(in []string, hasRef bool) ([]string, error) {
	if len(in) == 0 {
		out := []string{"scene", "text", "faces", "color", "quality"}
		if hasRef {
			out = append(out, "compare")
		}
		return out, nil
	}
	known := map[string]bool{"scene": true, "text": true, "faces": true, "color": true, "quality": true, "compare": true}
	seen := map[string]bool{}
	for _, part := range in {
		part = strings.TrimSpace(part)
		if !known[part] {
			return nil, fmt.Errorf("unknown part: %s", part)
		}
		seen[part] = true
	}
	var out []string
	for _, part := range []string{"scene", "text", "faces", "color", "quality", "compare"} {
		if seen[part] {
			out = append(out, part)
		}
	}
	return out, nil
}

func normalizeSpan(span string) (string, error) {
	switch strings.TrimSpace(span) {
	case "", "frame":
		return "frame", nil
	case "clip":
		return "clip", nil
	default:
		return "", fmt.Errorf("unknown span: %s", strings.TrimSpace(span))
	}
}

func normalizeSamples(n *int) (int, error) {
	if n == nil {
		return 0, nil
	}
	if *n < 2 {
		return 0, fmt.Errorf("samples must be from 2 to 8")
	}
	if *n > 8 {
		return 8, nil
	}
	return *n, nil
}

func hasPart(parts []string, name string) bool {
	for _, part := range parts {
		if part == name {
			return true
		}
	}
	return false
}

func applyVMAF(ctx context.Context, res *Result, span, path, ref, work string, run cmdFunc) {
	if res.Compare == nil {
		res.Compare = &Compare{}
	}
	dist, reference := filepath.Join(work, "a.png"), filepath.Join(work, "b.png")
	if span == "clip" && res.Kind == "video" {
		dist, reference = path, ref
	} else if _, err := os.Stat(dist); err != nil {
		res.Compare.VMAFError = "frame was not written"
		return
	} else if _, err := os.Stat(reference); err != nil {
		res.Compare.VMAFError = "frame was not written"
		return
	}
	probe, err := run(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-filters")
	if err != nil || !strings.Contains(probe, "libvmaf") {
		res.Compare.VMAFError = vmafMissing
		return
	}
	logPath := filepath.Join(work, "vmaf.json")
	graph := "[0:v][1:v]libvmaf=log_fmt=json:log_path=" + logPath + ":n_threads=4"
	limit := vmafFrameLimit
	if span == "clip" && res.Kind == "video" {
		limit = vmafClipLimit
	}
	vctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	text, runErr := run(vctx, "ffmpeg", "-nostdin", "-hide_banner", "-i", dist, "-i", reference, "-an", "-lavfi", graph, "-f", "null", "-")
	if runErr != nil {
		if errors.Is(vctx.Err(), context.DeadlineExceeded) {
			res.Compare.VMAFError = "vmaf timed out"
			return
		}
		msg := oneLine(text)
		if msg == "" {
			msg = runErr.Error()
		}
		res.Compare.VMAFError = "vmaf failed: " + msg
		return
	}
	mean, err := vmafMean(logPath)
	if err != nil {
		res.Compare.VMAFError = "vmaf failed: " + err.Error()
		return
	}
	rounded := math.Round(mean*10) / 10
	res.Compare.VMAF = &rounded
}

func vmafMean(path string) (float64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var doc map[string]any
	if json.Unmarshal(b, &doc) != nil {
		return 0, fmt.Errorf("bad vmaf log")
	}
	pooled, _ := doc["pooled_metrics"].(map[string]any)
	block, _ := pooled["vmaf"].(map[string]any)
	mean, ok := block["mean"].(float64)
	if !ok {
		return 0, fmt.Errorf("vmaf log has no mean")
	}
	return mean, nil
}

func fitResult(r Result) Result {
	for {
		b, err := json.MarshalIndent(r, "", "  ")
		if err != nil || len(b) <= maxResultBytes {
			return r
		}
		switch {
		case len(r.Text) > 0:
			r.Text = r.Text[:len(r.Text)-1]
		case len(r.Scene) > 0:
			r.Scene = r.Scene[:len(r.Scene)-1]
		case len(r.Codes) > 0:
			r.Codes = r.Codes[:len(r.Codes)-1]
		case len(r.FaceBoxes) > 0:
			r.FaceBoxes = r.FaceBoxes[:len(r.FaceBoxes)-1]
		case len(r.Samples) > 0:
			r.Samples = r.Samples[:len(r.Samples)-1]
		default:
			return r
		}
		r.Truncated = true
	}
}

func execCmd(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

var helperMu sync.Mutex

func helperBinary() (string, error) {
	helperMu.Lock()
	defer helperMu.Unlock()
	swiftc, err := exec.LookPath("swiftc")
	if err != nil {
		return "", fmt.Errorf("swiftc is not available")
	}
	sum := sha256.Sum256([]byte(visionSource))
	dir := cacheDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, helperTag+hex.EncodeToString(sum[:8]))
	if st, err := os.Stat(bin); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
		return bin, nil
	}
	src := filepath.Join(dir, "vision.swift")
	if err := os.WriteFile(src, []byte(visionSource), 0o644); err != nil {
		return "", err
	}
	tmp := bin + ".tmp"
	cmd := exec.Command(swiftc, "-swift-version", "5", "-O", "-o", tmp, src, "-framework", "Vision", "-framework", "AVFoundation", "-framework", "ImageIO", "-framework", "CoreGraphics", "-framework", "CoreMedia")
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(tmp)
		msg := oneLine(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("swiftc failed: %s", msg)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, bin); err != nil {
		return "", err
	}
	return bin, nil
}

func cacheDir() string {
	if w := strings.TrimSpace(os.Getenv("GOAGENT_WORKDIR")); w != "" {
		return filepath.Join(w, "cache")
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "goagent")
	}
	return filepath.Join(dir, "goagent")
}

func runVision(ctx context.Context, req visionReq) (Result, error) {
	bin, err := helperBinary()
	if err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}
	vctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(vctx, bin)
	cmd.Stdin = bytes.NewReader(body)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	runErr := cmd.Run()
	var got Result
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &got) != nil {
		msg := oneLine(errb.String())
		if msg == "" {
			msg = oneLine(out.String())
		}
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if msg == "" {
			msg = "cannot read frame"
		}
		return Result{}, fmt.Errorf("%s", msg)
	}
	if got.Error != "" {
		return got, errors.New(got.Error)
	}
	if runErr != nil {
		msg := oneLine(errb.String())
		if msg == "" {
			msg = runErr.Error()
		}
		return Result{}, fmt.Errorf("%s", msg)
	}
	return got, nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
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
