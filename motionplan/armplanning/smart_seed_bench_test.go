//go:build !386

package armplanning

import (
	"runtime"
	"sort"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
)

func processCPUSeconds(tb testing.TB) float64 {
	var usage syscall.Rusage
	test.That(tb, syscall.Getrusage(syscall.RUSAGE_SELF, &usage), test.ShouldBeNil)

	return float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6
}

// trackPeakHeap samples HeapInuse until the returned function is called, which returns the peak seen.
func trackPeakHeap() func() uint64 {
	var (
		peak uint64
		lock sync.Mutex
		stop = make(chan struct{})
		done = make(chan struct{})
	)

	go func() {
		defer close(done)

		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)

				lock.Lock()
				peak = max(peak, stats.HeapInuse)
				lock.Unlock()
			}
		}
	}()

	return func() uint64 {
		close(stop)
		<-done

		lock.Lock()
		defer lock.Unlock()

		return peak
	}
}

// Baseline:
//
//	time to build: 9.163945555s for: arm-left size: 19487171
//	time to build: 9.313261193s for: arm-right size: 19487171
//	time to build: 929.692µs for: head size: 1331
//	frame arm-left     dof: 7 entries: 19487171 boxes: 544903
//	frame arm-right    dof: 7 entries: 19487171 boxes: 544903
//	frame head         dof: 3 entries: 1331 boxes: 16
//
// Baseline vs RSDK-15062:
// ┌───────────────────────┬─────────────────┬─────────────────┬──────────────────┐
// │                       │  main baseline  │ current branch  │      change      │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ retained_heap_objects │ 42,249,236      │ 2,179,632       │ −95% (19× fewer) │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ retained_heap_MB      │ 5,181           │ 3,275           │ −37%             │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ peak_heap_MB          │ 8,277           │ 6,331           │ −24%             │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ wall time             │ 18.5 s          │ 11.3 s          │ −39%             │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ cpu_s/op              │ 67.5            │ 48.2            │ −29%             │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ per-arm cache build   │ 8.9 s and 9.5 s │ 5.6 s and 5.7 s │ about −40%       │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ total_alloc_MB        │ 16,533          │ 16,333          │ −1%              │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ gcs                   │ 11              │ 14              │ +3               │
// ├───────────────────────┼─────────────────┼─────────────────┼──────────────────┤
// │ entries_kept          │ 38,975,673      │ 38,975,673      │ same             │
// └───────────────────────┴─────────────────┴─────────────────┴──────────────────┘
func BenchmarkSmartSeedCacheBuild(b *testing.B) {
	req, err := ReadRequestFromFile("data/rsdk-15062-plans/counter-post-segmented/counter-post-segmented-1.json")
	test.That(b, err, test.ShouldBeNil)

	planReq, _, err := frozenRequest(req)
	test.That(b, err, test.ShouldBeNil)

	logger := logging.NewBlankLogger("seed-cache-bench")

	for range b.N {
		b.StopTimer()
		ClearSeedCache()
		runtime.GC()

		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		cpuBefore := processCPUSeconds(b)
		stopPeakTracking := trackPeakHeap()
		b.StartTimer()

		ssc, err := smartSeed(planReq.FrameSystem, logger)

		b.StopTimer()
		peakHeapInuse := stopPeakTracking()
		cpuSeconds := processCPUSeconds(b) - cpuBefore
		test.That(b, err, test.ShouldBeNil)

		runtime.GC()

		var after runtime.MemStats
		runtime.ReadMemStats(&after)

		sscCacheLock.Lock()
		distinctCaches := len(sscCache)
		entriesKept := 0
		for _, cache := range sscCache {
			entriesKept += cache.totalSize
		}
		sscCacheLock.Unlock()

		frameNames := make([]string, 0, len(ssc.rawCache))
		for name := range ssc.rawCache {
			frameNames = append(frameNames, name)
		}
		sort.Strings(frameNames)

		for _, name := range frameNames {
			cache := ssc.rawCache[name]
			b.Logf("frame %-12s dof: %d entries: %d boxes: %d", name, len(planReq.FrameSystem.Frame(name).DoF()), cache.totalSize, len(cache.boxes))
		}

		mb := float64(1 << 20)
		b.ReportMetric(float64(len(ssc.rawCache)), "frames_cached")
		b.ReportMetric(float64(distinctCaches), "distinct_caches")
		b.ReportMetric(float64(entriesKept), "entries_kept")
		b.ReportMetric(cpuSeconds, "cpu_s/op")
		b.ReportMetric(float64(peakHeapInuse)/mb, "peak_heap_MB")
		b.ReportMetric(float64(after.HeapAlloc)/mb, "retained_heap_MB")
		b.ReportMetric(float64(after.TotalAlloc-before.TotalAlloc)/mb, "total_alloc_MB")
		b.ReportMetric(float64(after.NumGC-before.NumGC), "gcs")
		// Live objects after a GC, so entries that share an allocation count once.
		b.ReportMetric(float64(after.HeapObjects-before.HeapObjects), "retained_heap_objects")

		runtime.KeepAlive(ssc)
	}
}
