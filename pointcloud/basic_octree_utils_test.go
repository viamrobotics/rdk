package pointcloud

import (
	"math"
	"math/rand"
	"testing"

	"github.com/golang/geo/r3"
	"github.com/pkg/errors"
	"go.viam.com/test"

	"go.viam.com/rdk/spatialmath"
)

// Test creation of empty leaf node, filled leaf node and internal node.
func TestNodeCreation(t *testing.T) {
	t.Run("Create empty leaf node", func(t *testing.T) {
		basicOct := newLeafNodeEmpty()

		test.That(t, basicOct.nodeType, test.ShouldResemble, leafNodeEmpty)
		test.That(t, basicOct.point, test.ShouldBeNil)
		test.That(t, basicOct.children, test.ShouldBeNil)
	})

	t.Run("Create filled leaf node", func(t *testing.T) {
		p := r3.Vector{X: 0, Y: 0, Z: 0}
		d := NewValueData(1.0)
		basicOct := newLeafNodeFilled(p, d)

		test.That(t, basicOct.nodeType, test.ShouldResemble, leafNodeFilled)
		test.That(t, basicOct.point.P, test.ShouldResemble, p)
		test.That(t, basicOct.point.D, test.ShouldResemble, d)
		test.That(t, basicOct.children, test.ShouldBeNil)
	})

	t.Run("Create internal node", func(t *testing.T) {
		var children []*BasicOctree
		basicOct := newInternalNode(children)

		test.That(t, basicOct.nodeType, test.ShouldResemble, internalNode)
		test.That(t, basicOct.point, test.ShouldBeNil)
		test.That(t, basicOct.children, test.ShouldResemble, children)
	})
}

// Tests that splitting a filled octree node results in seven empty leaf nodes and
// one filled one as well as the splitting of an empty octree node will result in
// eight empty children nodes.
func TestSplitIntoOctants(t *testing.T) {
	center := r3.Vector{X: 0, Y: 0, Z: 0}
	side := 1.0

	t.Run("Splitting empty octree node into octants", func(t *testing.T) {
		basicOct := newBasicOctree(center, side, defaultConfidenceThreshold)
		err := basicOct.splitIntoOctants()
		test.That(t, err, test.ShouldBeError, errors.New("error attempted to split empty leaf node"))
	})

	t.Run("Splitting filled basic octree node into octants", func(t *testing.T) {
		basicOct := newBasicOctree(center, side, defaultConfidenceThreshold)

		pointsAndData := []PointAndData{
			{P: r3.Vector{X: 0, Y: 0, Z: 0}, D: NewValueData(1)},
		}

		err := addPoints(basicOct, pointsAndData)
		test.That(t, err, test.ShouldBeNil)

		err = basicOct.splitIntoOctants()
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(basicOct.node.children), test.ShouldEqual, 8)
		test.That(t, basicOct.node.nodeType, test.ShouldResemble, internalNode)
		test.That(t, basicOct.node.point, test.ShouldBeNil)

		filledLeaves := []*BasicOctree{}
		nilChildren := 0
		internalLeaves := []*BasicOctree{}

		for _, child := range basicOct.node.children {
			if child == nil {
				nilChildren++
				continue
			}
			switch child.node.nodeType {
			case leafNodeFilled:
				filledLeaves = append(filledLeaves, child)
			case leafNodeEmpty:
				t.Error("empty octant was allocated")
			case internalNode:
				internalLeaves = append(internalLeaves, child)
			}
		}
		test.That(t, len(filledLeaves), test.ShouldEqual, 1)
		test.That(t, nilChildren, test.ShouldEqual, 7)
		test.That(t, len(internalLeaves), test.ShouldEqual, 0)
		test.That(t, filledLeaves[0].checkPointPlacement(pointsAndData[0].P), test.ShouldBeTrue)

		checkPoints(t, basicOct, pointsAndData)

		validateBasicOctree(t, basicOct, center, side)
	})

	t.Run("Splitting internal basic octree node with point into octants", func(t *testing.T) {
		basicOct := newBasicOctree(center, side, defaultConfidenceThreshold)

		pointsAndData := []PointAndData{
			{P: r3.Vector{X: 0, Y: 0, Z: 0}, D: NewValueData(1)},
			{P: r3.Vector{X: .5, Y: 0, Z: 0}, D: NewValueData(2)},
		}

		err := addPoints(basicOct, pointsAndData)
		test.That(t, err, test.ShouldBeNil)

		checkPoints(t, basicOct, pointsAndData)

		d, ok := basicOct.At(0, 1, .5)
		test.That(t, ok, test.ShouldBeFalse)
		test.That(t, d, test.ShouldBeNil)

		err = basicOct.splitIntoOctants()
		test.That(t, err, test.ShouldBeError, errors.New("error attempted to split internal node"))
	})

	t.Run("Splitting invalid basic octree node", func(t *testing.T) {
		basicOct := newBasicOctree(center, side, defaultConfidenceThreshold)
		basicOct.node = newLeafNodeFilled(r3.Vector{X: 0, Y: 0, Z: 10}, NewValueData(1.0))
		err := basicOct.splitIntoOctants()
		test.That(t, err, test.ShouldBeError, errors.New("error point is outside the bounds of this octree"))

		basicOct.node = newLeafNodeFilled(r3.Vector{X: 0, Y: 0, Z: 10}, NewValueData(1.0))
		err1 := basicOct.Set(r3.Vector{X: 0, Y: 0, Z: 0}, NewValueData(1.0))
		test.That(t, err1, test.ShouldBeError, errors.Errorf("error in splitting octree into new octants: %v", err))
	})
}

