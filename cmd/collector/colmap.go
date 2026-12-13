package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// colmap runs the colmap binary one stage at a time. Its log (thousands of
// lines) goes to <out>/logs/<stage>.log; the terminal gets one progress line
// every few seconds and, on failure, the log's tail.
type colmap struct {
	bin    string
	logDir string
	out    io.Writer
}

// Progress: "[12/418]" (extraction, sequential matching, mapping) or
// "[3/9, 7/9]" (exhaustive matching, block row and column).
var colmapProgress = regexp.MustCompile(`\[(\d+)/(\d+)(?:,\s*(\d+)/(\d+))?\]`)

func progressText(m []string) string {
	if m[3] == "" {
		return m[1] + "/" + m[2]
	}
	row, _ := strconv.Atoi(m[1])
	rows, _ := strconv.Atoi(m[2])
	col, _ := strconv.Atoi(m[3])
	cols, _ := strconv.Atoi(m[4])
	if rows == 0 || cols == 0 {
		return m[0]
	}
	done := float64((row-1)*cols+col) / float64(rows*cols)
	return fmt.Sprintf("block %d/%d (%.0f%%)", (row-1)*cols+col, rows*cols, done*100)
}

func (c colmap) run(stage string, args ...string) error {
	if err := os.MkdirAll(c.logDir, 0o755); err != nil {
		return err
	}
	logPath := filepath.Join(c.logDir, stage+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	fmt.Fprintf(logFile, "$ %s %s\n", c.bin, strings.Join(args, " "))

	cmd := exec.Command(c.bin, args...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	start := time.Now()
	fmt.Fprintf(c.out, "  %-12s colmap %s\n", stage, args[0])
	if err := cmd.Start(); err != nil {
		pw.Close()
		return fmt.Errorf("%s: %w", stage, err)
	}
	done := make(chan []string)
	go func() {
		var tail []string
		last := time.Now()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			fmt.Fprintln(logFile, line)
			tail = append(tail, line)
			if len(tail) > 15 {
				tail = tail[1:]
			}
			if m := colmapProgress.FindStringSubmatch(line); m != nil && time.Since(last) > 10*time.Second {
				fmt.Fprintf(c.out, "  %-12s %s after %s\n", "", progressText(m), time.Since(start).Round(time.Second))
				last = time.Now()
			}
		}
		io.Copy(io.Discard, pr)
		done <- tail
	}()
	err = cmd.Wait()
	pw.Close()
	tail := <-done
	if err != nil {
		return fmt.Errorf("%s failed (%w); log: %s\n%s", stage, err, logPath, strings.Join(tail, "\n"))
	}
	fmt.Fprintf(c.out, "  %-12s done in %s\n", "", time.Since(start).Round(time.Second))
	return nil
}

func (c colmap) version() string {
	out, _ := exec.Command(c.bin, "-h").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "COLMAP") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// ModelStats is one reconstruction, from colmap model_analyzer.
type ModelStats struct {
	Path       string  `json:"path"`
	Registered int     `json:"registered"`
	Points     int     `json:"points"`
	ReprojPx   float64 `json:"reprojection_px"`
	TrackLen   float64 `json:"mean_track_length"`
}

var (
	reRegistered = regexp.MustCompile(`Registered images:\s*(\d+)`)
	rePoints     = regexp.MustCompile(`\bPoints:\s*(\d+)`)
	reReproj     = regexp.MustCompile(`Mean reprojection error:\s*([0-9.]+)`)
	reTrack      = regexp.MustCompile(`Mean track length:\s*([0-9.]+)`)
)

func parseModelStats(log string) (ModelStats, error) {
	var s ModelStats
	m := reRegistered.FindStringSubmatch(log)
	if m == nil {
		return s, errors.New("model_analyzer printed no image count")
	}
	s.Registered, _ = strconv.Atoi(m[1])
	if m := rePoints.FindStringSubmatch(log); m != nil {
		s.Points, _ = strconv.Atoi(m[1])
	}
	if m := reReproj.FindStringSubmatch(log); m != nil {
		s.ReprojPx, _ = strconv.ParseFloat(m[1], 64)
	}
	if m := reTrack.FindStringSubmatch(log); m != nil {
		s.TrackLen, _ = strconv.ParseFloat(m[1], 64)
	}
	return s, nil
}

func (c colmap) analyze(model string) (ModelStats, error) {
	out, err := exec.Command(c.bin, "model_analyzer", "--path", model).CombinedOutput()
	if err != nil {
		return ModelStats{}, fmt.Errorf("model_analyzer %s: %w: %s", model, err, lastLine(string(out)))
	}
	s, err := parseModelStats(string(out))
	s.Path = model
	return s, err
}

// models lists the reconstructions a mapper wrote under dir (dir/0, dir/1,
// ...), largest first.
func (c colmap) models(dir string) ([]ModelStats, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []ModelStats
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if !e.IsDir() || !isModel(path) {
			continue
		}
		s, err := c.analyze(path)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Registered != out[j].Registered {
			return out[i].Registered > out[j].Registered
		}
		return out[i].ReprojPx < out[j].ReprojPx
	})
	return out, nil
}

func isModel(dir string) bool {
	for _, name := range []string{"cameras.bin", "cameras.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// Camera is one line of cameras.txt.
type Camera struct {
	Model  string    `json:"model"`
	Width  int       `json:"width"`
	Height int       `json:"height"`
	Params []float64 `json:"params"`
}

// readCameras reads a text model's cameras.txt.
func readCameras(model string) ([]Camera, error) {
	data, err := os.ReadFile(filepath.Join(model, "cameras.txt"))
	if err != nil {
		return nil, err
	}
	return parseCameras(string(data))
}

func parseCameras(text string) ([]Camera, error) {
	var out []Camera
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 5 {
			return nil, fmt.Errorf("cameras.txt: short line %q", line)
		}
		c := Camera{Model: f[1]}
		var err error
		if c.Width, err = strconv.Atoi(f[2]); err != nil {
			return nil, fmt.Errorf("cameras.txt: %q: %w", line, err)
		}
		if c.Height, err = strconv.Atoi(f[3]); err != nil {
			return nil, fmt.Errorf("cameras.txt: %q: %w", line, err)
		}
		for _, p := range f[4:] {
			v, err := strconv.ParseFloat(p, 64)
			if err != nil {
				return nil, fmt.Errorf("cameras.txt: %q: %w", line, err)
			}
			c.Params = append(c.Params, v)
		}
		out = append(out, c)
	}
	return out, nil
}

// toText rewrites a binary model in place as text: Brush reads COLMAP 4's
// text models, and text is what a person can check.
func (c colmap) toText(stage, model string) error {
	tmp := model + ".txt.tmp"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	if err := c.run(stage, "model_converter", "--input_path", model, "--output_path", tmp, "--output_type", "TXT"); err != nil {
		return err
	}
	if err := os.RemoveAll(model); err != nil {
		return err
	}
	return os.Rename(tmp, model)
}
