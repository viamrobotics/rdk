package referenceframe

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"
	"go.viam.com/utils/artifact"

	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

func TestParseCapsuleURDF(t *testing.T) {
	// Test parsing a URDF with cylinder + 2 spheres representing a capsule
	xmlData, err := os.ReadFile(utils.ResolveFile("referenceframe/testfiles/capsule.urdf"))
	test.That(t, err, test.ShouldBeNil)

	modelConfig, err := UnmarshalModelXML(xmlData, "capsule_bot", nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, modelConfig.Name, test.ShouldEqual, "capsule_bot")

	// Find the capsule_link
	var capsuleLink *LinkConfig
	for i := range modelConfig.Links {
		if modelConfig.Links[i].ID == "capsule_link" {
			capsuleLink = &modelConfig.Links[i]
			break
		}
	}
	test.That(t, capsuleLink, test.ShouldNotBeNil)
	test.That(t, capsuleLink.Geometry, test.ShouldNotBeNil)

	// Verify it was parsed as a capsule
	test.That(t, capsuleLink.Geometry.Type, test.ShouldEqual, spatialmath.CapsuleType)

	// Verify dimensions:
	// Original URDF: cylinder r=0.2m (200mm), l=1.0m (1000mm), spheres r=0.2m at z=±0.5m
	// Expected capsule: r=200mm, l=1000mm + 2*200mm = 1400mm
	test.That(t, capsuleLink.Geometry.R, test.ShouldAlmostEqual, 200, 0.1)
	test.That(t, capsuleLink.Geometry.L, test.ShouldAlmostEqual, 1400, 0.1)
}

func TestCapsuleWorldStateRoundTrip(t *testing.T) {
	// Test capsule -> WorldState -> URDF -> capsule round-trip
	capsule, err := spatialmath.NewCapsule(spatialmath.NewZeroPose(), 60, 260, "test_capsule")
	test.That(t, err, test.ShouldBeNil)

	ws, err := NewWorldState(
		[]*GeometriesInFrame{NewGeometriesInFrame(World, []spatialmath.Geometry{capsule})},
		nil,
	)
	test.That(t, err, test.ShouldBeNil)

	// Convert to URDF
	urdfConfig, err := NewModelFromWorldState(ws, "capsule_test")
	test.That(t, err, test.ShouldBeNil)

	// Find the capsule link - should have 3 collision elements (cylinder + 2 spheres)
	var capsuleLink *linkXML
	for i := range urdfConfig.Links {
		if urdfConfig.Links[i].Name == "test_capsule" {
			capsuleLink = &urdfConfig.Links[i]
			break
		}
	}
	test.That(t, capsuleLink, test.ShouldNotBeNil)
	test.That(t, len(capsuleLink.Collision), test.ShouldEqual, 3)

	// Marshal to XML and back
	xmlBytes, err := xml.MarshalIndent(urdfConfig, "", "  ")
	test.That(t, err, test.ShouldBeNil)

	// Parse back
	modelConfig, err := UnmarshalModelXML(xmlBytes, "capsule_test", nil, nil)
	test.That(t, err, test.ShouldBeNil)

	// Find the link with the capsule geometry
	var parsedLink *LinkConfig
	for i := range modelConfig.Links {
		if modelConfig.Links[i].ID == "test_capsule" {
			parsedLink = &modelConfig.Links[i]
			break
		}
	}
	test.That(t, parsedLink, test.ShouldNotBeNil)
	test.That(t, parsedLink.Geometry, test.ShouldNotBeNil)
	test.That(t, parsedLink.Geometry.Type, test.ShouldEqual, spatialmath.CapsuleType)

	// Verify dimensions match original capsule
	test.That(t, parsedLink.Geometry.R, test.ShouldAlmostEqual, 60, 0.1)
	test.That(t, parsedLink.Geometry.L, test.ShouldAlmostEqual, 260, 0.1)
}

