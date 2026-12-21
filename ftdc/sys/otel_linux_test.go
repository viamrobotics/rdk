//go:build linux

package sys

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/procfs"
	"go.viam.com/test"
)

func TestNetworkMetricsSkipUnreadableSockets(t *testing.T) {
	provider, reader := newTestMeterProvider(t)

	// A proc filesystem that lists UDP sockets but has no TCP socket file to read.
	procDir := t.TempDir()
	test.That(t, os.Mkdir(filepath.Join(procDir, "net"), 0o750), test.ShouldBeNil)
	udp := "   sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops\n" +
		"  100: 00000000:0044 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 1 2 0000000000000000 7\n"
	test.That(t, os.WriteFile(filepath.Join(procDir, "net", "udp"), []byte(udp), 0o600), test.ShouldBeNil)
	fs, err := procfs.NewFS(procDir)
	test.That(t, err, test.ShouldBeNil)

	unregister, err := registerNetworkMetrics(provider, &netStatser{fs})
	test.That(t, err, test.ShouldBeNil)
	defer unregister()

	points := collect(t, reader)
	for _, name := range []string{NetworkSocketCountMetric, NetworkSocketQueueLengthMetric} {
		for _, p := range points[name] {
			test.That(t, p.attr("network.transport"), test.ShouldEqual, "udp")
		}
	}
	test.That(t, len(points[NetworkSocketCountMetric]), test.ShouldEqual, 1)
	test.That(t, len(points[NetworkSocketQueueLengthMetric]), test.ShouldEqual, 2)
	test.That(t, len(points[NetworkUDPDropsMetric]), test.ShouldEqual, 1)
	test.That(t, points[NetworkUDPDropsMetric][0].value, test.ShouldEqual, 7)
}
