package referenceframe

import (
	"fmt"

	"github.com/golang/geo/r3"
)

// ChainFrame is one frame on the path from a model's base to the frame Transform reports, with
// where its inputs sit in the model's input vector. Composing the frames of a chain in order is
// Transform.
type ChainFrame struct {
	// Frame is a static, revolute or prismatic frame in a model read from a file. A model built
	// from frames in code may also carry a frame with several inputs, such as a pose frame, and a
	// model built over a frame system of parts carries each part's model as one frame taking that
	// part's inputs. Both come back as they are.
	Frame Frame
	// Offset is the index of the frame's first input in the model's input vector, 0 for a frame
	// with no inputs and -1 for one that follows another.
	Offset int
	// Mimic describes the input of a frame that follows another, and is nil otherwise.
	Mimic *MimicInput
}

// MimicInput derives a frame's input as ValueMultiplier times the input at Source plus ValueOffset.
type MimicInput struct {
	Source          int
	ValueMultiplier float64
	ValueOffset     float64
}

// RevoluteFrame is a frame that turns about one axis and takes one input, in radians.
type RevoluteFrame interface {
	Frame
	// RotationAxis is the unit axis the frame turns about, in its parent's frame.
	RotationAxis() r3.Vector
}

// PrismaticFrame is a frame that slides along one axis and takes one input, in millimeters.
type PrismaticFrame interface {
	Frame
	// TranslationAxis is the unit axis the frame slides along, in its parent's frame.
	TranslationAxis() r3.Vector
}

// Chain returns the frames from the model's base to the frame Transform reports, in order. The
// walk goes up the parents from the output frame, so for a ur5e it visits ee_link, wrist_3_joint,
// wrist_3_link, wrist_2_joint and so on down to base_link and stops short of the world frame, and
// the chain comes back the other way round, base_link first, since that is the order Transform
// composes it in. A model with no frames gives an empty chain. A frame renamed with NewNamedFrame
// comes back as the frame underneath so that the axis interfaces assert on it, except a part's
// model, which keeps the part's name.
//
// The path may not run through a frame the frame system copied in from one of the model's parts,
// as it would for a probe parented to hand:right_finger, since the model hands its inputs to the
// part whole and has no offset for a frame inside it. That chain is the frame system's to give.
func (m *SimpleModel) Chain() ([]ChainFrame, error) {
	if m.internalFS == nil {
		return nil, NewFrameMissingError(m.primaryOutputFrame)
	}
	var names []string
	for name := m.primaryOutputFrame; name != World; {
		if part, inside := m.internalFS.internalToComponent[name]; inside {
			return nil, fmt.Errorf("frame %q of model %q is inside part %q, which takes its inputs whole", name, m.name, part)
		}
		parent, ok := m.internalFS.parents[name]
		if !ok {
			return nil, NewFrameMissingError(name)
		}
		names = append(names, name)
		name = parent
	}
	offsets := map[string]int{}
	if m.inputSchema != nil {
		for _, meta := range m.inputSchema.metas {
			offsets[meta.frameName] = meta.offset
		}
	}
	chain := make([]ChainFrame, 0, len(names))
	for i := len(names) - 1; i >= 0; i-- {
		frame := m.internalFS.lookupFrame(names[i])
		if frame == nil {
			return nil, NewFrameMissingError(names[i])
		}
		entry := ChainFrame{Frame: frame}
		if asFlattenableModel(frame) == nil {
			entry.Frame = unwrapNamed(frame)
		}
		switch mm := m.mimicMappings[names[i]]; {
		case len(frame.DoF()) == 0:
		case mm != nil:
			entry.Offset = -1
			entry.Mimic = &MimicInput{Source: mm.sourceInputIdx, ValueMultiplier: mm.valueMultiplier, ValueOffset: mm.valueOffset}
		default:
			offset, ok := offsets[names[i]]
			if !ok {
				return nil, fmt.Errorf("frame %q of model %q takes inputs the model does not carry", names[i], m.name)
			}
			entry.Offset = offset
		}
		chain = append(chain, entry)
	}
	return chain, nil
}