// Test the function responsible for checking if the specified point will fit in the octree given its center and side.
func TestCheckPointPlacement(t *testing.T) {
	center := r3.Vector{X: 0, Y: 0, Z: 0}
	side := 2.0

	basicOct := newBasicOctree(center, side, defaultConfidenceThreshold)

	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 0, Y: 0, Z: 0}), test.ShouldBeTrue)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: .25, Y: .25, Z: .25}), test.ShouldBeTrue)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: .5, Y: .5, Z: .5}), test.ShouldBeTrue)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 1.01, Y: 0, Z: 0}), test.ShouldBeFalse)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 1.00, Y: 1.01, Z: 0}), test.ShouldBeFalse)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 0.99, Y: 0, Z: 1.01}), test.ShouldBeFalse)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 2, Y: 0, Z: 0}), test.ShouldBeFalse)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: -1000, Y: 0, Z: 0}), test.ShouldBeFalse)

	center = r3.Vector{X: 1000, Y: -1000, Z: 10}
	side = 24.0

	basicOct = newBasicOctree(center, side, defaultConfidenceThreshold)

	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 1000, Y: -1000, Z: 5}), test.ShouldBeTrue)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: 1000, Y: -994, Z: .5}), test.ShouldBeTrue)
	test.That(t, basicOct.checkPointPlacement(r3.Vector{X: -1000, Y: 0, Z: 0}), test.ShouldBeFalse)

	validateBasicOctree(t, basicOct, center, side)
}

// Helper function that recursively checks a basic octree's structure and metadata.
func validateBasicOctree(t *testing.T, bOct *BasicOctree, center r3.Vector, sideLength float64) (int, int) {
	t.Helper()

	test.That(t, sideLength, test.ShouldEqual, bOct.sideLength)
	test.That(t, center, test.ShouldResemble, bOct.center)

	validateMetadata(t, bOct)

	var size int
	maxVal := math.MinInt
	switch bOct.node.nodeType {
	case internalNode:
		test.That(t, len(bOct.node.children), test.ShouldEqual, 8)
		test.That(t, bOct.node.point, test.ShouldBeNil)

		for c, child := range bOct.node.children {
			if child == nil {
				maxVal = max(maxVal, defaultConfidenceThreshold)
				continue
			}
			test.That(t, child.node.nodeType, test.ShouldNotEqual, leafNodeEmpty)

			var i, j, k float64
			if c%8 < 4 {
				i = -1
			} else {
				i = 1
			}
			if c%4 < 2 {
				j = -1
			} else {
				j = 1
			}
			if c%2 < 1 {
				k = -1
			} else {
				k = 1
			}

			childSize, childMaxProb := validateBasicOctree(t, child, r3.Vector{
				X: center.X + i*sideLength/4.,
				Y: center.Y + j*sideLength/4.,
				Z: center.Z + k*sideLength/4.,
			}, sideLength/2.)
			size += childSize
			maxVal = int(math.Max(float64(maxVal), float64(childMaxProb)))
		}
		test.That(t, size, test.ShouldEqual, bOct.size)
		test.That(t, bOct.node.maxVal, test.ShouldEqual, maxVal)
		test.That(t, bOct.node.maxVal, test.ShouldEqual, bOct.MaxVal())
	case leafNodeFilled:
		test.That(t, len(bOct.node.children), test.ShouldEqual, 0)
		test.That(t, bOct.node.point, test.ShouldNotBeNil)
		test.That(t, bOct.checkPointPlacement(bOct.node.point.P), test.ShouldBeTrue)
		test.That(t, bOct.size, test.ShouldEqual, 1)
		size = bOct.size
		maxVal = bOct.node.maxVal
	case leafNodeEmpty:
		test.That(t, len(bOct.node.children), test.ShouldEqual, 0)
		test.That(t, bOct.node.point, test.ShouldBeNil)
		test.That(t, bOct.size, test.ShouldEqual, 0)
		size = bOct.size
		maxVal = defaultConfidenceThreshold
	}
	return size, maxVal
}

