package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// align-ply applies reconstruct's alignment to a splat already trained on
// the unaligned model, so it need not be trained again: positions get
// s R x + t, log scales + ln s, rotations R q, normals R n.
//
// It can also crop (after aligning, in metres when the alignment is
// metric), dropping:
//   - splats farther from the flight's centre than --radius, horizontally
//     (auto: 1.2x the flight radius reconstruct measured): the neighbours'
//     houses and trees. Training needs them, to explain every pixel of
//     every photo; the level does not.
//   - splats larger than --max-size: the blobs that stand in for sky and
//     far background.
//   - splats more transparent than --min-opacity: floaters.
//
// The spherical-harmonic colours (f_rest_*) are left as they are: rotating
// them is a per-degree matrix nobody needs here, since sandtable draws the
// base colour only. In a viewer that draws view-dependent colour the
// highlights come from the old directions; train on the aligned model for
// that.

func runAlignPly(args []string) error {
	flags := flag.NewFlagSet("align-ply", flag.ContinueOnError)
	in := flags.String("in", "", "splat .ply trained on the unaligned model")
	out := flags.String("out", "", "aligned .ply to write (default <in>.aligned.ply)")
	sim3 := flags.String("sim3", "", "the alignment, <dataset>/recon/aligned.sim3")
	radius := flags.String("radius", "", "crop: keep splats within this horizontal distance of the flight's centre; \"auto\" = 1.2x the flight radius")
	var crop plyCrop
	flags.Float64Var(&crop.maxSize, "max-size", 0, "crop: drop splats larger than this (their largest axis, after scaling)")
	flags.Float64Var(&crop.minOpacity, "min-opacity", 0, "crop: drop splats more transparent than this (0..1)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *in == "" || *sim3 == "" {
		return errors.New("--in and --sim3 are required")
	}
	if *out == "" {
		*out = strings.TrimSuffix(*in, filepath.Ext(*in)) + ".aligned.ply"
	}
	t, err := readSim3(*sim3)
	if err != nil {
		return err
	}
	switch *radius {
	case "":
	case "auto":
		data, err := os.ReadFile(filepath.Join(filepath.Dir(*sim3), "report.json"))
		if err != nil {
			return fmt.Errorf("--radius auto reads reconstruct's report.json beside the .sim3: %w", err)
		}
		var rep ReconstructReport
		if err := json.Unmarshal(data, &rep); err != nil || rep.Alignment == nil || rep.Alignment.FlightRadius <= 0 {
			return errors.New("--radius auto: the report has no flight radius (re-run reconstruct), or give one in metres")
		}
		crop.radius = 1.2 * rep.Alignment.FlightRadius
	default:
		if crop.radius, err = strconv.ParseFloat(*radius, 64); err != nil || crop.radius <= 0 {
			return fmt.Errorf("--radius %q: want auto or a distance", *radius)
		}
	}
	st, err := alignPlyFile(*in, *out, t, crop)
	if err != nil {
		return err
	}
	fmt.Printf("%d splats aligned (scale %.4f)", st.in, t.S)
	if crop.active() {
		fmt.Printf("; kept %d (%.0f%%)", st.kept, 100*float64(st.kept)/float64(max(st.in, 1)))
		if crop.radius > 0 {
			fmt.Printf(", dropped %d outside %.1f", st.far, crop.radius)
		}
		if crop.maxSize > 0 {
			fmt.Printf(", %d larger than %g", st.large, crop.maxSize)
		}
		if crop.minOpacity > 0 {
			fmt.Printf(", %d more transparent than %g", st.faint, crop.minOpacity)
		}
	}
	fmt.Printf(": %s\n", *out)
	return nil
}

type plyCrop struct {
	radius, maxSize, minOpacity float64
}

func (c plyCrop) active() bool { return c.radius > 0 || c.maxSize > 0 || c.minOpacity > 0 }

