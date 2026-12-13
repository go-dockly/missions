package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Aligning a COLMAP model with the world. COLMAP's frame has no up and no
// unit: the scene comes out tilted and at an arbitrary scale. sandtable (and
// any game camera) needs up = +Y and metres. Drone footage carries both:
//
//   - up: a gimbal keeps the camera from rolling, so every camera's right
//     axis lies in the horizontal plane; up is the direction perpendicular
//     to all of them (the smallest eigenvector of the sum of their outer
//     products). Cameras that did roll (a crash: the drone on its side)
//     are dropped, repeatedly, until the rest agree. The cameras' mean up
//     vector only picks its sign. This needs
//     the flight to have turned: with one heading the right axes are all
//     parallel, and up is the mean camera up instead, tilted by the pitch.
//   - scale: the telemetry's height above take-off against the level
//     cameras' heights along that up. The fit starts from the median of
//     pairwise slopes, so a camera COLMAP put hundreds of units away (the
//     frame after a crash) cannot drag it, then refines by least squares
//     without outliers. It also sets the origin: take-off height is 0.
//
// The result is a similarity transform x' = s R x + t in the frame of the
// splat PLY (x right, y down, z forward, which sandtable turns into y up),
// written for colmap model_transformer and for align-ply.

type vec3 [3]float64
type mat3 [3][3]float64

func (a vec3) dot(b vec3) float64   { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }
func (a vec3) scale(s float64) vec3 { return vec3{a[0] * s, a[1] * s, a[2] * s} }
func (a vec3) add(b vec3) vec3      { return vec3{a[0] + b[0], a[1] + b[1], a[2] + b[2]} }
func (a vec3) sub(b vec3) vec3      { return vec3{a[0] - b[0], a[1] - b[1], a[2] - b[2]} }
func (a vec3) norm() float64        { return math.Sqrt(a.dot(a)) }
func (a vec3) unit() vec3           { return a.scale(1 / a.norm()) }
func (a vec3) cross(b vec3) vec3 {
	return vec3{a[1]*b[2] - a[2]*b[1], a[2]*b[0] - a[0]*b[2], a[0]*b[1] - a[1]*b[0]}
}

func (m mat3) mul(v vec3) vec3 {
	return vec3{m[0][0]*v[0] + m[0][1]*v[1] + m[0][2]*v[2],
		m[1][0]*v[0] + m[1][1]*v[1] + m[1][2]*v[2],
		m[2][0]*v[0] + m[2][1]*v[1] + m[2][2]*v[2]}
}

func (m mat3) transpose() mat3 {
	var t mat3
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			t[i][j] = m[j][i]
		}
	}
	return t
}

// quat is w, x, y, z, COLMAP's and the PLY's order.
type quat [4]float64

func (q quat) mat() mat3 {
	n := math.Sqrt(q[0]*q[0] + q[1]*q[1] + q[2]*q[2] + q[3]*q[3])
	w, x, y, z := q[0]/n, q[1]/n, q[2]/n, q[3]/n
	return mat3{
		{1 - 2*(y*y+z*z), 2 * (x*y - w*z), 2 * (x*z + w*y)},
		{2 * (x*y + w*z), 1 - 2*(x*x+z*z), 2 * (y*z - w*x)},
		{2 * (x*z - w*y), 2 * (y*z + w*x), 1 - 2*(x*x+y*y)},
	}
}

func (a quat) mul(b quat) quat {
	return quat{
		a[0]*b[0] - a[1]*b[1] - a[2]*b[2] - a[3]*b[3],
		a[0]*b[1] + a[1]*b[0] + a[2]*b[3] - a[3]*b[2],
		a[0]*b[2] - a[1]*b[3] + a[2]*b[0] + a[3]*b[1],
		a[0]*b[3] + a[1]*b[2] - a[2]*b[1] + a[3]*b[0],
	}
}

