package models3d

import (
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/components/gripper/kinematics"
	"go.viam.com/rdk/referenceframe"
)

// glbBounds reads the position bounds a GLB declares, in millimeters.
func glbBounds(t *testing.T, glb []byte) (r3.Vector, r3.Vector) {
	t.Helper()
	test.That(t, string(glb[:4]), test.ShouldEqual, "glTF")
	jsonLen := binary.LittleEndian.Uint32(glb[12:16])
	var doc struct {
		Meshes []struct {
			Primitives []struct {
				Attributes struct {
					Position int `json:"POSITION"`
				} `json:"attributes"`
			} `json:"primitives"`
		} `json:"meshes"`
		Accessors []struct {
			Min []float64 `json:"min"`
			Max []float64 `json:"max"`
		} `json:"accessors"`
	}
	test.That(t, json.Unmarshal(glb[20:20+jsonLen], &doc), test.ShouldBeNil)
	test.That(t, doc.Meshes, test.ShouldHaveLength, 1)
	pos := doc.Accessors[doc.Meshes[0].Primitives[0].Attributes.Position]
	return r3.Vector{X: pos.Min[0], Y: pos.Min[1], Z: pos.Min[2]}.Mul(1000),
		r3.Vector{X: pos.Max[0], Y: pos.Max[1], Z: pos.Max[2]}.Mul(1000)
}

func TestAttachVisuals(t *testing.T) {
	for _, gripperModel := range kinematics.Models() {
		t.Run(gripperModel, func(t *testing.T) {
			m, err := kinematics.ModelFromName(gripperModel, "g")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, AttachVisuals(m, gripperModel), test.ShouldBeNil)
			meshes := referenceframe.VisualMeshes(m)
			want, err := Visuals(gripperModel)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, len(meshes), test.ShouldEqual, len(want))
			for link, glb := range want {
				test.That(t, meshes[link].GetMesh(), test.ShouldResemble, glb)
				test.That(t, meshes[link].GetContentType(), test.ShouldEqual, ContentType)
				test.That(t, meshes[link].GetOriginalFileSourcePathDiagnostic(), test.ShouldEqual, gripperModel+"/"+link+".glb")
			}

			// The viewer draws a link's model at the center of its geometry, so every link with a
			// geometry has a model, and each model is authored about that center to the box's size.
			gifs, err := m.Geometries(make([]referenceframe.Input, len(m.DoF())))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, gifs.Geometries(), test.ShouldHaveLength, len(want))
			for _, g := range gifs.Geometries() {
				link := g.Label()[len("g:"):]
				glb, ok := want[link]
				test.That(t, ok, test.ShouldBeTrue)
				lo, hi := glbBounds(t, glb)
				test.That(t, lo.Add(hi).Mul(0.5).Norm(), test.ShouldBeLessThan, 0.01)
				dims := g.ToProtobuf().GetBox().GetDimsMm()
				test.That(t, dims, test.ShouldNotBeNil)
				size := hi.Sub(lo)
				test.That(t, size.Sub(r3.Vector{X: dims.GetX(), Y: dims.GetY(), Z: dims.GetZ()}).Norm(), test.ShouldBeLessThan, 0.05)
			}
		})
	}

	t.Run("a gripper model with no visuals is left alone", func(t *testing.T) {
		visuals, err := Visuals("not_a_gripper")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, visuals, test.ShouldBeNil)
		m, err := kinematics.ModelFromName(kinematics.Lite6Gripper, "g")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, AttachVisuals(m, "not_a_gripper"), test.ShouldBeNil)
		test.That(t, referenceframe.VisualMeshes(m), test.ShouldBeEmpty)
	})

	t.Run("a link the model does not have is an error", func(t *testing.T) {
		m, err := kinematics.ModelFromName(kinematics.Lite6Gripper, "g")
		test.That(t, err, test.ShouldBeNil)
		err = AttachVisuals(m, kinematics.Robotiq2F85)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `gripper model "robotiq_2f85"`)
	})
}
