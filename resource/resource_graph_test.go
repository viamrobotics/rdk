package resource

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
)

type fakeComponent struct {
	Name      Name
	DependsOn []Name
}

var apiA = APINamespace("namespace").WithType("atype").WithSubtype("aapi")

var commonCfg = []fakeComponent{
	{
		Name:      NewName(apiA, "A"),
		DependsOn: []Name{},
	},
	{
		Name:      NewName(apiA, "B"),
		DependsOn: []Name{NewName(apiA, "A")},
	},
	{
		Name:      NewName(apiA, "C"),
		DependsOn: []Name{NewName(apiA, "B")},
	},
	{
		Name: NewName(apiA, "D"),
		DependsOn: []Name{
			NewName(apiA, "B"),
			NewName(apiA, "E"),
		},
	},
	{
		Name:      NewName(apiA, "E"),
		DependsOn: []Name{NewName(apiA, "B")},
	},
	{
		Name: NewName(apiA, "F"),
		DependsOn: []Name{
			NewName(apiA, "A"),
			NewName(apiA, "C"),
			NewName(apiA, "E"),
		},
	},
	{
		Name:      NewName(apiA, "G"),
		DependsOn: []Name{},
	},
}

func TestResourceGraphConstruct(t *testing.T) {
	for idx, c := range []struct {
		conf []fakeComponent
		err  string
	}{
		{
			[]fakeComponent{
				{
					Name:      NewName(apiA, "A"),
					DependsOn: []Name{},
				},
				{
					Name:      NewName(apiA, "B"),
					DependsOn: []Name{NewName(apiA, "A")},
				},
				{
					Name:      NewName(apiA, "C"),
					DependsOn: []Name{NewName(apiA, "B")},
				},
				{
					Name:      NewName(apiA, "D"),
					DependsOn: []Name{NewName(apiA, "C")},
				},
				{
					Name:      NewName(apiA, "E"),
					DependsOn: []Name{},
				},
				{
					Name: NewName(apiA, "F"),
					DependsOn: []Name{
						NewName(apiA, "A"),
						NewName(apiA, "E"),
						NewName(apiA, "B"),
					},
				},
			},
			"",
		},
		{
			[]fakeComponent{
				{
					Name:      NewName(apiA, "A"),
					DependsOn: []Name{NewName(apiA, "B")},
				},
				{
					Name:      NewName(apiA, "B"),
					DependsOn: []Name{NewName(apiA, "A")},
				},
			},
			"circular dependency - A already depends on B",
		},
		{
			[]fakeComponent{
				{
					Name:      NewName(apiA, "A"),
					DependsOn: []Name{},
				},
				{
					Name:      NewName(apiA, "B"),
					DependsOn: []Name{NewName(apiA, "B")},
				},
			},
			"B cannot depend on itself",
		},
	} {
		t.Run(fmt.Sprintf("%d", idx), func(t *testing.T) {
			logger := logging.NewTestLogger(t)
			g := NewGraph(logger)
			test.That(t, g, test.ShouldNotBeNil)
			for i, component := range c.conf {
				test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
				for _, dep := range component.DependsOn {
					err := g.AddChild(component.Name, dep)
					if i > 0 && c.err != "" {
						test.That(t, err.Error(), test.ShouldContainSubstring, c.err)
					} else {
						test.That(t, err, test.ShouldBeNil)
					}
				}
			}
		})
	}
}

func TestResourceGraphGetParentsAndChildren(t *testing.T) {
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range commonCfg {
		test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, g.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	out := g.GetAllChildrenOf(NewName(apiA, "A"))
	test.That(t, len(out), test.ShouldEqual, 2)
	test.That(t, out, test.ShouldContain,
		NewName(apiA, "F"),
	)
	test.That(t, out, test.ShouldContain,
		NewName(apiA, "B"),
	)
	out = g.GetAllParentsOf(NewName(apiA, "F"))
	test.That(t, len(out), test.ShouldEqual, 3)
	test.That(t, out, test.ShouldContain,
		NewName(apiA, "C"),
	)
	test.That(t, out, test.ShouldContain,
		NewName(apiA, "A"),
	)
	out = g.GetAllChildrenOf(NewName(apiA, "C"))
	test.That(t, len(out), test.ShouldEqual, 1)
	test.That(t, out, test.ShouldContain,
		NewName(apiA, "F"),
	)
	g.RemoveChild(NewName(apiA, "F"),
		NewName(apiA, "C"))
	out = g.GetAllChildrenOf(NewName(apiA, "C"))
	test.That(t, len(out), test.ShouldEqual, 0)

	test.That(t, g.GetAllParentsOf(NewName(apiA, "Z")),
		test.ShouldBeEmpty)

	test.That(t, g.IsNodeDependingOn(NewName(apiA, "A"),
		NewName(apiA, "F")), test.ShouldBeTrue)
	test.That(t, g.IsNodeDependingOn(NewName(apiA, "F"),
		NewName(apiA, "A")), test.ShouldBeFalse)
	test.That(t, g.IsNodeDependingOn(NewName(apiA, "Z"),
		NewName(apiA, "F")), test.ShouldBeFalse)
	test.That(t, g.IsNodeDependingOn(NewName(apiA, "A"),
		NewName(apiA, "Z")), test.ShouldBeFalse)

	for _, p := range g.GetAllParentsOf(NewName(apiA, "F")) {
		g.removeChild(NewName(apiA, "F"), p)
	}
	g.remove(NewName(apiA, "F"))
	out = g.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:3]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "G"),
			NewName(apiA, "C"),
			NewName(apiA, "D"),
		}...))
	test.That(t, newResourceNameSet(out[3]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "E"),
	}...))
	test.That(t, newResourceNameSet(out[4]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "B"),
	}...))
	test.That(t, newResourceNameSet(out[5]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "A"),
	}...))
}