type plyStats struct{ in, kept, far, large, faint int }

func alignPlyFile(inPath, outPath string, t Sim3, crop plyCrop) (plyStats, error) {
	in, err := os.Open(inPath)
	if err != nil {
		return plyStats{}, err
	}
	defer in.Close()
	tmp := outPath + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return plyStats{}, err
	}
	st, err := alignPly(bufio.NewReaderSize(in, 1<<20), out, t, crop)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return plyStats{}, err
	}
	return st, os.Rename(tmp, outPath)
}

type plyProp struct {
	name   string
	offset int
	size   int
	float  bool // float32
}

func plyTypeSize(t string) int {
	switch t {
	case "char", "uchar", "int8", "uint8":
		return 1
	case "short", "ushort", "int16", "uint16":
		return 2
	case "int", "uint", "float", "int32", "uint32", "float32":
		return 4
	case "double", "float64":
		return 8
	}
	return 0
}

// alignPly streams the splats from r to w. When cropping, the vertex count
// in the header is only known at the end, so the splats go through a
// temporary file first.
func alignPly(r *bufio.Reader, w io.Writer, t Sim3, crop plyCrop) (plyStats, error) {
	var st plyStats
	n, err := alignPlyBody(r, w, t, crop, &st)
	st.in = n
	return st, err
}

func alignPlyBody(r *bufio.Reader, w io.Writer, t Sim3, crop plyCrop, st *plyStats) (int, error) {
	var header []string
	vertexLine := -1
	var props []plyProp
	count, stride := -1, 0
	inVertex := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, fmt.Errorf("ply header: %w", err)
		}
		header = append(header, line)
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "ply", "comment", "obj_info":
		case "format":
			if len(f) < 2 || f[1] != "binary_little_endian" {
				return 0, fmt.Errorf("ply format %q: only binary_little_endian", strings.Join(f[1:], " "))
			}
		case "element":
			if len(f) != 3 {
				return 0, fmt.Errorf("ply: bad element line %q", strings.TrimSpace(line))
			}
			inVertex = f[1] == "vertex"
			if inVertex {
				if count >= 0 {
					return 0, errors.New("ply: two vertex elements")
				}
				if len(props) > 0 || stride > 0 {
					return 0, errors.New("ply: an element comes before vertex")
				}
				if count, err = strconv.Atoi(f[2]); err != nil {
					return 0, fmt.Errorf("ply vertex count: %w", err)
				}
				vertexLine = len(header) - 1
			} else if count < 0 {
				return 0, errors.New("ply: an element comes before vertex")
			}
		case "property":
			if !inVertex {
				continue // after the vertex data: copied as it is
			}
			if len(f) != 3 {
				return 0, fmt.Errorf("ply: list or bad property %q in vertex", strings.TrimSpace(line))
			}
			size := plyTypeSize(f[1])
			if size == 0 {
				return 0, fmt.Errorf("ply: unknown type %q", f[1])
			}
			props = append(props, plyProp{name: f[2], offset: stride, size: size, float: f[1] == "float" || f[1] == "float32"})
			stride += size
		case "end_header":
			goto data
		default:
			return 0, fmt.Errorf("ply: unexpected header line %q", strings.TrimSpace(line))
		}
	}
