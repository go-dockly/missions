package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The camera COLMAP starts from. Global SfM needs a focal length to begin
// with: without one it guesses 1.2x the image width, rotation averaging then
// throws out good pairs and the model falls apart into pieces.
//
// Where it comes from, best first:
//  1. --camera-model / --camera-params
//  2. cameras.json, the cache of cameras COLMAP has calibrated before,
//     keyed by what the telemetry says about the camera (learned after
//     every good reconstruction, so the second flight starts calibrated)
//  3. the telemetry's 35 mm-equivalent focal length
//  4. DJI telemetry without one: DJI's wide cameras are all about 24 mm
//  5. nothing: COLMAP guesses, and the report says so

type Prior struct {
	Key    string    `json:"key,omitempty"` // cameras.json entry
	Model  string    `json:"model,omitempty"`
	Params []float64 `json:"params,omitempty"`
	Width  int       `json:"width"`
	Height int       `json:"height"`
	Single bool      `json:"single_camera"` // one camera for every image
	From   string    `json:"from"`
	Warn   []string  `json:"warnings,omitempty"`
}

type CameraEntry struct {
	Model      string    `json:"model"`
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	Params     []float64 `json:"params"`
	Dataset    string    `json:"learned_from"`
	Registered int       `json:"registered"`
	Images     int       `json:"images"`
	ReprojPx   float64   `json:"reprojection_px"`
	Updated    time.Time `json:"updated"`
}

type CameraCache map[string]CameraEntry

func readCameraCache(path string) (CameraCache, error) {
	c := CameraCache{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %w (fix or delete it)", path, err)
	}
	return c, nil
}

// cameraKey names a camera by what identifies it: the drone's aperture
// (f/1.7 is the Mini 3 / Mini 4 Pro family), the frame size (video modes
// crop the sensor differently) and the focal length when written.
func cameraKey(s SourceRecord) string {
	t := s.Telemetry
	if t == nil || t.FNumber <= 0 {
		return ""
	}
	key := fmt.Sprintf("%s f/%.1f %dx%d", t.Format, t.FNumber, s.Width, s.Height)
	if t.Focal35mm > 0 {
		key += fmt.Sprintf(" %gmm", t.Focal35mm)
	}
	return key
}

// djiDefaultFocal35 covers DJI telemetry without focal_len: the main
// cameras of the Mini, Air and Mavic lines are 22-24 mm equivalent, and
// COLMAP refines it anyway; it only has to be close.
const djiDefaultFocal35 = 24.0

// resolvePrior picks the starting camera for the images in selected.
func resolvePrior(m Manifest, selected []string, cache CameraCache, model, params string) (Prior, error) {
	var p Prior
	bySource := map[string]SourceRecord{}
	for _, s := range m.Sources {
		bySource[s.Path] = s
	}
	inSelection := map[string]bool{}
	for _, name := range selected {
		inSelection["images/"+name] = true
	}
	used := map[string]SourceRecord{}
	for _, f := range m.Frames {
		if inSelection[f.Path] {
			used[f.Source] = bySource[f.Source]
		}
	}
	if len(used) == 0 {
		return p, errors.New("no selected frame is in the manifest (re-run select)")
	}
	var sources []SourceRecord
	for _, s := range used {
		sources = append(sources, s)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Path < sources[j].Path })
	first := sources[0]
	p.Width, p.Height = first.Width, first.Height
	p.Key = cameraKey(first)

	// One camera for all images only when they surely share one.
	p.Single = true
	for _, s := range sources[1:] {
		if s.Width != first.Width || s.Height != first.Height || cameraKey(s) != p.Key || p.Key == "" {
			p.Single = false
		}
	}
	if !p.Single {
		p.Key = ""
		p.Warn = append(p.Warn, fmt.Sprintf("%d sources from different or unknown cameras: one camera per image, no focal prior", len(sources)))
	}
	for _, s := range sources {
		if t := s.Telemetry; t != nil && t.DZoomMax > 1.001 {
			p.Warn = append(p.Warn, fmt.Sprintf("%s used digital zoom (up to %.1fx): the focal length changes within the video", s.Path, t.DZoomMax))
		}
	}

	switch {
	case model != "" || params != "":
		if model == "" || params == "" {
			return p, errors.New("--camera-model and --camera-params go together")
		}
		values, err := parseParams(params)
		if err != nil {
			return p, err
		}
		p.Model, p.Params, p.From = model, values, "command line"
	case !p.Single:
		p.From = "none: COLMAP estimates each camera"
	case p.Key != "" && cache[p.Key].Width == p.Width && cache[p.Key].Height == p.Height:
		e := cache[p.Key]
		p.Model, p.Params = e.Model, e.Params
		p.From = fmt.Sprintf("cameras.json %q, calibrated on %s (%d/%d images, %.2f px)", p.Key, e.Dataset, e.Registered, e.Images, e.ReprojPx)
	case first.Telemetry != nil && (first.Telemetry.Focal35mm > 0 || first.Telemetry.Format == "dji"):
		focal35, from := first.Telemetry.Focal35mm, "telemetry"
		if focal35 <= 0 {
			focal35, from = djiDefaultFocal35, "DJI default"
		}
		// 35 mm equivalent over the 36 mm frame width. Video modes crop, so
		// this runs a few percent short; COLMAP refines it.
		f := focal35 * float64(p.Width) / 36
		p.Model = "SIMPLE_RADIAL"
		p.Params = []float64{round1(f), float64(p.Width) / 2, float64(p.Height) / 2, 0}
		p.From = fmt.Sprintf("estimate from %g mm equivalent (%s)", focal35, from)
	default:
		p.From = "none: COLMAP guesses the focal length (expect a weaker global mapping)"
	}
	return p, nil
}

func parseParams(s string) ([]float64, error) {
	var out []float64
	for _, part := range strings.Split(s, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return nil, fmt.Errorf("camera params %q: %w", s, err)
		}
		out = append(out, v)
	}
	return out, nil
}

func formatParams(v []float64) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(x, 'g', 10, 64)
	}
	return strings.Join(parts, ",")
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

func (p Prior) describe() string {
	if p.Model == "" {
		return p.From
	}
	return fmt.Sprintf("%s %s, from %s", p.Model, formatParams(p.Params), p.From)
}