func TestResourceGraphSubGraph(t *testing.T) {
	cfg := []fakeComponent{
		{
			Name:      NewName(apiA, "A"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "B"),
			DependsOn: []Name{NewName(apiA, "A")},
		},
		{
			Name:      NewName(apiA, "C"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
		{
			Name: NewName(apiA, "D"),
			DependsOn: []Name{
				NewName(apiA, "B"),
				NewName(apiA, "C"),
			},
		},
		{
			Name:      NewName(apiA, "E"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
		{
			Name: NewName(apiA, "F"),
			DependsOn: []Name{
				NewName(apiA, "A"),
				NewName(apiA, "C"),
			},
		},
	}
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range cfg {
		test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, g.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	sg, err := g.SubGraphFrom(NewName(apiA, "W"))
	test.That(t, sg, test.ShouldBeNil)
	test.That(t, err.Error(), test.ShouldResemble,
		"cannot create sub-graph from non existing node W ")
	sg, err = g.SubGraphFrom(NewName(apiA, "C"))
	test.That(t, sg, test.ShouldNotBeNil)
	test.That(t, err, test.ShouldBeNil)
	out := sg.TopologicalSort()
	test.That(t, newResourceNameSet(out...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "D"),
		NewName(apiA, "F"),
		NewName(apiA, "C"),
	}...))

	// D and F also depend on B and A, which are not in the sub-graph, so those edges are
	// left out of it.
	c, d, f := NewName(apiA, "C"), NewName(apiA, "D"), NewName(apiA, "F")
	test.That(t, newResourceNameSet(sg.GetAllChildrenOf(c)...), test.ShouldResemble, newResourceNameSet(d, f))
	test.That(t, sg.GetAllChildrenOf(d), test.ShouldBeEmpty)
	test.That(t, sg.GetAllChildrenOf(f), test.ShouldBeEmpty)
	test.That(t, sg.GetAllParentsOf(c), test.ShouldBeEmpty)
	test.That(t, sg.GetAllParentsOf(d), test.ShouldResemble, []Name{c})
	test.That(t, sg.GetAllParentsOf(f), test.ShouldResemble, []Name{c})
	test.That(t, sg.transitiveClosureMatrix, test.ShouldResemble, transitiveClosureMatrix{
		c: {c: 1, d: 0, f: 0},
		d: {c: 1, d: 1, f: 0},
		f: {c: 1, d: 0, f: 1},
	})
}

func TestResourceGraphDepTree(t *testing.T) {
	cfg := []fakeComponent{
		{
			Name:      NewName(apiA, "A"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "B"),
			DependsOn: []Name{NewName(apiA, "A")},
		},
		{
			Name:      NewName(apiA, "C"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
		{
			Name: NewName(apiA, "D"),
			DependsOn: []Name{
				NewName(apiA, "B"),
				NewName(apiA, "E"),
			},
		},
		{
			Name:      NewName(apiA, "E"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
		{
			Name:      NewName(apiA, "F"),
			DependsOn: []Name{NewName(apiA, "E")},
		},
	}
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range cfg {
		test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, g.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	err := g.AddChild(NewName(apiA, "A"),
		NewName(apiA, "F"))
	test.That(t, err.Error(), test.ShouldEqual, "circular dependency - F already depends on A")
	test.That(t, g.AddChild(NewName(apiA, "D"),
		NewName(apiA, "F")), test.ShouldBeNil)
}

func TestResourceGraphTopologicalSort(t *testing.T) {
	cfg := []fakeComponent{
		{
			Name:      NewName(apiA, "A"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "B"),
			DependsOn: []Name{NewName(apiA, "A")},
		},
		{
			Name:      NewName(apiA, "C"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
		{
			Name:      NewName(apiA, "D"),
			DependsOn: []Name{NewName(apiA, "C")},
		},
		{
			Name:      NewName(apiA, "E"),
			DependsOn: []Name{NewName(apiA, "D")},
		},
		{
			Name: NewName(apiA, "F"),
			DependsOn: []Name{
				NewName(apiA, "A"),
				NewName(apiA, "E"),
				NewName(apiA, "B"),
			},
		},
	}
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range cfg {
		test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, g.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	out := g.TopologicalSort()
	test.That(t, out, test.ShouldResemble, []Name{
		NewName(apiA, "F"),
		NewName(apiA, "E"),
		NewName(apiA, "D"),
		NewName(apiA, "C"),
		NewName(apiA, "B"),
		NewName(apiA, "A"),
	})

	outLevels := g.TopologicalSortInLevels()
	test.That(t, outLevels, test.ShouldHaveLength, 6)
	test.That(t, outLevels, test.ShouldResemble, [][]Name{
		{
			NewName(apiA, "F"),
		},
		{
			NewName(apiA, "E"),
		},
		{
			NewName(apiA, "D"),
		},
		{
			NewName(apiA, "C"),
		},
		{
			NewName(apiA, "B"),
		},
		{
			NewName(apiA, "A"),
		},
	})

	gNode, ok := g.Node(NewName(apiA, "F"))
	test.That(t, ok, test.ShouldBeTrue)
	gNode.MarkForRemoval()
	test.That(t, g.RemoveMarked(), test.ShouldHaveLength, 1)
	out = g.TopologicalSort()
	test.That(t, out, test.ShouldResemble, []Name{
		NewName(apiA, "E"),
		NewName(apiA, "D"),
		NewName(apiA, "C"),
		NewName(apiA, "B"),
		NewName(apiA, "A"),
	})
}

func TestResourceGraphReverseTopologicalSortInLevels(t *testing.T) {
	cfg := []fakeComponent{
		{
			Name:      NewName(apiA, "base"),
			DependsOn: []Name{NewName(apiA, "board")},
		},
		{
			Name:      NewName(apiA, "camera"),
			DependsOn: []Name{NewName(apiA, "board")},
		},
		{
			Name:      NewName(apiA, "left_motor"),
			DependsOn: []Name{NewName(apiA, "base")},
		},
		{
			Name:      NewName(apiA, "right_motor"),
			DependsOn: []Name{NewName(apiA, "base")},
		},
		{
			Name:      NewName(apiA, "board"),
			DependsOn: []Name{},
		},
		{
			Name: NewName(apiA, "motor_sensor"),
			DependsOn: []Name{
				NewName(apiA, "left_motor"),
				NewName(apiA, "right_motor"),
			},
		},
	}
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range cfg {
		test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, g.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	levels := g.ReverseTopologicalSortInLevels()
	test.That(t, levels, test.ShouldHaveLength, 4)
	test.That(t, levels[0], test.ShouldResemble, []Name{NewName(apiA, "board")})
	test.That(t, levels[1], test.ShouldResemble, []Name{NewName(apiA, "base")})
	test.That(t, levels[2], test.ShouldHaveLength, 2)
	test.That(t, levels[2], test.ShouldContain, NewName(apiA, "left_motor"))
	test.That(t, levels[2], test.ShouldContain, NewName(apiA, "right_motor"))
	test.That(t, levels[3], test.ShouldHaveLength, 2)
	test.That(t, levels[3], test.ShouldContain, NewName(apiA, "camera"))
	test.That(t, levels[3], test.ShouldContain, NewName(apiA, "motor_sensor"))
}

func TestResourceGraphMergeAdd(t *testing.T) {
	cfgA := []fakeComponent{
		{
			Name:      NewName(apiA, "A"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "B"),
			DependsOn: []Name{NewName(apiA, "A")},
		},
		{
			Name:      NewName(apiA, "C"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
	}
	cfgB := []fakeComponent{
		{
			Name:      NewName(apiA, "D"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "E"),
			DependsOn: []Name{NewName(apiA, "D")},
		},
		{
			Name:      NewName(apiA, "F"),
			DependsOn: []Name{NewName(apiA, "E")},
		},
	}
	logger := logging.NewTestLogger(t)
	gA := NewGraph(logger)
	test.That(t, gA, test.ShouldNotBeNil)
	for _, component := range cfgA {
		test.That(t, gA.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gA.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	out := gA.TopologicalSort()
	test.That(t, out, test.ShouldResemble, []Name{
		NewName(apiA, "C"),
		NewName(apiA, "B"),
		NewName(apiA, "A"),
	})
	gB := NewGraph(logger)
	test.That(t, gB, test.ShouldNotBeNil)
	for _, component := range cfgB {
		test.That(t, gB.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gB.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	out = gB.TopologicalSort()
	test.That(t, out, test.ShouldResemble, []Name{
		NewName(apiA, "F"),
		NewName(apiA, "E"),
		NewName(apiA, "D"),
	})
	test.That(t, gA.MergeAdd(gB), test.ShouldBeNil)
	test.That(t, gA.AddChild(NewName(apiA, "D"),
		NewName(apiA, "C")), test.ShouldBeNil)
	out = gA.TopologicalSort()
	test.That(t, out, test.ShouldResemble, []Name{
		NewName(apiA, "F"),
		NewName(apiA, "E"),
		NewName(apiA, "D"),
		NewName(apiA, "C"),
		NewName(apiA, "B"),
		NewName(apiA, "A"),
	})
}

func TestResourceGraphMergeRemove(t *testing.T) {
	cfgA := []fakeComponent{
		{
			Name:      NewName(apiA, "1"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "2"),
			DependsOn: []Name{NewName(apiA, "1")},
		},
		{
			Name: NewName(apiA, "3"),
			DependsOn: []Name{
				NewName(apiA, "1"),
				NewName(apiA, "11"),
			},
		},
		{
			Name:      NewName(apiA, "4"),
			DependsOn: []Name{NewName(apiA, "2")},
		},
		{
			Name:      NewName(apiA, "5"),
			DependsOn: []Name{NewName(apiA, "4")},
		},
		{
			Name:      NewName(apiA, "6"),
			DependsOn: []Name{NewName(apiA, "4")},
		},
		{
			Name:      NewName(apiA, "7"),
			DependsOn: []Name{NewName(apiA, "4")},
		},
		{
			Name: NewName(apiA, "8"),
			DependsOn: []Name{
				NewName(apiA, "3"),
				NewName(apiA, "2"),
			},
		},
		{
			Name:      NewName(apiA, "9"),
			DependsOn: []Name{NewName(apiA, "8")},
		},
		{
			Name: NewName(apiA, "10"),
			DependsOn: []Name{
				NewName(apiA, "12"),
				NewName(apiA, "8"),
			},
		},
		{
			Name:      NewName(apiA, "11"),
			DependsOn: []Name{},
		},
		{
			Name:      NewName(apiA, "12"),
			DependsOn: []Name{NewName(apiA, "11")},
		},
		{
			Name:      NewName(apiA, "13"),
			DependsOn: []Name{NewName(apiA, "11")},
		},
		{
			Name:      NewName(apiA, "14"),
			DependsOn: []Name{NewName(apiA, "11")},
		},
	}
	logger := logging.NewTestLogger(t)
	gA := NewGraph(logger)
	test.That(t, gA, test.ShouldNotBeNil)
	for _, component := range cfgA {
		test.That(t, gA.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gA.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	out := gA.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:7]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "5"),
			NewName(apiA, "6"),
			NewName(apiA, "7"),
			NewName(apiA, "9"),
			NewName(apiA, "10"),
			NewName(apiA, "13"),
			NewName(apiA, "14"),
		}...))
	test.That(t, newResourceNameSet(out[7:10]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "4"),
			NewName(apiA, "8"),
			NewName(apiA, "12"),
		}...))
	test.That(t, newResourceNameSet(out[10:12]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "2"),
			NewName(apiA, "3"),
		}...))
	test.That(t, newResourceNameSet(out[12:14]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "1"),
			NewName(apiA, "11"),
		}...))
	removalList := []Name{
		NewName(apiA, "5"),
		NewName(apiA, "7"),
		NewName(apiA, "12"),
		NewName(apiA, "2"),
		NewName(apiA, "13"),
	}
	gB := NewGraph(logger)
	for _, comp := range removalList {
		gC, err := gA.SubGraphFrom(comp)
		test.That(t, err, test.ShouldBeNil)
		gB.MergeAdd(gC)
	}
	gA.MarkForRemoval(gB)
	test.That(t, gA.RemoveMarked(), test.ShouldHaveLength, 10)

	out = gA.TopologicalSort()
	test.That(t, len(out), test.ShouldEqual, 4)
	test.That(t, newResourceNameSet(out[0:2]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "14"),
			NewName(apiA, "3"),
		}...))
	test.That(t, newResourceNameSet(out[2:4]...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "11"),
		NewName(apiA, "1"),
	}...))
}

func newResourceNameSet(resourceNames ...Name) map[Name]*GraphNode {
	set := make(map[Name]*GraphNode, len(resourceNames))
	for _, val := range resourceNames {
		set[val] = &GraphNode{}
	}
	return set
}

var cfgA = []fakeComponent{
	{
		Name:      NewName(apiA, "A"),
		DependsOn: []Name{},
	},
	{
		Name:      NewName(apiA, "B"),
		DependsOn: []Name{NewName(apiA, "A")},
	},
	{
		Name:      NewName(apiA, "C"),
		DependsOn: []Name{NewName(apiA, "B")},
	},
	{
		Name: NewName(apiA, "D"),
		DependsOn: []Name{
			NewName(apiA, "A"),
			NewName(apiA, "B"),
		},
	},
	{
		Name:      NewName(apiA, "E"),
		DependsOn: []Name{NewName(apiA, "D")},
	},
	{
		Name:      NewName(apiA, "F"),
		DependsOn: []Name{NewName(apiA, "A")},
	},
	{
		Name:      NewName(apiA, "G"),
		DependsOn: []Name{NewName(apiA, "F")},
	},
	{
		Name:      NewName(apiA, "H"),
		DependsOn: []Name{NewName(apiA, "F")},
	},
}

func TestResourceGraphReplaceNodesParents(t *testing.T) {
	logger := logging.NewTestLogger(t)
	gA := NewGraph(logger)
	test.That(t, gA, test.ShouldNotBeNil)
	for _, component := range cfgA {
		test.That(t, gA.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gA.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	out := gA.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:4]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "G"),
			NewName(apiA, "H"),
			NewName(apiA, "E"),
			NewName(apiA, "C"),
		}...))
	test.That(t, newResourceNameSet(out[4:6]...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "F"),
		NewName(apiA, "D"),
	}...))
	test.That(t, newResourceNameSet(out[6]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "B"),
	}...))
	test.That(t, newResourceNameSet(out[7]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "A"),
	}...))

	cfgB := []fakeComponent{
		{
			Name:      NewName(apiA, "F"),
			DependsOn: []Name{},
		},
		{
			Name: NewName(apiA, "B"),
			DependsOn: []Name{
				NewName(apiA, "A"),
				NewName(apiA, "F"),
			},
		},
		{
			Name:      NewName(apiA, "C"),
			DependsOn: []Name{NewName(apiA, "B")},
		},
		{
			Name:      NewName(apiA, "D"),
			DependsOn: []Name{NewName(apiA, "A")},
		},
		{
			Name:      NewName(apiA, "G"),
			DependsOn: []Name{NewName(apiA, "C")},
		},
		{
			Name:      NewName(apiA, "H"),
			DependsOn: []Name{NewName(apiA, "D")},
		},
	}
	gB := NewGraph(logger)
	test.That(t, gB, test.ShouldNotBeNil)
	for _, component := range cfgB {
		test.That(t, gB.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gB.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	for n := range gB.nodes.Keys() {
		test.That(t, gA.ReplaceNodesParents(n, gB), test.ShouldBeNil)
	}
	out = gA.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:3]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "G"),
			NewName(apiA, "H"),
			NewName(apiA, "E"),
		}...))
	test.That(t, newResourceNameSet(out[3:5]...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "C"),
		NewName(apiA, "D"),
	}...))
	test.That(t, newResourceNameSet(out[5]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "B"),
	}...))
	test.That(t, newResourceNameSet(out[6:8]...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "A"),
		NewName(apiA, "F"),
	}...))

	cfgC := []fakeComponent{
		{
			Name:      NewName(apiA, "W"),
			DependsOn: []Name{},
		},
	}
	gC := NewGraph(logger)
	test.That(t, gC, test.ShouldNotBeNil)
	for _, component := range cfgC {
		test.That(t, gC.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gC.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	test.That(t, gA.ReplaceNodesParents(NewName(apiA, "W"), gC), test.ShouldNotBeNil)
}

func TestResourceGraphCopyNodeAndChildren(t *testing.T) {
	logger := logging.NewTestLogger(t)
	gA := NewGraph(logger)
	test.That(t, gA, test.ShouldNotBeNil)
	for _, component := range cfgA {
		test.That(t, gA.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			test.That(t, gA.AddChild(component.Name, dep), test.ShouldBeNil)
		}
	}
	gB := NewGraph(logger)
	test.That(t, gB, test.ShouldNotBeNil)
	test.That(t, gB.CopyNodeAndChildren(NewName(apiA, "F"), gA), test.ShouldBeNil)
	out := gB.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:2]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "G"),
			NewName(apiA, "H"),
		}...))
	test.That(t, newResourceNameSet(out[2]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "F"),
	}...))

	test.That(t, gB.CopyNodeAndChildren(NewName(apiA, "D"), gA), test.ShouldBeNil)
	out = gB.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:3]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "G"),
			NewName(apiA, "H"),
			NewName(apiA, "E"),
		}...))
	test.That(t, newResourceNameSet(out[3:5]...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "F"),
		NewName(apiA, "D"),
	}...))

	for n := range gA.nodes.Keys() {
		test.That(t, gB.CopyNodeAndChildren(n, gA), test.ShouldBeNil)
	}
	out = gB.TopologicalSort()
	test.That(t, newResourceNameSet(out[0:4]...), test.ShouldResemble,
		newResourceNameSet([]Name{
			NewName(apiA, "G"),
			NewName(apiA, "H"),
			NewName(apiA, "E"),
			NewName(apiA, "C"),
		}...))
	test.That(t, newResourceNameSet(out[4:6]...), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "F"),
		NewName(apiA, "D"),
	}...))
	test.That(t, newResourceNameSet(out[6]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "B"),
	}...))
	test.That(t, newResourceNameSet(out[7]), test.ShouldResemble, newResourceNameSet([]Name{
		NewName(apiA, "A"),
	}...))
}

