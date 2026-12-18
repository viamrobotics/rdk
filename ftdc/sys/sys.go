// Package sys provides functionality for gathering system metrics in an FTDC compliant API.
package sys

import (
	"os"

	"go.viam.com/rdk/ftdc"
)

type stats struct {
	UserCPUSecs     float64
	SystemCPUSecs   float64
	ElapsedTimeSecs float64
	VssMB           float64
	RssMB           float64
}

// processUsage is one reading of a process' resource usage.
type processUsage struct {
	userCPUSecs   float64
	systemCPUSecs float64
	uptimeSecs    float64
	vssBytes      int64
	rssBytes      int64
}

// Stats returns the process' usage, zeroed if it cannot be read. The process having exited is the
// expected reason.
func (sys *UsageStatser) Stats() any {
	usage, err := sys.usage()
	if err != nil {
		return stats{}
	}
	return stats{
		UserCPUSecs:     usage.userCPUSecs,
		SystemCPUSecs:   usage.systemCPUSecs,
		ElapsedTimeSecs: usage.uptimeSecs,
		VssMB:           float64(usage.vssBytes) / 1_000_000.0,
		RssMB:           float64(usage.rssBytes) / 1_000_000.0,
	}
}

// NewSysUsageStatser returns a system ftdc statser based on the passed pid.
func NewSysUsageStatser(pid int) (ftdc.Statser, error) {
	return newSysUsageStatser(pid)
}

// NewSelfSysUsageStatser returns a system ftdc statser based on the current pid.
func NewSelfSysUsageStatser() (ftdc.Statser, error) {
	return newSysUsageStatser(os.Getpid())
}
