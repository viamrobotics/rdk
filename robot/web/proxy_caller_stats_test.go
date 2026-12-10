package web

import (
	"context"
	"fmt"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.viam.com/test"

	"go.viam.com/rdk/config"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
)

type proxyCallPoint struct {
	machine, caller, resource, decision string
}

func collectProxyCalls(t *testing.T, reader *sdkmetric.ManualReader) map[proxyCallPoint]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	test.That(t, reader.Collect(context.Background(), &rm), test.ShouldBeNil)
	counts := map[proxyCallPoint]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != ProxyCallerRequestsMetric {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			test.That(t, ok, test.ShouldBeTrue)
			for _, dp := range sum.DataPoints {
				machine, _ := dp.Attributes.Value(ProxyCallerMachineAttribute)
				caller, _ := dp.Attributes.Value(ProxyCallerCallerAttribute)
				res, _ := dp.Attributes.Value(ResourceNameAttribute)
				decision, _ := dp.Attributes.Value(ProxyCallerDecisionAttribute)
				counts[proxyCallPoint{machine.AsString(), caller.AsString(), res.AsString(), decision.AsString()}] += dp.Value
			}
		}
	}
	return counts
}

func TestProxyCallerStats(t *testing.T) {
	key := proxyCallKey{machine: "api-key-id/machine", caller: "api-key-id/member", resource: "cam1"}

	t.Run("counts allowed and rejected calls per key for FTDC and OTel", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		prevProvider := otel.GetMeterProvider()
		otel.SetMeterProvider(provider)
		defer func() {
			otel.SetMeterProvider(prevProvider)
			test.That(t, provider.Shutdown(context.Background()), test.ShouldBeNil)
		}()

		stats := newProxyCallerStats(logging.NewTestLogger(t))
		stats.record(context.Background(), key, true)
		stats.record(context.Background(), key, true)
		stats.record(context.Background(), key, false)

		test.That(t, stats.Stats(), test.ShouldResemble, map[string]int64{
			"api-key-id/machine.api-key-id/member.cam1.allowed":  2,
			"api-key-id/machine.api-key-id/member.cam1.rejected": 1,
		})
		test.That(t, collectProxyCalls(t, reader), test.ShouldResemble, map[proxyCallPoint]int64{
			{"api-key-id/machine", "api-key-id/member", "cam1", "allowed"}:  2,
			{"api-key-id/machine", "api-key-id/member", "cam1", "rejected"}: 1,
		})
	})

	t.Run("keys past the limit are counted as overflow", func(t *testing.T) {
		stats := newProxyCallerStats(logging.NewTestLogger(t))
		for i := range maxProxyCallSeries + 5 {
			stats.record(context.Background(), proxyCallKey{"m", "c", fmt.Sprintf("res%d", i)}, false)
		}
		stats.record(context.Background(), proxyCallKey{"m", "c", "res0"}, true)

		counts := stats.Stats().(map[string]int64)
		test.That(t, counts, test.ShouldHaveLength, 2*(maxProxyCallSeries+1))
		test.That(t, counts["overflow.overflow.overflow.rejected"], test.ShouldEqual, 5)
		test.That(t, counts["m.c.res0.allowed"], test.ShouldEqual, 1)
	})

	t.Run("a nil stats does nothing", func(t *testing.T) {
		var stats *ProxyCallerStats
		stats.record(context.Background(), key, true)
		test.That(t, stats.Stats(), test.ShouldResemble, map[string]int64{})
	})
}

func TestProxyCallKey(t *testing.T) {
	const machineKeyID, memberKeyID = "machine-key-id", "member-key-id"
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{User: apiKeyUser(machineKeyID)},
		{User: apiKeyUser(memberKeyID)},
		{User: config.User{Type: config.UserTypeAppUserID, ID: testAppUserID}},
	}, logging.NewTestLogger(t))
	machine := rdkgrpc.Identity{Entity: machineKeyID}

	_, ok := ra.proxyCallKey(rdkgrpc.Caller{Identity: machine})
	test.That(t, ok, test.ShouldBeFalse)

	for _, tc := range []struct {
		name   string
		caller rdkgrpc.Caller
		want   proxyCallKey
	}{
		{
			"the first label is the caller",
			rdkgrpc.Caller{Identity: machine, ProxyCallers: []rdkgrpc.Identity{{Entity: memberKeyID}, {Entity: "hop"}}},
			proxyCallKey{machine: "api-key-id/" + machineKeyID, caller: "api-key-id/" + memberKeyID},
		},
		{
			"an app-user-id caller",
			rdkgrpc.Caller{Identity: machine, ProxyCallers: []rdkgrpc.Identity{{AppUserID: testAppUserID}}},
			proxyCallKey{machine: "api-key-id/" + machineKeyID, caller: "app-user-id/" + testAppUserID},
		},
		{
			"a caller with no entry is unknown",
			rdkgrpc.Caller{Identity: machine, ProxyCallers: []rdkgrpc.Identity{{Entity: "outsider"}, {Entity: memberKeyID}}},
			proxyCallKey{machine: "api-key-id/" + machineKeyID, caller: unknownProxyCallKey},
		},
		{
			"unparseable labels are invalid",
			rdkgrpc.Caller{Identity: machine, InvalidProxyCallers: true},
			proxyCallKey{machine: "api-key-id/" + machineKeyID, caller: invalidProxyCallKey},
		},
		{
			"an unauthenticated connection",
			rdkgrpc.Caller{ProxyCallers: []rdkgrpc.Identity{{Entity: memberKeyID}}},
			proxyCallKey{machine: "unauthenticated", caller: "api-key-id/" + memberKeyID},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, ok := ra.proxyCallKey(tc.caller)
			test.That(t, ok, test.ShouldBeTrue)
			test.That(t, key, test.ShouldResemble, tc.want)
		})
	}
}