func TestResourceGraphRandomRemoval(t *testing.T) {
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range commonCfg {
		test.That(t, g.AddNode(component.Name, &GraphNode{}), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			err := g.AddChild(component.Name, dep)
			test.That(t, err, test.ShouldBeNil)
		}
	}

	name := NewName(apiA, "B")

	for _, c := range commonCfg {
		if c.Name == name {
			continue
		}
		for _, dep := range c.DependsOn {
			if dep == name {
				test.That(t, g.GetAllParentsOf(c.Name), test.ShouldContain, name)
				break
			}
		}
	}

	g.remove(name)
	test.That(t, g.GetAllParentsOf(name), test.ShouldBeEmpty)
	test.That(t, g.GetAllChildrenOf(name), test.ShouldBeEmpty)
}

func TestResourceGraphMarkForRemoval(t *testing.T) {
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)

	test.That(t, g, test.ShouldNotBeNil)
	for _, component := range commonCfg {
		res := &someResource{Named: component.Name.AsNamed()}
		test.That(t, g.AddNode(component.Name, NewConfiguredGraphNode(
			Config{},
			res,
			DefaultModelFamily.WithModel("foo"),
		)), test.ShouldBeNil)
		for _, dep := range component.DependsOn {
			err := g.AddChild(component.Name, dep)
			test.That(t, err, test.ShouldBeNil)
		}
	}

	name := NewName(apiA, "B")

	for _, c := range commonCfg {
		if c.Name == name {
			continue
		}
		for _, dep := range c.DependsOn {
			if dep == name {
				test.That(t, g.GetAllParentsOf(c.Name), test.ShouldContain, name)
				break
			}
		}
	}

	subG, err := g.SubGraphFrom(name)
	test.That(t, err, test.ShouldBeNil)
	g.MarkForRemoval(subG)

	toClose := g.RemoveMarked()
	test.That(t, toClose, test.ShouldHaveLength, 5)
	namesToClose := make(map[Name]struct{}, len(toClose))
	for _, res := range toClose {
		namesToClose[res.Name()] = struct{}{}
	}
	test.That(t, namesToClose, test.ShouldResemble, map[Name]struct{}{
		NewName(apiA, "B"): {},
		NewName(apiA, "F"): {},
		NewName(apiA, "D"): {},
		NewName(apiA, "C"): {},
		NewName(apiA, "E"): {},
	})

	test.That(t, g.GetAllParentsOf(name), test.ShouldBeEmpty)
	test.That(t, g.GetAllChildrenOf(name), test.ShouldBeEmpty)
}

func TestResourceGraphClock(t *testing.T) {
	// This test verifies that the logical clock is incremented correctly for:
	// 1. Basic SwapResource operations
	// 2. Multiple independent nodes
	// 3. All resource state transitions: removal, usable→unusable, and unusable→usable
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)

	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 0)

	name1 := NewName(apiA, "a")
	name2 := NewName(apiA, "b")
	node1 := &GraphNode{}
	test.That(t, g.AddNode(name1, node1), test.ShouldBeNil)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 0)
	node2 := &GraphNode{}
	test.That(t, g.AddNode(name1, node2), test.ShouldBeNil)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 0)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 0)
	n, ok := g.Node(name1)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, n, test.ShouldNotEqual, node2) // see docs of AddNode/GraphNode.replace
	test.That(t, n, test.ShouldEqual, node1)    // see docs of AddNode/GraphNode.replace

	// Test basic SwapResource behavior.
	res1 := &someResource{Named: name1.AsNamed()}
	node1.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 1)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 1)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 0)
	node1.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 2)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 2)

	// Test multiple independent nodes.
	node2 = &GraphNode{}
	test.That(t, g.AddNode(name2, node2), test.ShouldBeNil)
	node2.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 3)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 2)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3)

	// Test state transitions on node1.
	// Mark node for removal (should increment clock).
	node1.MarkForRemoval()
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 4)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 4)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged

	// Swap resource to bring node1 back to usable state (increments clock).
	node1.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 5)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 5)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged

	// Set error to transition from usable to unusable (should increment clock).
	node1.LogAndSetLastError(errors.New("first error"))
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 6)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 6)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged

	// Set another error while already unusable (should NOT increment clock).
	node1.LogAndSetLastError(errors.New("second error"))
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 6)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 6)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged

	// Set yet another error while already unusable (should still NOT increment clock).
	node1.LogAndSetLastError(errors.New("third error"))
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 6)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 6)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged

	// Swap resource to transition back to usable (should increment clock).
	node1.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 7)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 7)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged

	// Set error again to verify the transition still works (should increment clock).
	node1.LogAndSetLastError(errors.New("fourth error"))
	test.That(t, g.CurrLogicalClockValue(), test.ShouldEqual, 8)
	test.That(t, node1.UpdatedAt(), test.ShouldEqual, 8)
	test.That(t, node2.UpdatedAt(), test.ShouldEqual, 3) // node2 unchanged
}

