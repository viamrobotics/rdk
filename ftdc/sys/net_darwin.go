//go:build darwin

package sys

import (
	"errors"
)

// netStatser is never constructed on darwin. It exists so that the code shared with the other
// platforms compiles.
type netStatser struct{}

// Network stats are not collected on darwin. gopsutil's darwin implementation shells out to
// `netstat -ibdnW` for interface counters and to `lsof` for the socket summaries, which measured
// at roughly 3.5ms and 23ms per call respectively. `Stats` runs once a second, so collecting
// these would spend ~50ms of every second forking subprocesses to gather metrics that are only
// consulted for deployed linux robots.
func newNetUsage() (*netStatser, error) {
	return nil, errors.New("network stats are not collected on darwin")
}

func (netStatser *netStatser) read() (ret networkStats, tcpOK, udpOK bool) {
	return networkStats{}, false, false
}
