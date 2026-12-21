package sys

import (
	"go.viam.com/rdk/ftdc"
)

type netDevLine struct {
	RxBytes   uint64
	RxPackets uint64
	RxErrors  uint64
	RxDropped uint64
	TxBytes   uint64
	TxPackets uint64
	TxErrors  uint64
	TxDropped uint64
}

type ifaceStats struct {
	TxQueueLength uint64
	RxQueueLength uint64
	UsedSockets   uint64
	Drops         uint64
}

type networkStats struct {
	Ifaces map[string]netDevLine
	TCP    ifaceStats
	UDP    ifaceStats
}

// NewNetUsageStatser returns a network ftdc statser.
func NewNetUsageStatser() (ftdc.Statser, error) {
	statser, err := newNetUsage()
	if err != nil {
		// Returned as a literal nil so that the interface does not box a nil pointer.
		return nil, err
	}
	return statser, nil
}

// Stats returns the network stats, with whatever could not be read left zeroed.
func (netStatser *netStatser) Stats() any {
	stats, _, _ := netStatser.read()
	return stats
}