func TestResourceGraphLastReconfigured(t *testing.T) {
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)

	name1 := NewName(apiA, "a")
	node1 := &GraphNode{}
	test.That(t, g.AddNode(name1, node1), test.ShouldBeNil)
	// Assert that uninitialized node has a nil lastReconfigured value.
	test.That(t, node1.LastReconfigured(), test.ShouldBeNil)

	res1 := &someResource{Named: name1.AsNamed()}
	node1.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	lr := node1.LastReconfigured()
	test.That(t, lr, test.ShouldNotBeNil)
	// Assert that after SwapResource, node's lastReconfigured time is between
	// 10s ago and now.
	test.That(t, *lr, test.ShouldHappenBetween,
		time.Now().Add(-10*time.Second), time.Now())

	// Mock a mutation with another SwapResource. Assert that lastReconfigured
	// value changed.
	node1.SwapResource(res1, DefaultModelFamily.WithModel("foo"), nil, true)
	newLR := node1.LastReconfigured()
	test.That(t, newLR, test.ShouldNotBeNil)
	// Assert that after another SwapResource, node's lastReconfigured time is
	// after old lr value and between 10s ago and now.
	test.That(t, *newLR, test.ShouldHappenAfter, *lr)
	test.That(t, *newLR, test.ShouldHappenBetween,
		time.Now().Add(-10*time.Second), time.Now())
}

func TestResourceGraphResolveDependencies(t *testing.T) {
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)
	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)

	name1 := NewName(APINamespaceRDK.WithComponentType("aapi"), "a")
	node1 := NewUnconfiguredGraphNode(Config{}, []string{"a", "b", "c", "d"})
	test.That(t, g.AddNode(name1, node1), test.ShouldBeNil)
	err := g.ResolveDependencies(logger)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, name1.String())
	test.That(t, err.Error(), test.ShouldContainSubstring, "depend on itself")
	test.That(t, node1.UnresolvedDependencies(), test.ShouldResemble, []string{"a", "b", "c", "d"})
	node1.setUnresolvedDependencies("b", "c", "d")

	name2 := NewName(APINamespaceRDK.WithComponentType("aapi"), "b")
	node2 := NewUnconfiguredGraphNode(Config{}, []string{"z"})
	test.That(t, g.AddNode(name2, node2), test.ShouldBeNil)

	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)
	test.That(t, node1.UnresolvedDependencies(), test.ShouldResemble, []string{"c", "d"})
	test.That(t, node2.UnresolvedDependencies(), test.ShouldResemble, []string{"z"})

	name3 := NewName(APINamespaceRDK.WithComponentType("aapi"), "rem1:c")
	node3 := NewUnconfiguredGraphNode(Config{}, []string{"z"})
	name4 := NewName(APINamespaceRDK.WithComponentType("aapi"), "rem2:c")
	node4 := NewUnconfiguredGraphNode(Config{}, []string{"z"})
	test.That(t, g.AddNode(name3, node3), test.ShouldBeNil)
	test.That(t, g.AddNode(name4, node4), test.ShouldBeNil)

	err = g.ResolveDependencies(logger)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "conflicting names")
	test.That(t, err.Error(), test.ShouldContainSubstring, name1.String())
	test.That(t, err.Error(), test.ShouldContainSubstring, name3.String())
	test.That(t, err.Error(), test.ShouldContainSubstring, name4.String())

	test.That(t, node1.UnresolvedDependencies(), test.ShouldResemble, []string{"c", "d"})
	test.That(t, node2.UnresolvedDependencies(), test.ShouldResemble, []string{"z"})
	test.That(t, node3.UnresolvedDependencies(), test.ShouldResemble, []string{"z"})
	test.That(t, node4.UnresolvedDependencies(), test.ShouldResemble, []string{"z"})

	test.That(t, node1.hasUnresolvedDependencies(), test.ShouldBeTrue)
	test.That(t, node2.hasUnresolvedDependencies(), test.ShouldBeTrue)
	test.That(t, node3.hasUnresolvedDependencies(), test.ShouldBeTrue)
	test.That(t, node4.hasUnresolvedDependencies(), test.ShouldBeTrue)

	g.remove(name3)
	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)

	test.That(t, node1.UnresolvedDependencies(), test.ShouldResemble, []string{"d"})
	test.That(t, node2.UnresolvedDependencies(), test.ShouldResemble, []string{"z"})
	test.That(t, node4.UnresolvedDependencies(), test.ShouldResemble, []string{"z"})

	test.That(t, node1.hasUnresolvedDependencies(), test.ShouldBeTrue)
	test.That(t, node2.hasUnresolvedDependencies(), test.ShouldBeTrue)
	test.That(t, node4.hasUnresolvedDependencies(), test.ShouldBeTrue)

	name5 := NewName(APINamespaceRDK.WithComponentType("aapi"), "z")
	node5 := NewUnconfiguredGraphNode(Config{}, []string{"rdk:component:foo/bar", "d"})
	test.That(t, g.AddNode(name5, node5), test.ShouldBeNil)
	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)

	test.That(t, node1.UnresolvedDependencies(), test.ShouldResemble, []string{"d"})
	test.That(t, node2.UnresolvedDependencies(), test.ShouldBeEmpty)
	test.That(t, node4.UnresolvedDependencies(), test.ShouldBeEmpty)
	test.That(t, node5.UnresolvedDependencies(), test.ShouldResemble, []string{"d"})

	test.That(t, node1.hasUnresolvedDependencies(), test.ShouldBeTrue)
	test.That(t, node2.hasUnresolvedDependencies(), test.ShouldBeFalse)
	test.That(t, node4.hasUnresolvedDependencies(), test.ShouldBeFalse)
	test.That(t, node5.hasUnresolvedDependencies(), test.ShouldBeTrue)

	name6 := NewName(APINamespaceRDK.WithComponentType("aapi"), "d")
	node6 := NewUnconfiguredGraphNode(Config{}, []string{})
	test.That(t, g.AddNode(name6, node6), test.ShouldBeNil)
	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)
	test.That(t, node1.UnresolvedDependencies(), test.ShouldBeEmpty)
	test.That(t, node2.UnresolvedDependencies(), test.ShouldBeEmpty)
	test.That(t, node4.UnresolvedDependencies(), test.ShouldBeEmpty)
	test.That(t, node5.UnresolvedDependencies(), test.ShouldBeEmpty)
	test.That(t, node6.UnresolvedDependencies(), test.ShouldBeEmpty)

	test.That(t, node1.hasUnresolvedDependencies(), test.ShouldBeFalse)
	test.That(t, node2.hasUnresolvedDependencies(), test.ShouldBeFalse)
	test.That(t, node4.hasUnresolvedDependencies(), test.ShouldBeFalse)
	test.That(t, node5.hasUnresolvedDependencies(), test.ShouldBeFalse)
	test.That(t, node6.hasUnresolvedDependencies(), test.ShouldBeFalse)
}

type someResource struct {
	Named
	TriviallyReconfigurable
	TriviallyCloseable
}

func TestNodeBySimpleNameAndAPI(t *testing.T) {
	// Tests the success and failure paths of NodeBySimpleNameAndAPI, which is invoked by
	// all gRPC server-wrappers to route gRPC requests to the correct resource and handles
	// duplicately-named resources.

	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)

	localName := Name{API: apiA, Remote: "", Name: "foo"}
	remote1Name := Name{API: apiA, Remote: "remote1", Name: "foo"}
	remote2Name := Name{API: apiA, Remote: "remote2", Name: "foo"}
	localNode := NewUnconfiguredGraphNode(Config{}, nil)
	remote1Node := NewUnconfiguredGraphNode(Config{}, nil)
	remote2Node := NewUnconfiguredGraphNode(Config{}, nil)

	fooNotFoundError := &NodeNotFoundError{Name: "foo", API: apiA}
	fooPrefixedNotFoundError := &NodeNotFoundError{Name: "prefix.foo", API: apiA}
	remote1AndRemote2MatchingError := &MultipleMatchingRemoteNodesError{
		Name:    "foo",
		API:     apiA,
		Remotes: []string{remote1Name.Remote, remote2Name.Remote},
	}
	remote1AndRemote2PrefixedMatchingError := &MultipleMatchingRemoteNodesError{
		Name:    "prefix.foo",
		API:     apiA,
		Remotes: []string{remote1Name.Remote, remote2Name.Remote},
	}

	// Assert that find on an empty graph returns the correct NodeNotFoundError.
	foundNode, err := g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, foundNode, test.ShouldBeNil)
	test.That(t, err, test.ShouldResemble, fooNotFoundError)

	// Assert that find with just a local "foo" finds localNode.
	g.AddNode(localName, localNode)
	foundNode, err = g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, foundNode, test.ShouldEqual, localNode)

	// Assert that find with a local "foo" _and_ a remote "foo" still finds localNode.
	g.AddNode(remote1Name, remote1Node)
	foundNode, err = g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, foundNode, test.ShouldEqual, localNode)

	// Assert that find with a local "foo" and _two_ remote "foo"s still finds localNode.
	g.AddNode(remote2Name, remote2Node)
	foundNode, err = g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, foundNode, test.ShouldEqual, localNode)

	// Assert that find with _two_ remote "foo"s returns the correct MultipleMatchingRemoteNodesError.
	localNode.MarkForRemoval()
	test.That(t, len(g.RemoveMarked()), test.ShouldEqual, 1)
	foundNode, err = g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, foundNode, test.ShouldBeNil)
	test.That(t, err, shouldMatchMultipleNodesErr, remote1AndRemote2MatchingError)

	// Assert that setting a prefix on remote1Node allows find to get remote2Node.
	g.UpdateNodePrefix(remote1Name, "prefix.")
	foundNode, err = g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, foundNode, test.ShouldEqual, remote2Node)

	// Assert that setting the same prefix on remote2Node makes find return the expected
	// MultipleMatchingRemoteNodesError when looking for "prefix.foo".
	g.UpdateNodePrefix(remote2Name, "prefix.")
	foundNode, err = g.NodeBySimpleNameAndAPI("prefix.foo", apiA)
	test.That(t, foundNode, test.ShouldBeNil)
	test.That(t, err, shouldMatchMultipleNodesErr, remote1AndRemote2PrefixedMatchingError)

	// Assert that removing remote1Node allows find to get remote2Node with "prefix.foo".
	remote1Node.MarkForRemoval()
	test.That(t, len(g.RemoveMarked()), test.ShouldEqual, 1)
	foundNode, err = g.NodeBySimpleNameAndAPI("prefix.foo", apiA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, foundNode, test.ShouldEqual, remote2Node)

	// Assert that after all nodes are removed, find returns the correct NodeNotFoundError
	// for both "prefix.foo" and "foo".
	remote2Node.MarkForRemoval()
	test.That(t, len(g.RemoveMarked()), test.ShouldEqual, 1)
	foundNode, err = g.NodeBySimpleNameAndAPI("foo", apiA)
	test.That(t, foundNode, test.ShouldBeNil)
	test.That(t, err, test.ShouldResemble, fooNotFoundError)
	foundNode, err = g.NodeBySimpleNameAndAPI("prefix.foo", apiA)
	test.That(t, foundNode, test.ShouldBeNil)
	test.That(t, err, test.ShouldResemble, fooPrefixedNotFoundError)
}

