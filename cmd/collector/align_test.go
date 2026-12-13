package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// syntheticFlight builds a drone flight in a true world (metres, z up),
// then hides it in a COLMAP-like model frame: rotated, scaled by 1/k and
// shifted. Cameras are level (no roll) and pitched down; height follows
// heightAt(i). It writes the model's images.txt and returns the manifest
// with telemetry heights, and the true camera centres.
func syntheticFlight(t *testing.T, n int, turn bool, k float64, heightAt func(i int) float64) (model string, m Manifest, truth []vec3) {
	t.Helper()
	rng := rand.New(rand.NewSource(7))
	axis := vec3{rng.Float64() - 0.5, rng.Float64() - 0.5, rng.Float64() - 0.5}.unit()
	hide := quat{math.Cos(1.1), axis[0] * math.Sin(1.1), axis[1] * math.Sin(1.1), axis[2] * math.Sin(1.1)}.mat()
	shift := vec3{3, -7, 11}
	toModel := func(x vec3) vec3 { return hide.mul(x).scale(1 / k).add(shift) }

	model = t.TempDir()
	var lines strings.Builder
	src := SourceRecord{Path: "DJI_0001.MP4", Width: 1920, Height: 1080, Telemetry: &Telemetry{Format: "dji", FNumber: 1.7}}
	for i := 0; i < n; i++ {
		var c, f vec3
		h := heightAt(i)
		if turn {
			a := 2 * math.Pi * float64(i) / float64(n) * 1.5
			c = vec3{25 * math.Cos(a), 25 * math.Sin(a), h}
			f = vec3{-math.Cos(a), -math.Sin(a), 0} // towards the house at the origin
		} else {
			c = vec3{float64(i) * 0.5, 0, h}
			f = vec3{0, 1, 0}
		}
		pitch := 0.3 + 0.4*float64(i%7)/7 // 17..40 degrees down
		f = f.scale(math.Cos(pitch)).add(vec3{0, 0, -math.Sin(pitch)}).unit()
		r := f.cross(vec3{0, 0, 1}).unit() // horizontal: no roll
		d := f.cross(r)
		trueR := mat3{r, d, f} // camera from true world
		modelR := matMul(trueR, hide.transpose())
		cm := toModel(c)
		tt := modelR.mul(cm).scale(-1)
		q := quatFromMat(modelR)
		name := fmt.Sprintf("dji_0001_x_%06d.jpg", i)
		fmt.Fprintf(&lines, "%d %.17g %.17g %.17g %.17g %.17g %.17g %.17g 1 %s\n\n", i+1, q[0], q[1], q[2], q[3], tt[0], tt[1], tt[2], name)
		ms := int64(i) * 250
		m.Frames = append(m.Frames, FrameRecord{Path: "images/" + name, Source: src.Path, TimestampMS: ms})
		truth = append(truth, c)
	}
	// telemetry: 1 Hz, 0.1 m resolution, like the Mini's
	for ms := int64(0); ms <= int64(n)*250; ms += 1000 {
		i := int(ms / 250)
		if i >= n {
			i = n - 1
		}
		src.Telemetry.Heights = append(src.Telemetry.Heights, HeightSample{MS: ms, M: math.Round(heightAt(i)*10) / 10})
	}
	m.Sources = []SourceRecord{src}
	if err := os.WriteFile(filepath.Join(model, "images.txt"), []byte("# Image list\n"+lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return model, m, truth
}

func matMul(a, b mat3) mat3 {
	var c mat3
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			for k := 0; k < 3; k++ {
				c[i][j] += a[i][k] * b[k][j]
			}
		}
	}
	return c
}