data:
	if count < 0 {
		return 0, errors.New("ply: no vertex element")
	}
	at := map[string]plyProp{}
	for _, p := range props {
		at[p.name] = p
	}
	need := func(names ...string) ([]int, error) {
		var offs []int
		for _, n := range names {
			p, ok := at[n]
			if !ok {
				return nil, fmt.Errorf("ply: no %s property", n)
			}
			if !p.float {
				return nil, fmt.Errorf("ply: %s is not float", n)
			}
			offs = append(offs, p.offset)
		}
		return offs, nil
	}
	pos, err := need("x", "y", "z")
	if err != nil {
		return 0, err
	}
	scl, errScale := need("scale_0", "scale_1", "scale_2")
	rot, errRot := need("rot_0", "rot_1", "rot_2", "rot_3")
	nrm, errNormal := need("nx", "ny", "nz")
	if errScale != nil || errRot != nil {
		return 0, fmt.Errorf("not a Gaussian splat ply: %v", errors.Join(errScale, errRot))
	}
	opa, errOpacity := need("opacity")
	if crop.minOpacity > 0 && errOpacity != nil {
		return 0, fmt.Errorf("--min-opacity: %w", errOpacity)
	}

	// Cropping: the splats go to a temporary file, the header (with the
	// count of those kept) and then they go to w.
	var body io.Writer = w
	var spill *os.File
	if crop.active() {
		f, err := os.CreateTemp("", "align-ply-*.bin")
		if err != nil {
			return 0, err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		spill = f
		body = f
	} else {
		for _, h := range header {
			if _, err := io.WriteString(w, h); err != nil {
				return 0, err
			}
		}
	}
	bw := bufio.NewWriterSize(body, 1<<20)

	rm := t.R.mat()
	logS := float32(math.Log(t.S))
	minLogit := math.Inf(-1)
	if crop.minOpacity > 0 {
		o := math.Min(crop.minOpacity, 1-1e-9)
		minLogit = math.Log(o / (1 - o))
	}
	maxLog := math.Inf(1)
	if crop.maxSize > 0 {
		maxLog = math.Log(crop.maxSize)
	}
	rec := make([]byte, stride)
	get := func(o int) float64 { return float64(math.Float32frombits(binary.LittleEndian.Uint32(rec[o:]))) }
	put := func(o int, v float64) { binary.LittleEndian.PutUint32(rec[o:], math.Float32bits(float32(v))) }
	for i := 0; i < count; i++ {
		if _, err := io.ReadFull(r, rec); err != nil {
			return 0, fmt.Errorf("ply: splat %d of %d: %w", i, count, err)
		}
		p := t.apply(vec3{get(pos[0]), get(pos[1]), get(pos[2])})
		if crop.radius > 0 && math.Hypot(p[0], p[2]) > crop.radius {
			st.far++
			continue
		}
		if crop.maxSize > 0 && math.Max(get(scl[0]), math.Max(get(scl[1]), get(scl[2])))+float64(logS) > maxLog {
			st.large++
			continue
		}
		if crop.minOpacity > 0 && get(opa[0]) < minLogit {
			st.faint++
			continue
		}
		st.kept++
		put(pos[0], p[0])
		put(pos[1], p[1])
		put(pos[2], p[2])
		for _, o := range scl {
			binary.LittleEndian.PutUint32(rec[o:], math.Float32bits(math.Float32frombits(binary.LittleEndian.Uint32(rec[o:]))+logS))
		}
		q := t.R.mul(quat{get(rot[0]), get(rot[1]), get(rot[2]), get(rot[3])})
		for k, o := range rot {
			put(o, q[k])
		}
		if errNormal == nil {
			n := rm.mul(vec3{get(nrm[0]), get(nrm[1]), get(nrm[2])})
			put(nrm[0], n[0])
			put(nrm[1], n[1])
			put(nrm[2], n[2])
		}
		if _, err := bw.Write(rec); err != nil {
			return 0, err
		}
	}
	// anything after the vertices (other elements) is copied unchanged
	if _, err := io.Copy(bw, r); err != nil {
		return 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, err
	}
	if spill == nil {
		return count, nil
	}
	header[vertexLine] = fmt.Sprintf("element vertex %d\n", st.kept)
	for _, h := range header {
		if _, err := io.WriteString(w, h); err != nil {
			return 0, err
		}
	}
	if _, err := spill.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	if _, err := io.Copy(w, bufio.NewReaderSize(spill, 1<<20)); err != nil {
		return 0, err
	}
	return count, nil
}
