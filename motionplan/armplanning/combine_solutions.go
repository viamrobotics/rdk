package armplanning

import (
	"math"
	"slices"
	"sort"

	"go.viam.com/rdk/referenceframe"
)

const maxCombinedSolutions = 25

// independentJointGroups returns the frames whose joints move each goal, or nil if any frame moves two goals.
func (mC *motionChains) independentJointGroups() [][]string {
	claimed := map[string]bool{}
	var groups [][]string
	for _, chain := range mC.inner {
		var group []string
		for _, frame := range chain.frames {
			if len(frame.DoF()) == 0 {
				continue
			}
			if claimed[frame.Name()] {
				return nil
			}
			claimed[frame.Name()] = true
			group = append(group, frame.Name())
		}
		if len(group) > 0 {
			groups = append(groups, group)
		}
	}

	if len(groups) < 2 {
		return nil
	}
	return groups
}

// IK solves every goal at once, so it often finds each goal's joints near start in separate solutions
// before it finds them together.
func combineAcrossGoals(start *referenceframe.LinearInputs, solutions []*referenceframe.LinearInputs, groups [][]string,
) []*referenceframe.LinearInputs {
	if len(groups) < 2 || len(solutions) < 2 {
		return nil
	}

	distance := func(a, b *referenceframe.LinearInputs, group []string) float64 {
		total := 0.0
		for _, name := range group {
			total += referenceframe.InputsL2Distance(a.Get(name), b.Get(name))
		}
		return total
	}

	perGroup := max(1, int(math.Pow(maxCombinedSolutions, 1/float64(len(groups)))))

	nearest := make([][]*referenceframe.LinearInputs, len(groups))
	for g, group := range groups {
		var distinct []*referenceframe.LinearInputs
		for _, solution := range solutions {
			seen := slices.ContainsFunc(distinct, func(other *referenceframe.LinearInputs) bool {
				return distance(other, solution, group) < defaultSimScore
			})
			if !seen {
				distinct = append(distinct, solution)
			}
		}

		sort.SliceStable(distinct, func(i, j int) bool {
			return distance(start, distinct[i], group) < distance(start, distinct[j], group)
		})
		nearest[g] = distinct[:min(len(distinct), perGroup)]
	}

	var combined []*referenceframe.LinearInputs
	choice := make([]int, len(groups))
	for {
		configuration := start.Copy()
		for g, group := range groups {
			for _, name := range group {
				configuration.Put(name, nearest[g][choice[g]].Get(name))
			}
		}
		combined = append(combined, configuration)

		// Advance choice like an odometer.
		g := 0
		for ; g < len(groups); g++ {
			choice[g]++
			if choice[g] < len(nearest[g]) {
				break
			}
			choice[g] = 0
		}
		if g == len(groups) {
			return combined
		}
	}
}