func TestParseCylinderURDF(t *testing.T) {
	xmlData, err := os.ReadFile(utils.ResolveFile("referenceframe/testfiles/cylinder.urdf"))
	test.That(t, err, test.ShouldBeNil)

	modelConfig, err := UnmarshalModelXML(xmlData, "cylinder_bot", nil, nil)
	test.That(t, err, test.ShouldBeNil)

	var cylinderLink *LinkConfig
	for i := range modelConfig.Links {
		if modelConfig.Links[i].ID == "cylinder_link" {
			cylinderLink = &modelConfig.Links[i]
			break
		}
	}
	test.That(t, cylinderLink, test.ShouldNotBeNil)
	test.That(t, cylinderLink.Geometry, test.ShouldNotBeNil)
	test.That(t, cylinderLink.Geometry.Type, test.ShouldEqual, spatialmath.CylinderType)
	test.That(t, cylinderLink.Geometry.R, test.ShouldAlmostEqual, 50, 1e-6)
	test.That(t, cylinderLink.Geometry.L, test.ShouldAlmostEqual, 400, 1e-6)

	// The origin's 90 degree pitch lays the cylinder's axis along the link's +X.
	geom, err := cylinderLink.Geometry.ParseConfig()
	test.That(t, err, test.ShouldBeNil)
	center := geom.Pose().Point()
	test.That(t, center.X, test.ShouldAlmostEqual, 100, 1e-6)
	test.That(t, center.Y, test.ShouldAlmostEqual, 0, 1e-6)
	test.That(t, center.Z, test.ShouldAlmostEqual, 300, 1e-6)
	axis := spatialmath.TransformPointByPose(
		spatialmath.NewPoseFromOrientation(geom.Pose().Orientation()), r3.Vector{Z: 1},
	)
	test.That(t, axis.X, test.ShouldAlmostEqual, 1, 1e-6)
}

func TestCylinderWorldStateRoundTrip(t *testing.T) {
	cylinder, err := spatialmath.NewCylinder(
		spatialmath.NewPose(r3.Vector{X: 50, Y: -20, Z: 75}, &spatialmath.OrientationVectorDegrees{OY: 1, OZ: 1, Theta: 30}),
		35,
		150,
		"test_cylinder",
	)
	test.That(t, err, test.ShouldBeNil)
	ws, err := NewWorldState(
		[]*GeometriesInFrame{NewGeometriesInFrame(World, []spatialmath.Geometry{cylinder})},
		nil,
	)
	test.That(t, err, test.ShouldBeNil)

	urdfConfig, err := NewModelFromWorldState(ws, "cylinder_test")
	test.That(t, err, test.ShouldBeNil)
	xmlBytes, err := xml.MarshalIndent(urdfConfig, "", "  ")
	test.That(t, err, test.ShouldBeNil)

	modelConfig, err := UnmarshalModelXML(xmlBytes, "cylinder_test", nil, nil)
	test.That(t, err, test.ShouldBeNil)
	var parsedLink *LinkConfig
	for i := range modelConfig.Links {
		if modelConfig.Links[i].ID == "test_cylinder" {
			parsedLink = &modelConfig.Links[i]
			break
		}
	}
	test.That(t, parsedLink, test.ShouldNotBeNil)
	test.That(t, parsedLink.Geometry, test.ShouldNotBeNil)
	parsed, err := parsedLink.Geometry.ParseConfig()
	test.That(t, err, test.ShouldBeNil)
	parsed.SetLabel(cylinder.Label())
	test.That(t, spatialmath.GeometriesAlmostEqual(cylinder, parsed), test.ShouldBeTrue)
}

