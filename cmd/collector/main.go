package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "extract":
		err = runExtract(os.Args[2:])
	case "analyze":
		err = runAnalyze(os.Args[2:])
	case "select":
		err = runSelect(os.Args[2:])
	case "telemetry":
		err = runTelemetry(os.Args[2:])
	case "reconstruct":
		err = runReconstruct(os.Args[2:])
	case "run":
		err = runRun(os.Args[2:])
	case "align-ply":
		err = runAlignPly(os.Args[2:])
	case "help", "-h", "--help":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`collector — turn reference videos into a COLMAP model ready for splat training

Usage:
  collector run         --input ./videos --dataset ./dataset    (all of the below)
  collector extract     --input ./videos --output ./dataset [--interval 500ms]
  collector telemetry   --input ./videos --dataset ./dataset
  collector analyze     --dataset ./dataset
  collector select      --dataset ./dataset [thresholds]
  collector reconstruct --dataset ./dataset [--mapper auto]
  collector align-ply   --in splat.ply --sim3 ./dataset/recon/aligned.sim3

extract   samples frames into <dataset>/images and finds shot cuts
analyze   scores every frame (sharpness, exposure, flatness, hash); cached
select    splits sources into shots, rejects bad frames, keeps keyframes,
          drops cross-source duplicates; writes selection.json, selected.txt
          (for colmap --image_list_path) and sheet.html (contact sheet)
telemetry reads drone telemetry (DJI subtitles) into the manifest; extract
          does this too, so it is only needed for older datasets
reconstruct  COLMAP features, sequential matching, global mapping (and the
          incremental mapper if the model falls apart), undistortion, a
          text model laid out for Brush; learns the camera in cameras.json

Run "collector <command> -h" for the options of a command.

Output:
  <dataset>/images/         Flat image directory suitable for COLMAP (never pruned)
  <dataset>/manifest.json   Source and per-frame provenance
  <dataset>/analysis.json   Per-frame scores
  <dataset>/selection.json  Decisions, with a reason for every rejected frame
  <dataset>/recon/          database, models, logs, report.json
  <dataset>/recon/undistorted/  images/ + sparse/0: load this in a splat trainer`)
}
