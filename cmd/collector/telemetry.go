package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Drone telemetry: DJI writes one subtitle entry per second (older models,
// "F/1.7, SS 190.06, ISO 100, ... GPS (lon, lat, n), D 10.90m, H 0.20m") or
// per frame (newer, "[iso: 100] [shutter: 1/400.0] [fnum: 1.7]
// [focal_len: 24.00] [latitude: ..] [rel_alt: ..]"), either as a mov_text
// stream inside the MP4 or as an .SRT beside it.
//
// Only a summary is kept, in the manifest: what identifies the camera
// (aperture, 35 mm-equivalent focal length, resolution), whether digital
// zoom was used (it changes the focal length mid-shot), and the height band
// flown. Coordinates are left out unless --keep-gps: these datasets live in
// a public repository, and a home flight's GPS is the home's address.

type Telemetry struct {
	Format    string   `json:"format"` // "dji"
	From      string   `json:"from"`   // "stream" or the .srt file name
	Samples   int      `json:"samples"`
	FNumber   float64  `json:"f_number,omitempty"`
	Focal35mm float64  `json:"focal_35mm,omitempty"` // only newer DJI models write it
	DZoomMax  float64  `json:"digital_zoom_max,omitempty"`
	ISO       float64  `json:"iso_median,omitempty"`
	Shutter   float64  `json:"shutter_median,omitempty"` // 1/x seconds
	HeightMin *float64 `json:"height_min_m,omitempty"`   // relative to take-off
	HeightMax *float64 `json:"height_max_m,omitempty"`
	HasGPS    bool     `json:"has_gps"`
	// Height above take-off over time, for scaling the model to metres
	// (align.go). Heights only: they say nothing about where the flight was.
	Heights   []HeightSample `json:"heights,omitempty"`
	Latitude  *float64       `json:"latitude,omitempty"` // --keep-gps only
	Longitude *float64       `json:"longitude,omitempty"`
}

type HeightSample struct {
	MS int64   `json:"ms"` // video time at the entry's start
	M  float64 `json:"m"`
}

type telemetrySample struct {
	startMS                          int64
	hasTime                          bool
	fnum, shutter, iso, dzoom, focal float64
	lat, lon, height                 float64
	hasGPS, hasHeight                bool
}

func runTelemetry(args []string) error {
	flags := flag.NewFlagSet("telemetry", flag.ContinueOnError)
	input := flags.String("input", "", "the video directory extract was run on")
	dataset := flags.String("dataset", "", "dataset directory")
	keepGPS := flags.Bool("keep-gps", false, "store the median position (left out by default: datasets are public)")
	ffmpeg := flags.String("ffmpeg", "ffmpeg", "ffmpeg executable")
	ffprobe := flags.String("ffprobe", "ffprobe", "ffprobe executable")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *input == "" || *dataset == "" {
		return errors.New("--input and --dataset are required")
	}
	manifestPath := filepath.Join(*dataset, "manifest.json")
	m, err := readManifest(manifestPath)
	if err != nil {
		return err
	}
	for i := range m.Sources {
		src := &m.Sources[i]
		video := filepath.Join(*input, filepath.FromSlash(src.Path))
		if _, err := os.Stat(video); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", src.Path, err)
			continue
		}
		t, err := readTelemetry(*ffmpeg, *ffprobe, video, *keepGPS)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", src.Path, err)
			continue
		}
		src.Telemetry = t
		fmt.Printf("%s: %s\n", src.Path, telemetryLine(t))
	}
	return writeJSON(manifestPath, m)
}

// readTelemetry returns nil, nil for a video without telemetry.
func readTelemetry(ffmpeg, ffprobe, video string, keepGPS bool) (*Telemetry, error) {
	text, from, err := telemetryText(ffmpeg, ffprobe, video)
	if err != nil || text == "" {
		return nil, err
	}
	samples := parseDJISubtitles(text)
	if len(samples) == 0 {
		return nil, nil
	}
	t := summarise(samples, keepGPS)
	t.From = from
	return t, nil
}

