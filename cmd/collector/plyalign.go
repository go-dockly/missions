package main

import (
	"bufio"
	"encoding/binary"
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
	n, err := alignPlyFile(*in, *out, t)
	if err != nil {
		return err
	}
	fmt.Printf("%d splats aligned (scale %.4f): %s\n", n, t.S, *out)
	return nil
}

func alignPlyFile(inPath, outPath string, t Sim3) (int, error) {
	in, err := os.Open(inPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	tmp := outPath + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	n, err := alignPly(bufio.NewReaderSize(in, 1<<20), out, t)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return n, os.Rename(tmp, outPath)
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

func alignPly(r *bufio.Reader, w io.Writer, t Sim3) (int, error) {
	bw := bufio.NewWriterSize(w, 1<<20)
	var header strings.Builder
	var props []plyProp
	count, stride := -1, 0
	inVertex := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, fmt.Errorf("ply header: %w", err)
		}
		header.WriteString(line)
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

	rm := t.R.mat()
	logS := float32(math.Log(t.S))
	if _, err := bw.WriteString(header.String()); err != nil {
		return 0, err
	}
	rec := make([]byte, stride)
	get := func(o int) float64 { return float64(math.Float32frombits(binary.LittleEndian.Uint32(rec[o:]))) }
	put := func(o int, v float64) { binary.LittleEndian.PutUint32(rec[o:], math.Float32bits(float32(v))) }
	for i := 0; i < count; i++ {
		if _, err := io.ReadFull(r, rec); err != nil {
			return 0, fmt.Errorf("ply: splat %d of %d: %w", i, count, err)
		}
		p := t.apply(vec3{get(pos[0]), get(pos[1]), get(pos[2])})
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
	return count, bw.Flush()
}
