package sys

import (
	"context"
	"runtime"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

const (
	// NetworkSocketCountMetric is the number of sockets in use, labeled by transport.
	NetworkSocketCountMetric = "viam.network.socket.count"
	// NetworkSocketQueueLengthMetric is the total length of all socket queues, labeled by transport
	// and direction. The lengths are in bytes, except that a listening TCP socket contributes the
	// number of connections in its accept backlog to the receive total. It is only reported on linux.
	NetworkSocketQueueLengthMetric = "viam.network.socket.queue.length"
	// NetworkUDPDropsMetric is the number of datagrams dropped by the UDP sockets that are currently
	// open, so it falls when one of them closes. It is only reported on linux.
	NetworkUDPDropsMetric = "viam.network.udp.drops"

	// ModuleNameAttribute is the name of the module a process metric describes. It is omitted for
	// viam-server's own process.
	ModuleNameAttribute = attribute.Key("viam.module.name")

	meterName = "go.viam.com/rdk/ftdc/sys"
)

// RegisterProcessMetrics reports the CPU time, uptime, and memory of the process with the given pid
// to the global MeterProvider, which records nothing unless metrics export is enabled. Processes
// are told apart by attrs. Nothing is reported once the process has exited. The returned function
// stops the reporting.
func RegisterProcessMetrics(pid int, attrs ...attribute.KeyValue) (func(), error) {
	statser, err := newSysUsageStatser(pid)
	if err != nil {
		return nil, err
	}

	meter := otel.Meter(meterName)
	cpuTime, err := meter.Float64ObservableCounter("process.cpu.time",
		metric.WithUnit("s"),
		metric.WithDescription("Total CPU seconds broken down by different states."))
	if err != nil {
		return nil, err
	}
	uptime, err := meter.Float64ObservableGauge("process.uptime",
		metric.WithUnit("s"),
		metric.WithDescription("The time the process has been running."))
	if err != nil {
		return nil, err
	}
	memUsage, err := meter.Int64ObservableUpDownCounter("process.memory.usage",
		metric.WithUnit("By"),
		metric.WithDescription("The amount of physical memory in use."))
	if err != nil {
		return nil, err
	}
	memVirtual, err := meter.Int64ObservableUpDownCounter("process.memory.virtual",
		metric.WithUnit("By"),
		metric.WithDescription("The amount of committed virtual memory."))
	if err != nil {
		return nil, err
	}

	all := metric.WithAttributeSet(attribute.NewSet(attrs...))
	user := metric.WithAttributeSet(attribute.NewSet(append([]attribute.KeyValue{semconv.CPUModeUser}, attrs...)...))
	system := metric.WithAttributeSet(attribute.NewSet(append([]attribute.KeyValue{semconv.CPUModeSystem}, attrs...)...))

	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		usage, err := statser.usage()
		if err != nil {
			// The process exiting is expected, and returning the error would log it on every
			// collection until the caller stops the reporting.
			return nil //nolint:nilerr
		}
		o.ObserveFloat64(cpuTime, usage.userCPUSecs, user)
		o.ObserveFloat64(cpuTime, usage.systemCPUSecs, system)
		o.ObserveFloat64(uptime, usage.uptimeSecs, all)
		o.ObserveInt64(memUsage, usage.rssBytes, all)
		o.ObserveInt64(memVirtual, usage.vssBytes, all)
		return nil
	}, cpuTime, uptime, memUsage, memVirtual)
	if err != nil {
		return nil, err
	}
	return unregisterFunc(reg), nil
}

// RegisterNetworkMetrics reports the machine's per-interface traffic and socket usage to the
// global MeterProvider, which records nothing unless metrics export is enabled. It returns an
// error on platforms where network stats are not collected. The returned function stops the
// reporting.
func RegisterNetworkMetrics() (func(), error) {
	statser, err := newNetUsage()
	if err != nil {
		return nil, err
	}
	return registerNetworkMetrics(statser)
}