func TestAlignOrbit(t *testing.T) {
	height := func(i int) float64 { return 4 + 6*math.Sin(float64(i)/15) } // -2..10 m around take-off
	model, m, truth := syntheticFlight(t, 200, true, 3.7, height)
	images, err := readImagesTXT(model)
	if err != nil || len(images) != 200 {
		t.Fatalf("images %d, %v", len(images), err)
	}
	a, err := computeAlignment(model, m)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Metric || a.From != "level cameras" || a.LevelDeg > 0.01 {
		t.Fatalf("alignment %+v", a)
	}
	if math.Abs(a.Sim3.S-3.7) > 0.05 {
		t.Errorf("scale %.4f, want 3.7", a.Sim3.S)
	}
	if a.Centre != "where the cameras look" {
		t.Errorf("centre %q", a.Centre)
	}
	if math.Abs(a.FlightRadius-25) > 0.5 {
		t.Errorf("flight radius %.2f m, want the orbit's 25", a.FlightRadius)
	}
	// Aligned: y = -height above take-off, distances in metres.
	for i, im := range images {
		p := a.Sim3.apply(im.c)
		if math.Abs(p[1]+truth[i][2]) > 0.15 {
			t.Fatalf("camera %d at y %.3f, want %.3f", i, p[1], -truth[i][2])
		}
	}
	d := a.Sim3.apply(images[0].c).sub(a.Sim3.apply(images[100].c)).norm()
	// Telemetry heights are rounded to 0.1 m and sampled at 1 Hz: the scale
	// comes out within about half a percent.
	if want := truth[0].sub(truth[100]).norm(); math.Abs(d-want) > 0.01*want {
		t.Errorf("distance %.3f m, want %.3f (1%%)", d, want)
	}
}

func TestAlignNoTelemetry(t *testing.T) {
	model, m, truth := syntheticFlight(t, 120, true, 2, func(i int) float64 { return 5 + float64(i%10) })
	m.Sources[0].Telemetry = nil
	a, err := computeAlignment(model, m)
	if err != nil {
		t.Fatal(err)
	}
	if a.Metric || a.Sim3.S != 1 || !strings.Contains(a.Note, "no telemetry") {
		t.Errorf("alignment %+v", a)
	}
	// Still upright: heights differ by the true differences / 2.
	images, _ := readImagesTXT(model)
	dy := a.Sim3.apply(images[3].c)[1] - a.Sim3.apply(images[0].c)[1]
	if want := -(truth[3][2] - truth[0][2]) / 2; math.Abs(dy-want) > 1e-6 {
		t.Errorf("dy %.6f, want %.6f", dy, want)
	}
}

func TestAlignStraightFlight(t *testing.T) {
	model, m, truth := syntheticFlight(t, 120, false, 1, func(i int) float64 { return 3 + float64(i)/10 })
	a, err := computeAlignment(model, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a.From, "mean camera up") {
		t.Errorf("one heading should fall back to the mean camera up: %q", a.From)
	}
	if a.Centre != "the cameras' centroid" {
		t.Errorf("parallel views have no common target: centre %q", a.Centre)
	}
	// Tilted by the mean pitch, but the right way up, and the telemetry
	// still scales it.
	images, _ := readImagesTXT(model)
	if p, q := a.Sim3.apply(images[0].c), a.Sim3.apply(images[119].c); q[1] >= p[1] {
		t.Errorf("climbing flight not going up: y %.2f -> %.2f (true %.1f -> %.1f)", p[1], q[1], truth[0][2], truth[119][2])
	}
}

func TestAlignFlatFlightNotScaled(t *testing.T) {
	model, m, _ := syntheticFlight(t, 120, true, 2, func(int) float64 { return 5 })
	a, err := computeAlignment(model, m)
	if err != nil {
		t.Fatal(err)
	}
	if a.Metric || !strings.Contains(a.Note, "too little") {
		t.Errorf("a flight at one height was scaled: %+v", a)
	}
}

func TestEigenSym(t *testing.T) {
	vals, vecs := eigenSym(mat3{{2, 1, 0}, {1, 2, 0}, {0, 0, 5}})
	if math.Abs(vals[0]-1) > 1e-9 || math.Abs(vals[1]-3) > 1e-9 || math.Abs(vals[2]-5) > 1e-9 {
		t.Errorf("values %v", vals)
	}
	if math.Abs(math.Abs(vecs[0][0])-math.Sqrt(0.5)) > 1e-9 || math.Abs(vecs[0][0]+vecs[0][1]) > 1e-9 {
		t.Errorf("vector %v", vecs[0])
	}
}

