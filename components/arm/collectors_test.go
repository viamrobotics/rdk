package arm_test

import (
	"context"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/golang/geo/r3"
	datasyncpb "go.viam.com/api/app/datasync/v1"
	pb "go.viam.com/api/component/arm/v1"
	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/data"
	datatu "go.viam.com/rdk/data/testutils"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	tu "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/inject"
)

const (
	componentName   = "arm"
	captureInterval = time.Millisecond
)

var (
	floatList    = &pb.JointPositions{Values: []float64{1.0, 2.0, 3.0}}
	doCommandMap = map[string]interface{}{
		"readings": map[string]interface{}{
			"values": []interface{}{1.0, 2.0, 3.0},
		},
	}
)

func TestCollectors(t *testing.T) {
	tests := []struct {
		name      string
		collector data.CollectorConstructor
		expected  []*datasyncpb.SensorData
	}{
		{
			name:      "End position collector should write a pose",
			collector: arm.NewEndPositionCollector,
			expected: []*datasyncpb.SensorData{{
				Metadata: &datasyncpb.SensorMetadata{},
				Data: &datasyncpb.SensorData_Struct{Struct: tu.ToStructPBStruct(t, map[string]any{
					"pose": map[string]any{
						"o_x":   0,
						"o_y":   0,
						"o_z":   1,
						"theta": 0,
						"x":     1,
						"y":     2,
						"z":     3,
					},
				})},
			}},
		},
		{
			name:      "Joint positions collector should write a list of positions",
			collector: arm.NewJointPositionsCollector,
			expected: []*datasyncpb.SensorData{{
				Metadata: &datasyncpb.SensorMetadata{},
				Data: &datasyncpb.SensorData_Struct{Struct: tu.ToStructPBStruct(t, map[string]any{
					"positions": map[string]any{
						"values": []any{1.0, 2.0, 3.0},
					},
				})},
			}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			buf := tu.NewMockBuffer(t)
			params := data.CollectorParams{
				DataType:      data.CaptureTypeTabular,
				ComponentName: componentName,
				Interval:      captureInterval,
				Logger:        logging.NewTestLogger(t),
				Clock:         clock.New(),
				Target:        buf,
			}

			arm := newArm()
			col, err := tc.collector(arm, params)
			test.That(t, err, test.ShouldBeNil)

			defer col.Close()
			col.Collect()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			tu.CheckMockBufferWrites(t, ctx, start, buf.Writes, tc.expected)
			buf.Close()
		})
	}
}

func TestCollectorOnCaptureClock(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := data.NewSimCaptureClock(start)
	buf := tu.NewMockBuffer(t)
	col, err := arm.NewJointPositionsCollector(newArm(), data.CollectorParams{
		DataType:      data.CaptureTypeTabular,
		ComponentName: componentName,
		Interval:      500 * time.Millisecond,
		Logger:        logging.NewTestLogger(t),
		CaptureClock:  clk,
		Target:        buf,
	})
	test.That(t, err, test.ShouldBeNil)
	defer col.Close()
	defer buf.Close()
	col.Collect()

	clk.SetSimTime(0)
	clk.SetSimTime(0.4)
	select {
	case <-buf.Writes:
		t.Fatal("captured before a capture interval of simulated time had passed")
	case <-time.After(50 * time.Millisecond):
	}

	clk.SetSimTime(0.5)
	select {
	case written := <-buf.Writes:
		captured := start.Add(500 * time.Millisecond)
		test.That(t, written[0].GetMetadata().GetTimeRequested().AsTime(), test.ShouldEqual, captured)
		test.That(t, written[0].GetMetadata().GetTimeReceived().AsTime(), test.ShouldEqual, captured)
	case <-time.After(time.Second):
		t.Fatal("did not capture once a capture interval of simulated time had passed")
	}
}

func TestDoCommandCollector(t *testing.T) {
	datatu.TestDoCommandCollector(t, datatu.DoCommandTestConfig{
		ComponentName:   componentName,
		CaptureInterval: captureInterval,
		DoCommandMap:    doCommandMap,
		Collector:       arm.NewDoCommandCollector,
		ResourceFactory: func() interface{} { return newArm() },
	})
}

func newArm() arm.Arm {
	a := &inject.Arm{}
	a.EndPositionFunc = func(ctx context.Context, extra map[string]interface{}) (spatialmath.Pose, error) {
		return spatialmath.NewPoseFromPoint(r3.Vector{X: 1, Y: 2, Z: 3}), nil
	}
	a.JointPositionsFunc = func(ctx context.Context, extra map[string]interface{}) ([]referenceframe.Input, error) {
		return referenceframe.JointPositionsToRadians(floatList), nil
	}
	a.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) {
		return nil, nil
	}
	a.DoFunc = func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
		return doCommandMap, nil
	}
	return a
}

func TestGetWorldPoseCollector(t *testing.T) {
	datatu.TestGetWorldPoseCollector(t, datatu.GetWorldPoseTestConfig{
		ComponentName:   componentName,
		CaptureInterval: captureInterval,
		Collector:       arm.NewGetWorldPoseCollector,
		ResourceFactory: func() interface{} { return newArm() },
	})
}