func registerNetworkMetrics(statser *netStatser) (func(), error) {
	meter := otel.Meter(meterName)
	counter := func(name, unit, desc string) (metric.Int64ObservableCounter, error) {
		return meter.Int64ObservableCounter(name, metric.WithUnit(unit), metric.WithDescription(desc))
	}
	ioBytes, err := counter("system.network.io", "By", "Bytes received and transmitted.")
	if err != nil {
		return nil, err
	}
	packets, err := counter("system.network.packet.count", "{packet}", "Packets received and transmitted.")
	if err != nil {
		return nil, err
	}
	errs, err := counter("system.network.errors", "{error}", "Count of network errors detected.")
	if err != nil {
		return nil, err
	}
	dropped, err := counter("system.network.packet.dropped", "{packet}",
		"Count of packets that are dropped or discarded even though there was no error.")
	if err != nil {
		return nil, err
	}
	udpDrops, err := meter.Int64ObservableGauge(NetworkUDPDropsMetric,
		metric.WithUnit("{packet}"),
		metric.WithDescription("Datagrams dropped by the UDP sockets that are currently open."))
	if err != nil {
		return nil, err
	}
	sockets, err := meter.Int64ObservableGauge(NetworkSocketCountMetric,
		metric.WithUnit("{socket}"),
		metric.WithDescription("Sockets in use."))
	if err != nil {
		return nil, err
	}
	queueLength, err := meter.Int64ObservableGauge(NetworkSocketQueueLengthMetric,
		metric.WithUnit("By"),
		metric.WithDescription("Total length of all socket queues."))
	if err != nil {
		return nil, err
	}

	// Queue lengths and UDP drops are only collected on linux; elsewhere they would read as zero.
	hasSocketDetails := runtime.GOOS == "linux"

	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		netStats, tcpOK, udpOK := statser.read()
		for name, line := range netStats.Ifaces {
			iface := semconv.NetworkInterfaceName(name)
			rx := metric.WithAttributes(iface, semconv.NetworkIODirectionReceive)
			tx := metric.WithAttributes(iface, semconv.NetworkIODirectionTransmit)
			observeUint64(o, ioBytes, line.RxBytes, rx)
			observeUint64(o, ioBytes, line.TxBytes, tx)
			observeUint64(o, packets, line.RxPackets, rx)
			observeUint64(o, packets, line.TxPackets, tx)
			observeUint64(o, errs, line.RxErrors, rx)
			observeUint64(o, errs, line.TxErrors, tx)
			observeUint64(o, dropped, line.RxDropped, rx)
			observeUint64(o, dropped, line.TxDropped, tx)
		}
		// A summary that could not be read is zeroed. Observing it would report a drop to zero, so
		// it is left out of this collection instead.
		for _, summary := range []struct {
			transport attribute.KeyValue
			stats     ifaceStats
			ok        bool
		}{
			{semconv.NetworkTransportTCP, netStats.TCP, tcpOK},
			{semconv.NetworkTransportUDP, netStats.UDP, udpOK},
		} {
			if !summary.ok {
				continue
			}
			observeUint64(o, sockets, summary.stats.UsedSockets, metric.WithAttributes(summary.transport))
			if hasSocketDetails {
				observeUint64(o, queueLength, summary.stats.RxQueueLength,
					metric.WithAttributes(summary.transport, semconv.NetworkIODirectionReceive))
				observeUint64(o, queueLength, summary.stats.TxQueueLength,
					metric.WithAttributes(summary.transport, semconv.NetworkIODirectionTransmit))
			}
		}
		if hasSocketDetails && udpOK {
			observeUint64(o, udpDrops, netStats.UDP.Drops)
		}
		return nil
	}, ioBytes, packets, errs, dropped, udpDrops, sockets, queueLength)
	if err != nil {
		return nil, err
	}
	return unregisterFunc(reg), nil
}

func observeUint64(o metric.Observer, inst metric.Int64Observable, v uint64, opts ...metric.ObserveOption) {
	o.ObserveInt64(inst, int64(v), opts...)
}

func unregisterFunc(reg metric.Registration) func() {
	return func() {
		if err := reg.Unregister(); err != nil {
			otel.Handle(err)
		}
	}
}
