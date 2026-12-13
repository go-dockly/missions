package main

import (
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The positions here are made up; tests never use a real flight's.
const djiOldSRT = `1
00:00:00,000 --> 00:00:01,000
F/1.7, SS 190.06, ISO 100, EV 0, DZOOM 1.000, GPS (10.0001, 50.0002, 23), D 10.90m, H 0.20m, H.S 0.00m/s, V.S -0.00m/s


2
00:00:01,000 --> 00:00:02,000
F/1.7, SS 183.98, ISO 100, EV 0, DZOOM 1.000, GPS (10.0001, 50.0002, 23), D 10.89m, H 1.70m, H.S 0.00m/s, V.S -0.00m/s

3
00:00:02,000 --> 00:00:03,000
F/1.7, SS 183.98, ISO 200, EV 0, DZOOM 1.000, GPS (10.0003, 50.0004, 23), D 10.85m, H 2.10m, H.S 0.00m/s, V.S -0.00m/s
`

const djiNewSRT = "1\r\n00:00:00,000 --> 00:00:00,033\r\n<font size=\"28\">FrameCnt: 1, DiffTime: 33ms\r\n2024-05-06 12:00:00.123\r\n" +
	"[iso: 110] [shutter: 1/400.0] [fnum: 2.8] [ev: 0] [color_md: default] [focal_len: 24.00] [dzoom_ratio: 10000, delta:0] " +
	"[latitude: 50.000100] [longtitude: 10.000200] [rel_alt: 30.500 abs_alt: 120.2] [ct: 5500] </font>\r\n\r\n" +
	"2\r\n00:00:00,033 --> 00:00:00,066\r\n<font size=\"28\">FrameCnt: 2\r\n" +
	"[iso: 110] [shutter: 1/400.0] [fnum: 2.8] [focal_len: 24.00] [dzoom_ratio: 20000, delta:0] " +
	"[latitude: 50.000100] [longtitude: 10.000200] [rel_alt: 42.000 abs_alt: 131.7] </font>\r\n"

func TestParseDJIOld(t *testing.T) {
	s := parseDJISubtitles(djiOldSRT)
	if len(s) != 3 {
		t.Fatalf("samples = %d, want 3", len(s))
	}
	if s[0].fnum != 1.7 || s[0].shutter != 190.06 || s[0].iso != 100 || s[0].dzoom != 1 {
		t.Errorf("first sample %+v", s[0])
	}
	// GPS (longitude, latitude, satellites)
	if !s[0].hasGPS || s[0].lat != 50.0002 || s[0].lon != 10.0001 {
		t.Errorf("gps %+v", s[0])
	}
	if !s[1].hasHeight || s[1].height != 1.7 {
		t.Errorf("height %+v", s[1])
	}
	sum := summarise(s, false)
	if sum.FNumber != 1.7 || sum.Focal35mm != 0 || !sum.HasGPS || sum.Latitude != nil {
		t.Errorf("summary %+v", sum)
	}
	if *sum.HeightMin != 0.2 || *sum.HeightMax != 2.1 {
		t.Errorf("height band %v..%v", *sum.HeightMin, *sum.HeightMax)
	}
	if kept := summarise(s, true); kept.Latitude == nil || *kept.Latitude != 50.0002 {
		t.Errorf("--keep-gps lost the position: %+v", kept)
	}
}

func TestParseDJINew(t *testing.T) {
	s := parseDJISubtitles(djiNewSRT)
	if len(s) != 2 {
		t.Fatalf("samples = %d, want 2", len(s))
	}
	if s[0].fnum != 2.8 || s[0].focal != 24 || s[0].shutter != 400 || s[0].iso != 110 {
		t.Errorf("first sample %+v", s[0])
	}
	if s[0].dzoom != 1 || s[1].dzoom != 2 {
		t.Errorf("dzoom %v %v", s[0].dzoom, s[1].dzoom)
	}
	if !s[0].hasGPS || s[0].lon != 10.0002 || s[1].height != 42 {
		t.Errorf("position %+v", s[0])
	}
	sum := summarise(s, false)
	if sum.DZoomMax != 2 || sum.Focal35mm != 24 {
		t.Errorf("summary %+v", sum)
	}
}

func TestParseIgnoresPlainSubtitles(t *testing.T) {
	if s := parseDJISubtitles("1\n00:00:00,000 --> 00:00:02,000\nHello there\n"); len(s) != 0 {
		t.Errorf("a plain subtitle parsed as telemetry: %+v", s)
	}
}

// TestTelemetryFromStream muxes the old format into an MP4 as mov_text, the
// way the Mini writes it, and reads it back through ffmpeg.
func TestTelemetryFromStream(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	srt := filepath.Join(dir, "in.srt")
	if err := os.WriteFile(srt, []byte(djiOldSRT), 0o644); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "DJI_0001.MP4")
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=gray:s=64x36:d=3",
		"-i", srt, "-map", "0", "-map", "1", "-c:v", "mpeg4", "-c:s", "mov_text", video).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	tel, err := readTelemetry("ffmpeg", "ffprobe", video, false)
	if err != nil || tel == nil {
		t.Fatalf("telemetry = %+v, %v", tel, err)
	}
	if tel.From != "stream" || tel.Samples != 3 || tel.FNumber != 1.7 {
		t.Errorf("telemetry %+v", tel)
	}
	// An .SRT beside the video wins over the stream.
	if err := os.WriteFile(filepath.Join(dir, "DJI_0001.SRT"), []byte(djiNewSRT), 0o644); err != nil {
		t.Fatal(err)
	}
	tel, _ = readTelemetry("ffmpeg", "ffprobe", video, false)
	if tel == nil || tel.From != "DJI_0001.SRT" || tel.FNumber != 2.8 {
		t.Errorf("sidecar telemetry %+v", tel)
	}
}

