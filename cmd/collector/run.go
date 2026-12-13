package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// run is the whole pipeline in one command, each step skipped or cached
// when its input has not changed:
//
//	extract      only if the dataset lacks a video or was sampled at another interval
//	telemetry    refreshed for datasets extracted before extract read it
//	analyze      cached per frame
//	select       always (about a second)
//	reconstruct  stages skipped by fingerprint (reconstruct.go)
func runRun(args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	input := flags.String("input", "", "video directory")
	dataset := flags.String("dataset", "", "dataset directory")
	interval := flags.Duration("interval", 250*time.Millisecond, "frame sampling interval (250ms: drone footage turns fast)")
	category := flags.String("category", "", "category for every video (default: from folder names)")
	reextract := flags.Bool("reextract", false, "extract even if the dataset looks current")
	keepGPS := flags.Bool("keep-gps", false, "store the telemetry's median position")
	var o reconstructOptions
	flags.StringVar(&o.out, "out", "", "reconstruction directory (default <dataset>/recon)")
	flags.StringVar(&o.colmapBin, "colmap", "colmap", "colmap executable")
	flags.StringVar(&o.mapper, "mapper", "auto", "global, incremental or auto")
	flags.Float64Var(&o.minShare, "min-registered", 0.9, "auto: share of images the global model must hold")
	flags.StringVar(&o.matcher, "matcher", "sequential", "sequential, loops (also other clips and revisits) or exhaustive (every pair)")
	flags.StringVar(&o.vocabTree, "vocab-tree", "", "loops: COLMAP vocabulary tree file (default: COLMAP downloads its own)")
	flags.IntVar(&o.overlap, "overlap", 20, "sequential matching overlap")
	flags.StringVar(&o.cameras, "cameras", "cameras.json", "camera cache")
	flags.StringVar(&o.cameraModel, "camera-model", "", "force a COLMAP camera model")
	flags.StringVar(&o.cameraParams, "camera-params", "", "with --camera-model")
	flags.BoolVar(&o.learn, "learn", true, "store a well-calibrated camera in --cameras")
	flags.BoolVar(&o.force, "force", false, "redo every reconstruction stage")
	flags.BoolVar(&o.align, "align", true, "turn the model upright and into metres")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *input == "" || *dataset == "" {
		return errors.New("--input and --dataset are required")
	}
	o.dataset = *dataset
	if o.out == "" {
		o.out = filepath.Join(*dataset, "recon")
	}

	step := func(name string) { fmt.Printf("\n== %s\n", name) }

	current, why := datasetCurrent(*input, *dataset, *interval)
	if *reextract || !current {
		step("extract (" + why + ")")
		a := []string{"--input", *input, "--output", *dataset, "--interval", interval.String()}
		if *category != "" {
			a = append(a, "--category", *category)
		}
		if *keepGPS {
			a = append(a, "--keep-gps")
		}
		if err := runExtract(a); err != nil {
			return err
		}
	} else {
		step("extract: current, skipped; refreshing telemetry")
		a := []string{"--input", *input, "--dataset", *dataset}
		if *keepGPS {
			a = append(a, "--keep-gps")
		}
		if err := runTelemetry(a); err != nil {
			return err
		}
	}
	step("analyze")
	if err := runAnalyze([]string{"--dataset", *dataset}); err != nil {
		return err
	}
	step("select")
	if err := runSelect([]string{"--dataset", *dataset}); err != nil {
		return err
	}
	step("reconstruct")
	_, err := reconstruct(o, os.Stdout)
	return err
}

// datasetCurrent says whether extract would produce what is already there:
// the same videos, sampled at the same interval.
func datasetCurrent(input, dataset string, interval time.Duration) (bool, string) {
	path := filepath.Join(dataset, "manifest.json")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, "new dataset"
	}
	m, err := readManifest(path)
	if err != nil {
		return false, err.Error()
	}
	if m.Interval != interval.String() {
		return false, fmt.Sprintf("sampled at %s, want %s", m.Interval, interval)
	}
	have := map[string]bool{}
	for _, s := range m.Sources {
		have[filepath.ToSlash(s.Path)] = true
	}
	var missing []string
	_ = filepath.WalkDir(input, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != input && strings.EqualFold(d.Name(), "historical") {
				return filepath.SkipDir
			}
			return nil
		}
		if !videoExtensions[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		rel, err := filepath.Rel(input, path)
		if err == nil && !have[filepath.ToSlash(rel)] {
			missing = append(missing, rel)
		}
		return nil
	})
	if len(missing) > 0 {
		return false, fmt.Sprintf("%d new video(s)", len(missing))
	}
	return true, ""
}