func TestSimpleNamesWhereNameUniqueness(t *testing.T) {
	// Verifies machine-wide name uniqueness in SimpleNamesWhere: a bare name claimed by more than
	// one advertised resource across APIs is hidden (a local resource wins over remotes). Only nodes
	// that are neither a component nor a service bypass grouping and are always emitted.
	logger := logging.NewTestLogger(t)

	compA := APINamespace("namespace").WithComponentType("aapi")
	svcB := APINamespace("namespace").WithServiceType("bapi")
	internalA := APINamespaceRDKInternal.WithServiceType("iapi")
	internalB := APINamespaceRDKInternal.WithServiceType("japi")
	// An API that is neither a component nor a service (e.g. a remote-machine connection node).
	nonResource := NewAPI("namespace", "remote", "capi")

	newNode := func() *GraphNode { return NewUnconfiguredGraphNode(Config{}, nil) }
	all := func(Name, *GraphNode) bool { return true }

	g := NewGraph(logger)

	// Single local resource: advertised.
	g.AddNode(Name{API: compA, Name: "solo"}, newNode())
	// A local component and a local service sharing a name: both hidden.
	g.AddNode(Name{API: compA, Name: "dupLocal"}, newNode())
	g.AddNode(Name{API: svcB, Name: "dupLocal"}, newNode())
	// Local + remote sharing a name across APIs: local wins, remote hidden.
	g.AddNode(Name{API: compA, Name: "localWins"}, newNode())
	g.AddNode(Name{API: svcB, Name: "localWins", Remote: "r1"}, newNode())
	// Two remotes sharing a name across APIs, no local: both hidden.
	g.AddNode(Name{API: compA, Name: "dupRemote", Remote: "r1"}, newNode())
	g.AddNode(Name{API: svcB, Name: "dupRemote", Remote: "r2"}, newNode())
	// rdk-internal services are NOT exempt: two sharing a name collapse like any other resource.
	g.AddNode(Name{API: internalA, Name: "shared"}, newNode())
	g.AddNode(Name{API: internalB, Name: "shared"}, newNode())
	// Resources sharing "builtin" across APIs are not exempt either, so all are hidden.
	g.AddNode(Name{API: compA, Name: DefaultServiceName}, newNode())
	g.AddNode(Name{API: svcB, Name: DefaultServiceName}, newNode())
	// A node that is neither a component nor a service (e.g. a remote-machine connection) bypasses
	// grouping and is emitted directly.
	g.AddNode(Name{API: nonResource, Name: "connection"}, newNode())

	got := g.SimpleNamesWhere(all)

	expected := []Name{
		{API: compA, Name: "solo"},
		{API: compA, Name: "localWins"},
		{API: nonResource, Name: "connection"},
	}
	test.That(t, len(got), test.ShouldEqual, len(expected))
	for _, e := range expected {
		test.That(t, got, test.ShouldContain, e)
	}
	// None of the collapsed names are advertised.
	for _, n := range got {
		test.That(t, n.Name, test.ShouldNotEqual, "dupLocal")
		test.That(t, n.Name, test.ShouldNotEqual, "dupRemote")
		test.That(t, n.Name, test.ShouldNotEqual, "shared")
		test.That(t, n.Name, test.ShouldNotEqual, DefaultServiceName)
	}
}

func TestOwnedNodeBySimpleNameAndAPI(t *testing.T) {
	// Only the node that owns a simple name machine-wide resolves; one hidden by a collision does not,
	// even though NodeBySimpleNameAndAPI still finds it.
	logger := logging.NewTestLogger(t)

	compA := APINamespace("namespace").WithComponentType("aapi")
	svcB := APINamespace("namespace").WithServiceType("bapi")
	internalA := APINamespaceRDKInternal.WithServiceType("iapi")
	internalB := APINamespaceRDKInternal.WithServiceType("japi")

	newNode := func() *GraphNode { return NewUnconfiguredGraphNode(Config{}, nil) }

	g := NewGraph(logger)
	solo := newNode()
	test.That(t, g.AddNode(Name{API: compA, Name: "solo"}, solo), test.ShouldBeNil)
	localWins := newNode()
	test.That(t, g.AddNode(Name{API: compA, Name: "localWins"}, localWins), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: svcB, Name: "localWins", Remote: "r1"}, newNode()), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: compA, Name: "dupRemote", Remote: "r1"}, newNode()), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: svcB, Name: "dupRemote", Remote: "r2"}, newNode()), test.ShouldBeNil)
	internal := newNode()
	test.That(t, g.AddNode(Name{API: internalA, Name: "shared"}, internal), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: internalB, Name: "shared"}, newNode()), test.ShouldBeNil)

	got, err := g.OwnedNodeBySimpleNameAndAPI("solo", compA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, solo)

	got, err = g.OwnedNodeBySimpleNameAndAPI("localWins", compA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, localWins)

	// Remote shadowed by a local resource of another API.
	_, err = g.NodeBySimpleNameAndAPI("localWins", svcB)
	test.That(t, err, test.ShouldBeNil)
	_, err = g.OwnedNodeBySimpleNameAndAPI("localWins", svcB)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)

	// Remotes colliding with each other across APIs.
	_, err = g.NodeBySimpleNameAndAPI("dupRemote", compA)
	test.That(t, err, test.ShouldBeNil)
	_, err = g.OwnedNodeBySimpleNameAndAPI("dupRemote", compA)
	test.That(t, IsMultipleMatchingNamesError(err), test.ShouldBeTrue)

	// rdk-internal resources are outside name uniqueness.
	got, err = g.OwnedNodeBySimpleNameAndAPI("shared", internalA)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, internal)
}

func TestStatusReachability(t *testing.T) {
	logger := logging.NewTestLogger(t)

	compA := APINamespace("namespace").WithComponentType("aapi")
	svcB := APINamespace("namespace").WithServiceType("bapi")

	newNode := func() *GraphNode { return NewUnconfiguredGraphNode(Config{}, nil) }
	disconnected := func() *GraphNode {
		n := newNode()
		n.markReachability(false)
		return n
	}

	g := NewGraph(logger)
	add := func(name Name, node *GraphNode) {
		test.That(t, g.AddNode(name, node), test.ShouldBeNil)
	}

	add(Name{API: compA, Name: "solo"}, newNode())
	add(Name{API: compA, Name: "remoteSolo", Remote: "r1"}, newNode())
	// Same API.
	add(Name{API: compA, Name: "sameAPILocal"}, newNode())
	add(Name{API: compA, Name: "sameAPILocal", Remote: "r1"}, newNode())
	add(Name{API: compA, Name: "sameAPIRemotes", Remote: "r1"}, newNode())
	add(Name{API: compA, Name: "sameAPIRemotes", Remote: "r2"}, newNode())
	// Across APIs.
	add(Name{API: compA, Name: "crossAPILocal"}, newNode())
	add(Name{API: svcB, Name: "crossAPILocal", Remote: "r1"}, newNode())
	add(Name{API: compA, Name: "crossAPIRemotes", Remote: "r1"}, newNode())
	add(Name{API: svcB, Name: "crossAPIRemotes", Remote: "r2"}, newNode())
	add(Name{API: compA, Name: "crossAPILocalAndRemotes"}, newNode())
	add(Name{API: svcB, Name: "crossAPILocalAndRemotes", Remote: "r1"}, newNode())
	add(Name{API: svcB, Name: "crossAPILocalAndRemotes", Remote: "r2"}, newNode())
	// Disconnected.
	add(Name{API: compA, Name: "gone", Remote: "r1"}, disconnected())
	add(Name{API: compA, Name: "goneAndShadowed"}, newNode())
	add(Name{API: compA, Name: "goneAndShadowed", Remote: "r1"}, disconnected())
	// A remote-machine node going down marks itself and its remote resources, not local dependents.
	remoteMachine := NewAPI("namespace", "remote", "")
	r3 := Name{API: remoteMachine, Name: "r3"}
	onR3 := Name{API: compA, Name: "onR3", Remote: "r3"}
	localDependent := Name{API: compA, Name: "localDependent"}
	add(r3, newNode())
	add(onR3, newNode())
	add(localDependent, newNode())
	test.That(t, g.AddChild(onR3, r3), test.ShouldBeNil)
	test.That(t, g.AddChild(localDependent, onR3), test.ShouldBeNil)
	test.That(t, g.MarkReachability(r3, false), test.ShouldBeNil)

	got := map[Name]Reachability{}
	for _, s := range g.Status() {
		got[s.Name] = s.Reachability
	}
	test.That(t, got, test.ShouldResemble, map[Name]Reachability{
		{API: compA, Name: "solo"}:                                 ReachabilityReachable,
		{API: compA, Name: "remoteSolo", Remote: "r1"}:             ReachabilityReachable,
		{API: compA, Name: "sameAPILocal"}:                         ReachabilityReachable,
		{API: compA, Name: "sameAPILocal", Remote: "r1"}:           ReachabilityShadowedByLocal,
		{API: compA, Name: "sameAPIRemotes", Remote: "r1"}:         ReachabilityAmbiguousRemote,
		{API: compA, Name: "sameAPIRemotes", Remote: "r2"}:         ReachabilityAmbiguousRemote,
		{API: compA, Name: "crossAPILocal"}:                        ReachabilityReachable,
		{API: svcB, Name: "crossAPILocal", Remote: "r1"}:           ReachabilityShadowedByLocal,
		{API: compA, Name: "crossAPIRemotes", Remote: "r1"}:        ReachabilityAmbiguousRemote,
		{API: svcB, Name: "crossAPIRemotes", Remote: "r2"}:         ReachabilityAmbiguousRemote,
		{API: compA, Name: "crossAPILocalAndRemotes"}:              ReachabilityReachable,
		{API: svcB, Name: "crossAPILocalAndRemotes", Remote: "r1"}: ReachabilityShadowedByLocal,
		{API: svcB, Name: "crossAPILocalAndRemotes", Remote: "r2"}: ReachabilityShadowedByLocal,
		{API: compA, Name: "gone", Remote: "r1"}:                   ReachabilityRemoteDisconnected,
		{API: compA, Name: "goneAndShadowed"}:                      ReachabilityReachable,
		{API: compA, Name: "goneAndShadowed", Remote: "r1"}:        ReachabilityShadowedByLocal,
		r3:             ReachabilityRemoteDisconnected,
		onR3:           ReachabilityRemoteDisconnected,
		localDependent: ReachabilityReachable,
	})
}

