package multiarm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	rdkutils "go.viam.com/rdk/utils"
)

// ErrLinkDrifted is returned when a linked pair of frames strays past its tolerance mid-move.
var ErrLinkDrifted = errors.New("linked frames drifted apart")

// StatusCommand is the DoCommand a driver may answer with timestamped joints, so arms read at
// slightly different moments can be compared at one instant: "received_at" (RFC 3339) and
// "jt_cur_pos_deg", optionally "jt_cur_tor_nm". Arms that don't answer it are read with
// JointPositions and stamped when the read returns.
var StatusCommand = map[string]interface{}{"command": "status"}

type doCommander interface {
	DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)
}

type armSample struct {
	at     time.Time
	joints []referenceframe.Input
	baseNm float64
}

type armHistory struct {
	prev, last *armSample
}

func (h *armHistory) add(s armSample) {
	if h.last != nil && s.at.Equal(h.last.at) {
		return
	}
	h.prev, h.last = h.last, &s
}

func (h *armHistory) jointsAt(t time.Time) []referenceframe.Input {
	if h.prev == nil || !t.Before(h.last.at) || t.Before(h.prev.at) {
		return h.last.joints
	}
	f := float64(t.Sub(h.prev.at)) / float64(h.last.at.Sub(h.prev.at))
	out := make([]referenceframe.Input, len(h.last.joints))
	for i := range out {
		out[i] = h.prev.joints[i] + f*(h.last.joints[i]-h.prev.joints[i])
	}
	return out
}

func statusSample(resp map[string]interface{}) (armSample, bool) {
	receivedAt, _ := resp["received_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, receivedAt)
	if err != nil {
		return armSample{}, false
	}
	degs, ok := resp["jt_cur_pos_deg"].([]interface{})
	if !ok || len(degs) == 0 {
		return armSample{}, false
	}
	joints := make([]referenceframe.Input, len(degs))
	for i, d := range degs {
		v, ok := d.(float64)
		if !ok {
			return armSample{}, false
		}
		joints[i] = rdkutils.DegToRad(v)
	}
	baseNm := math.NaN()
	if torques, ok := resp["jt_cur_tor_nm"].([]interface{}); ok && len(torques) > 0 {
		if v, ok := torques[0].(float64); ok {
			baseNm = v
		}
	}
	return armSample{at: at, joints: joints, baseNm: baseNm}, true
}

// deviation is how far a link strays from its offset.
type deviation struct {
	mm  float64
	deg float64
}

func (d deviation) String() string {
	return fmt.Sprintf("%.2fmm / %.3f°", d.mm, d.deg)
}

func (d deviation) worst(o deviation) deviation {
	return deviation{mm: math.Max(d.mm, o.mm), deg: math.Max(d.deg, o.deg)}
}

// linkMonitor polls every arm's joints and checks each link still holds its offset.
type linkMonitor struct {
	fs       *referenceframe.FrameSystem
	base     referenceframe.FrameSystemInputs // inputs for every frame other than the arms
	arms     []Member
	links    []motionplan.RelativePoseConstraint
	interval time.Duration

	history  []armHistory
	noStatus []bool
	worstNm  []float64
}

// watch polls until ctx ends and returns the worst deviation seen. It calls breach and returns an
// error as soon as a link exceeds its tolerance, or when the arms cannot be read, since an unread
// link cannot be called safe.
func (m *linkMonitor) watch(ctx context.Context, breach func()) (deviation, error) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	var worst deviation
	for {
		select {
		case <-ctx.Done():
			return worst, nil
		case <-ticker.C:
		}
		d, err := m.measure(ctx)
		worst = worst.worst(d)
		if err != nil {
			if ctx.Err() != nil {
				return worst, nil
			}
			breach()
			return worst, fmt.Errorf("link monitor: %w", err)
		}
	}
}

// measure reads every arm and returns the worst deviation over the links, or ErrLinkDrifted when
// one is past its tolerance.
func (m *linkMonitor) measure(ctx context.Context) (deviation, error) {
	if m.history == nil {
		m.history = make([]armHistory, len(m.arms))
		m.noStatus = make([]bool, len(m.arms))
		m.worstNm = make([]float64, len(m.arms))
		for i := range m.worstNm {
			m.worstNm[i] = math.NaN()
		}
	}
	samples := make([]armSample, len(m.arms))
	errs := make([]error, len(m.arms))
	var wg sync.WaitGroup
	for i := range m.arms {
		wg.Go(func() { samples[i], errs[i] = m.read(ctx, i) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return deviation{}, err
	}
	common := samples[0].at
	for i, s := range samples {
		m.history[i].add(s)
		if s.at.Before(common) {
			common = s.at
		}
		if nm := math.Abs(s.baseNm); !math.IsNaN(nm) && (math.IsNaN(m.worstNm[i]) || nm > m.worstNm[i]) {
			m.worstNm[i] = nm
		}
	}
	inputs := referenceframe.FrameSystemInputs{}
	for name, in := range m.base {
		inputs[name] = in
	}
	for i, a := range m.arms {
		inputs[a.Name] = m.history[i].jointsAt(common)
	}
	return linkDeviation(m.fs, inputs, m.links)
}

func (m *linkMonitor) read(ctx context.Context, i int) (armSample, error) {
	a := m.arms[i]
	if dc, ok := a.Arm.(doCommander); ok && !m.noStatus[i] {
		resp, err := dc.DoCommand(ctx, StatusCommand)
		if err == nil {
			if s, ok := statusSample(resp); ok {
				return s, nil
			}
		}
		m.noStatus[i] = true
	}
	joints, err := a.Arm.JointPositions(ctx, nil)
	return armSample{at: time.Now(), joints: joints, baseNm: math.NaN()}, err
}

func (m *linkMonitor) baseTorques() string {
	var parts []string
	for i, nm := range m.worstNm {
		if !math.IsNaN(nm) {
			parts = append(parts, fmt.Sprintf("%s %.0f Nm", m.arms[i].Name, nm))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ", worst base-joint torque " + strings.Join(parts, " / ")
}

// linkDeviation is the worst deviation, in mm and degrees, over links at inputs. It returns
// ErrLinkDrifted with the first link past its tolerance.
func linkDeviation(
	fs *referenceframe.FrameSystem, inputs referenceframe.FrameSystemInputs, links []motionplan.RelativePoseConstraint,
) (deviation, error) {
	lin := inputs.ToLinearInputs()
	pose := func(frame string) (spatialmath.Pose, error) {
		tf, err := fs.Transform(lin, referenceframe.NewZeroPoseInFrame(frame), referenceframe.World)
		if err != nil {
			return nil, err
		}
		return tf.(*referenceframe.PoseInFrame).Pose(), nil
	}
	var worst deviation
	for _, link := range links {
		a, err := pose(link.FrameA)
		if err != nil {
			return worst, err
		}
		b, err := pose(link.FrameB)
		if err != nil {
			return worst, err
		}
		mm, deg := spatialmath.RelativePoseDeviation(a, b, link.Offset)
		d := deviation{mm: mm, deg: deg}
		worst = worst.worst(d)
		if mm > link.PositionToleranceMM || deg > link.OrientationToleranceDegs {
			return worst, fmt.Errorf("%w: %s to %s is off by %s, limit %.2fmm / %.3f°",
				ErrLinkDrifted, link.FrameA, link.FrameB, d, link.PositionToleranceMM, link.OrientationToleranceDegs)
		}
	}
	return worst, nil
}
