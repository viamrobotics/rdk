package sys

import (
	"context"
	"os"
	"runtime"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.viam.com/test"
)

// point is one collected data point, with its value converted to a float.
type point struct {
	attrs attribute.Set
	value float64
}

func (p point) attr(key attribute.Key) string {
	v, _ := p.attrs.Value(key)
	return v.AsString()
}

func newTestMeterProvider(t *testing.T) (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		test.That(t, provider.Shutdown(context.Background()), test.ShouldBeNil)
	})
	return provider, reader
}

// collect returns the data points of every collected metric by metric name.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string][]point {
	t.Helper()
	var rm metricdata.ResourceMetrics
	test.That(t, reader.Collect(context.Background(), &rm), test.ShouldBeNil)
	ret := map[string][]point{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					ret[m.Name] = append(ret[m.Name], point{dp.Attributes, float64(dp.Value)})
				}
			case metricdata.Sum[float64]:
				for _, dp := range data.DataPoints {
					ret[m.Name] = append(ret[m.Name], point{dp.Attributes, dp.Value})
				}
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					ret[m.Name] = append(ret[m.Name], point{dp.Attributes, float64(dp.Value)})
				}
			case metricdata.Gauge[float64]:
				for _, dp := range data.DataPoints {
					ret[m.Name] = append(ret[m.Name], point{dp.Attributes, dp.Value})
				}
			default:
				t.Fatalf("unexpected data type %T for metric %v", data, m.Name)
			}
		}
	}
	return ret
}

func TestRegisterProcessMetrics(t *testing.T) {
	provider, reader := newTestMeterProvider(t)

	unregisterSelf, err := RegisterProcessMetrics(provider, os.Getpid())
	test.That(t, err, test.ShouldBeNil)
	unregisterModule, err := RegisterProcessMetrics(provider, os.Getpid(), ModuleNameAttribute.String("mod"))
	test.That(t, err, test.ShouldBeNil)

	points := collect(t, reader)

	// Each registration reports its own series, told apart by the module name.
	for _, name := range []string{"process.uptime", "process.memory.usage", "process.memory.virtual"} {
		test.That(t, len(points[name]), test.ShouldEqual, 2)
		modules := map[string]bool{}
		for _, p := range points[name] {
			modules[p.attr(ModuleNameAttribute)] = true
			// qemu-user, which runs the 32-bit arm CI job, reports the memory fields as 0.
			if name == "process.uptime" || runtime.GOARCH != "arm" {
				test.That(t, p.value, test.ShouldBeGreaterThan, 0)
			}
		}
		test.That(t, modules, test.ShouldResemble, map[string]bool{"": true, "mod": true})
	}

	// Memory is reported in bytes: this process occupies more than a megabyte, and a value in
	// megabytes would not reach 1,000,000.
	if runtime.GOARCH != "arm" {
		test.That(t, points["process.memory.usage"][0].value, test.ShouldBeGreaterThan, 1_000_000)
	}

	type cpuSeries struct{ module, mode string }
	cpuTimes := map[cpuSeries]bool{}
	for _, p := range points["process.cpu.time"] {
		test.That(t, p.value, test.ShouldBeGreaterThanOrEqualTo, 0)
		cpuTimes[cpuSeries{p.attr(ModuleNameAttribute), p.attr(semconv.CPUModeKey)}] = true
	}
	test.That(t, cpuTimes, test.ShouldResemble, map[cpuSeries]bool{
		{"", "user"}: true, {"", "system"}: true, {"mod", "user"}: true, {"mod", "system"}: true,
	})

	unregisterModule()
	points = collect(t, reader)
	test.That(t, len(points["process.uptime"]), test.ShouldEqual, 1)
	test.That(t, points["process.uptime"][0].attr(ModuleNameAttribute), test.ShouldEqual, "")

	unregisterSelf()
	test.That(t, collect(t, reader)["process.uptime"], test.ShouldBeEmpty)
}

func TestRegisterProcessMetricsInvalidPid(t *testing.T) {
	_, err := RegisterProcessMetrics(noop.NewMeterProvider(), -1)
	test.That(t, err, test.ShouldNotBeNil)
}

func TestRegisterNetworkMetrics(t *testing.T) {
	provider, reader := newTestMeterProvider(t)

	unregister, err := RegisterNetworkMetrics(provider)
	if runtime.GOOS == "darwin" {
		test.That(t, err, test.ShouldNotBeNil)
		return
	}
	test.That(t, err, test.ShouldBeNil)

	points := collect(t, reader)

	// Every machine has a loopback interface, and each interface reports both directions.
	for _, name := range []string{
		"system.network.io", "system.network.packet.count", "system.network.errors", "system.network.packet.dropped",
	} {
		directions := map[string]map[string]bool{}
		for _, p := range points[name] {
			iface := p.attr(semconv.NetworkInterfaceNameKey)
			test.That(t, iface, test.ShouldNotBeEmpty)
			if directions[iface] == nil {
				directions[iface] = map[string]bool{}
			}
			directions[iface][p.attr(semconv.NetworkIODirectionKey)] = true
		}
		test.That(t, len(directions), test.ShouldBeGreaterThan, 0)
		for _, dirs := range directions {
			test.That(t, dirs, test.ShouldResemble, map[string]bool{"receive": true, "transmit": true})
		}
	}

	transports := map[string]bool{}
	for _, p := range points[NetworkSocketCountMetric] {
		transports[p.attr(semconv.NetworkTransportKey)] = true
	}
	test.That(t, transports, test.ShouldResemble, map[string]bool{"tcp": true, "udp": true})

	// Queue lengths and UDP drops are only collected on linux.
	if runtime.GOOS == "linux" {
		test.That(t, len(points[NetworkSocketQueueLengthMetric]), test.ShouldEqual, 4)
		test.That(t, len(points[NetworkUDPDropsMetric]), test.ShouldEqual, 1)
	} else {
		test.That(t, points[NetworkSocketQueueLengthMetric], test.ShouldBeEmpty)
		test.That(t, points[NetworkUDPDropsMetric], test.ShouldBeEmpty)
	}

	unregister()
	test.That(t, collect(t, reader)["system.network.io"], test.ShouldBeEmpty)
}