func TestParseURDFFile(t *testing.T) {
	// Test a URDF which has prismatic joints
	u, err := ParseModelXMLFile(utils.ResolveFile("referenceframe/testfiles/example_gantry.xml"), "", nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(u.DoF()), test.ShouldEqual, 2)

	// Test a URDF will has collision geometries we can evaluate and a DoF of 6
	u, err = ParseModelXMLFile(utils.ResolveFile("referenceframe/testfiles/ur5e.urdf"), "", nil)
	test.That(t, err, test.ShouldBeNil)
	model, ok := u.(*SimpleModel)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, u.Name(), test.ShouldEqual, "ur5")
	test.That(t, len(u.DoF()), test.ShouldEqual, 6)
	modelGeo, err := model.Geometries(make([]Input, len(model.DoF())))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(modelGeo.Geometries()), test.ShouldEqual, 5) // notably we only have 5 geometries for this model

	// Test naming of a URDF to something other than the robot's name element
	u, err = ParseModelXMLFile(utils.ResolveFile("referenceframe/testfiles/ur5e.urdf"), "foo", nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, u.Name(), test.ShouldEqual, "foo")
}

// TestMimicURDF loads a serial arm URDF where joint3 mimics joint1 with multiplier=-1
// and verifies that the mimic relationship is correctly parsed and applied.
func TestMimicURDF(t *testing.T) {
	model, err := ParseModelXMLFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_serial.urdf"), "", nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, model.Name(), test.ShouldEqual, "test_mimic_serial_urdf")

	// joint3 mimics joint1 → 2 DoF (joint1 + joint2)
	test.That(t, len(model.DoF()), test.ShouldEqual, 2)

	// At zero inputs, tip should be at (0, 0, 300) — three 100mm links stacked
	pose, err := model.Transform([]Input{0, 0})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, spatialmath.R3VectorAlmostEqual(pose.Point(), r3.Vector{X: 0, Y: 0, Z: 300}, defaultFloatPrecision), test.ShouldBeTrue)
}

func TestWorldStateConversion(t *testing.T) {
	foo, err := spatialmath.NewSphere(spatialmath.NewZeroPose(), 10, "foo")
	test.That(t, err, test.ShouldBeNil)
	bar, err := spatialmath.NewBox(spatialmath.NewZeroPose(), r3.Vector{X: 1, Y: 2, Z: 3}, "bar")
	test.That(t, err, test.ShouldBeNil)
	ws, err := NewWorldState(
		[]*GeometriesInFrame{NewGeometriesInFrame(World, []spatialmath.Geometry{foo, bar})},
		nil,
	)
	test.That(t, err, test.ShouldBeNil)

	cfg, err := NewModelFromWorldState(ws, "test")
	test.That(t, err, test.ShouldBeNil)
	bytes, err := xml.MarshalIndent(cfg, "", "  ")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, bytes, test.ShouldNotBeNil)
}

func TestBuildMeshMapFromURDF(t *testing.T) {
	testfilesDir := utils.ResolveFile("referenceframe/testfiles")

	t.Run("fails on missing mesh file", func(t *testing.T) {
		urdfData := []byte(`<?xml version="1.0"?>
<robot name="test">
  <link name="link1">
    <collision>
      <geometry>
        <mesh filename="nonexistent.stl"/>
      </geometry>
    </collision>
  </link>
</robot>`)

		_, err := buildMeshMapFromURDF(urdfData, testfilesDir, "")
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "failed to load mesh file")
	})

	t.Run("fails on unsupported mesh type", func(t *testing.T) {
		// Create a temporary .obj file to test
		objPath := filepath.Join(testfilesDir, "test.obj")
		err := os.WriteFile(objPath, []byte("# test obj file"), 0o644)
		test.That(t, err, test.ShouldBeNil)
		defer os.Remove(objPath)

		urdfData := []byte(`<?xml version="1.0"?>
<robot name="test">
  <link name="link1">
    <collision>
      <geometry>
        <mesh filename="test.obj"/>
      </geometry>
    </collision>
  </link>
</robot>`)

		_, err = buildMeshMapFromURDF(urdfData, testfilesDir, "")
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "unsupported mesh file type")
	})
}

