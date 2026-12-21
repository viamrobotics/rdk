package robotimpl

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap/zapcore"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/testutils"

	// TODO(RSDK-7884): change everything that depends on this import to a mock.
	"go.viam.com/rdk/components/arm"
	// TODO(RSDK-7884): change everything that depends on this import to a mock.
	"go.viam.com/rdk/components/arm/fake"
	// TODO(RSDK-7884): change everything that depends on this import to a mock.
	"go.viam.com/rdk/components/base"
	"go.viam.com/rdk/components/camera"
	// TODO(RSDK-7884): change everything that depends on this import to a mock.
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/examples/customresources/apis/gizmoapi"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	rtestutils "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

type someTypeWithWeakAndStrongDeps struct {
	resource.Named
	resource.TriviallyCloseable
	resources resource.Dependencies
}

type someTypeWithWeakAndStrongDepsConfig struct {
	deps     []resource.Name
	weakDeps []resource.Name
}

func (s *someTypeWithWeakAndStrongDepsConfig) Validate(path string) ([]string, []string, error) {
	depNames := make([]string, 0, len(s.deps))
	for _, dep := range s.deps {
		depNames = append(depNames, dep.String())
	}
	return depNames, nil, nil
}

func TestUpdateWeakDependents(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)

	var emptyCfg config.Config
	test.That(t, emptyCfg.Ensure(false, logger), test.ShouldBeNil)

	robot := setupLocalRobot(t, context.Background(), &emptyCfg, logger)

	// Register a `Resource` that generates weak dependencies. Specifically instance of
	// this resource will depend on every `component` resource.
	weakAPI := resource.NewAPI(uuid.NewString(), "component", "weak")
	weakModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	weak1Name := resource.NewName(weakAPI, "weak1")
	resource.Register(
		weakAPI,
		weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(
				ctx context.Context,
				deps resource.Dependencies,
				conf resource.Config,
				logger logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{
					Named:     conf.ResourceName().AsNamed(),
					resources: deps,
				}, nil
			},
			WeakDependencies: []resource.Matcher{resource.TypeMatcher{Type: resource.APITypeComponentName}},
		},
	)
	defer resource.Deregister(weakAPI, weakModel)

	// Create a configuration with a single component that has an explicit, unresolved
	// dependency. Reconfiguring will succeed, but getting a handle on the `weak1Name` resource fails
	// with `unresolved dependencies`.
	base1Name := base.Named("base1")
	weakCfg1 := config.Config{
		Components: []resource.Config{
			{
				Name:      weak1Name.Name,
				API:       weakAPI,
				Model:     weakModel,
				DependsOn: []string{base1Name.Name},
			},
		},
	}
	test.That(t, weakCfg1.Ensure(false, logger), test.ShouldBeNil)
	robot.Reconfigure(context.Background(), &weakCfg1)

	_, err := robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldNotBeNil)
	// Assert that the explicit dependency was observed.
	test.That(t, err.Error(), test.ShouldContainSubstring, "unresolved dependencies")
	test.That(t, err.Error(), test.ShouldContainSubstring, "base1")

	// Reconfigure without the explicit dependency. While also adding a second component that would
	// have satisfied the dependency from the prior `weakCfg1`. Due to the weak dependency wildcard
	// matcher, this `base1` component will be parsed as a weak dependency of weak1.
	weakCfg2 := config.Config{
		Components: []resource.Config{
			{
				Name:  weak1Name.Name,
				API:   weakAPI,
				Model: weakModel,
			},
			{
				Name:  base1Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
		},
	}
	test.That(t, weakCfg2.Ensure(false, logger), test.ShouldBeNil)
	robot.Reconfigure(context.Background(), &weakCfg2)

	weakRes, err := robot.ResourceByName(weak1Name)
	// The resource was found and all dependencies were properly resolved.
	test.That(t, err, test.ShouldBeNil)
	weak1, err := resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	// Assert that the weak dependency was tracked.
	test.That(t, weak1.resources, test.ShouldHaveLength, 1)
	test.That(t, weak1.resources, test.ShouldContainKey, base1Name)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 2)

	// Reconfigure again with a new third `arm` component.
	arm1Name := arm.Named("arm1")
	weakCfg3 := config.Config{
		Components: []resource.Config{
			{
				Name:  weak1Name.Name,
				API:   weakAPI,
				Model: weakModel,
			},
			{
				Name:  base1Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
			{
				Name:                arm1Name.Name,
				API:                 arm.API,
				Model:               fake.Model,
				ConvertedAttributes: &fake.Config{},
			},
		},
	}
	test.That(t, weakCfg3.Ensure(false, logger), test.ShouldBeNil)
	robot.Reconfigure(context.Background(), &weakCfg3)

	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	// With two other components, weak1 now has two (weak) dependencies.
	test.That(t, weak1.resources, test.ShouldHaveLength, 2)
	test.That(t, weak1.resources, test.ShouldContainKey, base1Name)
	test.That(t, weak1.resources, test.ShouldContainKey, arm1Name)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 2)

	base2Name := base.Named("base2")
	weakCfg5 := config.Config{
		Components: []resource.Config{
			{
				Name:  weak1Name.Name,
				API:   weakAPI,
				Model: weakModel,
				// We need the following `robot.Reconfigure` to rebuild this weak1 component
				// We change the `Attributes` field from the previous (nil) value to force that diff.
				Attributes: rutils.AttributeMap{"version": 1},
				ConvertedAttributes: &someTypeWithWeakAndStrongDepsConfig{
					deps: []resource.Name{generic.Named("foo")},
				},
			},
			{
				Name:  base1Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
			{
				Name:  base2Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
		},
	}
	test.That(t, weakCfg5.Ensure(false, logger), test.ShouldBeNil)
	robot.Reconfigure(context.Background(), &weakCfg5)

	_, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "not initialized")
	// Construction count is unchanged: the unresolved-dep error happens before weak1's
	// constructor runs.
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 2)

	weakCfg6 := config.Config{
		Components: []resource.Config{
			{
				Name:       weak1Name.Name,
				API:        weakAPI,
				Model:      weakModel,
				Attributes: rutils.AttributeMap{"version": 2},
				ConvertedAttributes: &someTypeWithWeakAndStrongDepsConfig{
					weakDeps: []resource.Name{base1Name},
				},
			},
			{
				Name:  base1Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
			{
				Name:  base2Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
		},
	}
	test.That(t, weakCfg6.Ensure(false, logger), test.ShouldBeNil)
	robot.Reconfigure(context.Background(), &weakCfg6)
	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, weak1.resources, test.ShouldHaveLength, 2)
	test.That(t, weak1.resources, test.ShouldContainKey, base1Name)
	test.That(t, weak1.resources, test.ShouldContainKey, base2Name)
	// weak1 was rebuilt by this config update, incrementing the count to 3.
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 3)

	weakCfg7 := config.Config{
		Components: []resource.Config{
			{
				Name:       weak1Name.Name,
				API:        weakAPI,
				Model:      weakModel,
				Attributes: rutils.AttributeMap{"version": 3},
				ConvertedAttributes: &someTypeWithWeakAndStrongDepsConfig{
					deps:     []resource.Name{base2Name},
					weakDeps: []resource.Name{base1Name},
				},
			},
			{
				Name:  base1Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
			{
				Name:  base2Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
		},
	}
	test.That(t, weakCfg7.Ensure(false, logger), test.ShouldBeNil)
	robot.Reconfigure(context.Background(), &weakCfg7)

	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, weak1.resources, test.ShouldHaveLength, 2)
	test.That(t, weak1.resources, test.ShouldContainKey, base1Name)
	test.That(t, weak1.resources, test.ShouldContainKey, base2Name)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 3)
}