// telemetryText prefers an .SRT beside the video (DJI's "video captions"),
// then the first subtitle stream in the file.
func telemetryText(ffmpeg, ffprobe, video string) (string, string, error) {
	base := strings.TrimSuffix(video, filepath.Ext(video))
	for _, ext := range []string{".SRT", ".srt"} {
		if data, err := os.ReadFile(base + ext); err == nil {
			return string(data), filepath.Base(base + ext), nil
		}
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "s",
		"-show_entries", "stream=index", "-of", "csv=p=0", video).Output()
	if err != nil {
		return "", "", fmt.Errorf("ffprobe: %w", err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", "", nil
	}
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-i", video, "-map", "0:s:0", "-f", "srt", "-")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("reading subtitle stream: %w: %s", err, lastLine(stderr.String()))
	}
	return stdout.String(), "stream", nil
}

var (
	srtTags   = regexp.MustCompile(`<[^>]*>`)
	reFNum    = regexp.MustCompile(`(?i)(?:\bF/|\[fnum\s*:\s*)([0-9.]+)`)
	reShutter = regexp.MustCompile(`(?i)(?:\bSS\s+|\[shutter\s*:\s*1/)([0-9.]+)`)
	reISO     = regexp.MustCompile(`(?i)(?:\bISO\s+|\[iso\s*:\s*)([0-9.]+)`)
	reDZoom   = regexp.MustCompile(`(?i)(?:\bDZOOM\s+|\[dzoom_ratio\s*:\s*)([0-9.]+)`)
	reFocal   = regexp.MustCompile(`(?i)\[focal_len\s*:\s*([0-9.]+)`)
	reGPS     = regexp.MustCompile(`(?i)\bGPS\s*\(\s*(-?[0-9.]+)\s*,\s*(-?[0-9.]+)`)
	reLat     = regexp.MustCompile(`(?i)\[latitude\s*:\s*(-?[0-9.]+)`)
	reLon     = regexp.MustCompile(`(?i)\[longt?itude\s*:\s*(-?[0-9.]+)`) // DJI spells it both ways
	reHeight  = regexp.MustCompile(`(?i)(?:\bH\s+|\[rel_alt\s*:\s*)(-?[0-9.]+)`)
	reSRTTime = regexp.MustCompile(`(\d+):(\d+):(\d+)[,.](\d+)\s*-->`)
)

// parseDJISubtitles reads SRT text into one sample per entry that carries
// any camera field; other subtitles (a title, a timestamp) are skipped.
func parseDJISubtitles(text string) []telemetrySample {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var out []telemetrySample
	for _, block := range strings.Split(text, "\n\n") {
		body := srtTags.ReplaceAllString(block, " ")
		var s telemetrySample
		found := false
		num := func(re *regexp.Regexp) (float64, bool) {
			m := re.FindStringSubmatch(body)
			if m == nil {
				return 0, false
			}
			v, err := strconv.ParseFloat(m[1], 64)
			return v, err == nil
		}
		if v, ok := num(reFNum); ok {
			s.fnum, found = v, true
			if s.fnum >= 20 { // Phantom-era "fnum: 280" is f/2.8
				s.fnum /= 100
			}
		}
		if v, ok := num(reShutter); ok {
			s.shutter, found = v, true
		}
		if v, ok := num(reISO); ok {
			s.iso, found = v, true
		}
		if v, ok := num(reDZoom); ok {
			s.dzoom, found = v, true
			if s.dzoom >= 100 { // "dzoom_ratio: 10000" is 1.0x
				s.dzoom /= 10000
			}
		}
		if v, ok := num(reFocal); ok {
			s.focal, found = v, true
			if s.focal >= 100 { // "focal_len: 240" is 24 mm
				s.focal /= 10
			}
		}
		if m := reGPS.FindStringSubmatch(body); m != nil {
			// The old format is (longitude, latitude, satellites).
			lon, err1 := strconv.ParseFloat(m[1], 64)
			lat, err2 := strconv.ParseFloat(m[2], 64)
			if err1 == nil && err2 == nil && (lat != 0 || lon != 0) {
				s.lat, s.lon, s.hasGPS = lat, lon, true
			}
		} else if lat, ok := num(reLat); ok {
			if lon, ok := num(reLon); ok && (lat != 0 || lon != 0) {
				s.lat, s.lon, s.hasGPS = lat, lon, true
			}
		}
		if v, ok := num(reHeight); ok {
			s.height, s.hasHeight = v, true
		}
		if m := reSRTTime.FindStringSubmatch(block); m != nil {
			h, _ := strconv.Atoi(m[1])
			mi, _ := strconv.Atoi(m[2])
			sec, _ := strconv.Atoi(m[3])
			ms, _ := strconv.Atoi((m[4] + "00")[:3])
			s.startMS = int64(((h*60+mi)*60+sec)*1000 + ms)
			s.hasTime = true
		}
		if found {
			out = append(out, s)
		}
	}
	return out
}

