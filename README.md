# missions

Reference material for commandos missions, and `collector`: a Go CLI that turns reference videos into a small, sharp, non-redundant image set and, through COLMAP, into camera poses a Gaussian-splat trainer (Brush) can load.

- `missions/<name>/`: mission notes, source links and datasets
- `docs/footage.md`: what footage helps a reconstruction, and how to mix sources
- `cmd/collector/`: the CLI (standard library only)
- `cameras.json`: cameras COLMAP has calibrated, so the next flight starts from them

## Setup

```bash
brew install ffmpeg colmap     # ffmpeg + ffprobe; colmap 4.0 or later
go build -o collector ./cmd/collector
```

## Workflow

One command, video to a model to train on:

```bash
./collector run --input missions/home --dataset missions/home
```

then load `missions/home/recon/undistorted` in Brush. Every step is skipped or cached when its input has not changed, so re-running after a tweak redoes only what it must. Step by step, for tuning:

```bash
D=missions/gorgopotamos/dataset
./collector extract --input missions/gorgopotamos/videos --output $D   # frames + shot cuts
./collector analyze --dataset $D                                       # per-frame scores, cached
./collector select  --dataset $D                                       # decisions + contact sheet
open $D/sheet.html
./collector reconstruct --dataset $D                                   # COLMAP, see below
```

Tune `select` by eye on the sheet and re-run it; it takes about a second and never touches `images/`. Re-run `analyze` after `extract` (it only measures new or changed frames).

## Layout

```text
videos/                  input; the folder name sets the category
├── aerial/              (or drone/)
├── ground/              (or pov/, walk/)
├── railway/             (or rail/, train/)
└── historical/          (or history/, archive/): skipped unless --include-historical
dataset/
├── images/              every sampled frame, flat: <source>_<hash>_<n>.jpg
├── manifest.json        sources, cuts and frames (extract)
├── analysis.json        per-frame scores and thumbnails (analyze)
├── selection.json       settings, per-source summary, a decision per frame (select)
├── selected.txt         kept image names, for colmap --image_list_path
├── sheet.html           contact sheet; open it from this folder
└── recon/               reconstruct (not in git)
    ├── database.db      features and matches
    ├── sparse/global/   global mapper's model(s): 0 is not always the largest
    ├── sparse/incremental/  incremental mapper's, if it ran
    ├── calibrated/      the chosen model as text: the calibrated camera
    ├── undistorted/     images/ + sparse/0 (text): load this in a splat trainer
    ├── logs/            every colmap stage's full output
    ├── state.json       what each stage was run on, to skip it next time
    └── report.json      models, the chosen one, the camera, advice
```

## extract

Samples every video under `--input` into `images/`, every 500 ms by default. That is denser than COLMAP needs on purpose, because `select` chooses keyframes by how far the view moved. A second full-rate pass finds shot cuts with FFmpeg's `scdet` filter.

| Flag | Default | |
| --- | --- | --- |
| `--interval` | `500ms` | try `250ms` for fast footage; `select` warns when a source needs it |
| `--category` | from folder | category for every video |
| `--include-historical` | off | archival footage doesn't belong in a modern reconstruction |
| `--cuts`, `--cut-threshold` | on, 10 | cut detection; lower finds more cuts |
| `--prune` | off | remove manifest sources whose video is no longer under `--input` |

Re-extracting a source replaces its frames. A source that was moved or renamed shows up as a warning, with a guess at where it went. `--prune` removes it. Pruning is opt-in, because extracting one subfolder into a shared dataset is normal.

## analyze

Decodes each frame once, at 360 px high so a 4K original and a 720p re-upload score alike. For each frame it measures sharpness (variance of the Laplacian), brightness, contrast, clipped pixels, flatness (the share of textureless blocks: sky, haze, fades, title cards), a luma histogram, and a 64×36 thumbnail. Results are cached by file size and modification time; `--force` re-measures everything.

## select

Every rejected frame gets a reason:

1. **Shots.** Frames are split at the cuts. A frame right at a cut moves to the side it matches.
2. **Quality.** `dark` (a fade; dim footage is fine), `bright`, `exposure`, `flat`, and `blur` (under half the sharpness of frames within ±2 s; motion blur is brief, soft content lasts).
3. **Keyframes.** Thumbnails are aligned to measure how far the view *shifted* and how much it *changed* otherwise (forward flight, turns). A window of frames lasts until the view has moved about 20%. The sharpest frame in each window is kept and the rest are `similar`. Kept neighbours overlap roughly 60–80%.
4. **Duplicates.** A kept frame showing the same view as a better one from another source, another shot or a later pass is a `duplicate`. Better means more pixels, then sharper.
5. **Gaps.** Consecutive samples too far apart to match get a warning: extract that source denser.

| Flag | Default | Raise it to... |
| --- | --- | --- |
| `--min-shift`, `--min-residual` | 0.2, 0.4 | keep fewer keyframes |
| `--blur` | 0.5 | reject more frames as blurry (share of nearby median) |
| `--min-sharpness` | off | drop a source that is soft throughout; the report's p10/p50/p90 per source show where |
| `--flat` | 0.85 | keep more sky and haze |
| `--dark`, `--bright`, `--clipped` | 12, 240, 0.4 | adjust the exposure rules |
| `--duplicate` | 0.25 | treat less similar views as duplicates; 0 turns the check off |
| `--gap-shift`, `--gap-residual` | 0.35, 0.6 | warn about gaps less often |

Err towards keeping. A frame kept wrongly costs little, because COLMAP drops what doesn't register. A frame rejected wrongly loses coverage.

## telemetry