func TestWeakDependentsExplicitDependency(t *testing.T) {
	// This test tests the behavior of weak dependents that have an explicit dependency.
	// The robot has 3 components:
	//   * base1 and base2: two fake base components.
	//   * weak1: a weak component that depends on all components and also has an explicit dependency on base1.
	logger, logs := logging.NewObservedTestLogger(t)

	// Register a `Resource` that generates weak dependencies. Specifically instance of
	// this resource will depend on every `component` resource.
	weakAPI := resource.NewAPI(uuid.NewString(), "component", "weak")
	weakModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	weak1Name := resource.NewName(weakAPI, "weak1")
	resource.Register(
		weakAPI,
		weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(
				ctx context.Context,
				deps resource.Dependencies,
				conf resource.Config,
				logger logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{
					Named:     conf.ResourceName().AsNamed(),
					resources: deps,
				}, nil
			},
			WeakDependencies: []resource.Matcher{resource.TypeMatcher{Type: resource.APITypeComponentName}},
		},
	)
	defer resource.Deregister(weakAPI, weakModel)

	// Start robot with two components and one resource with weak dependencies
	// (that also has an explicit dependency on one of the components).
	// The following scenario is expected:
	// 1) base1 and base2 are constructed first in parallel, alongside any default resources (motion).
	// 2) Prior to calling the constructor for the resources and subsequently `SwapResource` (which bumps the
	//    logical clock), `completeConfig` checks to see if there is a need to call `updateWeakAndOptionalDependents`.
	//    Both conditions below have to be met for `updateWeakAndOptionalDependents` to be called:
	//    - At least one resource being built in this level (base1, base2, motion)
	//      depends on at least one resource with weak dependencies (weak dependents)
	//    - The logical clock (0) is higher than the `lastWeakAndOptionalDependentsRound` (0) value
	//
	//    Both conditions are false. There will be no call to `updateWeakAndOptionalDependents` because
	//    the logical clock has not changed and there is nothing in the current level that depends on
	//    resources with weak dependencies, e.g., weak1.
	//
	//    base1 and base2 are constructed, each advancing the logical clock.
	// 3) weak1 is processed in a separate level. Prior to that, `completeConfig` checks if there is
	//    a need to call `updateWeakAndOptionalDependents`. The logical clock has changed since
	//    `lastWeakAndOptionalDependentsRound` (0), but resources in this level (weak1) do not
	//    themselves depend on resources with weak dependencies. Therefore no call is made. weak1 is
	//    constructed advancing the clock to 3.
	// 4) After returning from the "levels" part of reconfiguration, `updateWeakAndOptionalDependents`
	//    is called. At construction weak1 only received its explicit dependency, base1. base2, a
	//    weak dependent, may not have been resolved until this call. If weak1's weak-dep snapshot
	// 	  differs from the now-resolved weak set (base1 and base2), it is rebuilt but does not advance
	//    the logical clock, so `lastWeakAndOptionalDependentsRound` is 3.

	t.Log("Robot startup")
	base1Name := base.Named("base1")
	base2Name := base.Named("base2")
	weakCfg := config.Config{
		Components: []resource.Config{
			{
				Name:                weak1Name.Name,
				API:                 weakAPI,
				Model:               weakModel,
				DependsOn:           []string{base1Name.String()},
				ConvertedAttributes: &someTypeWithWeakAndStrongDepsConfig{},
			},
			{
				Name:  base1Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
			{
				Name:  base2Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
		},
	}
	robot := setupLocalRobot(t, context.Background(), &weakCfg, logger)

	weakRes, err := robot.ResourceByName(weak1Name)
	// The resource was found and all dependencies were properly resolved.
	test.That(t, err, test.ShouldBeNil)
	weak1, err := resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	// Assert that the weak dependency was tracked.
	test.That(t, weak1.resources, test.ShouldHaveLength, 2)
	test.That(t, weak1.resources, test.ShouldContainKey, base1Name)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	lRobot := robot.(*localRobot)
	test.That(t, lRobot.lastWeakAndOptionalDependentsRound.Load(), test.ShouldEqual, 3)

	// Introduce a config diff for base1. This test serves to ensure that updating the configuration
	// of an "explicit" dependency of a resource with weak dependencies functions as expected. The
	// following scenario is expected:
	// 1) base1 has a config diff and will be rebuilt in the first level, alongside base2 and motion
	//    (neither of which needs to be rebuilt because their configs did not change).
	// 2) Prior to base1's rebuild and subsequent `SwapResource` (which bumps the logical clock),
	//    `completeConfig` checks whether to call `updateWeakAndOptionalDependents`. Both conditions
	//    must be met:
	//    - At least one resource being processed in this level (base1) depends on a resource with
	//      weak dependencies
	//    - The logical clock (3) is higher than `lastWeakAndOptionalDependentsRound` (3)
	//
	//    Both are false here, so no call is made. base1 is rebuilt and the logical clock is bumped to 4.
	// 3) weak1 is processed in its own level. weak1 itself has no config diff and its explicit
	//    dependent (base1) was rebuilt in-place into the same gNode (no new resource pointer
	//    surfaced to weak1's level), so weak1 is not rebuilt via processResource. The completeConfig
	//    pre-level check for `updateWeakAndOptionalDependents` also fails.
	// 4) After the "levels" pass, `updateWeakAndOptionalDependents` runs and consults weak1's
	//    snapshot: base1's clock advanced, so weak1's snapshot is stale and weak1 is rebuilt
	//    via the inline rebuild path. That rebuild does not advance the logical clock, so
	//    `lastWeakAndOptionalDependentsRound` is updated to 4.
	t.Log("Reconfigure base1")
	weakCfg.Components[1].Attributes = rutils.AttributeMap{"version": 1}
	robot.Reconfigure(context.Background(), &weakCfg)

	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	test.That(t, lRobot.lastWeakAndOptionalDependentsRound.Load(), test.ShouldEqual, 4)

	// Introduce a config diff for base2. The test serves to ensure that updating the configuration
	// of a weak dependency functions as expected. The following scenario is expected:
	// 1) base2 has a config diff and will be rebuilt in the first level, alongside base1 and motion
	//    (neither of which needs to be rebuilt because their configs did not change).
	// 2) Prior to base2's rebuild and subsequent `SwapResource` (which bumps the logical clock),
	//    `completeConfig` checks whether to call `updateWeakAndOptionalDependents`. Both conditions
	//    must be met:
	//    - At least one resource being processed in this level (base2) depends on a resource with
	//      weak dependencies
	//    - The logical clock (4) is higher than `lastWeakAndOptionalDependentsRound` (4)
	//
	//    Both are false here, so no call is made. base2 is rebuilt and the logical clock is bumped to 5.
	// 3) weak1 is processed in its own level but is not rebuilt via processResource because weak1's
	//    config has no diff and base1 (its explicit dep) was rebuilt in-place into the same gNode.
	// 4) After the "levels" pass, `updateWeakAndOptionalDependents` runs and consults weak1's
	//    snapshot: base2's clock advanced, so weak1's snapshot is stale and weak1 is rebuilt via
	//    the inline rebuild path. That rebuild does not advance the logical clock, so
	//    `lastWeakAndOptionalDependentsRound` is updated to 5.
	t.Log("Reconfigure base2")
	weakCfg.Components[2].Attributes = rutils.AttributeMap{"version": 1}
	robot.Reconfigure(context.Background(), &weakCfg)

	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	test.That(t, lRobot.lastWeakAndOptionalDependentsRound.Load(), test.ShouldEqual, 5)

	// check that calling getDependencies for either weak1 or base1 does not have side effects
	// such as calling `updateWeakAndOptionalDependents` and changing weak1's construction count.
	node, ok := lRobot.manager.resources.Node(weak1Name)
	test.That(t, ok, test.ShouldBeTrue)
	lRobot.getDependencies(weak1Name, node)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	node, ok = lRobot.manager.resources.Node(base1Name)
	test.That(t, ok, test.ShouldBeTrue)
	lRobot.getDependencies(base1Name, node)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)
}

