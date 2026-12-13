package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// reconstruct turns a selection into a COLMAP model a splat trainer can
// load, the way the first dry run on missions/home was done by hand:
//
//	features  feature_extractor on selected.txt, one camera, focal prior
//	matching  sequential_matcher (video frames are ordered)
//	mapping   global_mapper; if it falls apart into pieces (auto), the
//	          slower incremental mapper as well, and the better model wins
//	align     up and metres from the cameras and the drone's telemetry
//	          (align.go), applied with model_transformer
//	undistort image_undistorter: splat trainers assume a pinhole camera
//	          and do not undo lens distortion
//	learn     the calibrated camera goes into cameras.json for next time
//
// Stages remember their inputs in <out>/state.json and are skipped when
// nothing changed, so re-running after a failure or a select tweak only
// redoes what has to be redone.

type reconstructState struct {
	Features string `json:"features,omitempty"`
	// The camera prior the features were made with. When this dataset's
	// own run refined the camera in cameras.json, the next run keeps this
	// one: a refinement of the same flight is no reason to match again.
	PriorModel  string    `json:"prior_model,omitempty"`
	PriorParams []float64 `json:"prior_params,omitempty"`
	Mapping     string    `json:"mapping,omitempty"`
	Undistor    string    `json:"undistort,omitempty"`
}

type ReconstructReport struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Colmap      string       `json:"colmap"`
	Images      int          `json:"images"`
	Prior       Prior        `json:"prior"`
	Mapper      string       `json:"mapper"` // the one whose model was kept
	Models      []ModelStats `json:"models"` // every model, all mappers, largest first
	Best        ModelStats   `json:"best"`
	Coverage    float64      `json:"registered_share"`
	Camera      *Camera      `json:"camera,omitempty"` // calibrated
	Alignment   *Alignment   `json:"alignment,omitempty"`
	Output      string       `json:"output"` // the trainer's input
	Advice      []string     `json:"advice,omitempty"`
}

type reconstructOptions struct {
	dataset, out, colmapBin, mapper, cameras string
	matcher, vocabTree                       string
	cameraModel, cameraParams                string
	overlap                                  int
	minShare                                 float64
	learn, force, align                      bool
}

func runReconstruct(args []string) error {
	flags := flag.NewFlagSet("reconstruct", flag.ContinueOnError)
	var o reconstructOptions
	flags.StringVar(&o.dataset, "dataset", "", "dataset directory (after select)")
	flags.StringVar(&o.out, "out", "", "output directory (default <dataset>/recon)")
	flags.StringVar(&o.colmapBin, "colmap", "colmap", "colmap executable (4.0 or later)")
	flags.StringVar(&o.mapper, "mapper", "auto", "global, incremental, or auto: global, then incremental if global registers too few")
	flags.Float64Var(&o.minShare, "min-registered", 0.9, "auto: share of images the global model must hold")
	flags.StringVar(&o.matcher, "matcher", "sequential", "sequential (neighbours only), loops (sequential plus the most similar frames anywhere: joins clips and revisits in minutes), or exhaustive (every pair: thorough, hours for many frames)")
	flags.StringVar(&o.vocabTree, "vocab-tree", "", "loops: COLMAP vocabulary tree file (default: COLMAP downloads its own)")
	flags.IntVar(&o.overlap, "overlap", 20, "sequential matching: neighbours each frame is matched with")
	flags.StringVar(&o.cameras, "cameras", "cameras.json", "cache of calibrated cameras, read and updated")
	flags.StringVar(&o.cameraModel, "camera-model", "", "force a COLMAP camera model, e.g. SIMPLE_RADIAL")
	flags.StringVar(&o.cameraParams, "camera-params", "", "with --camera-model, e.g. 1408,960,540,0.03")
	flags.BoolVar(&o.learn, "learn", true, "store a well-calibrated camera in --cameras")
	flags.BoolVar(&o.force, "force", false, "redo every stage")
	flags.BoolVar(&o.align, "align", true, "turn the model upright and into metres (needs drone telemetry for metres)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if o.dataset == "" {
		return errors.New("--dataset is required")
	}
	if o.out == "" {
		o.out = filepath.Join(o.dataset, "recon")
	}
	if err := o.check(); err != nil {
		return err
	}
	_, err := reconstruct(o, os.Stdout)
	return err
}