func shouldMatchMultipleNodesErr(actual interface{}, expected ...interface{}) string {
	if len(expected) != 1 {
		panic("takes exactly one argument")
	}
	expectedErr := expected[0].(*MultipleMatchingRemoteNodesError)
	if actual == nil {
		return "expected non-nil error"
	}
	actualErr := actual.(*MultipleMatchingRemoteNodesError)
	if msg := test.ShouldResemble(actualErr.API, expectedErr.API); msg != "" {
		return msg
	}
	if msg := test.ShouldResemble(actualErr.Name, expectedErr.Name); msg != "" {
		return msg
	}
	if msg := test.ShouldHaveLength(actualErr.Remotes, len(expectedErr.Remotes)); msg != "" {
		return msg
	}
	for _, n := range expectedErr.Remotes {
		if msg := test.ShouldContain(actualErr.Remotes, n); msg != "" {
			return msg
		}
	}
	return ""
}

func TestFindBySimpleName(t *testing.T) {
	// FindBySimpleName resolves a simple name to the single owner under machine-wide name
	// uniqueness (a local wins over same-named remotes; a MultipleMatchingNamesError if there are
	// multiple locals or no local with multiple remotes; a NodeNotFoundError if nothing matches).
	// FindAllBySimpleName returns every match unresolved.
	logger := logging.NewTestLogger(t)

	compA := APINamespace("namespace").WithComponentType("aapi")
	svcB := APINamespace("namespace").WithServiceType("bapi")
	newNode := func() *GraphNode { return NewUnconfiguredGraphNode(Config{}, nil) }

	g := NewGraph(logger)
	// One local: resolves to it.
	g.AddNode(Name{API: compA, Name: "solo"}, newNode())
	// Local + remote sharing a name across APIs: local wins.
	g.AddNode(Name{API: compA, Name: "localWins"}, newNode())
	g.AddNode(Name{API: svcB, Name: "localWins", Remote: "r1"}, newNode())
	// A single remote with no local: resolves to the remote.
	g.AddNode(Name{API: compA, Name: "remoteOnly", Remote: "r1"}, newNode())
	// Two remotes across APIs with no local: unavailable.
	g.AddNode(Name{API: compA, Name: "dupRemote", Remote: "r1"}, newNode())
	g.AddNode(Name{API: svcB, Name: "dupRemote", Remote: "r2"}, newNode())
	// Two locals across APIs: unavailable.
	g.AddNode(Name{API: compA, Name: "dupLocal"}, newNode())
	g.AddNode(Name{API: svcB, Name: "dupLocal"}, newNode())

	// Single-owner resolution.
	resolved, err := g.FindBySimpleName("solo")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resolved, test.ShouldResemble, Name{API: compA, Name: "solo"})
	resolved, err = g.FindBySimpleName("localWins")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resolved, test.ShouldResemble, Name{API: compA, Name: "localWins"})
	resolved, err = g.FindBySimpleName("remoteOnly")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resolved, test.ShouldResemble, Name{API: compA, Name: "remoteOnly", Remote: "r1"})

	// Ambiguous names return a MultipleMatchingNamesError carrying every match.
	_, err = g.FindBySimpleName("dupRemote")
	test.That(t, IsMultipleMatchingNamesError(err), test.ShouldBeTrue)
	_, err = g.FindBySimpleName("dupLocal")
	test.That(t, IsMultipleMatchingNamesError(err), test.ShouldBeTrue)
	// A name with no match returns a NodeNotFoundError.
	_, err = g.FindBySimpleName("nonexistent")
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)

	// FindAllBySimpleName returns every match without resolution.
	test.That(t, g.FindAllBySimpleName("localWins"), test.ShouldHaveLength, 2)
	test.That(t, g.FindAllBySimpleName("dupRemote"), test.ShouldHaveLength, 2)
	test.That(t, g.FindAllBySimpleName("solo"), test.ShouldHaveLength, 1)
	test.That(t, g.FindAllBySimpleName("nonexistent"), test.ShouldHaveLength, 0)
}

// TestResolveDependenciesSkipsDependencyMarkedForRemoval verifies that ResolveDependencies does
// not build an edge to a dependency whose node is already marked for removal.
func TestResolveDependenciesSkipsDependencyMarkedForRemoval(t *testing.T) {
	logger := logging.NewTestLogger(t)
	g := NewGraph(logger)

	nameA := NewName(apiA, "A") // dependency, marked for removal
	nameB := NewName(apiA, "B") // dependent declaring A

	nodeA := &GraphNode{}
	test.That(t, g.AddNode(nameA, nodeA), test.ShouldBeNil)
	nodeA.MarkForRemoval()

	bCfg := Config{API: apiA, Name: "B", ImplicitDependsOn: []string{nameA.String()}}
	test.That(t, g.AddNode(nameB, NewUnconfiguredGraphNode(bCfg, bCfg.Dependencies())), test.ShouldBeNil)

	// A is present but marked for removal, so B must not resolve it: no edge, stays pending.
	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)
	test.That(t, g.GetAllParentsOf(nameB), test.ShouldBeEmpty)

	// Replace A with a live node; B now resolves it on the next pass.
	g.remove(nameA)
	test.That(t, g.AddNode(nameA, &GraphNode{}), test.ShouldBeNil)
	test.That(t, g.ResolveDependencies(logger), test.ShouldBeNil)
	test.That(t, g.GetAllParentsOf(nameB), test.ShouldResemble, []Name{nameA})
}

func TestSimpleNameQueriesSkipRemovingNode(t *testing.T) {
	// When a resource's advertised API under a name changes, the old node is marked for removal but lingers
	// under the same name as the new node until a later sweep. The simple-name queries must skip it, so
	// FindBySimpleName/FindAllBySimpleName resolve to the live node and CollidingNames does not report it as
	// a collision with its replacement.
	logger := logging.NewTestLogger(t)
	compA := APINamespace("namespace").WithComponentType("aapi")
	compC := APINamespace("namespace").WithComponentType("capi")
	newNode := func() *GraphNode { return NewUnconfiguredGraphNode(Config{}, nil) }

	g := NewGraph(logger)
	live, removing := newNode(), newNode()
	test.That(t, g.AddNode(Name{API: compA, Name: "combo", Remote: "r1"}, live), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: compC, Name: "combo", Remote: "r1"}, removing), test.ShouldBeNil)
	removing.MarkForRemoval()

	// Resolution: only the live node matches; the marked-for-removal sibling is skipped.
	all := g.FindAllBySimpleName("combo")
	test.That(t, all, test.ShouldResemble, []Name{{API: compA, Name: "combo", Remote: "r1"}})
	resolved, err := g.FindBySimpleName("combo")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resolved, test.ShouldResemble, Name{API: compA, Name: "combo", Remote: "r1"})

	// CollidingNames (local nodes only): two live nodes under one name collide, but once one is on its way
	// out it must not be reported as colliding with the live node replacing it.
	liveLocal, removingLocal := newNode(), newNode()
	test.That(t, g.AddNode(Name{API: compA, Name: "dup"}, liveLocal), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: compC, Name: "dup"}, removingLocal), test.ShouldBeNil)
	test.That(t, len(g.CollidingNames()), test.ShouldEqual, 2)
	removingLocal.MarkForRemoval()
	test.That(t, g.CollidingNames(), test.ShouldBeEmpty)
}