func TestWeakDependentsDependedOn(t *testing.T) {
	// This test tests the behavior of weak dependents that have an explicit dependency.
	// The robot has 3 components:
	//   * base1: a fake base component that has an explicit dependency on weak1.
	//   * base2: a fake base component.
	//   * weak1: a weak component that depends on all components.
	logger, logs := logging.NewObservedTestLogger(t)

	// Register a `Resource` that generates weak dependencies. Specifically, instances of
	// this resource will depend on every `component` resource.
	weakAPI := resource.NewAPI(uuid.NewString(), "component", "weak")
	weakModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	weak1Name := resource.NewName(weakAPI, "weak1")
	resource.Register(
		weakAPI,
		weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(
				ctx context.Context,
				deps resource.Dependencies,
				conf resource.Config,
				logger logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{
					Named:     conf.ResourceName().AsNamed(),
					resources: deps,
				}, nil
			},
			WeakDependencies: []resource.Matcher{resource.TypeMatcher{Type: resource.APITypeComponentName}},
		},
	)
	defer resource.Deregister(weakAPI, weakModel)

	// Start robot with two components (one of which has an explicit dependency on weak dependents)
	// and one resource with weak dependencies.
	// The following scenario is expected:
	// 1) base2 and weak1 are constructed first in parallel, alongside any default resources (motion).
	// 2) Prior to constructing the resources and subsequently `SwapResource` (which bumps the
	//    logical clock), `completeConfig` checks whether to call `updateWeakAndOptionalDependents`.
	//    Both conditions must be met:
	//    - At least one resource being processed in this level (base2, weak1, motion) depends
	//      on a resource with weak dependencies (weak dependents)
	//    - The logical clock (0) is higher than `lastWeakAndOptionalDependentsRound` (0)
	//
	//    Both are false here, so no call is made. base2 and weak1 are constructed and
	//    the logical clock is bumped to 2.
	// 3) base1 is processed in a separate level (it depends on weak1) and is constructed, advancing
	//    the logical clock to 3. Prior to this, `completeConfig`'s pre-level `updateWeakAndOptionalDependents`
	//    call runs, but may or may not rebuild weak1: It rebuilds weak1 only if base2 is now resolvable but
	//    was not in its construction dependency snapshot; otherwise nothing has changed.
	// 4) After the "levels" pass, `updateWeakAndOptionalDependents` runs and consults weak1's construction
	//    snapshot. base1 depends on weak1, so it is built afterward and is never in that snapshot; the
	//    now-resolved weak set therefore always differs from it, and weak1 is rebuilt via the inline rebuild
	// 	  path but does not advance the logical clock, so `lastWeakAndOptionalDependentsRound` is 3.
	t.Log("Robot startup")
	base1Name := base.Named("base1")
	base2Name := base.Named("base2")
	weakCfg := config.Config{
		Components: []resource.Config{
			{
				Name:                weak1Name.Name,
				API:                 weakAPI,
				Model:               weakModel,
				ConvertedAttributes: &someTypeWithWeakAndStrongDepsConfig{},
			},
			{
				Name:      base1Name.Name,
				API:       base.API,
				Model:     fake.Model,
				DependsOn: []string{weak1Name.String()},
			},
			{
				Name:  base2Name.Name,
				API:   base.API,
				Model: fake.Model,
			},
		},
	}
	robot := setupLocalRobot(t, context.Background(), &weakCfg, logger)

	weakRes, err := robot.ResourceByName(weak1Name)
	// The resource was found and all dependencies were properly resolved.
	test.That(t, err, test.ShouldBeNil)
	weak1, err := resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	// Assert that the weak dependency was tracked.
	test.That(t, weak1.resources, test.ShouldHaveLength, 2)
	test.That(t, weak1.resources, test.ShouldContainKey, base1Name)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	lRobot := robot.(*localRobot)
	test.That(t, lRobot.lastWeakAndOptionalDependentsRound.Load(), test.ShouldEqual, 3)

	// Introduce a config diff for base1. This test serves to ensure that updating the configuration
	// of a resource with a dependency on a resource with weak dependencies functions as expected.
	// The following scenario is expected:
	// 1) base2, weak1, and motion are processed in the first level and none of them is rebuilt as
	//    their configs did not change.
	//
	//    Because none of the resources is rebuilt, the check for whether to call
	//    `updateWeakAndOptionalDependents` fails. The logical clock does not advance.
	// 2) base1 has a config diff and will be rebuilt. Prior to base1's rebuild and subsequent
	//    `SwapResource` (which bumps the logical clock), `completeConfig` checks whether to call
	//    `updateWeakAndOptionalDependents`. Both conditions must be met:
	//    - At least one resource being processed in this level (base1) depends on a resource
	//      with weak dependencies
	//    - The logical clock (3) is higher than `lastWeakAndOptionalDependentsRound` (3)
	//
	//    The first condition is true while the second is false, so no call is made yet.
	//    base1 is rebuilt and the logical clock is bumped to 4.
	// 3) After the "levels" pass, `updateWeakAndOptionalDependents` runs and consults weak1's
	//    snapshot: base1's clock advanced, so the snapshot is stale and weak1 is rebuilt via
	//    the inline rebuild path. That rebuild does not advance the logical clock, so
	//    `lastWeakAndOptionalDependentsRound` is updated to 4.

	t.Log("Reconfigure base1")
	weakCfg.Components[1].Attributes = rutils.AttributeMap{"version": 1}
	robot.Reconfigure(context.Background(), &weakCfg)

	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	test.That(t, lRobot.lastWeakAndOptionalDependentsRound.Load(), test.ShouldEqual, 4)

	// Introduce a config diff for base2. The test serves to ensure that updating the configuration
	// of a weak dependency functions as expected. The following scenario is expected:
	// 1) base2 has a config diff and will be rebuilt in the first level, alongside weak1 and motion
	//    (neither of which needs to be rebuilt because their configs did not change).
	// 2) Prior to base2's rebuild and subsequent `SwapResource` (which bumps the logical clock),
	//    `completeConfig` checks whether to call `updateWeakAndOptionalDependents`. Both conditions
	//    must be met:
	//    - At least one resource being processed in this level (base2) depends on a resource
	//      with weak dependencies
	//    - The logical clock (4) is higher than `lastWeakAndOptionalDependentsRound` (4)
	//
	//    Both are false here, so no call is made. base2 is rebuilt and the logical clock is bumped to 5.
	// 3) base1 is processed in its own level but is not rebuilt because base1's config has no diff
	//    and its explicit dependents were not rebuilt. The pre-level check for
	//    `updateWeakAndOptionalDependents` also fails.
	// 4) After the "levels" pass, `updateWeakAndOptionalDependents` runs and consults weak1's
	//    snapshot: base2's clock advanced, so the snapshot is stale and weak1 is rebuilt via
	//    the inline rebuild path. That rebuild does not advance the logical clock, so
	//    `lastWeakAndOptionalDependentsRound` is updated to 5.
	t.Log("Reconfigure base2")
	weakCfg.Components[2].Attributes = rutils.AttributeMap{"version": 1}
	robot.Reconfigure(context.Background(), &weakCfg)

	weakRes, err = robot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	test.That(t, lRobot.lastWeakAndOptionalDependentsRound.Load(), test.ShouldEqual, 5)

	// check that calling getDependencies for either weak1 or base1 does not have side effects
	// such as calling `updateWeakAndOptionalDependents` and changing weak1's construction count.
	node, ok := lRobot.manager.resources.Node(weak1Name)
	test.That(t, ok, test.ShouldBeTrue)
	lRobot.getDependencies(weak1Name, node)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)

	node, ok = lRobot.manager.resources.Node(base1Name)
	test.That(t, ok, test.ShouldBeTrue)
	lRobot.getDependencies(base1Name, node)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: weak1.Name()}).Len(),
		test.ShouldEqual, 1)
}

