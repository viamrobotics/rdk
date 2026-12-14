package web

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	echopb "go.viam.com/api/component/testecho/v1"
	robotpb "go.viam.com/api/robot/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/generic"
	rgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	genericservice "go.viam.com/rdk/services/generic"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
)

type durationPoint struct {
	resourceName, service, method string
	code                          codes.Code
}

// collectDurations returns the number of recorded requests per resource, service, method, and
// status code.
func collectDurations(t *testing.T, reader *sdkmetric.ManualReader) map[durationPoint]uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	test.That(t, reader.Collect(context.Background(), &rm), test.ShouldBeNil)
	counts := map[durationPoint]uint64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != RequestDurationMetric {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			test.That(t, ok, test.ShouldBeTrue)
			for _, dp := range hist.DataPoints {
				value := func(key attribute.Key) attribute.Value {
					v, _ := dp.Attributes.Value(key)
					return v
				}
				counts[durationPoint{
					resourceName: value(ResourceNameAttribute).AsString(),
					service:      value(semconv.RPCServiceKey).AsString(),
					method:       value(semconv.RPCMethodKey).AsString(),
					code:         codes.Code(value(semconv.RPCGRPCStatusCodeKey).AsInt64()),
				}] += dp.Count
			}
		}
	}
	return counts
}

const (
	robotService     = "viam.robot.v1.RobotService"
	echoService      = "viam.component.testecho.v1.TestEchoService"
	genericComponent = "viam.component.generic.v1.GenericService"
	genericService   = "viam.service.generic.v1.GenericService"
)

func TestRequestDurationMetric(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	prevProvider := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	defer func() {
		otel.SetMeterProvider(prevProvider)
		test.That(t, provider.Shutdown(context.Background()), test.ShouldBeNil)
	}()

	echoAPI := resource.NewAPI("rdk", "component", "echo")
	resource.RegisterAPI(echoAPI, resource.APIRegistration[resource.Resource]{
		RPCServiceServerConstructor: func(apiResColl resource.APIResourceGetter[resource.Resource], logger logging.Logger) interface{} {
			return &echoServer{}
		},
		RPCServiceHandler: echopb.RegisterTestEchoServiceHandlerFromEndpoint,
		RPCServiceDesc:    &echopb.TestEchoService_ServiceDesc,
	})
	defer resource.DeregisterAPI(echoAPI)

	logger := logging.NewTestLogger(t)
	ctx, iRobot := setupRobotCtx(t)
	iRobot.(*inject.Robot).MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
		return robot.MachineStatus{}, nil
	}

	svc := New(iRobot, logger)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, svc.Start(ctx, options), test.ShouldBeNil)
	defer func() { test.That(t, svc.Close(ctx), test.ShouldBeNil) }()

	conn, err := rgrpc.Dial(context.Background(), addr, logger, rpc.WithWebRTCOptions(rpc.DialWebRTCOptions{Disable: true}))
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, conn.Close(), test.ShouldBeNil) }()

	_, err = robotpb.NewRobotServiceClient(conn).GetMachineStatus(ctx, &robotpb.GetMachineStatusRequest{})
	test.That(t, err, test.ShouldBeNil)

	echoClient := echopb.NewTestEchoServiceClient(conn)
	for range 2 {
		_, err = echoClient.Echo(ctx, &echopb.EchoRequest{Name: "test1"})
		test.That(t, err, test.ShouldBeNil)
	}
	_, err = echoClient.Echo(ctx, &echopb.EchoRequest{Name: "test2"})
	test.That(t, err, test.ShouldBeNil)

	stream, err := echoClient.EchoMultiple(ctx, &echopb.EchoMultipleRequest{Name: "test1", Message: "ab"})
	test.That(t, err, test.ShouldBeNil)
	for {
		if _, err := stream.Recv(); err != nil {
			test.That(t, err, test.ShouldEqual, io.EOF)
			break
		}
	}

	generic, err := genericservice.NewClientFromConn(ctx, conn, "", genericservice.Named("generictest"), logger)
	test.That(t, err, test.ShouldBeNil)
	// The injected resource has no DoCommand, so the handler panics.
	_, err = generic.DoCommand(ctx, nil)
	test.That(t, status.Code(err), test.ShouldEqual, codes.Internal)
	iRobot.(*inject.Robot).FindBySimpleNameAndAPIFunc = func(s string, a resource.API) (resource.Resource, error) {
		return nil, resource.NewNotFoundError(resource.NewName(a, s))
	}
	_, err = generic.DoCommand(ctx, nil)
	test.That(t, status.Code(err), test.ShouldEqual, codes.Unknown)

	test.That(t, collectDurations(t, reader), test.ShouldResemble, map[durationPoint]uint64{
		{"", robotService, "GetMachineStatus", codes.OK}:             1,
		{"test1", echoService, "Echo", codes.OK}:                     2,
		{"test2", echoService, "Echo", codes.OK}:                     1,
		{"test1", echoService, "EchoMultiple", codes.OK}:             1,
		{"", genericService, "DoCommand", codes.Unknown}:             1,
		{"generictest", genericService, "DoCommand", codes.Internal}: 1,
	})
}

func newTestRequestDuration(t *testing.T) (*requestDuration, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { test.That(t, provider.Shutdown(context.Background()), test.ShouldBeNil) })
	histogram, err := provider.Meter("test").Float64Histogram(RequestDurationMetric)
	test.That(t, err, test.ShouldBeNil)
	return &requestDuration{histogram: histogram}, reader
}

func TestRequestDurationSeparatesAmbiguousShortPaths(t *testing.T) {
	d, reader := newTestRequestDuration(t)

	component := extractViamAPI("/" + genericComponent + "/DoCommand")
	service := extractViamAPI("/" + genericService + "/DoCommand")
	test.That(t, component.shortPath, test.ShouldEqual, service.shortPath)

	ctx := context.Background()
	d.record(ctx, "", component, time.Millisecond, nil)
	d.record(ctx, "", service, time.Millisecond, nil)
	d.record(ctx, "", service, time.Millisecond, nil)

	test.That(t, collectDurations(t, reader), test.ShouldResemble, map[durationPoint]uint64{
		{"", genericComponent, "DoCommand", codes.OK}: 1,
		{"", genericService, "DoCommand", codes.OK}:   2,
	})
}

func TestRequestDurationDropsMissingResourceNames(t *testing.T) {
	d, reader := newTestRequestDuration(t)
	method := extractViamAPI("/" + genericComponent + "/DoCommand")
	name := resource.NewName(generic.API, "gone")
	unavailable := resource.NewNotAvailableError(name, errors.New("still building"))

	ctx := context.Background()
	d.record(ctx, "gone", method, time.Millisecond, resource.NewNotFoundError(name))
	d.record(ctx, "gone", method, time.Millisecond, &resource.NodeNotFoundError{Name: name.Name, API: name.API})
	d.record(ctx, "present", method, time.Millisecond, unavailable)

	test.That(t, collectDurations(t, reader), test.ShouldResemble, map[durationPoint]uint64{
		{"", genericComponent, "DoCommand", codes.Unknown}:        2,
		{"present", genericComponent, "DoCommand", codes.Unknown}: 1,
	})
}