func TestRotationBetween(t *testing.T) {
	for _, a := range []vec3{{0, 1, 0}, {0, -1, 0}, {1, 2, 3}, {-0.2, 0.9, -0.1}} {
		a = a.unit()
		r := rotationBetween(a, vec3{0, -1, 0})
		if got := r.mul(a); got.sub(vec3{0, -1, 0}).norm() > 1e-9 {
			t.Errorf("%v -> %v", a, got)
		}
		if q := quatFromMat(r).mat(); matMul(q, r.transpose())[0][0] < 1-1e-9 {
			t.Errorf("quaternion round trip of %v", a)
		}
	}
}

func TestSim3File(t *testing.T) {
	s := Sim3{S: 3.7, R: quat{0.5, 0.5, 0.5, 0.5}, T: vec3{1, -2, 3}}
	path := filepath.Join(t.TempDir(), "a.sim3")
	os.WriteFile(path, []byte(s.String()+"\n"), 0o644)
	got, err := readSim3(path)
	if err != nil || got != s {
		t.Errorf("round trip %+v, %v", got, err)
	}
}

type splatRec struct {
	X, Y, Z, NX, NY, NZ, DC0, DC1, DC2, Op, S0, S1, S2, R0, R1, R2, R3 float32
}

func splatPLY(t *testing.T, splats []splatRec, trailer string) []byte {
	t.Helper()
	var b bytes.Buffer
	fmt.Fprintf(&b, "ply\nformat binary_little_endian 1.0\ncomment from a test\nelement vertex %d\n", len(splats))
	for _, p := range []string{"x", "y", "z", "nx", "ny", "nz", "f_dc_0", "f_dc_1", "f_dc_2", "opacity", "scale_0", "scale_1", "scale_2", "rot_0", "rot_1", "rot_2", "rot_3"} {
		fmt.Fprintf(&b, "property float %s\n", p)
	}
	b.WriteString("end_header\n")
	for _, s := range splats {
		binary.Write(&b, binary.LittleEndian, s)
	}
	b.WriteString(trailer)
	return b.Bytes()
}

func TestAlignPly(t *testing.T) {
	in := []splatRec{
		{X: 1, Y: 2, Z: 3, NX: 0, NY: 0, NZ: 1, DC0: 0.5, DC1: -0.5, DC2: 0.25, Op: 2, S0: -3, S1: -2, S2: -1, R0: 1},
		{X: -1, Y: 0, Z: 0, NY: 1, DC0: 1, Op: -1, S0: 0, S1: 0, S2: 0, R0: 0.7071068, R3: 0.7071068},
	}
	// 90 degrees about x: y -> z, z -> -y; scale 2; shift (10, 0, -1).
	tr := Sim3{S: 2, R: quat{math.Cos(math.Pi / 4), math.Sin(math.Pi / 4), 0, 0}, T: vec3{10, 0, -1}}
	var out bytes.Buffer
	st, err := alignPly(bufio.NewReader(bytes.NewReader(splatPLY(t, in, ""))), &out, tr, plyCrop{})
	if err != nil || st.in != 2 {
		t.Fatalf("n %d, %v", st.in, err)
	}
	r := bufio.NewReader(&out)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "end_header\n" {
			break
		}
	}
	got := make([]splatRec, 2)
	if err := binary.Read(r, binary.LittleEndian, got); err != nil {
		t.Fatal(err)
	}
	near := func(name string, a float32, b float64) {
		if math.Abs(float64(a)-b) > 1e-5 {
			t.Errorf("%s = %v, want %v", name, a, b)
		}
	}
	// (1,2,3): R -> (1,-3,2), *2 -> (2,-6,4), + t -> (12,-6,3)
	near("x", got[0].X, 12)
	near("y", got[0].Y, -6)
	near("z", got[0].Z, 3)
	near("ny", got[0].NY, -1) // normal (0,0,1) -> (0,-1,0)
	near("scale_0", got[0].S0, -3+math.Log(2))
	near("opacity", got[0].Op, 2)
	near("f_dc_1", got[0].DC1, -0.5)
	// rotation: identity -> R itself
	near("rot_0", got[0].R0, math.Cos(math.Pi/4))
	near("rot_1", got[0].R1, math.Sin(math.Pi/4))
	// second: R * (90 deg about z)
	want := tr.R.mul(quat{0.7071068, 0, 0, 0.7071068})
	near("rot2_0", got[1].R0, want[0])
	near("rot2_2", got[1].R2, want[2])
	near("rot2_3", got[1].R3, want[3])
	if rest, _ := io.ReadAll(r); len(rest) != 0 {
		t.Errorf("%d bytes after the splats", len(rest))
	}
}