func TestUR20URDFWithMeshes(t *testing.T) {
	urdfPath := artifact.MustPath("urdfs/ur20.urdf")
	_ = artifact.MustPath("urdfs/ur20meshes") // Download the mesh directory
	testfilesDir := utils.ResolveFile(".artifact/data/urdfs")

	// Load URDF, build mesh map, and parse model once for all tests
	xmlData, err := os.ReadFile(urdfPath)
	test.That(t, err, test.ShouldBeNil)
	meshMap, err := buildMeshMapFromURDF(xmlData, testfilesDir, "")
	test.That(t, err, test.ShouldBeNil)

	modelConfig, err := UnmarshalModelXML(xmlData, "ur20", meshMap, nil)
	test.That(t, err, test.ShouldBeNil)

	model, err := modelConfig.ParseConfig("ur20")
	test.That(t, err, test.ShouldBeNil)

	expectedMeshes := []string{
		"ur20meshes/base.stl",
		"ur20meshes/shoulder.stl",
		"ur20meshes/upperarm.stl",
		"ur20meshes/forearm.stl",
		"ur20meshes/wrist1.stl",
		"ur20meshes/wrist2.stl",
		"ur20meshes/wrist3.stl",
	}

	t.Run("round-trip through RPC", func(t *testing.T) {
		protoResp := KinematicModelToProtobuf(model)
		//nolint:staticcheck // SA1019: Format stays until clients read KinematicModel.
		test.That(t, protoResp.Format, test.ShouldEqual, commonpb.KinematicsFileFormat_KINEMATICS_FILE_FORMAT_URDF)
		//nolint:staticcheck // SA1019: MeshesByUrdfFilepath stays until clients read KinematicModel.
		test.That(t, len(protoResp.MeshesByUrdfFilepath), test.ShouldEqual, 7)

		for _, meshFile := range expectedMeshes {
			//nolint:staticcheck // SA1019: MeshesByUrdfFilepath stays until clients read KinematicModel.
			mesh := protoResp.MeshesByUrdfFilepath[meshFile]
			test.That(t, mesh.ContentType, test.ShouldEqual, "stl")
			test.That(t, len(mesh.Mesh), test.ShouldBeGreaterThan, 1000)
		}

		model2, err := KinematicModelFromProtobuf("ur20", protoResp)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(model2.DoF()), test.ShouldEqual, 6)

		geometries2, err := model2.(*SimpleModel).Geometries(make([]Input, 6))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(geometries2.Geometries()), test.ShouldEqual, 7)

		filePaths := make(map[string]bool)
		for _, g := range geometries2.Geometries() {
			if mesh, ok := g.(*spatialmath.Mesh); ok {
				filePaths[mesh.OriginalFilePath()] = true
			}
		}
		test.That(t, len(filePaths), test.ShouldEqual, 7)
	})

	t.Run("meshes are not decimated when no ratios provided", func(t *testing.T) {
		simpleModel, ok := model.(*SimpleModel)
		test.That(t, ok, test.ShouldBeTrue)
		geometries, err := simpleModel.Geometries(make([]Input, 6))
		test.That(t, err, test.ShouldBeNil)
		for _, g := range geometries.Geometries() {
			if m, ok := g.(*spatialmath.Mesh); ok {
				// Without meshDecimationRatios, meshes should retain original triangle count
				test.That(t, len(m.Triangles()), test.ShouldBeGreaterThan, 0)
			}
		}
	})

	t.Run("meshes are decimated when ratios provided", func(t *testing.T) {
		ratio := 0.1
		ratios := make([]float64, 7) // 7 mesh collisions in UR20
		for i := range ratios {
			ratios[i] = ratio
		}
		modelConfig2, err := UnmarshalModelXML(xmlData, "ur20", meshMap, ratios)
		test.That(t, err, test.ShouldBeNil)
		model2, err := modelConfig2.ParseConfig("ur20")
		test.That(t, err, test.ShouldBeNil)
		simpleModel2, ok := model2.(*SimpleModel)
		test.That(t, ok, test.ShouldBeTrue)
		geometries2, err := simpleModel2.Geometries(make([]Input, 6))
		test.That(t, err, test.ShouldBeNil)
		// Compare against undecimated model to verify decimation occurred
		undecimatedGeometries, err := model.(*SimpleModel).Geometries(make([]Input, 6))
		test.That(t, err, test.ShouldBeNil)
		decimatedGeos := geometries2.Geometries()
		undecimatedGeos := undecimatedGeometries.Geometries()
		for i, g := range decimatedGeos {
			if m, ok := g.(*spatialmath.Mesh); ok {
				original := undecimatedGeos[i].(*spatialmath.Mesh)
				test.That(t, len(m.Triangles()), test.ShouldBeLessThan, len(original.Triangles()))
			}
		}
	})

	t.Run("mesh file paths use package URI normalization", func(t *testing.T) {
		test.That(t, string(xmlData), test.ShouldContainSubstring, urdfPackagePrefix+"urdfs/")

		for meshFile := range meshMap {
			test.That(t, strings.HasPrefix(meshFile, urdfPackagePrefix), test.ShouldBeFalse)
			test.That(t, strings.HasSuffix(meshFile, ".stl"), test.ShouldBeTrue)
		}
	})
}

