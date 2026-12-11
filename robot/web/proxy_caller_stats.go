package web

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/utils/ssync"
)

const (
	// ProxyCallerRequestsMetric counts calls carrying viam-proxy-caller metadata that user_permissions
	// allowed or rejected, labeled by the calling machine, the originating caller, the resource, and
	// the decision.
	ProxyCallerRequestsMetric = "viam.proxy_caller.requests"

	// ProxyCallerMachineAttribute is the identity of the calling machine.
	ProxyCallerMachineAttribute = attribute.Key("viam.proxy_caller.machine")
	// ProxyCallerCallerAttribute is the first viam-proxy-caller label: the caller that started the
	// chain of calls.
	ProxyCallerCallerAttribute = attribute.Key("viam.proxy_caller.caller")
	// ProxyCallerDecisionAttribute is "allowed" or "rejected".
	ProxyCallerDecisionAttribute = attribute.Key("viam.proxy_caller.decision")

	// unknownProxyCallKey replaces a caller label or resource name that is not known to this
	// machine.
	unknownProxyCallKey = "unknown"
	// invalidProxyCallKey is the caller of a call whose viam-proxy-caller metadata did not parse.
	invalidProxyCallKey = "invalid"
	// anyResourceProxyCallKey is the resource of a stream rejected before its first message, which
	// names the resource, arrives.
	anyResourceProxyCallKey = "_any"
	// overflowProxyCallKey replaces every part of a key once maxProxyCallSeries keys exist.
	overflowProxyCallKey = "overflow"

	// maxProxyCallSeries bounds the number of distinct keys, as a backstop to the per-part bounds.
	maxProxyCallSeries = 1000
)

type proxyCallKey struct {
	machine, caller, resource string
}

type proxyCallCounts struct {
	allowed, rejected atomic.Int64
}

type proxyCallSeries struct {
	key     proxyCallKey
	allowed bool
}

// ProxyCallerStats counts calls carrying viam-proxy-caller metadata that user_permissions allowed
// or rejected, for FTDC and OTel.
type ProxyCallerStats struct {
	logger logging.Logger

	counts       ssync.Map[proxyCallKey, *proxyCallCounts]
	numKeys      atomic.Int64
	overflowOnce atomic.Bool

	// requests is nil if its instrument could not be created.
	requests metric.Int64Counter
	// attrs caches each series' attributes so steady-state calls do not allocate them.
	attrs ssync.Map[proxyCallSeries, metric.AddOption]
}

// newProxyCallerStats returns stats whose FTDC counts are always kept. Its OTel counter comes from
// the global MeterProvider, which records nothing unless OTLP metrics export is configured.
func newProxyCallerStats(logger logging.Logger) *ProxyCallerStats {
	s := &ProxyCallerStats{logger: logger}
	requests, err := otel.Meter("go.viam.com/rdk/robot/web").Int64Counter(ProxyCallerRequestsMetric,
		metric.WithDescription("Calls carrying viam-proxy-caller metadata allowed or rejected by user_permissions."))
	if err != nil {
		logger.Warnw("Failed to create proxy caller metric", "metric", ProxyCallerRequestsMetric, "err", err)
		return s
	}
	s.requests = requests
	return s
}

func (s *ProxyCallerStats) record(ctx context.Context, key proxyCallKey, allowed bool) {
	if s == nil {
		return
	}
	key, counts := s.countsFor(key)
	if allowed {
		counts.allowed.Add(1)
	} else {
		counts.rejected.Add(1)
	}
	if s.requests == nil {
		return
	}
	series := proxyCallSeries{key: key, allowed: allowed}
	opt, ok := s.attrs.Load(series)
	if !ok {
		decision := "rejected"
		if allowed {
			decision = "allowed"
		}
		opt, _ = s.attrs.LoadOrStore(series, metric.WithAttributeSet(attribute.NewSet(
			ProxyCallerMachineAttribute.String(series.key.machine),
			ProxyCallerCallerAttribute.String(series.key.caller),
			ResourceNameAttribute.String(series.key.resource),
			ProxyCallerDecisionAttribute.String(decision),
		)))
	}
	s.requests.Add(ctx, 1, opt)
}

// countsFor returns key and its counts, or the overflow key and its counts if key is new and
// maxProxyCallSeries keys already exist.
func (s *ProxyCallerStats) countsFor(key proxyCallKey) (proxyCallKey, *proxyCallCounts) {
	if counts, ok := s.counts.Load(key); ok {
		return key, counts
	}
	if s.numKeys.Add(1) > maxProxyCallSeries {
		s.numKeys.Add(-1)
		if s.overflowOnce.CompareAndSwap(false, true) {
			s.logger.Warnw("Too many distinct proxy caller series; counting further ones as overflow",
				"limit", maxProxyCallSeries)
		}
		key = proxyCallKey{overflowProxyCallKey, overflowProxyCallKey, overflowProxyCallKey}
		counts, _ := s.counts.LoadOrStore(key, &proxyCallCounts{})
		return key, counts
	}
	counts, loaded := s.counts.LoadOrStore(key, &proxyCallCounts{})
	if loaded {
		s.numKeys.Add(-1)
	}
	return key, counts
}

// Stats satisfies the ftdc.Statser interface. Keys are "<machine>.<caller>.<resource>.allowed" and
// ".rejected".
func (s *ProxyCallerStats) Stats() any {
	ret := map[string]int64{}
	if s == nil {
		return ret
	}
	for key, counts := range s.counts.Range {
		prefix := key.machine + "." + key.caller + "." + key.resource
		ret[prefix+".allowed"] = counts.allowed.Load()
		ret[prefix+".rejected"] = counts.rejected.Load()
	}
	return ret
}