DJI drones record camera settings, position and height as subtitles: an `.SRT` beside the video ("video captions" on) or a subtitle stream inside the MP4. `extract` reads either into the manifest; `collector telemetry --input ... --dataset ...` adds it to a dataset extracted before. Kept: aperture, 35 mm-equivalent focal length (newer models only), digital zoom, ISO and shutter, the height band flown, and whether there was GPS. The position itself is left out unless `--keep-gps`: datasets are public, and a home flight's GPS is the home's address. (`*.srt` is git-ignored for the same reason.)

Telemetry GPS is too coarse to help camera poses (1 Hz, about 10 m steps in the older format), so it is not given to COLMAP.

## reconstruct

What the first dry run did by hand, in order:

1. **features**: `feature_extractor` on `selected.txt`, one camera for all images when they come from the same camera, with a starting focal length (below).
2. **matching**: `sequential_matcher`, each frame against the next `--overlap` (20). `--matcher loops` adds loop detection: every 10th frame is also matched with the 50 frames that look most like it, from anywhere, which joins separate clips and places the flight returns to in minutes (COLMAP 3.12+ downloads its vocabulary tree; `--vocab-tree` gives a file instead). `--matcher exhaustive` matches every pair instead: roughly 10× slower (about 25 minutes for 400 frames on an M4 CPU), but it also links views the flight returns to, which joins models that sequential matching leaves in pieces.
3. **mapping**: `global_mapper`. If its largest model holds less than `--min-registered` (90%) of the images, the incremental `mapper` runs too, and the model with more images wins. `--mapper global|incremental` runs one only.
4. **align**: the model turned upright and scaled to metres (below), applied with `model_transformer`. `--align=false` skips it.
5. **undistort**: `image_undistorter` on the chosen model. Splat trainers assume a distortion-free camera.
6. **layout**: `undistorted/` gets `images/` and `sparse/0/` as a text model, what Brush loads.
7. **learn**: if at least 80% of the images registered at under 1.5 px, the calibrated camera goes into `cameras.json`.

The starting focal length matters to the global mapper: without one COLMAP guesses 1.2× the image width, rotation averaging throws out good pairs and the model falls apart. It comes from, first found:

| Source | When |
| --- | --- |
| `--camera-model` + `--camera-params` | given |
| `cameras.json` | a camera with the same telemetry key (`dji f/1.7 1920x1080`) and frame size was calibrated before |
| telemetry | the 35 mm-equivalent focal length × width / 36 |
| DJI default | DJI telemetry without one: 24 mm |
| none | COLMAP guesses; the report says so |

Sources from different cameras (a drone flight and a YouTube clip) get a camera each and no prior.

### align

COLMAP's model has no up and no unit; sandtable needs +Y up and metres. A drone flight has both:

- **Up.** The gimbal keeps the camera from rolling, so every camera's right axis is horizontal: up is the direction perpendicular to all of them. Frames from a crash (the drone on its side or upside down) are dropped first; the summary says how many cameras were level, and their roll (a degree or two for a gimbal). A flight that never turned has parallel right axes; up is then the cameras' mean up, tilted by their pitch, and the summary says so.
- **Metres.** The telemetry's height above take-off against the level cameras' heights. The fit starts from the median of pairwise slopes, so a camera COLMAP misplaced after a crash cannot drag it; cameras far from the rest are left out. It needs a few metres of climb, and heights the 1 Hz telemetry can follow; otherwise the model stays upright but unscaled, and the summary says why. Take-off height becomes y = 0.

The transform is written to `recon/aligned.sim3`. A splat trained before alignment needs no retraining for sandtable:

```bash
./collector align-ply --in export_30000.ply --sim3 missions/home/recon/aligned.sim3   # writes export_30000.aligned.ply
```

It moves, scales and turns every splat. The origin is the point the cameras look at when the flight orbited something (their viewing rays meet), otherwise the cameras' centroid; take-off height is y = 0.

### crop

Training needs the whole neighbourhood: every pixel of every photo must be explained by something, and without the background the trainer puts stand-ins in front of the house. The level does not need it. `align-ply` crops after aligning:

```bash
./collector align-ply --in export_30000.ply --sim3 missions/home/recon/aligned.sim3 \
  --radius auto --max-size 2 --min-opacity 0.05
```

| Flag | Drops |
| --- | --- |
| `--radius auto` or metres | splats farther from the origin than this, horizontally. `auto` is 1.2× the flight radius (90% of the cameras within it) that `reconstruct` reports |
| `--max-size` metres | splats whose largest axis is longer: the blobs standing in for sky and far background |
| `--min-opacity` 0..1 | splats more transparent: floaters |

It says how many each dropped. Crop too tight and the edge of the property goes; check in sandtable and widen `--radius`.

View-dependent colour (`f_rest_*`) is not rotated: sandtable draws the base colour only; for other viewers, train on the aligned model.

Each stage records its inputs in `state.json`; a new selection or a new camera prior redoes features onwards, a new mapper setting redoes mapping onwards, `--force` redoes everything. `report.json` and the summary say how many images the model holds, in how many pieces, and what to try: extract denser, raise the overlap, or, from the telemetry, fly at more than one height.

## Limits

- Manifest timestamps are nominal (index × interval), not source timestamps.
- `reconstruct` assumes the frames of one video are in order (sequential matching); loops back to the start are only found within `--overlap` frames.
- Alignment models one global shift. Forward flight and zoom are measured as residual, not as shift.
- The defaults are tuned on one 720p drone video and on synthetic footage.

## Next

- Zone tags per video or frame range, and a coverage report per zone
- Overrides: force-keep or force-reject frames from the sheet, kept across re-runs
- Video-level tags (season, weather, time of day), to keep reconstruction groups consistent
- A `train` step: run Brush headless on `recon/undistorted` and export the `.ply` for sandtable