func TestWeakDependencyOnNewRemoteResource(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	// Remote robot starts with no components.
	remoteCfg := &config.Config{}
	test.That(t, remoteCfg.Ensure(false, logger), test.ShouldBeNil)
	remoteRobot := setupLocalRobot(t, ctx, remoteCfg, logger.Sublogger("remote"))

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remoteRobot.StartWeb(ctx, options), test.ShouldBeNil)

	// Register a weak-dependency resource that weakly depends on every component.
	weakAPI := resource.NewAPI(uuid.NewString(), "component", "weak")
	weakModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	weak1Name := resource.NewName(weakAPI, "weak1")
	resource.Register(weakAPI, weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{Named: conf.ResourceName().AsNamed(), resources: deps}, nil
			},
			WeakDependencies: []resource.Matcher{resource.TypeMatcher{Type: resource.APITypeComponentName}},
		})
	defer resource.Deregister(weakAPI, weakModel)

	// Main robot: weak1 plus a connection to the (currently empty) remote.
	mainCfg := &config.Config{
		Components: []resource.Config{
			{
				Name:                weak1Name.Name,
				API:                 weakAPI,
				Model:               weakModel,
				ConvertedAttributes: &someTypeWithWeakAndStrongDepsConfig{},
			},
		},
		Remotes: []config.Remote{{Name: "foo", Address: addr}},
	}
	test.That(t, mainCfg.Ensure(false, logger), test.ShouldBeNil)
	mainRobot := setupLocalRobot(t, ctx, mainCfg, logger.Sublogger("main"))

	remoteBaseName := base.Named("remotebase")

	// weak1 came up with an empty weak set: the remote has no components yet.
	res, err := mainRobot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err := resource.AsType[*someTypeWithWeakAndStrongDeps](res)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, weak1.resources, test.ShouldNotContainKey, remoteBaseName)

	// Add a base to the remote after the fact.
	newRemoteCfg := &config.Config{
		Components: []resource.Config{
			{Name: remoteBaseName.Name, API: base.API, Model: fake.Model},
		},
	}
	test.That(t, newRemoteCfg.Ensure(false, logger), test.ShouldBeNil)
	remoteRobot.Reconfigure(ctx, newRemoteCfg)

	lr := mainRobot.(*localRobot)

	// Wait until the main robot's remote client has discovered the new resource and
	// added it to the graph, driving the remote-update path each iteration.
	prefixedName := base.Named("foo:remotebase")
	testutils.WaitForAssertionWithSleep(t, time.Second, 30, func(tb testing.TB) {
		tb.Helper()
		lr.updateRemotesAndRetryResourceConfigure()
		_, err := mainRobot.ResourceByName(prefixedName)
		test.That(tb, err, test.ShouldBeNil)
	})

	// The new remote resource matches weak1's component matcher, so a weak/optional
	// update should rebuild weak1 to include it. If adding the remote node didn't
	// bump the clock and the round-counter short-circuited the update, weak1 will not
	// have picked it up and this assertion fails.
	res, err = mainRobot.ResourceByName(weak1Name)
	test.That(t, err, test.ShouldBeNil)
	weak1, err = resource.AsType[*someTypeWithWeakAndStrongDeps](res)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, weak1.resources, test.ShouldContainKey, remoteBaseName)
}