// Helper function for checking basic octree metadata.
func validateMetadata(t *testing.T, bOct *BasicOctree) {
	t.Helper()

	metadata := NewMetaData()
	bOct.Iterate(0, 0, func(p r3.Vector, d Data) bool {
		metadata.Merge(p, d)
		return true
	})

	test.That(t, bOct.meta.HasColor, test.ShouldEqual, metadata.HasColor)
	test.That(t, bOct.meta.HasValue, test.ShouldEqual, metadata.HasValue)
	test.That(t, bOct.meta.MaxX, test.ShouldEqual, metadata.MaxX)
	test.That(t, bOct.meta.MinX, test.ShouldEqual, metadata.MinX)
	test.That(t, bOct.meta.MaxY, test.ShouldEqual, metadata.MaxY)
	test.That(t, bOct.meta.MinY, test.ShouldEqual, metadata.MinY)
	test.That(t, bOct.meta.MaxZ, test.ShouldEqual, metadata.MaxZ)
	test.That(t, bOct.meta.MinZ, test.ShouldEqual, metadata.MinZ)

	// tolerance value to handle uncertainties in float point calculations
	tolerance := 0.0001
	test.That(t, bOct.meta.TotalX(), test.ShouldBeBetween, metadata.TotalX()-tolerance, metadata.TotalX()+tolerance)
	test.That(t, bOct.meta.TotalY(), test.ShouldBeBetween, metadata.TotalY()-tolerance, metadata.TotalY()+tolerance)
	test.That(t, bOct.meta.TotalZ(), test.ShouldBeBetween, metadata.TotalZ()-tolerance, metadata.TotalZ()+tolerance)
}

// Helper function to create lopsided octree for testing of recursion depth limit.
func createLopsidedOctree(oct *BasicOctree, i, max int) *BasicOctree { //nolint: revive
	if i >= max {
		return oct
	}

	children := []*BasicOctree{}
	newSideLength := oct.sideLength / 2
	for _, i := range []float64{-1.0, 1.0} {
		for _, j := range []float64{-1.0, 1.0} {
			for _, k := range []float64{-1.0, 1.0} {
				centerOffset := r3.Vector{
					X: i * newSideLength / 2.,
					Y: j * newSideLength / 2.,
					Z: k * newSideLength / 2.,
				}
				newCenter := oct.center.Add(centerOffset)

				// Create a new basic octree child
				child := &BasicOctree{
					center:              newCenter,
					sideLength:          newSideLength,
					size:                0,
					node:                newLeafNodeEmpty(),
					meta:                NewMetaData(),
					confidenceThreshold: oct.confidenceThreshold,
				}
				children = append(children, child)
			}
		}
	}
	oct.node = newInternalNode(children)
	oct.node.children[0] = createLopsidedOctree(oct.node.children[0], i+1, max)
	return oct
}

