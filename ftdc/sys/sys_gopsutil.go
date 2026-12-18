//go:build darwin || windows

package sys

import (
	"time"

	"github.com/shirou/gopsutil/v3/process"
)

// UsageStatser can be used to get system metrics for a process.
type UsageStatser struct {
	proc *process.Process
}

// newSysUsageStatser will return a `UsageStatser` for the given process id.
func newSysUsageStatser(pid int) (*UsageStatser, error) {
	proc, err := process.NewProcess(int32(pid))
	if err != nil {
		return nil, err
	}
	return &UsageStatser{proc}, nil
}

func (sys *UsageStatser) usage() (processUsage, error) {
	cpuTimes, err := sys.proc.Times()
	if err != nil {
		return processUsage{}, err
	}

	memInfo, err := sys.proc.MemoryInfo()
	if err != nil {
		return processUsage{}, err
	}

	// CreateTime returns process creations time, in ms.
	createTime, err := sys.proc.CreateTime()
	if err != nil {
		return processUsage{}, err
	}

	return processUsage{
		userCPUSecs:   cpuTimes.User,
		systemCPUSecs: cpuTimes.System,
		uptimeSecs:    float64(time.Now().UnixMilli()-createTime) / 1000.0,
		vssBytes:      int64(memInfo.VMS),
		rssBytes:      int64(memInfo.RSS),
	}, nil
}