func TestCompositeNodeForAPIResolvesEachAPI(t *testing.T) {
	model := NewModel("acme", "test", "graphcombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	canonical := NewName(testCamAPI, "dev")
	res := &combo{Named: canonical.AsNamed()}
	node := NewConfiguredGraphNode(Config{Name: "dev", API: testCamAPI, Model: model}, res, model)
	test.That(t, g.AddNode(canonical, node), test.ShouldBeNil)

	// The node is stored under the canonical api and resolves directly
	got, err := g.NodeBySimpleNameAndAPI("dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)

	// Each api resolves to the same one node, even though nothing is cached under it
	got, err = g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)

	// An api the model does not serve is still not found
	_, err = g.NodeBySimpleNameAndAPI("dev", testMotorAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
}

func TestLocalCompositeWinsOverRemote(t *testing.T) {
	// A local composite serves a non-configured API only via the composite index (not primary).
	// If a remote advertises the composite's simple name under one of those APIs, the remote
	// lands in primary under that (name, api) key. "Local wins over same-named remotes" must
	// still hold, so the lookup must resolve the local composite, not the remote.
	model := NewModel("acme", "test", "localwins")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	canonical := NewName(testCamAPI, "dev")
	localComposite := NewConfiguredGraphNode(
		Config{Name: "dev", API: testCamAPI, Model: model}, &combo{Named: canonical.AsNamed()}, model,
	)
	test.That(t, g.AddNode(canonical, localComposite), test.ShouldBeNil)

	// A remote advertises a sensor also named "dev", the composite's non-configured API.
	remoteSensor := Name{API: testSensAPI, Remote: "r1", Name: "dev"}
	test.That(t, g.AddNode(remoteSensor, NewUnconfiguredGraphNode(Config{}, nil)), test.ShouldBeNil)

	// Resolving the sensor API must return the local composite, not the same-named remote sensor.
	got, err := g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, localComposite)

	// The composite's canonical API still resolves to it directly, and the remote is reachable only
	// under its own prefixed name once prefixed (unprefixed, local wins).
	got, err = g.NodeBySimpleNameAndAPI("dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, localComposite)

	// The composite owns "dev", so it passes the ownership check under either API.
	for _, api := range []API{testCamAPI, testSensAPI} {
		got, err = g.OwnedNodeBySimpleNameAndAPI("dev", api)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, got, test.ShouldEqual, localComposite)
	}
}

func TestCompositeIndexMaintenance(t *testing.T) {
	// The composite index that lets a non-configured API resolve to a composite's one node must be kept
	// in sync as the node is deleted, or such a lookup would resolve a stale/dead node.
	model := NewModel("acme", "test", "graphidx")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	canonical := NewName(testCamAPI, "dev")
	node := NewConfiguredGraphNode(Config{Name: "dev", API: testCamAPI, Model: model}, &combo{Named: canonical.AsNamed()}, model)
	test.That(t, g.AddNode(canonical, node), test.ShouldBeNil)

	// The non-configured API resolves to the one node via the index.
	got, err := g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)

	// Deleting the composite drops both its canonical primary entry and its composite index
	// entry, so neither api resolves afterward.
	g.nodes.Delete(canonical)
	_, err = g.NodeBySimpleNameAndAPI("dev", testCamAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
	_, err = g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
	test.That(t, g.nodes.simpleNames.composite, test.ShouldBeEmpty)
}

func TestCompositeIndexModelReconfigure(t *testing.T) {
	// An in-place model reconfigure rebuilds on the same node via SwapResource and never re-runs Set or
	// UpdateSimpleName, so the composite index must be refreshed explicitly (ReindexComposite). When the
	// model's served API set changes, a newly-served API must resolve and a dropped one must stop resolving
	// to this node.
	modelCamSens := NewModel("acme", "test", "idxrecfg-camsens")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, modelCamSens, newComboConstructor())
	defer Deregister(testCamAPI, modelCamSens)
	defer Deregister(testSensAPI, modelCamSens)
	modelCamMotor := NewModel("acme", "test", "idxrecfg-cammotor")
	RegisterMultiAPI([]API{testCamAPI, testMotorAPI}, modelCamMotor, newComboConstructor())
	defer Deregister(testCamAPI, modelCamMotor)
	defer Deregister(testMotorAPI, modelCamMotor)

	g := NewGraph(logging.NewTestLogger(t))
	name := NewName(testCamAPI, "dev")
	node := NewConfiguredGraphNode(
		Config{Name: "dev", API: testCamAPI, Model: modelCamSens},
		&combo{Named: name.AsNamed()}, modelCamSens,
	)
	test.That(t, g.AddNode(name, node), test.ShouldBeNil)

	// cam+sens: the sens API resolves; motor does not.
	_, err := g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	_, err = g.NodeBySimpleNameAndAPI("dev", testMotorAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)

	// Reconfigure the model in place to cam+motor, mirroring the manager's rebuild (new config + a new
	// resource swapped onto the same node), then re-index.
	node.SetNewConfig(Config{Name: "dev", API: testCamAPI, Model: modelCamMotor}, nil)
	node.SwapResource(&combo{Named: name.AsNamed()}, modelCamMotor, nil, false)
	g.ReindexComposite(name)

	// The dropped sens API no longer resolves to this node; the newly-served motor API now does; and
	// the configured API still resolves throughout.
	_, err = g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
	_, err = g.NodeBySimpleNameAndAPI("dev", testMotorAPI)
	test.That(t, err, test.ShouldBeNil)
	_, err = g.NodeBySimpleNameAndAPI("dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
}

func TestCompositeIndexViaPlaceholderReplace(t *testing.T) {
	// A composite depended on before it is configured is first added as an uninitialized placeholder,
	// then replaced by its configured node (addNode's replace path). The composite index must be
	// populated there too (the model only becomes known at replace) or the composite would resolve
	// under its configured API but not resolve under its other APIs.
	model := NewModel("acme", "test", "phcombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	compName := NewName(testCamAPI, "dev")
	test.That(t, g.AddNode(compName, NewUninitializedNode()), test.ShouldBeNil)

	configured := NewConfiguredGraphNode(Config{Name: "dev", API: testCamAPI, Model: model}, &combo{Named: compName.AsNamed()}, model)
	test.That(t, g.AddNode(compName, configured), test.ShouldBeNil)

	_, err := g.NodeBySimpleNameAndAPI("dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	_, err = g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
}

func TestFindBySimpleNameCompositeNotACollision(t *testing.T) {
	model := NewModel("acme", "test", "graphcombo2")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))

	// A composite is a single node, so a bare-name lookup finds exactly one match, not a collision.
	comboName := NewName(testCamAPI, "combo")
	comboNode := NewConfiguredGraphNode(
		Config{Name: "combo", API: testCamAPI, Model: model},
		&combo{Named: comboName.AsNamed()}, model,
	)
	test.That(t, g.AddNode(comboName, comboNode), test.ShouldBeNil)
	_, err := g.FindBySimpleName("combo")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, g.FindAllBySimpleName("combo"), test.ShouldHaveLength, 1)

	// Two genuinely distinct nodes sharing a simple name still collide. Name uniqueness
	// detection must not regress, so the resolver returns a MultipleMatchingNamesError and the
	// all-matches scan returns two matches.
	camDup := NewName(testCamAPI, "dup")
	sensDup := NewName(testSensAPI, "dup")
	test.That(t, g.AddNode(camDup, NewConfiguredGraphNode(
		Config{Name: "dup", API: testCamAPI}, &combo{Named: camDup.AsNamed()}, Model{},
	)), test.ShouldBeNil)
	test.That(t, g.AddNode(sensDup, NewConfiguredGraphNode(
		Config{Name: "dup", API: testSensAPI}, &combo{Named: sensDup.AsNamed()}, Model{},
	)), test.ShouldBeNil)
	_, err = g.FindBySimpleName("dup")
	test.That(t, IsMultipleMatchingNamesError(err), test.ShouldBeTrue)
	test.That(t, g.FindAllBySimpleName("dup"), test.ShouldHaveLength, 2)
}

func TestExpandCompositeNames(t *testing.T) {
	model := NewModel("acme", "test", "graphcombo3")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	comboName := NewName(testCamAPI, "combo")
	test.That(t, g.AddNode(comboName, NewConfiguredGraphNode(
		Config{Name: "combo", API: testCamAPI, Model: model},
		&combo{Named: comboName.AsNamed()}, model,
	)), test.ShouldBeNil)

	// A plain single-API node advertises unchanged
	plainName := NewName(testMotorAPI, "plain")
	test.That(t, g.AddNode(plainName, NewConfiguredGraphNode(
		Config{Name: "plain", API: testMotorAPI}, &combo{Named: plainName.AsNamed()}, Model{},
	)), test.ShouldBeNil)

	unknown := NewName(testMotorAPI, "ghost")
	out := g.ExpandCompositeNames([]Name{comboName, plainName, unknown})

	// Composite fans out to one name per api; the others pass through untouched
	test.That(t, out, test.ShouldContain, NewName(testCamAPI, "combo"))
	test.That(t, out, test.ShouldContain, NewName(testSensAPI, "combo"))
	test.That(t, out, test.ShouldContain, plainName)
	test.That(t, out, test.ShouldContain, unknown)
	test.That(t, out, test.ShouldHaveLength, 4)
}

func TestGraphCloneCompositeIndex(t *testing.T) {
	// Clone copies the graph via graphStorage.Copy; the composite index must come with it, or a
	// non-configured API stops resolving on the clone (used for reconfigure snapshots).
	model := NewModel("acme", "test", "clonecombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	canonical := NewName(testCamAPI, "dev")
	node := NewConfiguredGraphNode(Config{Name: "dev", API: testCamAPI, Model: model}, &combo{Named: canonical.AsNamed()}, model)
	test.That(t, g.AddNode(canonical, node), test.ShouldBeNil)

	clone := g.Clone()
	got, err := clone.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)
}

