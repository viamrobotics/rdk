// Package multiarm moves several arms through one planned trajectory together: every arm follows
// one timeline, all start at the same wall-clock moment, and, when the arms are linked through a
// held object, all are stopped as soon as the link drifts past its tolerance.
package multiarm

import (
	"errors"
	"math"
	"time"
)

// maxSegmentRad bounds how far any joint moves between two points of the timed path. The speed
// profile is only acceleration-limited at points, so long segments are split first.
const maxSegmentRad = 0.005

var (
	errTooFewWaypoints = errors.New("need at least two waypoints")
	errRaggedPath      = errors.New("waypoints differ in joint count")
	errBadLimits       = errors.New("velocity and acceleration limits must be positive")
)

// timedPath is a joint-space path through every arm's joints with one timestamp per point.
type timedPath struct {
	points [][]float64
	times  []time.Duration
}

// timeSharedPath gives every waypoint of path (each row holds every arm's joints) a single
// timestamp, so all arms are commanded to the same point at the same moment. Between waypoints
// the arms move linearly in joint space, which is how the planner checked the path.
//
// The profile starts and ends at rest, keeps every joint at or under maxVel, and limits the
// change in the fastest joint's speed to maxAcc. Speed is measured along the path by its
// largest joint delta, so where the path turns sharply an individual joint can briefly exceed
// maxAcc; planned paths are dense and smooth, so this stays small.
func timeSharedPath(path [][]float64, maxVel, maxAcc float64) (timedPath, error) {
	if len(path) < 2 {
		return timedPath{}, errTooFewWaypoints
	}
	if maxVel <= 0 || maxAcc <= 0 {
		return timedPath{}, errBadLimits
	}
	points, err := densify(path)
	if err != nil {
		return timedPath{}, err
	}
	if len(points) < 2 {
		// Every waypoint is the same configuration: nothing to move.
		return timedPath{points: points[:1], times: []time.Duration{0}}, nil
	}

	seg := make([]float64, len(points)-1)
	for k := range seg {
		seg[k] = linf(points[k], points[k+1])
	}

	// Where the path turns, a joint's velocity changes in the time it takes to cross the point, so
	// cap the speed there: at speed v over segments averaging span, the joint whose share of the
	// motion changes most by turn accelerates at v^2 * turn / span. A reversal comes near rest.
	limit := make([]float64, len(points))
	for k := range limit {
		limit[k] = maxVel
	}
	for k := 1; k < len(points)-1; k++ {
		turn := 0.0
		for j := range points[k] {
			in := (points[k][j] - points[k-1][j]) / seg[k-1]
			out := (points[k+1][j] - points[k][j]) / seg[k]
			turn = math.Max(turn, math.Abs(out-in))
		}
		if turn > 0 {
			// The segments on either side are crossed at their average speed, so cap their ends too.
			v := math.Sqrt(maxAcc * (seg[k-1] + seg[k]) / 2 / turn)
			for _, i := range []int{k - 1, k, k + 1} {
				limit[i] = math.Min(limit[i], v)
			}
		}
	}

	// Path speed at each point, the fastest joint's speed there: forward pass for acceleration,
	// backward pass for deceleration, both from rest.
	speed := make([]float64, len(points))
	for i := 1; i < len(points); i++ {
		speed[i] = math.Min(limit[i], math.Sqrt(speed[i-1]*speed[i-1]+2*maxAcc*seg[i-1]))
	}
	speed[len(speed)-1] = 0
	for i := len(points) - 2; i >= 0; i-- {
		speed[i] = math.Min(speed[i], math.Sqrt(speed[i+1]*speed[i+1]+2*maxAcc*seg[i]))
	}

	times := make([]time.Duration, len(points))
	var elapsed float64
	for k, length := range seg {
		avg := (speed[k] + speed[k+1]) / 2
		if avg <= 0 {
			// Only a single segment starting and ending at rest has no average speed; time it
			// as a triangle profile.
			avg = math.Sqrt(maxAcc*length) / 2
		}
		elapsed += length / avg
		times[k+1] = time.Duration(elapsed * float64(time.Second))
	}
	return timedPath{points: points, times: times}, nil
}

// densify drops repeated waypoints and splits segments so no joint moves more than
// maxSegmentRad between consecutive points.
func densify(path [][]float64) ([][]float64, error) {
	dof := len(path[0])
	out := [][]float64{path[0]}
	for _, next := range path[1:] {
		if len(next) != dof {
			return nil, errRaggedPath
		}
		prev := out[len(out)-1]
		d := linf(prev, next)
		if d == 0 {
			continue
		}
		n := int(math.Ceil(d / maxSegmentRad))
		for s := 1; s <= n; s++ {
			out = append(out, lerp(prev, next, float64(s)/float64(n)))
		}
	}
	return out, nil
}

// sample returns the path's configuration every spacing, plus its final point, interpolating
// linearly in joint space between timed points.
func (tp timedPath) sample(spacing time.Duration) ([]time.Duration, [][]float64) {
	end := tp.times[len(tp.times)-1]
	if end == 0 {
		return []time.Duration{0}, [][]float64{tp.points[0]}
	}
	var times []time.Duration
	var configs [][]float64
	k := 0
	for t := time.Duration(0); t < end; t += spacing {
		for tp.times[k+1] < t {
			k++
		}
		frac := float64(t-tp.times[k]) / float64(tp.times[k+1]-tp.times[k])
		times = append(times, t)
		configs = append(configs, lerp(tp.points[k], tp.points[k+1], frac))
	}
	return append(times, end), append(configs, tp.points[len(tp.points)-1])
}

func linf(a, b []float64) float64 {
	m := 0.0
	for i := range a {
		m = math.Max(m, math.Abs(b[i]-a[i]))
	}
	return m
}

func lerp(a, b []float64, frac float64) []float64 {
	out := make([]float64, len(a))
	for i := range a {
		out[i] = a[i] + (b[i]-a[i])*frac
	}
	return out
}