func summarise(samples []telemetrySample, keepGPS bool) *Telemetry {
	t := &Telemetry{Format: "dji", Samples: len(samples)}
	pick := func(get func(telemetrySample) (float64, bool)) []float64 {
		var v []float64
		for _, s := range samples {
			if x, ok := get(s); ok {
				v = append(v, x)
			}
		}
		sort.Float64s(v)
		return v
	}
	positive := func(f func(telemetrySample) float64) func(telemetrySample) (float64, bool) {
		return func(s telemetrySample) (float64, bool) { x := f(s); return x, x > 0 }
	}
	median := func(v []float64) float64 {
		if len(v) == 0 {
			return 0
		}
		return v[len(v)/2]
	}
	t.FNumber = median(pick(positive(func(s telemetrySample) float64 { return s.fnum })))
	t.Focal35mm = median(pick(positive(func(s telemetrySample) float64 { return s.focal })))
	t.ISO = median(pick(positive(func(s telemetrySample) float64 { return s.iso })))
	t.Shutter = median(pick(positive(func(s telemetrySample) float64 { return s.shutter })))
	if z := pick(positive(func(s telemetrySample) float64 { return s.dzoom })); len(z) > 0 {
		t.DZoomMax = z[len(z)-1]
	}
	if h := pick(func(s telemetrySample) (float64, bool) { return s.height, s.hasHeight }); len(h) > 0 {
		lo, hi := h[0], h[len(h)-1]
		t.HeightMin, t.HeightMax = &lo, &hi
	}
	for _, s := range samples {
		if s.hasHeight && s.hasTime {
			t.Heights = append(t.Heights, HeightSample{MS: s.startMS, M: s.height})
		}
	}
	lats := pick(func(s telemetrySample) (float64, bool) { return s.lat, s.hasGPS })
	t.HasGPS = len(lats) > 0
	if t.HasGPS && keepGPS {
		lat := median(lats)
		lon := median(pick(func(s telemetrySample) (float64, bool) { return s.lon, s.hasGPS }))
		t.Latitude, t.Longitude = &lat, &lon
	}
	return t
}

func telemetryLine(t *Telemetry) string {
	if t == nil {
		return "no telemetry"
	}
	parts := []string{fmt.Sprintf("%s telemetry (%s, %d samples)", t.Format, t.From, t.Samples)}
	if t.FNumber > 0 {
		parts = append(parts, fmt.Sprintf("f/%.1f", t.FNumber))
	}
	if t.Focal35mm > 0 {
		parts = append(parts, fmt.Sprintf("%.0f mm equiv.", t.Focal35mm))
	}
	if t.DZoomMax > 1.001 {
		parts = append(parts, fmt.Sprintf("digital zoom up to %.1fx", t.DZoomMax))
	}
	if t.HeightMin != nil {
		parts = append(parts, fmt.Sprintf("height %.1f–%.1f m", *t.HeightMin, *t.HeightMax))
	}
	if t.Shutter > 0 {
		parts = append(parts, fmt.Sprintf("shutter 1/%.0f", t.Shutter))
	}
	return strings.Join(parts, ", ")
}