// Test the functionalities involved with converting a pointcloud into a basic octree.
func TestBasicOctreeCollision(t *testing.T) {
	startPC, err := makeFullPointCloudFromArtifact(t, "pointcloud/collision_pointcloud_0.pcd", BasicType)
	test.That(t, err, test.ShouldBeNil)

	meta := startPC.MetaData()
	center := meta.Center()
	maxSideLength := meta.MaxSideLength()

	basicOct := newBasicOctree(center, maxSideLength, defaultConfidenceThreshold)

	startPC.Iterate(0, 0, func(p r3.Vector, d Data) bool {
		// Blue channel is used to determine probability in pcds produced by cartographer
		_, _, blueProb := d.RGB255()
		d.SetValue(int(blueProb))
		if err = basicOct.Set(p, d); err != nil {
			return false
		}
		return true
	})

	test.That(t, startPC.Size(), test.ShouldEqual, basicOct.Size())

	t.Run("no collision with box far from octree points", func(t *testing.T) {
		// create a non-colliding obstacle far away from any octree point
		far, err := spatialmath.NewBox(spatialmath.NewZeroPose(), r3.Vector{1, 2, 3}, "far")
		test.That(t, err, test.ShouldBeNil)
		collides, _, err := basicOct.CollidesWith(far, 1.)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, collides, test.ShouldBeFalse)
	})

	t.Run("no collision with box near octree points", func(t *testing.T) {
		// create a non-colliding obstacle near an octree point
		near, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{-2443, 0, 3855}), r3.Vector{1, 2, 3}, "near")
		test.That(t, err, test.ShouldBeNil)
		collides, _, err := basicOct.CollidesWith(near, 1.)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, collides, test.ShouldBeFalse)
	})

	t.Run("collision with box near octree points when a large buffer is used", func(t *testing.T) {
		// create a non-colliding obstacle near an octree point
		near, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{-2443, 0, 3855}), r3.Vector{1, 2, 3}, "near")
		test.That(t, err, test.ShouldBeNil)
		collides, _, err := basicOct.CollidesWith(near, 10.0)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, collides, test.ShouldBeTrue)
	})

	t.Run("collision with box overlapping octree points", func(t *testing.T) {
		// create a colliding obstacle overlapping an octree point
		hit, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{-2443, 0, 3855}), r3.Vector{12, 2, 30}, "hit")
		test.That(t, err, test.ShouldBeNil)
		collides, _, err := basicOct.CollidesWith(hit, 1.)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, collides, test.ShouldBeTrue)
	})

	t.Run("no collision with box overlapping low-probability octree points", func(t *testing.T) {
		// add a new point to the tree and make sure nothing else can interact with it
		threshold := 1e-8
		lowProbPt := r3.Vector{-1000, -1000, -1000}
		data := NewValueData(0)
		err := basicOct.Set(lowProbPt, data)
		test.That(t, err, test.ShouldBeNil)

		// create a colliding obstacle overlapping an octree point that has sub-threshold probability
		lowprob, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(lowProbPt), r3.Vector{threshold, threshold, threshold}, "")
		test.That(t, err, test.ShouldBeNil)
		collides, _, err := basicOct.CollidesWith(lowprob, threshold)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, collides, test.ShouldBeFalse)
	})
}

func fillNilOctants(octree *BasicOctree) {
	for i, child := range octree.node.children {
		if child == nil {
			octree.node.children[i] = octree.newOctant(i)
			continue
		}
		fillNilOctants(child)
	}
}

func TestNilOctantsMatchEmptyLeaves(t *testing.T) {
	for _, threshold := range []int{0, defaultConfidenceThreshold} {
		rng := rand.New(rand.NewSource(1))
		sparse := newBasicOctree(r3.Vector{}, 200, threshold)
		dense := newBasicOctree(r3.Vector{}, 200, threshold)
		for range 500 {
			x, y := rng.Float64()*200-100, rng.Float64()*200-100
			p, d := r3.Vector{X: x, Y: y, Z: 30 * math.Sin(x/40)}, NewValueData(rng.Intn(101))
			test.That(t, sparse.Set(p, d), test.ShouldBeNil)
			test.That(t, dense.Set(p, d), test.ShouldBeNil)
		}
		fillNilOctants(dense)
		validateBasicOctree(t, sparse, r3.Vector{}, 200)

		decoded, err := NewPointCloudFromProto(sparse.ToProtobuf().GetPointcloud(), "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, decoded.Size(), test.ShouldEqual, sparse.Size())

		for _, batch := range []int{0, 3, 6} {
			var sparsePts, densePts []r3.Vector
			sparse.Iterate(7, batch, func(p r3.Vector, _ Data) bool { sparsePts = append(sparsePts, p); return true })
			dense.Iterate(7, batch, func(p r3.Vector, _ Data) bool { densePts = append(densePts, p); return true })
			test.That(t, sparsePts, test.ShouldResemble, densePts)
		}

		hits := 0
		for range 200 {
			center := r3.Vector{X: rng.Float64()*240 - 120, Y: rng.Float64()*240 - 120, Z: rng.Float64()*120 - 60}
			_, sparseFound := sparse.At(center.X, center.Y, center.Z)
			_, denseFound := dense.At(center.X, center.Y, center.Z)
			test.That(t, sparseFound, test.ShouldEqual, denseFound)

			sphere, err := spatialmath.NewSphere(spatialmath.NewPoseFromPoint(center), 10, "")
			test.That(t, err, test.ShouldBeNil)
			sparseHit, sparseDist, err := sparse.CollidesWith(sphere, 1)
			test.That(t, err, test.ShouldBeNil)
			denseHit, denseDist, err := dense.CollidesWith(sphere, 1)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, sparseHit, test.ShouldEqual, denseHit)
			test.That(t, sparseDist, test.ShouldEqual, denseDist)
			geoms := []spatialmath.Geometry{sphere}
			test.That(t, sparse.PointsCollidingWith(geoms, 1), test.ShouldResemble, dense.PointsCollidingWith(geoms, 1))
			if sparseHit {
				hits++
			}
		}
		test.That(t, hits, test.ShouldBeBetween, 0, 200)
	}
}
