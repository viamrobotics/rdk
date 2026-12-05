package referenceframe

import "fmt"

// ChainFrom returns the frames from base out to tip, in order, so that composing them gives tip in
// the frame of base, with the schema of the inputs the frames' offsets index. A name is a frame of
// the frame system, with part:frame naming a frame inside a part the way a config's parent does.
// A part's name stands for its output frame, so a chain to or from a part runs through the part's
// own frames, and an empty base means the world frame. The walk goes up the parents from tip and
// has to meet base on the way, since a path that climbs through a joint is not a chain, and the
// same frame for both gives an empty chain.
//
// The schema holds each part the chain moves, whole, in the order the chain meets them, so a
// joint's Offset and a mimic's Source index the vector GetLinearInputs lays out from a
// FrameSystemInputs. A frame inside a part comes back as the part's own frame, unwrapped since the
// name wrapper hides the axis methods, and the part it belongs to is the one whose span in the
// schema holds its Offset.
func (sfs *FrameSystem) ChainFrom(base, tip string) ([]ChainFrame, *LinearInputsSchema, error) {
	if base == "" {
		base = World
	}
	for _, name := range []string{base, tip} {
		if sfs.lookupFrame(name) == nil {
			return nil, nil, NewFrameMissingError(name)
		}
	}
	var names []string
	for name := tip; name != base; {
		frame := sfs.lookupFrame(name)
		if frame == nil {
			return nil, nil, NewFrameMissingError(name)
		}
		// a part's frames hang off the part's parent, so stepping into the part at its output
		// frame leaves it where the walk would have left the part itself
		if part := asFlattenableModel(frame); part != nil && part.primaryOutputFrame != World {
			name = name + ":" + part.primaryOutputFrame
			continue
		}
		parent, ok := sfs.parents[name]
		if !ok {
			return nil, nil, fmt.Errorf("frame %q is not between %q and the world frame", base, tip)
		}
		names = append(names, name)
		name = parent
	}

	schema := &LinearInputsSchema{}
	starts := map[string]int{}
	total := 0
	slot := func(name string) (int, error) {
		// a frame inside a part takes its input from the part, at the index the part's schema
		// gives it. Transform reaches no deeper than one part, so neither does this.
		index := 0
		if part, inside := sfs.internalToComponent[name]; inside {
			if outer, nested := sfs.internalToComponent[part]; nested {
				return 0, fmt.Errorf("frame %q is inside part %q inside part %q, which the frame system's inputs do not reach", name, part, outer)
			}
			within, err := sfs.offsetWithin(part, name)
			if err != nil {
				return 0, err
			}
			index = within
			name = part
		}
		start, seen := starts[name]
		if !seen {
			frame := sfs.lookupFrame(name)
			start = total
			starts[name] = start
			schema.metas = append(schema.metas, linearInputMeta{frameName: name, offset: start, dof: len(frame.DoF()), frame: frame})
			total += len(frame.DoF())
		}
		return start + index, nil
	}

	chain := make([]ChainFrame, 0, len(names))
	for i := len(names) - 1; i >= 0; i-- {
		name := names[i]
		frame := sfs.lookupFrame(name)
		entry := ChainFrame{Frame: frame}
		if asFlattenableModel(frame) == nil {
			entry.Frame = unwrapNamed(frame)
		}
		switch mm := sfs.mimicFrames[name]; {
		case len(frame.DoF()) == 0:
		case mm != nil:
			source, err := slot(mm.sourceFrameName)
			if err != nil {
				return nil, nil, err
			}
			entry.Offset = -1
			entry.Mimic = &MimicInput{Source: source, ValueMultiplier: mm.multiplier, ValueOffset: mm.offset}
		default:
			offset, err := slot(name)
			if err != nil {
				return nil, nil, err
			}
			entry.Offset = offset
		}
		chain = append(chain, entry)
	}
	return chain, schema, nil
}

// offsetWithin is where a part's frame starts in the part's inputs.
func (sfs *FrameSystem) offsetWithin(part, name string) (int, error) {
	if bundle := sfs.flattened[part]; bundle != nil {
		for _, meta := range bundle.schema.metas {
			if meta.frameName == name {
				return meta.offset, nil
			}
		}
	}
	return 0, fmt.Errorf("frame %q takes inputs that part %q does not carry", name, part)
}