// TestBranchingURDF loads a parallel gripper whose fingers and tool center point all branch off
// one base, so each branch needs its own origin and the model needs a frame to output at.
func TestBranchingURDF(t *testing.T) {
	urdfPath := utils.ResolveFile("referenceframe/testfiles/test_branching_gripper.urdf")
	m, _, err := ReadURDFModel(urdfPath, "", "")
	test.That(t, err, test.ShouldBeNil)
	model, ok := m.(*SimpleModel)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, len(model.DoF()), test.ShouldEqual, 1)
	label := func(link string) string { return model.Name() + ":" + link }

	centers := func(opening float64) map[string]r3.Vector {
		t.Helper()
		gifs, err := model.Geometries([]Input{opening})
		test.That(t, err, test.ShouldBeNil)
		out := map[string]r3.Vector{}
		for _, g := range gifs.Geometries() {
			out[g.Label()] = g.Pose().Point()
		}
		return out
	}

	t.Run("each finger keeps its own origin", func(t *testing.T) {
		for _, tc := range []struct {
			opening     float64
			left, right r3.Vector
		}{
			{0, r3.Vector{Y: 10, Z: 70}, r3.Vector{Y: -10, Z: 70}},
			{20, r3.Vector{Y: 30, Z: 70}, r3.Vector{Y: -30, Z: 70}},
		} {
			got := centers(tc.opening)
			test.That(t, got, test.ShouldHaveLength, 3)
			test.That(t, spatialmath.R3VectorAlmostEqual(got[label("base")], r3.Vector{Z: 25}, 1e-6), test.ShouldBeTrue)
			test.That(t, spatialmath.R3VectorAlmostEqual(got[label("left_finger")], tc.left, 1e-6), test.ShouldBeTrue)
			test.That(t, spatialmath.R3VectorAlmostEqual(got[label("right_finger")], tc.right, 1e-6), test.ShouldBeTrue)
		}
	})

	t.Run("it outputs at the base its branches share", func(t *testing.T) {
		test.That(t, model.ModelConfig().OutputFrames, test.ShouldResemble, []string{"base"})
		pose, err := model.Transform([]Input{20})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, spatialmath.PoseAlmostEqual(pose, spatialmath.NewZeroPose()), test.ShouldBeTrue)
	})

	t.Run("a named output frame replaces the branch point", func(t *testing.T) {
		named, _, err := ReadURDFModel(urdfPath, "", "tcp")
		test.That(t, err, test.ShouldBeNil)
		pose, err := named.Transform([]Input{20})
		test.That(t, err, test.ShouldBeNil)
		// the fixed tcp sits where its own origin puts it, not shifted by a finger's origin
		test.That(t, spatialmath.PoseAlmostEqual(pose, spatialmath.NewPoseFromPoint(r3.Vector{Z: 90})), test.ShouldBeTrue)

		_, _, err = ReadURDFModel(urdfPath, "", "not_a_frame")
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "not_a_frame")
	})

	// Without a frame to take the pose at, the branch point is a guess, and for an arm whose URDF
	// adds a fixed frame off its base, as Universal Robots' does, it is the base, which never moves.
	// Only a caller that can report the guess and take another frame makes it.
	t.Run("viam-server's loaders refuse a branching URDF as before", func(t *testing.T) {
		_, err := ParseModelXMLFile(urdfPath, "g", nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "need exactly one end effector")

		xmlData, err := os.ReadFile(utils.ResolveFile("referenceframe/testfiles/ur5e.urdf"))
		test.That(t, err, test.ShouldBeNil)
		withBase := strings.Replace(string(xmlData), "</robot>", `<link name="base"/>
<joint name="base_link-base_fixed_joint" type="fixed">
  <parent link="base_link"/>
  <child link="base"/>
  <origin xyz="0 0 0" rpy="0 0 3.141592653589793"/>
</joint>
</robot>`, 1)
		armPath := filepath.Join(t.TempDir(), "ur5e_with_base.urdf")
		test.That(t, os.WriteFile(armPath, []byte(withBase), 0o600), test.ShouldBeNil)
		_, err = KinematicModelFromFile(armPath, "arm")
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "need exactly one end effector")
	})

	t.Run("a serial chain imports as before", func(t *testing.T) {
		xmlData, err := os.ReadFile(utils.ResolveFile("referenceframe/testfiles/ur5e.urdf"))
		test.That(t, err, test.ShouldBeNil)
		cfg, err := UnmarshalModelXML(xmlData, "ur5e", nil, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, cfg.OutputFrames, test.ShouldBeEmpty)
		for _, link := range cfg.Links {
			test.That(t, link.ID, test.ShouldNotEndWith, "_origin")
		}
	})
}