func quatFromMat(m mat3) quat {
	var q quat
	tr := m[0][0] + m[1][1] + m[2][2]
	switch {
	case tr > 0:
		s := math.Sqrt(tr+1) * 2
		q = quat{s / 4, (m[2][1] - m[1][2]) / s, (m[0][2] - m[2][0]) / s, (m[1][0] - m[0][1]) / s}
	case m[0][0] > m[1][1] && m[0][0] > m[2][2]:
		s := math.Sqrt(1+m[0][0]-m[1][1]-m[2][2]) * 2
		q = quat{(m[2][1] - m[1][2]) / s, s / 4, (m[0][1] + m[1][0]) / s, (m[0][2] + m[2][0]) / s}
	case m[1][1] > m[2][2]:
		s := math.Sqrt(1+m[1][1]-m[0][0]-m[2][2]) * 2
		q = quat{(m[0][2] - m[2][0]) / s, (m[0][1] + m[1][0]) / s, s / 4, (m[1][2] + m[2][1]) / s}
	default:
		s := math.Sqrt(1+m[2][2]-m[0][0]-m[1][1]) * 2
		q = quat{(m[1][0] - m[0][1]) / s, (m[0][2] + m[2][0]) / s, (m[1][2] + m[2][1]) / s, s / 4}
	}
	if q[0] < 0 {
		q = quat{-q[0], -q[1], -q[2], -q[3]}
	}
	return q
}

// Sim3 is COLMAP's file format for model_transformer: scale, rotation
// (w x y z), translation, applied as x' = s R x + t.
type Sim3 struct {
	S float64 `json:"scale"`
	R quat    `json:"rotation_wxyz"`
	T vec3    `json:"translation"`
}

func (t Sim3) apply(x vec3) vec3 { return t.R.mat().mul(x).scale(t.S).add(t.T) }

func (t Sim3) String() string {
	f := func(v float64) string { return strconv.FormatFloat(v, 'g', 17, 64) }
	return strings.Join([]string{f(t.S), f(t.R[0]), f(t.R[1]), f(t.R[2]), f(t.R[3]), f(t.T[0]), f(t.T[1]), f(t.T[2])}, " ")
}

