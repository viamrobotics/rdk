package sim

import (
	"context"
	"errors"
	"fmt"

	commonpb "go.viam.com/api/common/v1"

	"go.viam.com/rdk/components/gripper/kinematics"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

func buildModel(resName string, conf *Config) (referenceframe.Model, error) {
	gripperModel := conf.Model
	modelPath := conf.ModelFilePath

	var model referenceframe.Model
	var err error
	switch {
	case gripperModel != "" && modelPath != "":
		return nil, errors.New("can only populate either gripper-model or model-path - not both")
	case gripperModel != "":
		model, err = kinematics.ModelFromName(gripperModel, resName)
	case modelPath != "":
		model, err = referenceframe.KinematicModelFromFile(modelPath, resName)
	default:
		return nil, fmt.Errorf("a model must be defined for a simulated gripper: a gripper-model (one of %v) or a model-path",
			kinematics.Models())
	}
	if err != nil {
		return nil, err
	}
	if len(model.DoF()) == 0 {
		return nil, errors.New("a simulated gripper's model needs at least one joint to open and close")
	}
	return model, nil
}

// Get3DModels returns the visual meshes the simulated gripper's model carries, keyed by link, which
// is empty for a model that carries none.
func (sg *simulatedGripper) Get3DModels(
	ctx context.Context, extra map[string]interface{},
) (map[string]*commonpb.Mesh, error) {
	sg.mu.Lock()
	defer sg.mu.Unlock()
	models := referenceframe.VisualMeshes(sg.model)
	if models == nil {
		models = map[string]*commonpb.Mesh{}
	}
	return models, nil
}

func (sg *simulatedGripper) Kinematics(ctx context.Context) (referenceframe.Model, error) {
	sg.mu.Lock()
	defer sg.mu.Unlock()

	return sg.model, nil
}

func (sg *simulatedGripper) Geometries(
	ctx context.Context, extra map[string]interface{},
) ([]spatialmath.Geometry, error) {
	inputs, err := sg.CurrentInputs(ctx)
	if err != nil {
		return nil, err
	}

	gif, err := sg.model.Geometries(inputs)
	if err != nil {
		return nil, err
	}

	return gif.Geometries(), nil
}