// TestWeakDependencyOnComposite asserts a composite is wired into a weakly dependent resource under
// each of the APIs the matcher matches, not only under its canonical API. It is wired as the composite
// wrapper. The combomodule composite is configured under camera (its canonical API), so a weak
// dependency matcher must wire it under every component API it serves: camera, movement_sensor, and the
// module-defined gizmo.
func TestWeakDependencyOnComposite(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	// A component that weak-depends on every component and records the deps it received.
	weakAPI := resource.NewAPI(uuid.NewString(), "component", "weakcomposite")
	weakModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	weakName := resource.NewName(weakAPI, "weak1")
	resource.Register(weakAPI, weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{Named: conf.ResourceName().AsNamed(), resources: deps}, nil
			},
			WeakDependencies: []resource.Matcher{resource.TypeMatcher{Type: resource.APITypeComponentName}},
		})
	defer resource.Deregister(weakAPI, weakModel)

	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule")
	model := resource.NewModel("acme", "demo", "combodevice")
	cfg := &config.Config{
		Modules: []config.Module{{Name: "combo-mod", ExePath: modPath}},
		Components: []resource.Config{
			{Name: "combo", API: camera.API, Model: model},
			{Name: weakName.Name, API: weakAPI, Model: weakModel},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	weakRes, err := r.ResourceByName(weakName)
	test.That(t, err, test.ShouldBeNil)
	weak, err := resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)

	// Wired under both camera (canonical) and movement_sensor (noncanonical), each as the composite wrapper.
	camDep, ok := weak.resources[camera.Named("combo")]
	test.That(t, ok, test.ShouldBeTrue)
	_, err = resource.AsType[camera.Camera](camDep)
	test.That(t, err, test.ShouldBeNil)

	msDep, ok := weak.resources[movementsensor.Named("combo")]
	test.That(t, ok, test.ShouldBeTrue)
	// It is the composite wrapper, which AsType resolves to the movement_sensor sub.
	_, err = resource.AsType[movementsensor.MovementSensor](msDep)
	test.That(t, err, test.ShouldBeNil)

	// Also wired under its module-defined gizmo API, which the component matcher matches too.
	gizDep, ok := weak.resources[gizmoapi.Named("combo")]
	test.That(t, ok, test.ShouldBeTrue)
	_, err = resource.AsType[gizmoapi.Gizmo](gizDep)
	test.That(t, err, test.ShouldBeNil)
}

