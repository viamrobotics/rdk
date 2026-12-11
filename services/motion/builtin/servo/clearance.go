package servo

import "time"

// Check returns the minimum slack (mm; negative inside the margin) of the arm at q, given its own brake
// time tSelf, and the geometry pair that set it.
type Check func(q []float64, tSelf time.Duration) (slackMM float64, pair [2]string, err error)