func TestCompositeIndexWhenConfigAPINotCanonical(t *testing.T) {
	// The node is stored under its config api (testsens), which is not the sorted-first api
	// (testcam < testsens). The index must resolve the other api regardless, since it excludes
	// the stored api (name.API), not apis[0].
	model := NewModel("acme", "test", "noncanoncombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	stored := NewName(testSensAPI, "dev")
	node := NewConfiguredGraphNode(Config{Name: "dev", API: testSensAPI, Model: model}, &combo{Named: stored.AsNamed()}, model)
	test.That(t, g.AddNode(stored, node), test.ShouldBeNil)

	// The stored api resolves directly; the sorted-first api resolves through the index.
	got, err := g.NodeBySimpleNameAndAPI("dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)
	got, err = g.NodeBySimpleNameAndAPI("dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)
}

func TestRemoteCompositeSimpleNamesAndExpand(t *testing.T) {
	// A remote composite is stored as one node under its canonical API, and SimpleNamesWhere surfaces it
	// once (ExpandCompositeNames re-expands it per-API downstream), while a genuine machine-wide
	// collision is still hidden.
	g := NewGraph(logging.NewTestLogger(t))
	add := func(n Name, res Resource) {
		test.That(t, g.AddNode(n, NewConfiguredGraphNode(Config{Name: n.Name, API: n.API}, res, Model{})), test.ShouldBeNil)
	}

	// A remote composite, one node under the canonical API (testcam < testsens), holding a MultiAPIResource.
	comboName := Name{API: testCamAPI, Name: "combo", Remote: "r1"}
	comboSub := &combo{Named: comboName.AsNamed()}
	comboRes, err := Compose(AsSub(testCamAPI, comboSub), AsSub(testSensAPI, comboSub))
	test.That(t, err, test.ShouldBeNil)
	add(comboName, comboRes)
	// A genuine collision: same name across different remotes, is hidden.
	add(Name{API: testCamAPI, Name: "dup", Remote: "r1"}, &combo{Named: Name{API: testCamAPI, Name: "dup", Remote: "r1"}.AsNamed()})
	add(Name{API: testSensAPI, Name: "dup", Remote: "r2"}, &combo{Named: Name{API: testSensAPI, Name: "dup", Remote: "r2"}.AsNamed()})
	// An ordinary single remote resource is surfaced.
	add(Name{API: testCamAPI, Name: "solo", Remote: "r1"}, &combo{Named: Name{API: testCamAPI, Name: "solo", Remote: "r1"}.AsNamed()})

	got := g.SimpleNamesWhere(func(Name, *GraphNode) bool { return true })
	test.That(t, got, test.ShouldContain, comboName)
	test.That(t, got, test.ShouldContain, Name{API: testCamAPI, Name: "solo", Remote: "r1"})

	byName := map[string]int{}
	for _, n := range got {
		byName[n.Name]++
	}
	test.That(t, byName["combo"], test.ShouldEqual, 1) // one canonical node
	test.That(t, byName["dup"], test.ShouldEqual, 0)   // collision hidden
	test.That(t, byName["solo"], test.ShouldEqual, 1)

	// ExpandCompositeNames re-expands the single node to both APIs.
	expanded := g.ExpandCompositeNames([]Name{comboName})
	test.That(t, expanded, test.ShouldContain, Name{API: testCamAPI, Name: "combo", Remote: "r1"})
	test.That(t, expanded, test.ShouldContain, Name{API: testSensAPI, Name: "combo", Remote: "r1"})
}

func TestCompositeRemotePrefixChangeKeepsAPIs(t *testing.T) {
	model := NewModel("acme", "test", "prefixcombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	// A remote composite advertised under its canonical api, then given a prefix.
	name := Name{API: testCamAPI, Remote: "r1", Name: "dev"}
	node := NewConfiguredGraphNode(Config{Name: "dev", API: testCamAPI, Model: model}, &combo{Named: name.AsNamed()}, model)
	test.That(t, g.AddNode(name, node), test.ShouldBeNil)
	g.UpdateNodePrefix(name, "p1.")

	// Resolves under both APIs at the initial prefix (the non-configured one via the composite index).
	got, err := g.NodeBySimpleNameAndAPI("p1.dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)
	got, err = g.NodeBySimpleNameAndAPI("p1.dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)

	// Change the prefix: both APIs must resolve under the NEW prefix (reindex moved the
	// composite entry, not just the primary one).
	g.UpdateNodePrefix(name, "p2.")
	got, err = g.NodeBySimpleNameAndAPI("p2.dev", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)
	got, err = g.NodeBySimpleNameAndAPI("p2.dev", testSensAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, node)

	// The old prefix no longer resolves under either API.
	_, err = g.NodeBySimpleNameAndAPI("p1.dev", testCamAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
	_, err = g.NodeBySimpleNameAndAPI("p1.dev", testSensAPI)
	test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
}

func TestRemoteCompositeAmbiguityCountsAllRemotes(t *testing.T) {
	// Two remotes, no local: remote A serves a composite "foo" {cam, sensor}, remote B a plain sensor
	// "foo". Looking up (foo, sensor) reaches A through the composite side map and B through primary. Both
	// are remote, so find must report the ambiguity, not silently return A.
	model := NewModel("acme", "test", "ambigcombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))

	compName := Name{API: testCamAPI, Remote: "remoteA", Name: "foo"}
	compNode := NewConfiguredGraphNode(Config{Name: "foo", API: testCamAPI, Model: model}, &combo{Named: compName.AsNamed()}, model)
	test.That(t, g.AddNode(compName, compNode), test.ShouldBeNil)

	plainName := Name{API: testSensAPI, Remote: "remoteB", Name: "foo"}
	test.That(t, g.AddNode(plainName, NewUnconfiguredGraphNode(Config{}, nil)), test.ShouldBeNil)

	_, err := g.NodeBySimpleNameAndAPI("foo", testSensAPI)
	test.That(t, err, shouldMatchMultipleNodesErr, &MultipleMatchingRemoteNodesError{
		Name:    "foo",
		API:     testSensAPI,
		Remotes: []string{"remoteA", "remoteB"},
	})

	// The composite's canonical api is served only by remote A, so it resolves to A with no ambiguity.
	got, err := g.NodeBySimpleNameAndAPI("foo", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, compNode)
}

// TestNodeBySimpleNameAndAPISkipsMarkedForRemovalComposite asserts that once a composite is marked for
// removal it stops resolving under every one of its APIs.
func TestNodeBySimpleNameAndAPISkipsMarkedForRemovalComposite(t *testing.T) {
	model := NewModel("acme", "test", "markremovalcombo")
	RegisterMultiAPI([]API{testCamAPI, testSensAPI}, model, newComboConstructor())
	defer Deregister(testCamAPI, model)
	defer Deregister(testSensAPI, model)

	g := NewGraph(logging.NewTestLogger(t))
	name := NewName(testCamAPI, "dev")
	node := NewConfiguredGraphNode(Config{Name: "dev", API: testCamAPI, Model: model}, &combo{Named: name.AsNamed()}, model)
	test.That(t, g.AddNode(name, node), test.ShouldBeNil)

	// Resolves under each API before removal.
	for _, api := range []API{testCamAPI, testSensAPI} {
		_, err := g.NodeBySimpleNameAndAPI("dev", api)
		test.That(t, err, test.ShouldBeNil)
	}

	node.MarkForRemoval()

	// Once marked for removal it is found under none of its APIs.
	for _, api := range []API{testCamAPI, testSensAPI} {
		_, err := g.NodeBySimpleNameAndAPI("dev", api)
		test.That(t, IsNodeNotFoundError(err), test.ShouldBeTrue)
	}
}

// TestNodeBySimpleNameAndAPISkipsRemovingRemote covers two remotes advertising the same name where one
// is being removed. Resolution returns the live one rather than reporting a spurious collision.
func TestNodeBySimpleNameAndAPISkipsRemovingRemote(t *testing.T) {
	g := NewGraph(logging.NewTestLogger(t))
	removing := NewUnconfiguredGraphNode(Config{}, nil)
	live := NewUnconfiguredGraphNode(Config{}, nil)
	test.That(t, g.AddNode(Name{API: testCamAPI, Name: "combo", Remote: "r1"}, removing), test.ShouldBeNil)
	test.That(t, g.AddNode(Name{API: testCamAPI, Name: "combo", Remote: "r2"}, live), test.ShouldBeNil)
	removing.MarkForRemoval()

	got, err := g.NodeBySimpleNameAndAPI("combo", testCamAPI)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldEqual, live)
}

// TestPrefixedRemoteCompositeSimpleNamesAndExpand covers a remote composite whose remote carries a
// prefix. It must still collapse to one canonical node, resolve under both APIs at its
// prefixed simple name, and re-expand to both APIs.
func TestPrefixedRemoteCompositeSimpleNamesAndExpand(t *testing.T) {
	g := NewGraph(logging.NewTestLogger(t))

	comboName := Name{API: testCamAPI, Name: "combo", Remote: "r1"}
	comboSub := &combo{Named: comboName.AsNamed()}
	comboRes, err := Compose(AsSub(testCamAPI, comboSub), AsSub(testSensAPI, comboSub))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, g.AddNode(comboName,
		NewConfiguredGraphNode(Config{Name: "combo", API: testCamAPI}, comboRes, Model{})), test.ShouldBeNil)
	g.UpdateNodePrefix(comboName, "p1.")

	prefixedCam := Name{API: testCamAPI, Name: "p1.combo", Remote: "r1"}
	prefixedSens := Name{API: testSensAPI, Name: "p1.combo", Remote: "r1"}

	// SimpleNamesWhere lists the composite once, under its prefixed name, not once per API.
	got := g.SimpleNamesWhere(func(Name, *GraphNode) bool { return true })
	test.That(t, got, test.ShouldContain, prefixedCam)
	byName := map[string]int{}
	for _, n := range got {
		byName[n.Name]++
	}
	test.That(t, byName["p1.combo"], test.ShouldEqual, 1)

	// Both APIs resolve under the prefixed simple name.
	for _, api := range []API{testCamAPI, testSensAPI} {
		_, err := g.NodeBySimpleNameAndAPI("p1.combo", api)
		test.That(t, err, test.ShouldBeNil)
	}

	// On the ResourceNames path, expanding what SimpleNamesWhere advertises (prefixed names) must
	// re-expand the one node into both APIs, still under the prefixed name.
	expanded := g.ExpandCompositeNames(got)
	test.That(t, expanded, test.ShouldContain, prefixedCam)
	test.That(t, expanded, test.ShouldContain, prefixedSens)
}