// optionalCompositeConfig declares an optional dependency on a single named resource.
type optionalCompositeConfig struct {
	Optional string `json:"optional"`
}

func (c *optionalCompositeConfig) Validate(_ string) ([]string, []string, error) {
	var optional []string
	if c.Optional != "" {
		optional = append(optional, c.Optional)
	}
	return nil, optional, nil
}

// optionalCompositeConsumer records the dependency map it was constructed with.
type optionalCompositeConsumer struct {
	resource.Named
	resource.TriviallyCloseable
	deps resource.Dependencies
}

func newOptionalCompositeConsumer(
	_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
) (*optionalCompositeConsumer, error) {
	return &optionalCompositeConsumer{Named: conf.ResourceName().AsNamed(), deps: deps}, nil
}

// TestOptionalDependencyOnComposite asserts a resource that optionally depends on a composite by simple
// name receives it under each of the composite's APIs, and still builds when the composite is absent.
func TestOptionalDependencyOnComposite(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	consumerAPI := resource.NewAPI(uuid.NewString(), "component", "optionalcompositeconsumer")
	consumerModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	consumerName := resource.NewName(consumerAPI, "consumer1")
	resource.Register(consumerAPI, consumerModel,
		resource.Registration[*optionalCompositeConsumer, *optionalCompositeConfig]{
			Constructor: newOptionalCompositeConsumer,
		})
	defer resource.Deregister(consumerAPI, consumerModel)

	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule")
	model := resource.NewModel("acme", "demo", "combodevice")

	// The composite is present: the consumer should receive it under each API.
	cfg := &config.Config{
		Modules: []config.Module{{Name: "combo-mod", ExePath: modPath}},
		Components: []resource.Config{
			{Name: "combo", API: camera.API, Model: model},
			{
				Name: consumerName.Name, API: consumerAPI, Model: consumerModel,
				ConvertedAttributes: &optionalCompositeConfig{Optional: "combo"},
			},
		},
	}
	test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
	r := setupLocalRobot(t, ctx, cfg, logger)

	consRes, err := r.ResourceByName(consumerName)
	test.That(t, err, test.ShouldBeNil)
	cons, err := resource.AsType[*optionalCompositeConsumer](consRes)
	test.That(t, err, test.ShouldBeNil)

	_, underCamera := cons.deps[camera.Named("combo")]
	test.That(t, underCamera, test.ShouldBeTrue)
	_, underMS := cons.deps[movementsensor.Named("combo")]
	test.That(t, underMS, test.ShouldBeTrue)

	// The composite is absent: the consumer still builds (the dependency is optional).
	cfgNoComposite := &config.Config{
		Components: []resource.Config{
			{
				Name: consumerName.Name, API: consumerAPI, Model: consumerModel,
				ConvertedAttributes: &optionalCompositeConfig{Optional: "combo"},
			},
		},
	}
	test.That(t, cfgNoComposite.Ensure(false, logger), test.ShouldBeNil)
	r2 := setupLocalRobot(t, ctx, cfgNoComposite, logger)
	_, err = r2.ResourceByName(consumerName)
	test.That(t, err, test.ShouldBeNil)
}

