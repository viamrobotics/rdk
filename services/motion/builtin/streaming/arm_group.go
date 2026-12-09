package streaming

import (
	"context"
	"sync"
	"time"

	"go.uber.org/multierr"

	arm "go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/services/motion/builtin/streaming/diagnostics"
)

// armJoints is an arm and how many consecutive joints of a group's joint vector it owns.
type armJoints struct {
	arm    arm.Arm
	joints int
}

// armGroup streams one trajectory over a joint vector to several arms, each one receiving its own
// span of every pvat, all on the same trajectory clock.
type armGroup struct {
	members []armJoints
	streams []*armStream
}

func newArmGroup(ctx context.Context, members []armJoints, diag *diagnostics.SingleSessionDiagnostics) *armGroup {
	g := &armGroup{members: members}
	for _, m := range members {
		g.streams = append(g.streams, newArmStream(ctx, m.arm, diag))
	}
	return g
}

func (g *armGroup) send(ctx context.Context, pvats []pvat) error {
	start := 0
	for i, m := range g.members {
		end := start + m.joints
		span := make([]pvat, len(pvats))
		for j, p := range pvats {
			span[j] = pvat{
				positions:     p.positions[start:end],
				velocities:    p.velocities[start:end],
				accelerations: p.accelerations[start:end],
				time:          p.time,
			}
		}
		if err := g.streams[i].send(ctx, span); err != nil {
			return err
		}
		start = end
	}
	return nil
}

// close ends every arm's stream and waits for all of them to finish executing. The streams are
// closed together: an arm left waiting on more input while another finishes would sit idle at
// the end of its trajectory instead of completing it.
func (g *armGroup) close() error {
	errs := make([]error, len(g.streams))
	var wg sync.WaitGroup
	for i, s := range g.streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.close()
		}()
	}
	wg.Wait()
	return multierr.Combine(errs...)
}

func (g *armGroup) stop(ctx context.Context) error {
	var err error
	for _, m := range g.members {
		err = multierr.Combine(err, stopArm(ctx, m.arm))
	}
	return err
}

func (g *armGroup) currentEstimatedRunwayInArm() time.Duration {
	runway := g.streams[0].currentEstimatedRunwayInArm()
	for _, s := range g.streams[1:] {
		runway = min(runway, s.currentEstimatedRunwayInArm())
	}
	return runway
}

const stopArmTimeout = time.Minute

// stopArm stops the arm within stopArmTimeout, regardless of whether ctx has been canceled.
func stopArm(ctx context.Context, a arm.Arm) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopArmTimeout)
	defer cancel()
	return a.Stop(stopCtx, nil)
}