func TestAlignPlyRejects(t *testing.T) {
	tr := Sim3{S: 1, R: quat{1, 0, 0, 0}}
	for name, ply := range map[string]string{
		"ascii":      "ply\nformat ascii 1.0\nelement vertex 0\nend_header\n",
		"no scales":  "ply\nformat binary_little_endian 1.0\nelement vertex 0\nproperty float x\nproperty float y\nproperty float z\nend_header\n",
		"mesh first": "ply\nformat binary_little_endian 1.0\nelement face 1\nproperty list uchar int vertex_indices\nelement vertex 0\nend_header\n",
	} {
		if _, err := alignPly(bufio.NewReader(strings.NewReader(ply)), io.Discard, tr, plyCrop{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAlignPlyFile(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "export_30000.ply")
	os.WriteFile(in, splatPLY(t, []splatRec{{X: 1, R0: 1}}, ""), 0o644)
	sim3 := filepath.Join(dir, "aligned.sim3")
	os.WriteFile(sim3, []byte(Sim3{S: 1, R: quat{1, 0, 0, 0}, T: vec3{0, 5, 0}}.String()), 0o644)
	if err := runAlignPly([]string{"--in", in, "--sim3", sim3}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "export_30000.aligned.ply")) || exists(filepath.Join(dir, "export_30000.aligned.ply.tmp")) {
		t.Error("output not where expected")
	}
}

// TestAlignSurvivesCrashes reproduces missions/home: a fifth of the frames
// from a crash (the camera rolled 60-180°, the drone on its side or upside
// down) and one camera COLMAP put hundreds of units away. Without dropping
// them, up came out 15° off and the height fit had r = 0.11.
func TestAlignSurvivesCrashes(t *testing.T) {
	height := func(i int) float64 { return 4 + 6*math.Sin(float64(i)/15) }
	model, m, truth := syntheticFlight(t, 200, true, 2.8, height)
	images, _ := readImagesTXT(model)
	path := filepath.Join(model, "images.txt")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	src := m.Sources[0].Path
	for k := 0; k < 50; k++ {
		im := images[k*4]
		roll := (60 + float64(k%5)*30) * math.Pi / 180 // 60..180 degrees about the view axis
		rz := mat3{{math.Cos(roll), -math.Sin(roll), 0}, {math.Sin(roll), math.Cos(roll), 0}, {0, 0, 1}}
		r := matMul(rz, im.r)
		c := im.c
		if k == 0 {
			c = c.add(vec3{120, -80, 260}) // misplaced
		}
		q := quatFromMat(r)
		tt := r.mul(c).scale(-1)
		name := fmt.Sprintf("dji_0001_crash_%03d.jpg", k)
		fmt.Fprintf(f, "%d %.17g %.17g %.17g %.17g %.17g %.17g %.17g 1 %s\n\n", 1000+k, q[0], q[1], q[2], q[3], tt[0], tt[1], tt[2], name)
		m.Frames = append(m.Frames, FrameRecord{Path: "images/" + name, Source: src, TimestampMS: int64(k*4) * 250})
	}
	f.Close()

	a, err := computeAlignment(model, m)
	if err != nil {
		t.Fatal(err)
	}
	if a.Level != 200 || a.Cameras != 250 || a.LevelDeg > 0.01 {
		t.Errorf("kept %d of %d cameras, roll %.2f°: want the 200 level ones", a.Level, a.Cameras, a.LevelDeg)
	}
	if !a.Metric || math.Abs(a.Sim3.S-2.8)/2.8 > 0.01 {
		t.Fatalf("scale %.3f (metric %v, %s), want 2.8", a.Sim3.S, a.Metric, a.Note)
	}
	for i, im := range images {
		if p := a.Sim3.apply(im.c); math.Abs(p[1]+truth[i][2]) > 0.2 {
			t.Fatalf("camera %d at y %.2f, want %.2f", i, p[1], -truth[i][2])
		}
	}
}

func TestAlignPlyCrop(t *testing.T) {
	logit := func(a float64) float32 { return float32(math.Log(a / (1 - a))) }
	in := []splatRec{
		{X: 1, Y: -2, Z: 1, Op: logit(0.9), S0: float32(math.Log(0.1)), R0: 1},   // kept
		{X: 30, Y: 0, Z: 0, Op: logit(0.9), S0: float32(math.Log(0.1)), R0: 1},   // the neighbour's
		{X: 0, Y: -50, Z: 2, Op: logit(0.9), S0: float32(math.Log(0.1)), R0: 1},  // high above: radius is horizontal
		{X: 2, Y: 0, Z: 2, Op: logit(0.9), S0: float32(math.Log(4)), R0: 1},      // a background blob
		{X: -1, Y: 0, Z: -1, Op: logit(0.01), S0: float32(math.Log(0.1)), R0: 1}, // a floater
		{X: 0, Y: 0, Z: 8, Op: logit(0.5), S1: float32(math.Log(0.3)), R0: 1},    // kept
	}
	// scale 2: the radius and size limits apply in the aligned metres
	tr := Sim3{S: 2, R: quat{1, 0, 0, 0}}
	var out bytes.Buffer
	st, err := alignPly(bufio.NewReader(bytes.NewReader(splatPLY(t, in, ""))), &out, tr,
		plyCrop{radius: 20, maxSize: 3, minOpacity: 0.05})
	if err != nil {
		t.Fatal(err)
	}
	if st.in != 6 || st.kept != 3 || st.far != 1 || st.large != 1 || st.faint != 1 {
		t.Fatalf("stats %+v", st)
	}
	r := bufio.NewReader(&out)
	count := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		fmt.Sscanf(line, "element vertex %d", &count)
		if line == "end_header\n" {
			break
		}
	}
	if count != 3 {
		t.Fatalf("header says %d splats, want 3", count)
	}
	got := make([]splatRec, 3)
	if err := binary.Read(r, binary.LittleEndian, got); err != nil {
		t.Fatal(err)
	}
	if got[0].X != 2 || got[1].Y != -100 || got[2].Z != 16 {
		t.Errorf("kept %v %v %v", got[0].X, got[1].Y, got[2].Z)
	}
	if rest, _ := io.ReadAll(r); len(rest) != 0 {
		t.Errorf("%d bytes after the splats", len(rest))
	}
}

func TestAlignPlyRadiusAuto(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "s.ply")
	os.WriteFile(in, splatPLY(t, []splatRec{{X: 1, R0: 1}, {X: 40, R0: 1}}, ""), 0o644)
	sim3 := filepath.Join(dir, "aligned.sim3")
	os.WriteFile(sim3, []byte(Sim3{S: 1, R: quat{1, 0, 0, 0}}.String()), 0o644)
	if err := runAlignPly([]string{"--in", in, "--sim3", sim3, "--radius", "auto"}); err == nil {
		t.Error("auto without a report accepted")
	}
	writeJSON(filepath.Join(dir, "report.json"), ReconstructReport{Alignment: &Alignment{FlightRadius: 10}})
	if err := runAlignPly([]string{"--in", in, "--sim3", sim3, "--radius", "auto"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "s.aligned.ply"))
	if !bytes.Contains(data, []byte("element vertex 1\n")) {
		t.Error("auto radius (12) did not drop the splat at 40")
	}
}