// TestWeakDependencySubtypeMatchesCompositeServedAPI asserts a SubtypeMatcher weak dependency matches a
// composite under an API it serves but is not configured under. combo is configured as a camera
// but also serves movement_sensor, and motion/datamanager weak-depend by subtype, so a movement_sensor
// matcher must pick it up under its movement_sensor API.
func TestWeakDependencySubtypeMatchesCompositeServedAPI(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	weakAPI := resource.NewAPI(uuid.NewString(), "component", "weaksubtypecomposite")
	weakModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(5))
	weakName := resource.NewName(weakAPI, "weak1")
	resource.Register(weakAPI, weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{Named: conf.ResourceName().AsNamed(), resources: deps}, nil
			},
			WeakDependencies: []resource.Matcher{resource.SubtypeMatcher{Subtype: movementsensor.SubtypeName}},
		})
	defer resource.Deregister(weakAPI, weakModel)

	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule")
	model := resource.NewModel("acme", "demo", "combodevice")
	cfg := &config.Config{
		Modules: []config.Module{{Name: "combo-mod", ExePath: modPath}},
		Components: []resource.Config{
			{Name: "combo", API: camera.API, Model: model},
			{Name: weakName.Name, API: weakAPI, Model: weakModel},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	weakRes, err := r.ResourceByName(weakName)
	test.That(t, err, test.ShouldBeNil)
	weak, err := resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)

	// Matched under its served movement_sensor API even though configured under camera.
	msDep, ok := weak.resources[movementsensor.Named("combo")]
	test.That(t, ok, test.ShouldBeTrue)
	_, err = resource.AsType[movementsensor.MovementSensor](msDep)
	test.That(t, err, test.ShouldBeNil)
	// Not matched under camera: the subtype matcher is movement_sensor-specific.
	_, cameraMatched := weak.resources[camera.Named("combo")]
	test.That(t, cameraMatched, test.ShouldBeFalse)
}