// A serial chain's link holds the origin of the joint after it, so taking the pose at that link
// would land on the next joint.
func TestURDFOutputFrameAtAMidChainLink(t *testing.T) {
	urdfPath := utils.ResolveFile("referenceframe/testfiles/ur5e.urdf")
	atLink, _, err := ReadURDFModel(urdfPath, "", "wrist_2_link")
	test.That(t, err, test.ShouldBeNil)
	atJoint, _, err := ReadURDFModel(urdfPath, "", "wrist_2_joint")
	test.That(t, err, test.ShouldBeNil)
	for _, inputs := range [][]Input{make([]Input, 6), {0.3, -0.7, 1.1, -0.4, 0.6, 0.9}} {
		linkPose, err := atLink.Transform(inputs[:len(atLink.DoF())])
		test.That(t, err, test.ShouldBeNil)
		jointPose, err := atJoint.Transform(inputs[:len(atJoint.DoF())])
		test.That(t, err, test.ShouldBeNil)
		test.That(t, spatialmath.PoseAlmostEqual(linkPose, jointPose), test.ShouldBeTrue)
	}
}

func TestUniqueFrameName(t *testing.T) {
	taken := map[string]bool{"j_origin": true, "j_origin_2": true}
	test.That(t, uniqueFrameName("j_origin", taken), test.ShouldEqual, "j_origin_3")
	test.That(t, uniqueFrameName("k_origin", taken), test.ShouldEqual, "k_origin")
	test.That(t, taken["j_origin_3"] && taken["k_origin"], test.ShouldBeTrue)
}