func (o *reconstructOptions) check() error {
	switch o.mapper {
	case "auto", "global", "incremental":
	default:
		return fmt.Errorf("--mapper %q: want auto, global or incremental", o.mapper)
	}
	switch o.matcher {
	case "":
		o.matcher = "sequential"
	case "sequential", "loops", "exhaustive":
	default:
		return fmt.Errorf("--matcher %q: want sequential, loops or exhaustive", o.matcher)
	}
	return nil
}

func reconstruct(o reconstructOptions, w io.Writer) (ReconstructReport, error) {
	if err := o.check(); err != nil {
		return ReconstructReport{}, err
	}
	var rep ReconstructReport
	c := colmap{bin: o.colmapBin, logDir: filepath.Join(o.out, "logs"), out: w}
	rep.Colmap = c.version()
	if rep.Colmap == "" {
		return rep, fmt.Errorf("cannot run %q (brew install colmap)", o.colmapBin)
	}

	manifest, err := readManifest(filepath.Join(o.dataset, "manifest.json"))
	if err != nil {
		return rep, err
	}
	selected, err := readLines(filepath.Join(o.dataset, "selected.txt"))
	if err != nil {
		return rep, fmt.Errorf("no selection (run select first): %w", err)
	}
	rep.Images = len(selected)
	cache, err := readCameraCache(o.cameras)
	if err != nil {
		return rep, err
	}
	prior, err := resolvePrior(manifest, selected, cache, o.cameraModel, o.cameraParams)
	if err != nil {
		return rep, err
	}

	statePath := filepath.Join(o.out, "state.json")
	var state reconstructState
	if !o.force {
		if data, err := os.ReadFile(statePath); err == nil {
			_ = json.Unmarshal(data, &state)
		}
	}
	if o.cameraModel == "" && prior.Key != "" && state.PriorModel != "" &&
		cache[prior.Key].Dataset == filepath.ToSlash(o.dataset) {
		prior.Model, prior.Params = state.PriorModel, state.PriorParams
		prior.From += "; kept as this dataset's last run used it"
	}
	rep.Prior = prior
	fmt.Fprintf(w, "%s\n%d images; camera: %s\n", rep.Colmap, len(selected), prior.describe())
	for _, warn := range prior.Warn {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	if err := os.MkdirAll(o.out, 0o755); err != nil {
		return rep, err
	}

	save := func() error { return writeJSON(statePath, state) }

	images := filepath.Join(o.dataset, "images")
	db := filepath.Join(o.out, "database.db")
	sparse := filepath.Join(o.out, "sparse")
	undist := filepath.Join(o.out, "undistorted")

	// features + matching: one fingerprint, because new features invalidate
	// every match in the database.
	matching := o.matcher
	if matching != "exhaustive" {
		matching += fmt.Sprint(o.overlap)
	}
	if o.matcher == "loops" {
		matching += o.vocabTree
	}
	featuresKey := fingerprint(strings.Join(selected, "\n"), prior.Model, formatParams(prior.Params),
		fmt.Sprint(prior.Single), matching)
	if state.Features != featuresKey || !exists(db) {
		state = reconstructState{}
		for _, p := range []string{db, db + "-wal", db + "-shm", sparse, undist} {
			os.RemoveAll(p)
		}
		args := []string{"feature_extractor", "--database_path", db, "--image_path", images,
			"--image_list_path", filepath.Join(o.dataset, "selected.txt")}
		if prior.Single {
			args = append(args, "--ImageReader.single_camera", "1")
		}
		if prior.Model != "" {
			args = append(args, "--ImageReader.camera_model", prior.Model,
				"--ImageReader.camera_params", formatParams(prior.Params))
		}
		if err := c.run("features", args...); err != nil {
			return rep, err
		}
		matchArgs := []string{"sequential_matcher", "--database_path", db, "--SequentialMatching.overlap", fmt.Sprint(o.overlap)}
		switch o.matcher {
		case "exhaustive":
			matchArgs = []string{"exhaustive_matcher", "--database_path", db}
		case "loops":
			// Every 10th frame is also matched with the 50 frames that look
			// most like it, wherever they are: other clips, returns to a
			// place. COLMAP 3.12+ downloads and caches its vocabulary tree.
			matchArgs = append(matchArgs, "--SequentialMatching.loop_detection", "1")
			if o.vocabTree != "" {
				matchArgs = append(matchArgs, "--SequentialMatching.vocab_tree_path", o.vocabTree)
			}
		}
		if err := c.run("matching", matchArgs...); err != nil {
			return rep, err
		}
		state.Features = featuresKey
		state.PriorModel, state.PriorParams = prior.Model, prior.Params
		if err := save(); err != nil {
			return rep, err
		}
	} else {
		fmt.Fprintln(w, "  features     unchanged, skipped")
		if state.PriorModel == "" && prior.Model != "" {
			// a state from before the prior was recorded: the fingerprint
			// matched, so this is the prior the features were made with
			state.PriorModel, state.PriorParams = prior.Model, prior.Params
			if err := save(); err != nil {
				return rep, err
			}
		}
	}

	mappingKey := fingerprint(featuresKey, o.mapper, fmt.Sprint(o.minShare))
	if state.Mapping != mappingKey || !exists(sparse) {
		state.Undistor = ""
		os.RemoveAll(sparse)
		os.RemoveAll(undist)
		if err := mapModels(c, o, db, images, sparse, len(selected)); err != nil {
			return rep, err
		}
		state.Mapping = mappingKey
		if err := save(); err != nil {
			return rep, err
		}
	} else {
		fmt.Fprintln(w, "  mapping      unchanged, skipped")
	}

	for _, m := range []string{"global", "incremental"} {
		dir := filepath.Join(sparse, m)
		if !exists(dir) {
			continue
		}
		models, err := c.models(dir)
		if err != nil {
			return rep, err
		}
		rep.Models = append(rep.Models, models...)
	}
	if len(rep.Models) == 0 {
		return rep, fmt.Errorf("no model: COLMAP registered nothing; see %s", c.logDir)
	}
	sortModels(rep.Models)
	rep.Best = rep.Models[0]
	rep.Mapper = filepath.Base(filepath.Dir(rep.Best.Path))
	rep.Coverage = float64(rep.Best.Registered) / float64(len(selected))

	// The chosen model as text: its camera, and the poses align reads.
	calibrated := filepath.Join(o.out, "calibrated")
	os.RemoveAll(calibrated)
	if err := copyModel(rep.Best.Path, calibrated); err != nil {
		return rep, err
	}
	if err := c.toText("calibrated", calibrated); err != nil {
		return rep, err
	}
	if cams, err := readCameras(calibrated); err == nil && len(cams) > 0 {
		rep.Camera = &cams[0]
	}

	trainInput := rep.Best.Path
	sim3Path := filepath.Join(o.out, "aligned.sim3")
	alignKey := "unaligned"
	if o.align {
		a, err := computeAlignment(calibrated, manifest)
		if err != nil {
			fmt.Fprintf(w, "  align        skipped: %v\n", err)
			os.Remove(sim3Path)
		} else {
			rep.Alignment = &a
			alignKey = a.Sim3.String()
			fmt.Fprintf(w, "  align        %s\n", a.line())
			if err := os.WriteFile(sim3Path, []byte(a.Sim3.String()+"\n"), 0o644); err != nil {
				return rep, err
			}
			trainInput = filepath.Join(sparse, "aligned")
		}
	} else {
		os.Remove(sim3Path)
	}

	undistortKey := fingerprint(mappingKey, alignKey)
	if state.Undistor != undistortKey || !exists(undist) {
		os.RemoveAll(undist)
		if trainInput != rep.Best.Path {
			os.RemoveAll(trainInput)
			if err := os.MkdirAll(trainInput, 0o755); err != nil {
				return rep, err
			}
			if err := c.run("align", "model_transformer", "--input_path", rep.Best.Path,
				"--output_path", trainInput, "--transform_path", sim3Path); err != nil {
				return rep, err
			}
		}
		if err := c.run("undistort", "image_undistorter", "--image_path", images,
			"--input_path", trainInput, "--output_path", undist, "--output_type", "COLMAP"); err != nil {
			return rep, err
		}
		if err := trainerLayout(c, undist); err != nil {
			return rep, err
		}
		state.Undistor = undistortKey
		if err := save(); err != nil {
			return rep, err
		}
	} else {
		fmt.Fprintln(w, "  undistort    unchanged, skipped")
	}
	rep.Output = undist

	rep.Advice = advise(rep, manifest, o)
	if o.learn && prior.Key != "" && rep.Camera != nil && len(rep.Models) > 0 &&
		rep.Coverage >= 0.8 && rep.Best.ReprojPx > 0 && rep.Best.ReprojPx < 1.5 {
		cache[prior.Key] = CameraEntry{
			Model: rep.Camera.Model, Width: rep.Camera.Width, Height: rep.Camera.Height,
			Params: rep.Camera.Params, Dataset: filepath.ToSlash(o.dataset),
			Registered: rep.Best.Registered, Images: len(selected), ReprojPx: rep.Best.ReprojPx,
			Updated: time.Now().UTC(),
		}
		if err := writeJSON(o.cameras, cache); err != nil {
			return rep, err
		}
		fmt.Fprintf(w, "  learned      %q -> %s\n", prior.Key, o.cameras)
	}

	rep.GeneratedAt = time.Now().UTC()
	if err := writeJSON(filepath.Join(o.out, "report.json"), rep); err != nil {
		return rep, err
	}
	printReconstruction(w, rep)
	return rep, nil
}

// mapModels runs the mapper(s) into sparse/global and sparse/incremental.
func mapModels(c colmap, o reconstructOptions, db, images, sparse string, n int) error {
	run := func(kind, command string) ([]ModelStats, error) {
		dir := filepath.Join(sparse, kind)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		runErr := c.run(kind, command, "--database_path", db, "--image_path", images, "--output_path", dir)
		models, err := c.models(dir)
		if err != nil {
			return nil, err
		}
		if runErr != nil {
			// global_mapper exits with an error when one small piece
			// fails, after writing the others: keep what it wrote.
			if len(models) == 0 {
				return nil, runErr
			}
			fmt.Fprintf(c.out, "  %-12s %s exited with an error after writing %d model(s); keeping them\n", "", command, len(models))
		}
		return models, nil
	}
	if o.mapper != "incremental" {
		models, err := run("global", "global_mapper")
		if err != nil && o.mapper == "global" {
			return err
		}
		if err == nil && len(models) > 0 {
			share := float64(models[0].Registered) / float64(n)
			fmt.Fprintf(c.out, "  %-12s %d/%d images in the largest of %d model(s)\n", "", models[0].Registered, n, len(models))
			if o.mapper == "global" || share >= o.minShare {
				return nil
			}
			fmt.Fprintf(c.out, "  %-12s under %.0f%%: trying the incremental mapper too (slower)\n", "", o.minShare*100)
		} else if err != nil {
			fmt.Fprintf(c.out, "  %-12s global mapper failed, trying the incremental mapper\n", "")
		}
	}
	models, err := run("incremental", "mapper")
	if err != nil {
		return err
	}
	if len(models) > 0 {
		fmt.Fprintf(c.out, "  %-12s %d/%d images in the largest of %d model(s)\n", "", models[0].Registered, n, len(models))
	}
	return nil
}

// trainerLayout gives the undistorted output the layout splat trainers
// (Brush, gsplat, nerfstudio) look for: images/ and sparse/0/ as text.
// image_undistorter writes the model straight into sparse/.
func trainerLayout(c colmap, undist string) error {
	sparse := filepath.Join(undist, "sparse")
	model := filepath.Join(sparse, "0")
	if err := os.MkdirAll(model, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(sparse)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if err := os.Rename(filepath.Join(sparse, e.Name()), filepath.Join(model, e.Name())); err != nil {
			return err
		}
	}
	// The undistorter's scripts for dense reconstruction are not needed.
	for _, name := range []string{"stereo", "run-colmap-geometric.sh", "run-colmap-photometric.sh"} {
		os.RemoveAll(filepath.Join(undist, name))
	}
	return c.toText("layout", model)
}

func copyModel(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func sortModels(m []ModelStats) {
	for i := 1; i < len(m); i++ {
		for j := i; j > 0 && better(m[j], m[j-1]); j-- {
			m[j], m[j-1] = m[j-1], m[j]
		}
	}
}

func better(a, b ModelStats) bool {
	if a.Registered != b.Registered {
		return a.Registered > b.Registered
	}
	return a.ReprojPx < b.ReprojPx
}

// advise says what to change when the result is weak, most useful first.
func advise(rep ReconstructReport, m Manifest, o reconstructOptions) []string {
	var out []string
	if rep.Coverage < o.minShare {
		pieces := 0
		for _, mod := range rep.Models {
			if filepath.Base(filepath.Dir(mod.Path)) == rep.Mapper {
				pieces++
			}
		}
		denser := "a shorter --interval"
		if d, err := time.ParseDuration(m.Interval); err == nil && d > 0 {
			denser = "--interval " + (d / 2).String()
		}
		switch o.matcher {
		case "sequential":
			out = append(out, fmt.Sprintf("only %.0f%% of the images are in the largest model (%d model(s) from the %s mapper): try --matcher loops, which also matches other clips and views the flight returns to; or extract denser (%s)",
				rep.Coverage*100, pieces, rep.Mapper, denser))
		case "loops":
			out = append(out, fmt.Sprintf("only %.0f%% of the images are in the largest model (%d model(s) from the %s mapper): try --matcher exhaustive (every pair: slow, but misses nothing); or extract denser (%s)",
				rep.Coverage*100, pieces, rep.Mapper, denser))
		default:
			out = append(out, fmt.Sprintf("only %.0f%% of the images are in the largest model (%d model(s) from the %s mapper), even matching every pair: some stretches of the flight share no view with the rest; extract denser (%s) or capture them again",
				rep.Coverage*100, pieces, rep.Mapper, denser))
		}
	}
	if rep.Prior.Model == "" && rep.Prior.Single {
		out = append(out, "no focal length was known: pass --camera-model/--camera-params, or let a good run fill cameras.json")
	}
	if rep.Best.ReprojPx > 1.5 {
		out = append(out, fmt.Sprintf("reprojection error %.2f px is high: rolling shutter or stabilisation warp; capture with stabilisation off and slower motion", rep.Best.ReprojPx))
	}
	for _, s := range m.Sources {
		if t := s.Telemetry; t != nil && t.HeightMin != nil && *t.HeightMax-*t.HeightMin < 3 {
			out = append(out, fmt.Sprintf("%s was flown within %.1f m of height: add orbits at other heights for surfaces seen from above and below", s.Path, *t.HeightMax-*t.HeightMin))
		}
	}
	return out
}

func printReconstruction(w io.Writer, rep ReconstructReport) {
	fmt.Fprintf(w, "\nModel: %d/%d images (%.0f%%), %d points, %.2f px, %s mapper\n",
		rep.Best.Registered, rep.Images, rep.Coverage*100, rep.Best.Points, rep.Best.ReprojPx, rep.Mapper)
	if len(rep.Models) > 1 {
		var sizes []string
		for _, m := range rep.Models[1:] {
			sizes = append(sizes, fmt.Sprint(m.Registered))
		}
		fmt.Fprintf(w, "Also: %d smaller model(s) with %s images (not used)\n", len(rep.Models)-1, strings.Join(sizes, ", "))
	}
	if rep.Camera != nil {
		fmt.Fprintf(w, "Camera: %s %dx%d %s\n", rep.Camera.Model, rep.Camera.Width, rep.Camera.Height, formatParams(rep.Camera.Params))
	}
	for _, a := range rep.Advice {
		fmt.Fprintf(w, "advice: %s\n", a)
	}
	if rep.Alignment != nil {
		fmt.Fprintf(w, "Aligned: %s\n", rep.Alignment.line())
	}
	fmt.Fprintf(w, "\nTrain on: %s (load the folder in Brush)\nReport:   %s\n", rep.Output, filepath.Join(filepath.Dir(rep.Output), "report.json"))
	if rep.Alignment != nil {
		unit := "m"
		if !rep.Alignment.Metric {
			unit = "units"
		}
		fmt.Fprintf(w, "Flight radius: %.1f %s (90%% of cameras within it)\n", rep.Alignment.FlightRadius, unit)
		fmt.Fprintf(w, "A trained splat, aligned and cropped to the property: collector align-ply --in <file.ply> --sim3 %s --radius auto\n", filepath.Join(filepath.Dir(rep.Output), "aligned.sim3"))
	}
}

func fingerprint(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:8])
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	return out, nil
}