func readSim3(path string) (Sim3, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Sim3{}, err
	}
	f := strings.Fields(string(data))
	if len(f) != 8 {
		return Sim3{}, fmt.Errorf("%s: want 8 numbers (scale qw qx qy qz tx ty tz), got %d", path, len(f))
	}
	var v [8]float64
	for i := range v {
		if v[i], err = strconv.ParseFloat(f[i], 64); err != nil {
			return Sim3{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return Sim3{S: v[0], R: quat{v[1], v[2], v[3], v[4]}, T: vec3{v[5], v[6], v[7]}}, nil
}

type modelImage struct {
	name string
	r    mat3 // camera from world
	c    vec3 // centre in the world
}

// readImagesTXT reads the poses of a text model: images.txt has a line
// "ID QW QX QY QZ TX TY TZ CAMERA_ID NAME" per image, then one of
// keypoints (in threes, so never 10 fields).
func readImagesTXT(model string) ([]modelImage, error) {
	data, err := os.ReadFile(filepath.Join(model, "images.txt"))
	if err != nil {
		return nil, err
	}
	var out []modelImage
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 10 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if _, err := strconv.Atoi(f[0]); err != nil {
			continue
		}
		var v [7]float64
		ok := true
		for i := range v {
			if v[i], err = strconv.ParseFloat(f[i+1], 64); err != nil {
				ok = false
			}
		}
		if !ok {
			continue
		}
		r := quat{v[0], v[1], v[2], v[3]}.mat()
		t := vec3{v[4], v[5], v[6]}
		out = append(out, modelImage{name: f[9], r: r, c: r.transpose().mul(t).scale(-1)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no image poses", filepath.Join(model, "images.txt"))
	}
	return out, nil
}

// Alignment is what align worked out, for the report.
type Alignment struct {
	Sim3      Sim3    `json:"sim3"`
	Up        vec3    `json:"up_in_model"`
	From      string  `json:"up_from"`             // "level cameras" or "mean camera up"
	LevelDeg  float64 `json:"camera_roll_rms_deg"` // how level the kept cameras were
	Level     int     `json:"level_cameras"`       // cameras used; the rest rolled
	Cameras   int     `json:"cameras"`
	Metric    bool    `json:"metric"`                 // scaled from telemetry heights
	HeightFit float64 `json:"height_fit_r,omitempty"` // correlation of the fit
	Samples   int     `json:"height_samples,omitempty"`
	ResidualM float64 `json:"height_residual_m,omitempty"`
	Note      string  `json:"note,omitempty"`
	// How far the flight went from its centre, after alignment (90th
	// percentile, horizontal): what align-ply --radius auto crops around.
	FlightRadius float64 `json:"flight_radius_p90"`
	Centre       string  `json:"centre"` // what the origin is
}

func computeAlignment(model string, m Manifest) (Alignment, error) {
	var a Alignment
	images, err := readImagesTXT(model)
	if err != nil {
		return a, err
	}
	if len(images) < 3 {
		return a, errors.New("fewer than 3 cameras")
	}
	up, rollDeg, level, keep := estimateUp(images)
	a.Up, a.LevelDeg, a.Cameras = up, rollDeg, len(images)
	for _, k := range keep {
		if k {
			a.Level++
		}
	}
	a.From = "level cameras"
	if !level {
		a.From = "mean camera up (the flight hardly turned)"
	}

	// Cameras far from the rest are misplaced, not flown: leave them out of
	// the centre and the height fit.
	near := nearCameras(images)
	var centre vec3
	var fitImages []modelImage
	for i, im := range images {
		if near[i] && keep[i] {
			centre = centre.add(im.c)
			fitImages = append(fitImages, im)
		}
	}
	centre = centre.scale(1 / float64(len(fitImages)))

	scale, offset, fit, ok := fitHeights(fitImages, up, m)
	if ok && scale < 0 {
		// The telemetry is the better judge of which way is up:
		// h = a (up.c) + b = (-a) ((-up).c) + b.
		up, scale = up.scale(-1), -scale
		a.Up = up
	}
	if ok {
		a.Metric, a.HeightFit, a.Samples, a.ResidualM = true, fit.r, fit.n, fit.residual
	} else {
		scale, a.Note = 1, fit.why
	}

	// R turns up into -Y (the PLY's y points down).
	r := rotationBetween(up, vec3{0, -1, 0})
	// The origin goes where the cameras look, when they look at one place
	// (an orbit around a house): that is the property's centre, and what
	// align-ply crops around. Otherwise the cameras' centroid.
	if look, ok := lookAt(fitImages, r); ok {
		centre = r.transpose().mul(vec3{look[0], r.mul(centre)[1], look[1]})
		a.Centre = "where the cameras look"
	} else {
		a.Centre = "the cameras' centroid"
	}
	rc := r.mul(centre).scale(scale)
	t := vec3{-rc[0], -rc[1], -rc[2]}
	if ok {
		// y' = -(height above take-off) = -(scale * up.x + offset).
		t[1] = -offset
	}
	a.Sim3 = Sim3{S: scale, R: quatFromMat(r), T: t}
	var dist []float64
	for _, im := range fitImages {
		p := a.Sim3.apply(im.c)
		dist = append(dist, math.Hypot(p[0], p[2]))
	}
	sort.Float64s(dist)
	a.FlightRadius = dist[len(dist)*9/10]
	return a, nil
}

// estimateUp: the unit vector most perpendicular to the right axes of the
// level cameras, signed to agree with their up. Cameras rolled more than 4x
// the median (at least 5°) are dropped and up found again, until no more
// drop out; so are cameras upside down. level is false when the right axes
// do not span the horizontal
// (one heading all flight); keep marks the cameras used.
func estimateUp(images []modelImage) (up vec3, rollDeg float64, level bool, keep []bool) {
	keep = make([]bool, len(images))
	for i := range keep {
		keep[i] = true
	}
	solve := func() (vec3, float64, bool) {
		var m mat3
		var meanUp vec3
		n := 0.0
		for i, im := range images {
			if !keep[i] {
				continue
			}
			n++
			right := vec3{im.r[0][0], im.r[0][1], im.r[0][2]}
			meanUp = meanUp.add(vec3{-im.r[1][0], -im.r[1][1], -im.r[1][2]})
			for a := 0; a < 3; a++ {
				for b := 0; b < 3; b++ {
					m[a][b] += right[a] * right[b]
				}
			}
		}
		vals, vecs := eigenSym(m)
		// vals ascending: vals[0] the up direction, vals[1] the spread of headings.
		if vals[1]/n < 0.05 {
			return meanUp.unit(), 0, false
		}
		u := vecs[0]
		if u.dot(meanUp) < 0 {
			u = u.scale(-1)
		}
		return u, math.Asin(math.Sqrt(math.Max(vals[0], 0)/n)) * 180 / math.Pi, true
	}
	for round := 0; round < 10; round++ {
		up, rollDeg, level = solve()
		if !level {
			return up, 0, false, keep
		}
		rolls := make([]float64, len(images))
		var kept []float64
		for i, im := range images {
			rolls[i] = math.Asin(math.Min(math.Abs(up.dot(vec3{im.r[0][0], im.r[0][1], im.r[0][2]})), 1)) * 180 / math.Pi
			if keep[i] {
				kept = append(kept, rolls[i])
			}
		}
		sort.Float64s(kept)
		limit := math.Max(5, 4*kept[len(kept)/2])
		changed, left := false, 0
		next := make([]bool, len(images))
		for i := range images {
			next[i] = rolls[i] <= limit
			changed = changed || next[i] != keep[i]
			if next[i] {
				left++
			}
		}
		if left < 3 || left < len(images)/4 {
			// most cameras rolled: no gimbal to trust; keep the last answer
			return up, rollDeg, level, keep
		}
		keep = next
		if !changed {
			break
		}
	}
	// Upside down (rolled 180°) passes the roll test, its right axis being
	// horizontal again; its up points the other way. Also a crash frame.
	for i, im := range images {
		if keep[i] && up.dot(vec3{-im.r[1][0], -im.r[1][1], -im.r[1][2]}) < 0 {
			keep[i] = false
		}
	}
	up, rollDeg, level = solve()
	return up, rollDeg, level, keep
}

// lookAt is the point, horizontally (x, z after rotating by r), closest to
// every camera's line of sight: the least-squares intersection of the
// viewing rays. ok is false when the rays are close to parallel (a flight
// past something, not around it) or meet far outside the flight, or
// behind most cameras.
func lookAt(images []modelImage, r mat3) ([2]float64, bool) {
	var a00, a01, a11, b0, b1 float64
	type ray struct{ c, d [2]float64 }
	var rays []ray
	for _, im := range images {
		f := r.mul(vec3{im.r[2][0], im.r[2][1], im.r[2][2]})
		c := r.mul(im.c)
		h := math.Hypot(f[0], f[2])
		if h < 0.3 { // looking almost straight down or up
			continue
		}
		dx, dz := f[0]/h, f[2]/h
		// (I - d d^T) projects onto the ray's normal
		p00, p01, p11 := 1-dx*dx, -dx*dz, 1-dz*dz
		a00, a01, a11 = a00+p00, a01+p01, a11+p11
		b0 += p00*c[0] + p01*c[2]
		b1 += p01*c[0] + p11*c[2]
		rays = append(rays, ray{[2]float64{c[0], c[2]}, [2]float64{dx, dz}})
	}
	n := float64(len(rays))
	det := a00*a11 - a01*a01
	if len(rays) < 10 || det < 0.05*n*n { // eigenvalues of the normalised matrix both well above 0
		return [2]float64{}, false
	}
	p := [2]float64{(a11*b0 - a01*b1) / det, (a00*b1 - a01*b0) / det}
	// In front of most cameras, and within the flight's reach.
	ahead, spread := 0, 0.0
	var mx, mz float64
	for _, ry := range rays {
		mx, mz = mx+ry.c[0], mz+ry.c[1]
	}
	mx, mz = mx/n, mz/n
	for _, ry := range rays {
		if (p[0]-ry.c[0])*ry.d[0]+(p[1]-ry.c[1])*ry.d[1] > 0 {
			ahead++
		}
		spread = math.Max(spread, math.Hypot(ry.c[0]-mx, ry.c[1]-mz))
	}
	if float64(ahead) < 0.75*n || math.Hypot(p[0]-mx, p[1]-mz) > spread {
		return [2]float64{}, false
	}
	return p, true
}

// nearCameras marks the cameras within 10x the median distance of the
// median centre: the rest are misplaced, not flown.
func nearCameras(images []modelImage) []bool {
	var xs, ys, zs []float64
	for _, im := range images {
		xs, ys, zs = append(xs, im.c[0]), append(ys, im.c[1]), append(zs, im.c[2])
	}
	med := func(v []float64) float64 {
		w := append([]float64(nil), v...)
		sort.Float64s(w)
		return w[len(w)/2]
	}
	centre := vec3{med(xs), med(ys), med(zs)}
	d := make([]float64, len(images))
	for i, im := range images {
		d[i] = im.c.sub(centre).norm()
	}
	limit := 10 * med(d)
	near := make([]bool, len(images))
	for i := range d {
		near[i] = d[i] <= limit || limit == 0
	}
	return near
}

// medianSlopeFit: the median of the slopes between pairs of points and the
// median intercept for it (Theil-Sen). Unlike least squares, a few wild
// points cannot move it. Over 1500 points it uses every k-th pair.
func medianSlopeFit(xs, ys []float64) (a, b float64) {
	n := len(xs)
	step := 1
	if n > 1500 {
		step = n / 1500
	}
	var slopes []float64
	for i := 0; i < n; i += step {
		for j := i + 1; j < n; j += step {
			if dx := xs[j] - xs[i]; math.Abs(dx) > 1e-9 {
				slopes = append(slopes, (ys[j]-ys[i])/dx)
			}
		}
	}
	if len(slopes) == 0 {
		return 0, 0
	}
	sort.Float64s(slopes)
	a = slopes[len(slopes)/2]
	icept := make([]float64, n)
	for i := range xs {
		icept[i] = ys[i] - a*xs[i]
	}
	sort.Float64s(icept)
	return a, icept[n/2]
}

// eigenSym: eigenvalues (ascending) and unit eigenvectors of a symmetric
// 3x3 matrix, by Jacobi rotations.
func eigenSym(a mat3) ([3]float64, [3]vec3) {
	v := mat3{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}
	for sweep := 0; sweep < 50; sweep++ {
		off := a[0][1]*a[0][1] + a[0][2]*a[0][2] + a[1][2]*a[1][2]
		if off < 1e-24 {
			break
		}
		for p := 0; p < 2; p++ {
			for q := p + 1; q < 3; q++ {
				if math.Abs(a[p][q]) < 1e-300 {
					continue
				}
				theta := (a[q][q] - a[p][p]) / (2 * a[p][q])
				t := math.Copysign(1, theta) / (math.Abs(theta) + math.Sqrt(theta*theta+1))
				c := 1 / math.Sqrt(t*t+1)
				s := t * c
				for k := 0; k < 3; k++ {
					akp, akq := a[k][p], a[k][q]
					a[k][p], a[k][q] = c*akp-s*akq, s*akp+c*akq
				}
				for k := 0; k < 3; k++ {
					apk, aqk := a[p][k], a[q][k]
					a[p][k], a[q][k] = c*apk-s*aqk, s*apk+c*aqk
				}
				for k := 0; k < 3; k++ {
					vkp, vkq := v[k][p], v[k][q]
					v[k][p], v[k][q] = c*vkp-s*vkq, s*vkp+c*vkq
				}
			}
		}
	}
	idx := []int{0, 1, 2}
	sort.Slice(idx, func(i, j int) bool { return a[idx[i]][idx[i]] < a[idx[j]][idx[j]] })
	var vals [3]float64
	var vecs [3]vec3
	for i, k := range idx {
		vals[i] = a[k][k]
		vecs[i] = vec3{v[0][k], v[1][k], v[2][k]}.unit()
	}
	return vals, vecs
}

// rotationBetween: the shortest rotation taking unit a to unit b.
func rotationBetween(a, b vec3) mat3 {
	v := a.cross(b)
	c := a.dot(b)
	if c < -1+1e-9 {
		// Opposite: half a turn about any axis perpendicular to a.
		axis := a.cross(vec3{1, 0, 0})
		if axis.norm() < 1e-6 {
			axis = a.cross(vec3{0, 0, 1})
		}
		axis = axis.unit()
		var m mat3
		for i := 0; i < 3; i++ {
			for j := 0; j < 3; j++ {
				m[i][j] = 2 * axis[i] * axis[j]
			}
			m[i][i] -= 1
		}
		return m
	}
	vx := mat3{{0, -v[2], v[1]}, {v[2], 0, -v[0]}, {-v[1], v[0], 0}}
	k := 1 / (1 + c)
	var m mat3
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			sq := 0.0
			for l := 0; l < 3; l++ {
				sq += vx[i][l] * vx[l][j]
			}
			m[i][j] = vx[i][j] + sq*k
		}
		m[i][i] += 1
	}
	return m
}

type heightFit struct {
	slope, r, residual float64
	n                  int
	why                string
}

// fitHeights fits telemetry height = scale * (up . centre) + offset over the
// images whose time falls inside their source's telemetry. A negative scale
// means up points the other way.
func fitHeights(images []modelImage, up vec3, m Manifest) (scale, offset float64, fit heightFit, ok bool) {
	frames := map[string]FrameRecord{}
	for _, f := range m.Frames {
		frames[strings.TrimPrefix(f.Path, "images/")] = f
	}
	heights := map[string][]HeightSample{}
	for _, s := range m.Sources {
		if s.Telemetry != nil && len(s.Telemetry.Heights) > 1 {
			heights[s.Path] = s.Telemetry.Heights
		}
	}
	if len(heights) == 0 {
		fit.why = "no telemetry heights: not scaled to metres (re-run telemetry, or set --world-scale in sandtable)"
		return 0, 0, fit, false
	}
	var xs, ys []float64
	for _, im := range images {
		f, found := frames[im.name]
		if !found {
			continue
		}
		h, inside := heightAt(heights[f.Source], f.TimestampMS)
		if !inside {
			continue
		}
		xs = append(xs, up.dot(im.c))
		ys = append(ys, h)
	}
	if len(xs) < 10 {
		fit.why = fmt.Sprintf("only %d images have a telemetry height: not scaled", len(xs))
		return 0, 0, fit, false
	}
	keep := make([]bool, len(xs))
	for i := range keep {
		keep[i] = true
	}
	a, b := medianSlopeFit(xs, ys)
	for round := 0; round < 5; round++ {
		if round > 0 {
			a, b = lineFit(xs, ys, keep)
		}
		res := make([]float64, 0, len(xs))
		for i := range xs {
			if keep[i] {
				res = append(res, math.Abs(ys[i]-(a*xs[i]+b)))
			}
		}
		sort.Float64s(res)
		limit := math.Max(3*1.4826*res[len(res)/2], 0.3) // 0.3 m: the telemetry's resolution
		for i := range xs {
			keep[i] = math.Abs(ys[i]-(a*xs[i]+b)) <= limit
		}
	}
	a, b = lineFit(xs, ys, keep)
	var kx, ky []float64
	var sq float64
	for i := range xs {
		if keep[i] {
			kx, ky = append(kx, xs[i]), append(ky, ys[i])
			d := ys[i] - (a*xs[i] + b)
			sq += d * d
		}
	}
	fit = heightFit{slope: a, r: correlation(kx, ky), n: len(kx), residual: math.Sqrt(sq / float64(len(kx)))}
	switch {
	case stddev(ky) < 1:
		fit.why = fmt.Sprintf("the flight's height varied by %.1f m only: too little to scale from", stddev(ky))
		return 0, 0, fit, false
	case math.Abs(fit.r) < 0.9:
		fit.why = fmt.Sprintf("camera heights do not follow the telemetry (r = %.2f): not scaled", fit.r)
		return 0, 0, fit, false
	}
	return a, b, fit, true
}

func heightAt(h []HeightSample, ms int64) (float64, bool) {
	if len(h) == 0 || ms < h[0].MS || ms > h[len(h)-1].MS {
		return 0, false
	}
	i := sort.Search(len(h), func(i int) bool { return h[i].MS >= ms })
	if h[i].MS == ms || i == 0 {
		return h[i].M, true
	}
	p, q := h[i-1], h[i]
	f := float64(ms-p.MS) / float64(q.MS-p.MS)
	return p.M + f*(q.M-p.M), true
}

func lineFit(xs, ys []float64, keep []bool) (a, b float64) {
	var n, sx, sy, sxx, sxy float64
	for i := range xs {
		if !keep[i] {
			continue
		}
		n++
		sx += xs[i]
		sy += ys[i]
		sxx += xs[i] * xs[i]
		sxy += xs[i] * ys[i]
	}
	d := n*sxx - sx*sx
	if n < 2 || d == 0 {
		return 0, sy / math.Max(n, 1)
	}
	a = (n*sxy - sx*sy) / d
	return a, (sy - a*sx) / n
}

func correlation(xs, ys []float64) float64 {
	n := float64(len(xs))
	var mx, my float64
	for i := range xs {
		mx += xs[i]
		my += ys[i]
	}
	mx, my = mx/n, my/n
	var sxy, sxx, syy float64
	for i := range xs {
		sxy += (xs[i] - mx) * (ys[i] - my)
		sxx += (xs[i] - mx) * (xs[i] - mx)
		syy += (ys[i] - my) * (ys[i] - my)
	}
	if sxx == 0 || syy == 0 {
		return 0
	}
	return sxy / math.Sqrt(sxx*syy)
}

func stddev(v []float64) float64 {
	var m float64
	for _, x := range v {
		m += x
	}
	m /= float64(len(v))
	var s float64
	for _, x := range v {
		s += (x - m) * (x - m)
	}
	return math.Sqrt(s / float64(len(v)))
}

func (a Alignment) line() string {
	s := fmt.Sprintf("up from %s", a.From)
	if a.LevelDeg > 0 {
		s += fmt.Sprintf(" (%d of %d cameras, roll %.1f° rms)", a.Level, a.Cameras, a.LevelDeg)
	}
	if a.Centre != "" {
		s += "; centre " + a.Centre
	}
	if a.Metric {
		s += fmt.Sprintf("; metres from %d telemetry heights (r = %.3f, ±%.2f m), take-off at y = 0", a.Samples, a.HeightFit, a.ResidualM)
	} else if a.Note != "" {
		s += "; " + a.Note
	}
	return s
}