func manifestWith(sources ...SourceRecord) (Manifest, []string) {
	var m Manifest
	var selected []string
	for _, s := range sources {
		m.Sources = append(m.Sources, s)
		id := sourceID(s.Path)
		for i := 0; i < 3; i++ {
			name := id + "_00000" + string(rune('0'+i)) + ".jpg"
			m.Frames = append(m.Frames, FrameRecord{Path: "images/" + name, Source: s.Path})
			selected = append(selected, name)
		}
	}
	return m, selected
}

func mini(path string) SourceRecord {
	return SourceRecord{Path: path, Width: 1920, Height: 1080,
		Telemetry: &Telemetry{Format: "dji", FNumber: 1.7}}
}

func TestPriorEstimate(t *testing.T) {
	m, sel := manifestWith(mini("DJI_0003.MP4"))
	p, err := resolvePrior(m, sel, CameraCache{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Single || p.Key != "dji f/1.7 1920x1080" || p.Model != "SIMPLE_RADIAL" {
		t.Fatalf("prior %+v", p)
	}
	// 24 mm equivalent over 36 mm at 1920 px: 1280 px.
	if p.Params[0] != 1280 || p.Params[1] != 960 || p.Params[2] != 540 {
		t.Errorf("params %v", p.Params)
	}
	if !strings.Contains(p.From, "DJI default") {
		t.Errorf("from %q", p.From)
	}
}

func TestPriorFromCache(t *testing.T) {
	m, sel := manifestWith(mini("DJI_0003.MP4"))
	cache := CameraCache{"dji f/1.7 1920x1080": {Model: "SIMPLE_RADIAL", Width: 1920, Height: 1080,
		Params: []float64{1407.66, 960, 540, 0.0328}, Dataset: "missions/home", Registered: 363, Images: 418, ReprojPx: 0.73}}
	p, err := resolvePrior(m, sel, cache, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Params[0] != 1407.66 || !strings.Contains(p.From, "missions/home") {
		t.Errorf("prior %+v", p)
	}
	// A cache entry for another frame size is not used.
	cache["dji f/1.7 1920x1080"] = CameraEntry{Model: "SIMPLE_RADIAL", Width: 3840, Height: 2160, Params: []float64{2815, 1920, 1080, 0}}
	p, _ = resolvePrior(m, sel, cache, "", "")
	if p.Params[0] != 1280 {
		t.Errorf("used a cache entry of another size: %+v", p)
	}
}

func TestPriorMixedSources(t *testing.T) {
	yt := SourceRecord{Path: "aerial/youtube.mp4", Width: 1280, Height: 720}
	m, sel := manifestWith(mini("DJI_0003.MP4"), yt)
	p, err := resolvePrior(m, sel, CameraCache{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Single || p.Model != "" || len(p.Warn) == 0 {
		t.Errorf("mixed sources shared a camera: %+v", p)
	}
	// Two flights of the same drone and mode do share one.
	m, sel = manifestWith(mini("DJI_0003.MP4"), mini("DJI_0004.MP4"))
	if p, _ = resolvePrior(m, sel, CameraCache{}, "", ""); !p.Single || p.Model == "" {
		t.Errorf("same camera not shared: %+v", p)
	}
}

func TestPriorOverride(t *testing.T) {
	m, sel := manifestWith(SourceRecord{Path: "clip.mp4", Width: 1920, Height: 1080})
	p, err := resolvePrior(m, sel, CameraCache{}, "OPENCV", "1408,1408,960,540,0.03,0,0,0")
	if err != nil {
		t.Fatal(err)
	}
	if p.Model != "OPENCV" || len(p.Params) != 8 || p.From != "command line" {
		t.Errorf("prior %+v", p)
	}
	if _, err := resolvePrior(m, sel, CameraCache{}, "OPENCV", ""); err == nil {
		t.Error("model without params accepted")
	}
	// No telemetry, no override: no prior, said so.
	if p, _ = resolvePrior(m, sel, CameraCache{}, "", ""); p.Model != "" || !strings.Contains(p.From, "guesses") {
		t.Errorf("prior %+v", p)
	}
}

func TestParseModelStats(t *testing.T) {
	log := `I20261212 17:40:15.712576 model.cc:434] Rigs: 1
I20261212 17:40:15.713037 model.cc:435] Cameras: 1
I20261212 17:40:15.713045 model.cc:440] Registered images: 363
I20261212 17:40:15.713048 model.cc:442] Points: 48536
I20261212 17:40:15.713049 model.cc:443] Observations: 195026
I20261212 17:40:15.713064 model.cc:445] Mean track length: 4.018172
I20261212 17:40:15.713079 model.cc:450] Mean reprojection error: 0.732446px`
	s, err := parseModelStats(log)
	if err != nil {
		t.Fatal(err)
	}
	if s.Registered != 363 || s.Points != 48536 || math.Abs(s.ReprojPx-0.732446) > 1e-9 || s.TrackLen < 4 {
		t.Errorf("stats %+v", s)
	}
}

func TestParseCameras(t *testing.T) {
	c, err := parseCameras("# Camera list\n# Number of cameras: 1\n1 SIMPLE_RADIAL 1920 1080 1407.6649779045974 960 540 0.032804325119524573\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c) != 1 || c[0].Model != "SIMPLE_RADIAL" || c[0].Width != 1920 || len(c[0].Params) != 4 || c[0].Params[0] < 1407 {
		t.Errorf("cameras %+v", c)
	}
}

// fakeColmap stands in for colmap 4: each command writes what the real one
// would and appends its name to calls.log. A model's size comes from a
// "registered" file in it, which model_analyzer reports.
const fakeColmap = `#!/bin/sh
cmd="$1"; shift
echo "$cmd" >> "$FAKE_DIR/calls.log"
arg() { key="$1"; shift; while [ $# -gt 0 ]; do if [ "$1" = "$key" ]; then echo "$2"; return; fi; shift; done; }
model() { mkdir -p "$1"; echo "$2" > "$1/registered"; : > "$1/cameras.bin"; : > "$1/images.bin"; : > "$1/points3D.bin"; }
case "$cmd" in
  -h) echo "COLMAP 4.2.1 (fake)";;
  feature_extractor)
    echo "$@" > "$FAKE_DIR/extractor.args"; : > "$(arg --database_path "$@")";;
  sequential_matcher|exhaustive_matcher) echo "$@" > "$FAKE_DIR/matcher.args"; echo "Processing image [1/4]";;
  global_mapper)
    out=$(arg --output_path "$@")
    model "$out/0" "$FAKE_GLOBAL"; model "$out/1" 3
    echo "E global_pipeline.cc:190] Global mapping failed"; exit 1;;
  mapper)
    out=$(arg --output_path "$@"); model "$out/0" "$FAKE_INCREMENTAL";;
  model_analyzer)
    p=$(arg --path "$@"); n=$(cat "$p/registered")
    echo "I model.cc:440] Registered images: $n" >&2
    echo "I model.cc:442] Points: 1000" >&2
    echo "I model.cc:450] Mean reprojection error: 0.7px" >&2;;
  image_undistorter)
    arg --input_path "$@" > "$FAKE_DIR/undistort.input"
    out=$(arg --output_path "$@"); mkdir -p "$out/images" "$out/sparse" "$out/stereo"
    cp "$(arg --input_path "$@")"/*.bin "$out/sparse/"; : > "$out/run-colmap-geometric.sh";;
  model_converter)
    out=$(arg --output_path "$@"); mkdir -p "$out"
    printf '# Camera list\n1 SIMPLE_RADIAL 1920 1080 1407.5 960 540 0.033\n' > "$out/cameras.txt"
    if [ -n "$FAKE_IMAGES" ]; then cp "$FAKE_IMAGES" "$out/images.txt"; else : > "$out/images.txt"; fi
    : > "$out/points3D.txt";;
  model_transformer)
    out=$(arg --output_path "$@"); mkdir -p "$out"; cp "$(arg --input_path "$@")"/*.bin "$out/"
    cp "$(arg --transform_path "$@")" "$FAKE_DIR/transform.used";;
  *) echo "unknown command $cmd" >&2; exit 2;;
esac
`

func fakeDataset(t *testing.T, n int) (dir, bin string) {
	t.Helper()
	root := t.TempDir()
	bin = filepath.Join(root, "colmap")
	if err := os.WriteFile(bin, []byte(fakeColmap), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DIR", root)
	dir = filepath.Join(root, "dataset")
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := mini("DJI_0003.MP4")
	low, high := 0.1, 1.9
	src.Telemetry.HeightMin, src.Telemetry.HeightMax = &low, &high
	m := Manifest{Sources: []SourceRecord{src}}
	var list strings.Builder
	for i := 0; i < n; i++ {
		name := "dji_0003_x_" + string(rune('a'+i)) + ".jpg"
		m.Frames = append(m.Frames, FrameRecord{Path: "images/" + name, Source: src.Path})
		list.WriteString(name + "\n")
	}
	if err := writeJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "selected.txt"), []byte(list.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, bin
}

func calls(t *testing.T) string {
	data, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
	os.Remove(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
	var out []string
	for _, c := range strings.Fields(string(data)) {
		if c != "-h" && c != "model_analyzer" && c != "model_converter" {
			out = append(out, c)
		}
	}
	return strings.Join(out, " ")
}

func TestReconstructFallsBackAndLearns(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir, bin := fakeDataset(t, 10)
	t.Setenv("FAKE_GLOBAL", "7") // 70%: under --min-registered
	t.Setenv("FAKE_INCREMENTAL", "10")
	cameras := filepath.Join(filepath.Dir(dir), "cameras.json")
	o := reconstructOptions{dataset: dir, out: filepath.Join(dir, "recon"), colmapBin: bin, mapper: "auto",
		cameras: cameras, overlap: 20, minShare: 0.9, learn: true}

	rep, err := reconstruct(o, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := calls(t); got != "feature_extractor sequential_matcher global_mapper mapper image_undistorter" {
		t.Errorf("stages run: %s", got)
	}
	args, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "extractor.args"))
	if !strings.Contains(string(args), "--ImageReader.camera_params 1280,960,540,0") ||
		!strings.Contains(string(args), "--ImageReader.single_camera 1") {
		t.Errorf("feature_extractor args: %s", args)
	}
	if rep.Mapper != "incremental" || rep.Best.Registered != 10 || rep.Coverage != 1 {
		t.Errorf("chose %s with %d", rep.Mapper, rep.Best.Registered)
	}
	if len(rep.Models) != 3 {
		t.Errorf("models %d, want 3 (2 global + 1 incremental)", len(rep.Models))
	}
	model := filepath.Join(dir, "recon", "undistorted", "sparse", "0")
	if !exists(filepath.Join(model, "cameras.txt")) || exists(filepath.Join(model, "cameras.bin")) {
		t.Error("undistorted model is not a text model in sparse/0")
	}
	if exists(filepath.Join(dir, "recon", "undistorted", "stereo")) {
		t.Error("dense-reconstruction leftovers kept")
	}
	if rep.Camera == nil || rep.Camera.Params[0] != 1407.5 {
		t.Errorf("calibrated camera %+v", rep.Camera)
	}
	found := false
	for _, a := range rep.Advice {
		found = found || strings.Contains(a, "within 1.8 m of height")
	}
	if !found {
		t.Errorf("no height-band advice: %v", rep.Advice)
	}

	// Learned: the next run starts from the calibrated camera...
	cache, err := readCameraCache(cameras)
	if err != nil || cache["dji f/1.7 1920x1080"].Params[0] != 1407.5 {
		t.Fatalf("cameras.json %+v, %v", cache, err)
	}
	// ...but a refinement learned from this very dataset does not make it
	// match again: every stage is skipped, with the prior it used.
	rep, err = reconstruct(o, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := calls(t); got != "" {
		t.Errorf("re-run after learning ran: %s", got)
	}
	if rep.Prior.Params[0] != 1280 || !strings.Contains(rep.Prior.From, "kept") {
		t.Errorf("re-run prior %+v", rep.Prior)
	}
	// --force starts over from the learned camera.
	o.force = true
	if rep, err = reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	o.force = false
	args, _ = os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "extractor.args"))
	if got := calls(t); !strings.HasPrefix(got, "feature_extractor") || !strings.Contains(string(args), "camera_params 1407.5,") {
		t.Errorf("--force: %s with %s", got, args)
	}
	// A new selection redoes it.
	os.WriteFile(filepath.Join(dir, "selected.txt"), []byte("dji_0003_x_a.jpg\ndji_0003_x_b.jpg\n"), 0o644)
	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := calls(t); !strings.HasPrefix(got, "feature_extractor") {
		t.Errorf("new selection did not redo features: %s", got)
	}
}

func TestReconstructGlobalEnough(t *testing.T) {
	dir, bin := fakeDataset(t, 10)
	t.Setenv("FAKE_GLOBAL", "10")
	t.Setenv("FAKE_INCREMENTAL", "10")
	o := reconstructOptions{dataset: dir, out: filepath.Join(dir, "recon"), colmapBin: bin, mapper: "auto",
		cameras: filepath.Join(filepath.Dir(dir), "cameras.json"), overlap: 20, minShare: 0.9, learn: false}
	rep, err := reconstruct(o, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := calls(t); strings.Contains(got, " mapper") {
		t.Errorf("incremental mapper ran although global held every image: %s", got)
	}
	if rep.Mapper != "global" {
		t.Errorf("mapper %s", rep.Mapper)
	}
	if exists(o.cameras) {
		t.Error("--learn=false wrote cameras.json")
	}
}

func TestReconstructExhaustiveMatcher(t *testing.T) {
	dir, bin := fakeDataset(t, 10)
	t.Setenv("FAKE_GLOBAL", "10")
	t.Setenv("FAKE_INCREMENTAL", "10")
	o := reconstructOptions{dataset: dir, out: filepath.Join(dir, "recon"), colmapBin: bin, mapper: "auto",
		cameras: filepath.Join(filepath.Dir(dir), "cameras.json"), overlap: 20, minShare: 0.9}
	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	calls(t)
	o.matcher = "exhaustive"
	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := calls(t); !strings.HasPrefix(got, "feature_extractor exhaustive_matcher global_mapper") {
		t.Errorf("switching to exhaustive ran: %s", got)
	}
	o.matcher = "loops"
	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := calls(t); !strings.HasPrefix(got, "feature_extractor sequential_matcher") {
		t.Errorf("switching to loops ran: %s", got)
	}
	o.vocabTree = "/trees/v.bin"
	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := calls(t); !strings.HasPrefix(got, "feature_extractor sequential_matcher") {
		t.Errorf("a new vocabulary tree did not match again: %s", got)
	}
	args, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "matcher.args"))
	if !strings.Contains(string(args), "--SequentialMatching.loop_detection 1") || !strings.Contains(string(args), "vocab_tree_path /trees/v.bin") {
		t.Errorf("loops matcher args: %s", args)
	}
	o.matcher = "pairs"
	if _, err := reconstruct(o, io.Discard); err == nil {
		t.Error("unknown matcher accepted")
	}
}

func TestProgressText(t *testing.T) {
	for line, want := range map[string]string{
		"I pairing.cc:562] Processing image [416/418]":        "416/418",
		"I pairing.cc:301] Processing block [3/9, 7/9]":       "block 25/81 (31%)",
		"I feature_extractor.cc:257] Processed file [12/418]": "12/418",
	} {
		m := colmapProgress.FindStringSubmatch(line)
		if m == nil {
			t.Errorf("%q: no progress found", line)
			continue
		}
		if got := progressText(m); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

func TestReconstructAligns(t *testing.T) {
	_, bin := fakeDataset(t, 1)
	model, m, _ := syntheticFlight(t, 60, true, 3, func(i int) float64 { return 2 + float64(i)/5 }) // climbing 0.8 m/s
	t.Setenv("FAKE_IMAGES", filepath.Join(model, "images.txt"))
	dir := filepath.Join(t.TempDir(), "flight")
	os.MkdirAll(filepath.Join(dir, "images"), 0o755)
	writeJSON(filepath.Join(dir, "manifest.json"), m)
	var list strings.Builder
	for _, f := range m.Frames {
		list.WriteString(strings.TrimPrefix(f.Path, "images/") + "\n")
	}
	os.WriteFile(filepath.Join(dir, "selected.txt"), []byte(list.String()), 0o644)
	t.Setenv("FAKE_GLOBAL", "60")
	t.Setenv("FAKE_INCREMENTAL", "60")
	o := reconstructOptions{dataset: dir, out: filepath.Join(dir, "recon"), colmapBin: bin, mapper: "auto",
		cameras: filepath.Join(t.TempDir(), "cameras.json"), overlap: 20, minShare: 0.9, align: true}

	rep, err := reconstruct(o, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Alignment == nil || !rep.Alignment.Metric || math.Abs(rep.Alignment.Sim3.S-3) > 0.05 {
		t.Fatalf("alignment %+v", rep.Alignment)
	}
	if got := calls(t); !strings.Contains(got, "model_transformer image_undistorter") {
		t.Errorf("stages: %s", got)
	}
	used, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "transform.used"))
	if strings.TrimSpace(string(used)) != rep.Alignment.Sim3.String() {
		t.Errorf("model_transformer got %q", used)
	}
	in, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "undistort.input"))
	if filepath.Base(strings.TrimSpace(string(in))) != "aligned" {
		t.Errorf("undistorted %s, not the aligned model", in)
	}
	if !exists(filepath.Join(dir, "recon", "aligned.sim3")) {
		t.Error("no aligned.sim3 for align-ply")
	}

	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := calls(t); got != "" {
		t.Errorf("unchanged run ran: %s", got)
	}

	o.align = false
	if _, err := reconstruct(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := calls(t); got != "image_undistorter" {
		t.Errorf("turning alignment off ran: %q", got)
	}
	if exists(filepath.Join(dir, "recon", "aligned.sim3")) {
		t.Error("aligned.sim3 left behind for an unaligned model")
	}
}
