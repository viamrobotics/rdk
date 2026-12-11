package capture

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"

	"go.viam.com/rdk/services/datamanager"
)

// openSequenceKey is the comparable identity of an open sequence, derived from canonicalized
// resources and tags. Stored as strings because Go map keys must be comparable.
type openSequenceKey struct {
	resources string
	tags      string
}

// OpenSequence is a sequence whose entry is still in the sensor's readings.
type OpenSequence struct {
	ID           string
	StartAt      time.Time
	Resources    []datamanager.ResourceMethod
	SequenceTags []string
}

// ClosedSequence is a sequence that ended and is awaiting upload.
type ClosedSequence struct {
	ID           string
	StartAt      time.Time
	EndAt        time.Time
	Resources    []datamanager.ResourceMethod
	SequenceTags []string
}

// SetActiveSequences reconciles open sequences against the sensor's latest readings.
// Newly-opened sequences are written to <id>.progseq; ended ones are written to <id>.seq
// (and the matching .progseq is removed). A cancelled entry deletes the matching .progseq
// without writing a .seq, and its key is not opened this tick even if also listed as active.
func (c *Capture) SetActiveSequences(active []datamanager.SequenceReading) {
	now := c.clk.Now()

	cancelledKeys := make(map[openSequenceKey]struct{})
	for _, s := range active {
		if s.Cancelled {
			cancelledKeys[newOpenSequenceKey(s)] = struct{}{}
		}
	}
	for k := range cancelledKeys {
		seq, open := c.openSequences[k]
		if !open {
			continue
		}
		c.logger.Infow("sequence cancelled",
			"id", seq.ID,
			"start_at", seq.StartAt,
			"cancelled_at", now,
			"resources", seq.Resources,
			"tags", seq.SequenceTags,
		)
		// Forget it even if removal fails: sync never uploads a .progseq, and the startup
		// orphan sweep moves any leftover to failed/.
		if err := removeOpenSequence(c.captureDir, seq.ID); err != nil {
			c.logger.Errorw("failed to remove cancelled sequence", "error", err, "id", seq.ID)
		}
		delete(c.openSequences, k)
	}

	activeKeys := make(map[openSequenceKey]struct{}, len(active))
	for _, s := range active {
		k := newOpenSequenceKey(s)
		if _, isCancelled := cancelledKeys[k]; isCancelled {
			continue
		}
		activeKeys[k] = struct{}{}
		if _, exists := c.openSequences[k]; !exists {
			seq := &OpenSequence{
				ID:           uuid.NewString(),
				StartAt:      now,
				Resources:    slices.Clone(s.Resources),
				SequenceTags: slices.Clone(s.SequenceTags),
			}
			c.openSequences[k] = seq
			c.logger.Infow("sequence started",
				"start_at", seq.StartAt,
				"resources", seq.Resources,
				"tags", seq.SequenceTags,
			)
			if err := writeOpenSequence(c.captureDir, *seq); err != nil {
				c.logger.Errorw("failed to persist open sequence",
					"error", err, "id", seq.ID, "start_at", seq.StartAt)
			}
		}
	}

	for k, seq := range c.openSequences {
		if _, stillActive := activeKeys[k]; stillActive {
			continue
		}
		closed := ClosedSequence{
			ID:           seq.ID,
			StartAt:      seq.StartAt,
			EndAt:        now,
			Resources:    seq.Resources,
			SequenceTags: seq.SequenceTags,
		}
		c.logger.Infow("sequence ended",
			"start_at", seq.StartAt,
			"end_at", now,
			"resources", seq.Resources,
			"tags", seq.SequenceTags,
		)
		if err := writeClosedSequence(c.captureDir, closed); err != nil {
			c.logger.Errorw("failed to persist closed sequence",
				"error", err, "id", closed.ID, "start_at", closed.StartAt, "end_at", closed.EndAt)
		}
		delete(c.openSequences, k)
	}
}

// flushOpenSequences closes all in-flight sequences and persists them as .seq. Called from
// Capture.Close so a clean shutdown produces .seq files instead of orphan .progseq files.
func (c *Capture) flushOpenSequences() {
	c.collectorsMu.Lock()
	defer c.collectorsMu.Unlock()
	now := c.clk.Now()
	for k, seq := range c.openSequences {
		closed := ClosedSequence{
			ID:           seq.ID,
			StartAt:      seq.StartAt,
			EndAt:        now,
			Resources:    seq.Resources,
			SequenceTags: seq.SequenceTags,
		}
		c.logger.Infow("sequence ended (flush)",
			"start_at", seq.StartAt,
			"end_at", now,
			"resources", seq.Resources,
			"tags", seq.SequenceTags,
		)
		if err := writeClosedSequence(c.captureDir, closed); err != nil {
			c.logger.Errorw("failed to persist flushed sequence",
				"error", err, "id", closed.ID, "start_at", closed.StartAt, "end_at", closed.EndAt)
		}
		delete(c.openSequences, k)
	}
}

// newOpenSequenceKey returns a comparable identity for s, sorted so input order doesn't matter
func newOpenSequenceKey(s datamanager.SequenceReading) openSequenceKey {
	resources := slices.Clone(s.Resources)
	slices.SortFunc(resources, func(a, b datamanager.ResourceMethod) int {
		if c := cmp.Compare(a.ResourceName, b.ResourceName); c != 0 {
			return c
		}
		return cmp.Compare(a.MethodName, b.MethodName)
	})
	tags := slices.Clone(s.SequenceTags)
	slices.Sort(tags)
	resourcesJSON, _ := json.Marshal(resources) //nolint:errcheck,errchkjson
	tagsJSON, _ := json.Marshal(tags)           //nolint:errcheck,errchkjson
	return openSequenceKey{
		resources: string(resourcesJSON),
		tags:      string(tagsJSON),
	}
}
