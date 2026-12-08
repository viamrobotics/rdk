// Package models3d holds the embedded visual meshes of the gripper models the simulated gripper can
// stand in for, and attaches them to a model as visual geometries keyed by link.
//
// Each GLB is one link's visual mesh from the gripper's upstream ROS description (see the LICENSE
// beside it), converted to meters and authored in the frame of that link's box geometry in the
// kinematics file: the viewer draws a link's model at its geometry's center, so the two have to
// agree. Each finger is its own link, so the meshes follow the gripper as it opens and closes.
package models3d

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

//go:embed lite6_gripper/*.glb robotiq_2f85/*.glb
var meshes embed.FS

// ContentType is the spelling the viewer reads a GLB by, the same one the arm meshes use.
const ContentType = "model/gltf-binary"

// Visuals returns the GLB of each link of a gripper model that has one, keyed by link id, or nil
// for a model that ships none.
func Visuals(gripperModel string) (map[string][]byte, error) {
	entries, err := fs.ReadDir(meshes, gripperModel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".glb") {
			continue
		}
		glb, err := meshes.ReadFile(path.Join(gripperModel, name))
		if err != nil {
			return nil, err
		}
		out[strings.TrimSuffix(name, ".glb")] = glb
	}
	return out, nil
}

// AttachVisuals sets each embedded GLB of a gripper model on the matching link of model as a visual
// geometry, so the typed model carries them and Get3DModels can be served from it. A gripper model
// that ships none leaves model as it is. A GLB named for a link the model does not have is an error,
// since the kinematics file and the meshes have drifted apart.
func AttachVisuals(model referenceframe.Model, gripperModel string) error {
	visuals, err := Visuals(gripperModel)
	if err != nil || len(visuals) == 0 {
		return err
	}
	sm, ok := model.(*referenceframe.SimpleModel)
	if !ok {
		return fmt.Errorf("cannot attach visuals to a %T", model)
	}
	for link, glb := range visuals {
		gc := spatialmath.GeometryConfig{
			Type:            spatialmath.MeshType,
			Label:           link,
			MeshData:        glb,
			MeshContentType: ContentType,
			MeshFilePath:    gripperModel + "/" + link + ".glb",
		}
		if err := sm.SetVisualGeometries(link, []spatialmath.GeometryConfig{gc}); err != nil {
			return fmt.Errorf("gripper model %q: %w", gripperModel, err)
		}
	}
	return nil
}
