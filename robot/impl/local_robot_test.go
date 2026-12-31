package robotimpl

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.mongodb.org/mongo-driver/bson/primitive"
	v1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap/zapcore"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"go.viam.com/utils/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/cloud"
	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/arm/fake"
	"go.viam.com/rdk/components/base"
	"go.viam.com/rdk/components/board"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/encoder"
	fakeencoder "go.viam.com/rdk/components/encoder/fake"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/components/motor"
	fakemotor "go.viam.com/rdk/components/motor/fake"
	"go.viam.com/rdk/components/movementsensor"
	_ "go.viam.com/rdk/components/register"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/examples/customresources/apis/gizmoapi"
	"go.viam.com/rdk/examples/customresources/apis/summationapi"
	rgrpc "go.viam.com/rdk/grpc"
	internalcloud "go.viam.com/rdk/internal/cloud"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	"go.viam.com/rdk/robot/packages"
	putils "go.viam.com/rdk/robot/packages/testutils"
	weboptions "go.viam.com/rdk/robot/web/options"
	"go.viam.com/rdk/services/datamanager"
	"go.viam.com/rdk/services/datamanager/builtin"
	genericservice "go.viam.com/rdk/services/generic"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/navigation"
	_ "go.viam.com/rdk/services/register"
	"go.viam.com/rdk/services/shell"
	"go.viam.com/rdk/services/slam"
	"go.viam.com/rdk/spatialmath"
	rtestutils "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

var fakeModel = resource.DefaultModelFamily.WithModel("fake")

func nodeNotFoundError(name string, api resource.API) error {
	return &resource.NodeNotFoundError{
		API:  api,
		Name: name,
	}
}

func TestConfig1(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/cfgtest1.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	r := setupLocalRobot(t, context.Background(), cfg, logger)

	c1, err := camera.FromProvider(r, "c1")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, c1.Name(), test.ShouldResemble, camera.Named("c1"))

	namedImages, _, err := c1.Images(context.Background(), nil, nil)
	test.That(t, err, test.ShouldBeNil)

	img, err := namedImages[0].Image(context.Background())
	test.That(t, err, test.ShouldBeNil)
	bounds := img.Bounds()

	test.That(t, bounds.Max.X, test.ShouldBeGreaterThanOrEqualTo, 32)
}

func TestConfigFake(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	setupLocalRobot(t, context.Background(), cfg, logger)
}

// this serves as a test for updateWeakDependents as the web service defines a weak
// dependency on all resources.
func TestConfigRemote(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()

	r := setupLocalRobot(t, ctx, cfg, logger.Sublogger("main_robot"))

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = r.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	o1 := &spatialmath.R4AA{
		Theta: math.Pi / 2.,
		RX:    0,
		RY:    0,
		RZ:    1,
	}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	remoteConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "foo",
				API:   base.API,
				Model: fakeModel,
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
			{
				Name:  "myParentIsRemote",
				API:   base.API,
				Model: fakeModel,
				Frame: &referenceframe.LinkConfig{
					Parent: "foo:cameraOver",
				},
			},
		},
		Services: []resource.Config{},
		Remotes: []config.Remote{
			{
				Name:    "foo",
				Address: addr,
				Frame: &referenceframe.LinkConfig{
					Parent:      "foo",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
		},
	}

	ctx2 := context.Background()
	r2 := setupLocalRobot(t, ctx2, remoteConfig, logger.Sublogger("remote_robot"))

	expected := []resource.Name{
		arm.Named("foo:pieceArm"),
		base.Named("foo"),
		base.Named("myParentIsRemote"),
		camera.Named("foo:cameraOver"),
		movementsensor.Named("foo:movement_sensor1"),
		movementsensor.Named("foo:movement_sensor2"),
		gripper.Named("foo:pieceGripper"),
	}

	resources2 := r2.ResourceNames()

	rtestutils.VerifySameResourceNames(t, resources2, expected)

	expectedRemotes := []string{"foo"}
	remotes2 := r2.RemoteNames()

	rtestutils.VerifySameElements(t, remotes2, expectedRemotes)

	arm2, err := r2.ResourceByName(arm.Named("foo:pieceArm"))
	test.That(t, err, test.ShouldBeNil)
	pos, err := arm2.(arm.Arm).EndPosition(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pos, test.ShouldNotBeNil)

	cfg2 := r2.Config()
	// Components should only include local components.
	test.That(t, len(cfg2.Components), test.ShouldEqual, 2)

	fsConfig, err := r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fsConfig.Parts, test.ShouldHaveLength, 7)
}

func TestConfigRemoteWithConflicts(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()

	r := setupLocalRobot(t, ctx, cfg, logger.Sublogger("main_robot"))

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = r.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	o1 := &spatialmath.R4AA{
		Theta: math.Pi / 2.,
		RX:    0,
		RY:    0,
		RZ:    1,
	}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	remoteConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "foo",
				API:   base.API,
				Model: fakeModel,
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
			{
				Name:  "myParentIsRemote",
				API:   base.API,
				Model: fakeModel,
				Frame: &referenceframe.LinkConfig{
					Parent: "foo:cameraOver",
				},
			},
		},
		Services: []resource.Config{},
		Remotes: []config.Remote{
			{
				Name:    "foo",
				Address: addr,
				Frame: &referenceframe.LinkConfig{
					Parent:      "foo",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
			{
				Name:    "bar",
				Address: addr,
			},
		},
	}

	ctx2 := context.Background()
	r2 := setupLocalRobot(t, ctx2, remoteConfig, logger.Sublogger("remote_robot"))

	expected := []resource.Name{
		base.Named("foo"),
		base.Named("myParentIsRemote"),
	}

	resources2 := r2.ResourceNames()

	rtestutils.VerifySameResourceNames(t, resources2, expected)

	expectedRemotes := []string{"foo", "bar"}
	remotes2 := r2.RemoteNames()

	rtestutils.VerifySameElements(t, remotes2, expectedRemotes)

	arm1Name := arm.Named("bar:pieceArm")
	_, err = r2.ResourceByName(arm1Name)
	test.That(t, err, test.ShouldNotBeNil)
	_, err = r2.ResourceByName(arm.Named("foo:pieceArm"))
	test.That(t, err, test.ShouldNotBeNil)

	cfg2 := r2.Config()
	// Components should only include local components.
	test.That(t, len(cfg2.Components), test.ShouldEqual, 2)

	fsConfig, err := r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fsConfig.Parts, test.ShouldHaveLength, 7)
}

func TestConfigRemoteWithPrefixes(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()

	r := setupLocalRobot(t, ctx, cfg, logger.Sublogger("main_robot"))

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = r.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	o1 := &spatialmath.R4AA{
		Theta: math.Pi / 2.,
		RX:    0,
		RY:    0,
		RZ:    1,
	}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	remoteConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "foo",
				API:   base.API,
				Model: fakeModel,
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
			{
				Name:  "myParentIsRemote",
				API:   base.API,
				Model: fakeModel,
				Frame: &referenceframe.LinkConfig{
					Parent: "foo:cameraOver",
				},
			},
		},
		Services: []resource.Config{},
		Remotes: []config.Remote{
			{
				Name:    "foo",
				Address: addr,
				Prefix:  "foo",
				Frame: &referenceframe.LinkConfig{
					Parent:      "foo",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
			{
				Name:    "bar",
				Address: addr,
				Prefix:  "bar",
			},
		},
	}

	ctx2 := context.Background()
	r2 := setupLocalRobot(t, ctx2, remoteConfig, logger.Sublogger("remote_robot"))

	expected := []resource.Name{
		arm.Named("foo:foopieceArm"),
		arm.Named("bar:barpieceArm"),
		base.Named("foo"),
		base.Named("myParentIsRemote"),
		camera.Named("foo:foocameraOver"),
		camera.Named("bar:barcameraOver"),
		movementsensor.Named("foo:foomovement_sensor1"),
		movementsensor.Named("bar:barmovement_sensor1"),
		movementsensor.Named("foo:foomovement_sensor2"),
		movementsensor.Named("bar:barmovement_sensor2"),
		gripper.Named("foo:foopieceGripper"),
		gripper.Named("bar:barpieceGripper"),
	}

	resources2 := r2.ResourceNames()

	rtestutils.VerifySameResourceNames(t, resources2, expected)

	expectedRemotes := []string{"foo", "bar"}
	remotes2 := r2.RemoteNames()

	rtestutils.VerifySameElements(t, remotes2, expectedRemotes)

	arm1Name := arm.Named("barpieceArm")
	arm1, err := r2.ResourceByName(arm1Name)
	test.That(t, err, test.ShouldBeNil)

	// The Name returned by calling Name on the arm gRPC client connected to the remote will
	// _not_ have a prefixed simple name. Only the resource name returned to an SDK will
	// have the "bar" prefix.
	test.That(t, arm1.Name().Name, test.ShouldEqual, "pieceArm")

	pos1, err := arm1.(arm.Arm).EndPosition(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	arm2, err := r2.ResourceByName(arm.Named("foopieceArm"))
	test.That(t, err, test.ShouldBeNil)
	pos2, err := arm2.(arm.Arm).EndPosition(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, spatialmath.PoseAlmostCoincident(pos1, pos2), test.ShouldBeTrue)

	cfg2 := r2.Config()
	// Components should only include local components.
	test.That(t, len(cfg2.Components), test.ShouldEqual, 2)

	fsConfig, err := r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fsConfig.Parts, test.ShouldHaveLength, 7)

	// Assert that a client connected to r2 gets the appropriate resource names from
	// ResourceNames. No `Remote` fields are set, and all prefixes are correctly applied.
	options, _, r2Addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = r2.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	r2Client, err := client.New(ctx, r2Addr, logger.Sublogger("client"))
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		test.That(t, r2Client.Close(ctx), test.ShouldBeNil)
	}()

	expectedResourceNamesFromClient := []resource.Name{
		arm.Named("foopieceArm"),
		arm.Named("barpieceArm"),
		base.Named("foo"),
		base.Named("myParentIsRemote"),
		camera.Named("foocameraOver"),
		camera.Named("barcameraOver"),
		movementsensor.Named("foomovement_sensor1"),
		movementsensor.Named("barmovement_sensor1"),
		movementsensor.Named("foomovement_sensor2"),
		movementsensor.Named("barmovement_sensor2"),
		gripper.Named("foopieceGripper"),
		gripper.Named("barpieceGripper"),
	}

	rtestutils.VerifySameResourceNames(
		t,
		r2Client.ResourceNames(),
		expectedResourceNamesFromClient,
	)
}

func TestConfigRemoteWithAuth(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	for _, tc := range []struct {
		Case    string
		Managed bool
	}{
		{Case: "unmanaged"},
		{Case: "managed", Managed: true},
	} {
		t.Run(tc.Case, func(t *testing.T) {
			ctx := context.Background()

			apiKeyID := "sosecretID"
			apiKey := "sosecret"

			srv := setupLocalRobot(t, ctx, cfg, logger)
			options, _, srvAddr := robottestutils.CreateBaseOptionsAndListener(t)
			options.Managed = tc.Managed
			options.LocalFQDN = primitive.NewObjectID().Hex()
			options.Auth.Handlers = []config.AuthHandlerConfig{
				{
					Type: rpc.CredentialsTypeAPIKey,
					Config: rutils.AttributeMap{
						apiKeyID: apiKey,
						"keys":   []string{apiKeyID},
					},
				},
			}
			if tc.Managed {
				options.BakedAuthEntity = "blah"
				options.BakedAuthCreds = rpc.Credentials{Type: "blah"}
			}
			test.That(t, srv.StartWeb(ctx, options), test.ShouldBeNil)

			remoteConfig := &config.Config{
				Debug: true,
				Remotes: []config.Remote{
					{
						Name:    "foo",
						Prefix:  "foo",
						Address: srvAddr,
						Auth: config.RemoteAuth{
							Managed: tc.Managed,
						},
					},
				},
			}

			// No credentials: the remote's dial fails and the resource is absent.
			setupLocalRobot(t, context.Background(), remoteConfig, logger)

			remoteConfig.Remotes[0].Auth.Credentials = &rpc.Credentials{
				Type:    rpc.CredentialsTypeAPIKey,
				Payload: apiKey,
			}

			var r2 robot.LocalRobot
			if tc.Managed {
				// Wrong entity still fails under managed mode.
				remoteConfig.Remotes[0].Auth.Entity = "wrong"
				setupLocalRobot(t, context.Background(), remoteConfig, logger)

				remoteConfig.AllowInsecureCreds = true

				r3 := setupLocalRobot(t, context.Background(), remoteConfig, logger)
				remoteBot, ok := r3.RemoteByName("foo")
				test.That(t, ok, test.ShouldBeFalse)
				test.That(t, remoteBot, test.ShouldBeNil)

				remoteConfig.Remotes[0].Auth.Entity = apiKeyID
				test.That(t, setupLocalRobot(t, context.Background(), remoteConfig, logger).Close(context.Background()), test.ShouldBeNil)

				r2 = setupLocalRobot(t, context.Background(), remoteConfig, logger)
			} else {
				setupLocalRobot(t, context.Background(), remoteConfig, logger)

				remoteConfig.AllowInsecureCreds = true

				test.That(t, setupLocalRobot(t, context.Background(), remoteConfig, logger).Close(context.Background()), test.ShouldBeNil)

				remoteConfig.Remotes[0].Auth.Entity = apiKeyID
				r2 = setupLocalRobot(t, context.Background(), remoteConfig, logger)
			}

			test.That(t, r2, test.ShouldNotBeNil)

			expected := []resource.Name{
				arm.Named("foo:foopieceArm"),
				camera.Named("foo:foocameraOver"),
				movementsensor.Named("foo:foomovement_sensor1"),
				movementsensor.Named("foo:foomovement_sensor2"),
				gripper.Named("foo:foopieceGripper"),
			}

			resources2 := r2.ResourceNames()

			rtestutils.VerifySameResourceNames(t, resources2, expected)

			remotes2 := r2.RemoteNames()
			rtestutils.VerifySameElements(t, remotes2, []string{"foo"})
		})
	}
}

func TestConfigRemoteWithTLSAuth(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()

	r := setupLocalRobot(t, ctx, cfg, logger)

	mdnsSupported := robottestutils.MDNSAvailable()

	altName := primitive.NewObjectID().Hex()
	cert, certFile, keyFile, certPool, err := testutils.GenerateSelfSignedCertificate("somename", altName)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() {
		os.Remove(certFile)
		os.Remove(keyFile)
	})

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	test.That(t, err, test.ShouldBeNil)

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	options.Network.TLSConfig = &tls.Config{
		RootCAs:      certPool,
		ClientCAs:    certPool,
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		ClientAuth:   tls.VerifyClientCertIfGiven,
	}
	options.Auth.TLSAuthEntities = leaf.DNSNames
	options.Managed = true
	options.FQDN = altName
	apiKeyID := "sosecretID"
	apiKey := "sosecret"

	options.Auth.Handlers = []config.AuthHandlerConfig{
		{
			Type: rpc.CredentialsTypeAPIKey,
			Config: rutils.AttributeMap{
				apiKeyID: apiKey,
				"keys":   []string{apiKeyID},
			},
		},
	}

	options.BakedAuthEntity = "blah"
	options.BakedAuthCreds = rpc.Credentials{Type: "blah"}

	err = r.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	remoteTLSConfig := options.Network.TLSConfig.Clone()
	remoteTLSConfig.Certificates = nil
	remoteTLSConfig.ServerName = "somename"
	remoteConfig := &config.Config{
		Debug: true,
		Remotes: []config.Remote{
			{
				Name:    "foo",
				Address: addr,
				Auth: config.RemoteAuth{
					Managed: true,
				},
			},
		},
		Network: config.NetworkConfig{
			NetworkConfigData: config.NetworkConfigData{
				TLSConfig: remoteTLSConfig,
			},
		},
	}

	// No creds: the dial fails.
	setupLocalRobot(t, context.Background(), remoteConfig, logger)

	// use API key
	remoteConfig.Remotes[0].Auth.Entity = apiKeyID
	remoteConfig.Remotes[0].Auth.Credentials = &rpc.Credentials{
		Type:    rpc.CredentialsTypeAPIKey,
		Payload: apiKey,
	}
	test.That(t, setupLocalRobot(t, context.Background(), remoteConfig, logger).Close(context.Background()), test.ShouldBeNil)

	// Clone TLS configs so each robot has its own.
	remoteConfig.Network.NetworkConfigData.TLSConfig = options.Network.TLSConfig.Clone()
	remoteTLSConfig = remoteConfig.Network.NetworkConfigData.TLSConfig
	// use cert
	remoteTLSConfig.Certificates = []tls.Certificate{cert}
	remoteTLSConfig.ServerName = "somename"
	remoteConfig.Remotes[0].Auth.Credentials = nil
	remoteConfig.Remotes[0].Auth.Entity = ""
	test.That(t, setupLocalRobot(t, context.Background(), remoteConfig, logger).Close(context.Background()), test.ShouldBeNil)

	// use cert with mDNS
	if mdnsSupported {
		remoteConfig.Remotes[0].Address = options.FQDN
		r2 := setupLocalRobot(t, context.Background(), remoteConfig, logger)

		expected := []resource.Name{
			arm.Named("foo:pieceArm"),
			camera.Named("foo:cameraOver"),
			movementsensor.Named("foo:movement_sensor1"),
			movementsensor.Named("foo:movement_sensor2"),
			gripper.Named("foo:pieceGripper"),
		}

		resources2 := r2.ResourceNames()

		rtestutils.VerifySameResourceNames(t, resources2, expected)
		rtestutils.VerifySameElements(t, r2.RemoteNames(), []string{"foo"})
	}
}

func TestStopAll(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	channel := make(chan struct{})

	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))

	var (
		stopCount1 int
		stopCount2 int

		extraOptions1 map[string]interface{}
		extraOptions2 map[string]interface{}
	)
	dummyArm1 := &inject.Arm{
		StopFunc: func(ctx context.Context, extra map[string]interface{}) error {
			stopCount1++
			extraOptions1 = extra
			return nil
		},
		DoFunc: func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
			close(channel)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	dummyArm2 := &inject.Arm{
		StopFunc: func(ctx context.Context, extra map[string]interface{}) error {
			stopCount2++
			extraOptions2 = extra
			return nil
		},
		DoFunc: func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
			close(channel)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	resource.RegisterComponent(
		arm.API,
		model,
		resource.Registration[arm.Arm, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (arm.Arm, error) {
			if conf.Name == "arm1" {
				return dummyArm1, nil
			}
			return dummyArm2, nil
		}},
	)

	armConfig := fmt.Sprintf(`{
		"components": [
			{
				"model": "%[1]s",
				"name": "arm1",
				"type": "arm"
			},
			{
				"model": "%[1]s",
				"name": "arm2",
				"type": "arm"
			}
		]
	}
	`, model.String())
	defer func() {
		resource.Deregister(arm.API, model)
	}()

	cfg, err := config.FromReader(context.Background(), "", strings.NewReader(armConfig), logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()
	r := setupLocalRobot(t, ctx, cfg, logger)

	test.That(t, stopCount1, test.ShouldEqual, 0)
	test.That(t, stopCount2, test.ShouldEqual, 0)

	test.That(t, extraOptions1, test.ShouldBeNil)
	test.That(t, extraOptions2, test.ShouldBeNil)

	err = r.StopAll(ctx, map[resource.Name]map[string]interface{}{arm.Named("arm2"): {"foo": "bar"}})
	test.That(t, err, test.ShouldBeNil)

	test.That(t, stopCount1, test.ShouldEqual, 1)
	test.That(t, stopCount2, test.ShouldEqual, 1)

	test.That(t, extraOptions1, test.ShouldBeNil)
	test.That(t, extraOptions2, test.ShouldResemble, map[string]interface{}{"foo": "bar"})

	// Test OPID cancellation
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = r.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	conn, err := rgrpc.Dial(ctx, addr, logger)
	test.That(t, err, test.ShouldBeNil)
	defer utils.UncheckedErrorFunc(conn.Close)
	arm1, err := arm.NewClientFromConn(ctx, conn, "somerem", arm.Named("arm1"), logger)
	test.That(t, err, test.ShouldBeNil)

	foundOPID := false
	stopAllErrCh := make(chan error, 1)
	go func() {
		<-channel
		for _, opid := range r.OperationManager().All() {
			if opid.Method == "/viam.component.arm.v1.ArmService/DoCommand" {
				foundOPID = true
				stopAllErrCh <- r.StopAll(ctx, nil)
			}
		}
	}()
	_, err = arm1.DoCommand(ctx, map[string]interface{}{})
	s, isGRPCErr := status.FromError(err)
	test.That(t, isGRPCErr, test.ShouldBeTrue)
	test.That(t, s.Code(), test.ShouldEqual, codes.Canceled)

	stopAllErr := <-stopAllErrCh
	test.That(t, foundOPID, test.ShouldBeTrue)
	test.That(t, stopAllErr, test.ShouldBeNil)
}

// TestStopAllDoesNotCancelOwnContext covers the RobotService.StopAll path: the
// RPC creates an operation whose context is passed into StopAll. Canceling that
// op would make modular actuator.Stop RPCs fail with context canceled.
func TestStopAllDoesNotCancelOwnContext(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))

	var (
		stopCalled bool
		stopCtxErr error
	)
	dummyArm := &inject.Arm{
		StopFunc: func(ctx context.Context, extra map[string]interface{}) error {
			stopCalled = true
			stopCtxErr = ctx.Err()
			return ctx.Err()
		},
	}
	resource.RegisterComponent(
		arm.API,
		model,
		resource.Registration[arm.Arm, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (arm.Arm, error) {
			return dummyArm, nil
		}},
	)
	defer resource.Deregister(arm.API, model)

	armConfig := fmt.Sprintf(`{
		"components": [
			{
				"model": "%[1]s",
				"name": "arm1",
				"type": "arm"
			}
		]
	}`, model.String())
	cfg, err := config.FromReader(context.Background(), "", strings.NewReader(armConfig), logger, nil)
	test.That(t, err, test.ShouldBeNil)

	r := setupLocalRobot(t, context.Background(), cfg, logger)

	// Simulate an in-flight move that StopAll should cancel.
	otherOpCtx, cleanupOther := r.OperationManager().Create(context.Background(), "/viam.component.arm.v1.ArmService/Move", nil)
	defer cleanupOther()

	// Simulate RobotService.StopAll: the interceptor attaches an op and passes that ctx.
	stopAllOpCtx, cleanupStopAll := r.OperationManager().Create(context.Background(), "/viam.robot.v1.RobotService/StopAll", nil)
	defer cleanupStopAll()

	err = r.StopAll(stopAllOpCtx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, stopCalled, test.ShouldBeTrue)
	test.That(t, stopCtxErr, test.ShouldBeNil)
	test.That(t, stopAllOpCtx.Err(), test.ShouldBeNil)
	test.That(t, otherOpCtx.Err(), test.ShouldEqual, context.Canceled)
}

func TestNewTeardown(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)

	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))

	var closeCount int
	resource.RegisterComponent(
		board.API,
		model,
		resource.Registration[board.Board, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (board.Board, error) {
			return &inject.Board{
				CloseFunc: func(ctx context.Context) error {
					closeCount++
					return nil
				},
			}, nil
		}},
	)
	resource.RegisterComponent(
		gripper.API,
		model,
		resource.Registration[gripper.Gripper, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (gripper.Gripper, error) {
			return nil, errors.New("whoops")
		}},
	)

	defer func() {
		resource.Deregister(board.API, model)
		resource.Deregister(gripper.API, model)
	}()

	failingConfig := fmt.Sprintf(`{
    "components": [
        {
            "model": "%[1]s",
            "name": "board1",
            "type": "board"
        },
        {
            "model": "%[1]s",
            "name": "gripper1",
            "type": "gripper",
            "depends_on": ["board1"]
        }
    ]
}
`, model)
	cfg, err := config.FromReader(context.Background(), "", strings.NewReader(failingConfig), logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()
	r := setupLocalRobot(t, ctx, cfg, logger)
	test.That(t, r.Close(ctx), test.ShouldBeNil)
	test.That(t, closeCount, test.ShouldEqual, 1)
}

func TestMetadataUpdate(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)

	ctx := context.Background()

	r := setupLocalRobot(t, ctx, cfg, logger)

	resources := r.ResourceNames()
	test.That(t, err, test.ShouldBeNil)

	test.That(t, len(resources), test.ShouldEqual, 5)
	test.That(t, err, test.ShouldBeNil)

	// 5 declared resources + default motion
	resourceNames := []resource.Name{
		arm.Named("pieceArm"),
		camera.Named("cameraOver"),
		gripper.Named("pieceGripper"),
		movementsensor.Named("movement_sensor1"),
		movementsensor.Named("movement_sensor2"),
	}

	resources = r.ResourceNames()
	test.That(t, len(resources), test.ShouldEqual, len(resourceNames))
	rtestutils.VerifySameResourceNames(t, resources, resourceNames)

	test.That(t, r.Close(context.Background()), test.ShouldBeNil)
	resources = r.ResourceNames()
	test.That(t, resources, test.ShouldBeEmpty)
}

func TestGetRemoteResourceAndGrandFather(t *testing.T) {
	// set up remotes
	options, _, addr1 := robottestutils.CreateBaseOptionsAndListener(t)

	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	remoteRemoteConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "arm1",
				API:   arm.API,
				Model: fakeModel,
				ConvertedAttributes: &fake.Config{
					ModelFilePath: "../../components/arm/kinematics/fake.json",
				},
			},
			{
				Name:  "arm2",
				API:   arm.API,
				Model: fakeModel,
				ConvertedAttributes: &fake.Config{
					ModelFilePath: "../../components/arm/kinematics/fake.json",
				},
			},
			{
				Name:  "pieceArm",
				API:   arm.API,
				Model: fakeModel,
				ConvertedAttributes: &fake.Config{
					ModelFilePath: "../../components/arm/kinematics/fake.json",
				},
			},
		},
		Services: []resource.Config{},
		Remotes:  []config.Remote{},
	}

	r0 := setupLocalRobot(t, ctx, remoteRemoteConfig, logger)

	err := r0.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	r0arm1, err := r0.ResourceByName(arm.Named("arm1"))
	test.That(t, err, test.ShouldBeNil)
	r0Arm, ok := r0arm1.(arm.Arm)
	test.That(t, ok, test.ShouldBeTrue)
	err = r0Arm.MoveToJointPositions(context.Background(), []referenceframe.Input{math.Pi}, nil)
	test.That(t, err, test.ShouldBeNil)
	p0Arm1, err := r0Arm.JointPositions(context.Background(), nil)
	test.That(t, err, test.ShouldBeNil)

	options, _, addr2 := robottestutils.CreateBaseOptionsAndListener(t)
	remoteConfig := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "remote",
				Address: addr2,
			},
		},
	}

	cfg, err := config.Read(context.Background(), "data/fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)
	cfg.Remotes = append(cfg.Remotes, config.Remote{
		Name:    "foo",
		Address: addr1,
	})
	r1 := setupLocalRobot(t, ctx, cfg, logger)
	err = r1.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	r := setupLocalRobot(t, ctx, remoteConfig, logger)

	rtestutils.VerifySameResourceNames(
		t,
		r.ResourceNames(),
		[]resource.Name{
			arm.Named("remote:arm1"),
			arm.Named("remote:arm2"),
			arm.Named("remote:pieceArm"),
			camera.Named("remote:cameraOver"),
			movementsensor.Named("remote:movement_sensor1"),
			movementsensor.Named("remote:movement_sensor2"),
			gripper.Named("remote:pieceGripper"),
		},
	)
	arm1, err := r.ResourceByName(arm.Named("arm1"))
	test.That(t, err, test.ShouldBeNil)
	rrArm1, ok := arm1.(arm.Arm)
	test.That(t, ok, test.ShouldBeTrue)
	pos, err := rrArm1.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pos, test.ShouldResemble, p0Arm1)

	arm1, err = r.ResourceByName(arm.Named("arm1"))
	test.That(t, err, test.ShouldBeNil)
	rrArm1, ok = arm1.(arm.Arm)
	test.That(t, ok, test.ShouldBeTrue)
	pos, err = rrArm1.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pos, test.ShouldResemble, p0Arm1)

	_, err = r.ResourceByName(arm.Named("pieceArm"))
	test.That(t, err, test.ShouldBeNil)
}

type someConfig struct {
	Thing string
}

func (someConfig) Validate(path string) ([]string, []string, error) {
	return nil, nil, errors.New("fail")
}

func TestValidationErrorOnReconfigure(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	badConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:                "test",
				API:                 base.API,
				Model:               resource.DefaultModelFamily.WithModel("random"),
				ConvertedAttributes: someConfig{},
			},
		},
		Services: []resource.Config{
			{
				Name:                "fake1",
				API:                 navigation.API,
				ConvertedAttributes: someConfig{},
			},
		},
		Remotes: []config.Remote{{
			Name:     "remote",
			Insecure: true,
			Address:  "",
		}},
		Cloud: &config.Cloud{},
	}
	r := setupLocalRobot(t, ctx, badConfig, logger)

	// Test Component Error
	name := base.Named("test")
	noBase, err := r.ResourceByName(name)
	test.That(
		t,
		err,
		test.ShouldBeError,
		resource.NewNotAvailableError(name, errors.New("resource config validation error: fail")),
	)
	test.That(t, noBase, test.ShouldBeNil)
	// Test Service Error
	s, err := r.ResourceByName(navigation.Named("fake1"))
	test.That(t, s, test.ShouldBeNil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "resource rdk:service:navigation/fake1 not available")
	// Test Remote Error
	rem, ok := r.RemoteByName("remote")
	test.That(t, rem, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeFalse)
}

func TestConfigStartsInvalidReconfiguresValid(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	badConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:                "test",
				API:                 base.API,
				Model:               fakeModel,
				ConvertedAttributes: someConfig{},
			},
		},
		Services: []resource.Config{
			{
				Name:                "fake1",
				API:                 datamanager.API,
				ConvertedAttributes: someConfig{},
			},
		},
		Remotes: []config.Remote{{
			Name:     "remote",
			Insecure: true,
			Address:  "",
		}},
	}
	test.That(t, badConfig.Ensure(false, logger), test.ShouldBeNil)
	r := setupLocalRobot(t, ctx, badConfig, logger)

	options1, _, addr1 := robottestutils.CreateBaseOptionsAndListener(t)
	err := r.StartWeb(context.Background(), options1)
	test.That(t, err, test.ShouldBeNil)

	goodConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "test",
				API:   base.API,
				Model: fakeModel,
				// Added to force a component reconfigure.
				Attributes: rutils.AttributeMap{"version": 1},
			},
		},
		Services: []resource.Config{
			{
				Name:  "fake1",
				API:   datamanager.API,
				Model: resource.DefaultServiceModel,
				// Added to force a service reconfigure.
				Attributes:          rutils.AttributeMap{"version": 1},
				ConvertedAttributes: &builtin.Config{},
			},
		},
		Remotes: []config.Remote{{
			Name:     "remote",
			Insecure: true,
			Address:  addr1,
		}},
	}
	test.That(t, goodConfig.Ensure(false, logger), test.ShouldBeNil)

	// Test Component Error
	name := base.Named("test")
	noBase, err := base.FromProvider(r, "test")
	test.That(
		t,
		err,
		test.ShouldBeError,
		resource.NewNotAvailableError(name, errors.New("resource config validation error: fail")),
	)
	test.That(t, noBase, test.ShouldBeNil)
	// Test Service Error
	s, err := r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, s, test.ShouldBeNil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "resource rdk:service:data_manager/fake1 not available")
	// Test Remote Error
	rem, ok := r.RemoteByName("remote")
	test.That(t, rem, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeFalse)

	r.Reconfigure(ctx, goodConfig)
	// Test Component Valid
	noBase, err = base.FromProvider(r, "test")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, noBase, test.ShouldNotBeNil)
	// Test Service Valid
	s, err = r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, s, test.ShouldNotBeNil)
	// Test Remote Valid
	rem, ok = r.RemoteByName("remote")
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, rem, test.ShouldNotBeNil)
}

func TestConfigStartsValidReconfiguresInvalid(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	armConfig := resource.Config{
		Name:  "arm1",
		API:   arm.API,
		Model: fakeModel,
		ConvertedAttributes: &fake.Config{
			ModelFilePath: "../../components/arm/kinematics/fake.json",
		},
	}
	cfg := config.Config{
		Components: []resource.Config{armConfig},
	}

	robotRemote := setupLocalRobot(t, ctx, &cfg, logger)
	options1, _, addr1 := robottestutils.CreateBaseOptionsAndListener(t)
	err := robotRemote.StartWeb(context.Background(), options1)
	test.That(t, err, test.ShouldBeNil)

	goodConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "test",
				API:   base.API,
				Model: fakeModel,
			},
		},
		Services: []resource.Config{
			{
				Name:                "fake1",
				API:                 datamanager.API,
				Model:               resource.DefaultServiceModel,
				ConvertedAttributes: &builtin.Config{},
			},
		},
		Remotes: []config.Remote{{
			Name:     "remote",
			Insecure: true,
			Address:  addr1,
		}},
	}
	test.That(t, goodConfig.Ensure(false, logger), test.ShouldBeNil)
	r := setupLocalRobot(t, ctx, goodConfig, logger)

	badConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "test",
				API:   base.API,
				Model: fakeModel,
				// Added to force a component reconfigure.
				Attributes:          rutils.AttributeMap{"version": 1},
				ConvertedAttributes: someConfig{},
			},
		},
		Services: []resource.Config{
			{
				Name: "fake1",
				API:  datamanager.API,
				// Added to force a service reconfigure.
				Attributes:          rutils.AttributeMap{"version": 1},
				ConvertedAttributes: someConfig{},
			},
		},
		Remotes: []config.Remote{{
			Name:     "remote",
			Insecure: true,
			Address:  "",
		}},
	}
	test.That(t, badConfig.Ensure(false, logger), test.ShouldBeNil)
	// Test Component Valid
	noBase, err := base.FromProvider(r, "test")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, noBase, test.ShouldNotBeNil)
	// Test Service Valid
	s, err := r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, s, test.ShouldNotBeNil)
	// Test Remote Valid
	rem, ok := r.RemoteByName("remote")
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, rem, test.ShouldNotBeNil)

	r.Reconfigure(ctx, badConfig)
	// Test Component Error
	name := base.Named("test")
	noBase, err = base.FromProvider(r, "test")
	test.That(
		t,
		err,
		test.ShouldBeError,
		resource.NewNotAvailableError(name, errors.New("resource config validation error: fail")),
	)
	test.That(t, noBase, test.ShouldBeNil)
	// Test Service Error
	s, err = r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, s, test.ShouldBeNil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "resource rdk:service:data_manager/fake1 not available")
	// Test Remote Error
	rem, ok = r.RemoteByName("remote")
	test.That(t, rem, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeFalse)
}

func TestResourceStartsOnReconfigure(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	badConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "fake0",
				API:   base.API,
				Model: resource.DefaultModelFamily.WithModel("random"),
			},
		},
		Services: []resource.Config{
			{
				Name: "fake1",
			},
		},
	}
	test.That(t, badConfig.Ensure(false, logger), test.ShouldBeNil)

	goodConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "fake0",
				API:   base.API,
				Model: fakeModel,
			},
		},
		Services: []resource.Config{
			{
				Name:                "fake1",
				API:                 datamanager.API,
				Model:               resource.DefaultServiceModel,
				ConvertedAttributes: &builtin.Config{},
			},
		},
	}
	test.That(t, goodConfig.Ensure(false, logger), test.ShouldBeNil)
	r := setupLocalRobot(t, ctx, badConfig, logger)

	noBase, err := r.ResourceByName(base.Named("fake0"))
	test.That(
		t,
		err,
		test.ShouldBeError,
		resource.NewNotAvailableError(
			base.Named("fake0"),
			errors.New(`resource build error: unknown resource type: API rdk:component:base with model rdk:builtin:random not registered; `+
				`There may be no module in config that provides this model`),
		),
	)
	test.That(t, noBase, test.ShouldBeNil)

	noSvc, err := r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, err, test.ShouldBeError, nodeNotFoundError("fake1", datamanager.API))
	test.That(t, noSvc, test.ShouldBeNil)

	r.Reconfigure(ctx, goodConfig)

	yesBase, err := r.ResourceByName(base.Named("fake0"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, yesBase, test.ShouldNotBeNil)

	yesSvc, err := r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, yesSvc, test.ShouldNotBeNil)
}

func TestConfigPackages(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	fakePackageServer, err := putils.NewFakePackageServer(ctx, logger)
	test.That(t, err, test.ShouldBeNil)
	defer utils.UncheckedErrorFunc(fakePackageServer.Shutdown)

	// Isolate package storage to a temp home dir (via WithViamHomeDir below) so this test
	// doesn't touch the real home directory. Packages are stored under <homeDir>/packages.
	viamHomeDir := t.TempDir()

	robotConfig := &config.Config{
		Packages: []config.PackageConfig{
			{
				Name:    "some-name-1",
				Package: "package-1",
				Version: "v1",
			},
		},
		Cloud: &config.Cloud{
			AppAddress: fmt.Sprintf("http://%s", fakePackageServer.Addr().String()),
		},
	}

	r := setupLocalRobot(t, ctx, robotConfig, logger, WithViamHomeDir(viamHomeDir))

	_, err = r.PackageManager().PackagePath("some-name-1")
	test.That(t, err, test.ShouldEqual, packages.ErrPackageMissing)

	robotConfig2 := &config.Config{
		Packages: []config.PackageConfig{
			{
				Name:    "some-name-1",
				Package: "package-1",
				Version: "v1",
				Type:    "ml_model",
			},
			{
				Name:    "some-name-2",
				Package: "package-2",
				Version: "v2",
				Type:    "ml_model",
			},
		},
		Cloud: &config.Cloud{
			AppAddress: fmt.Sprintf("http://%s", fakePackageServer.Addr().String()),
		},
	}

	fakePackageServer.StorePackage(robotConfig2.Packages...)
	r.Reconfigure(ctx, robotConfig2)

	packagesDir := path.Join(viamHomeDir, config.PackagesDirName)
	path1, err := r.PackageManager().PackagePath("some-name-1")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, path1, test.ShouldEqual, path.Join(packagesDir, "data", "ml_model", "package-1-v1"))

	path2, err := r.PackageManager().PackagePath("some-name-2")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, path2, test.ShouldEqual, path.Join(packagesDir, "data", "ml_model", "package-2-v2"))
}

// createTarballModule builds the test module and packages it with a meta.json into a
// local tarball module, returning the tarball's path. If firstRunScript is non-empty it
// is included as a first_run script in the tarball.
func createTarballModule(t *testing.T, firstRunScript string) string {
	t.Helper()
	exePath := rtestutils.BuildTempModule(t, "module/testmodule")

	tarballPath := filepath.Join(t.TempDir(), "tarball-module.tar.gz")
	tarball, err := os.Create(tarballPath)
	test.That(t, err, test.ShouldBeNil)
	gzWriter := gzip.NewWriter(tarball)
	tarWriter := tar.NewWriter(gzWriter)

	writeFile := func(name string, contents []byte, mode int64) {
		err := tarWriter.WriteHeader(&tar.Header{Name: name, Size: int64(len(contents)), Mode: mode})
		test.That(t, err, test.ShouldBeNil)
		_, err = tarWriter.Write(contents)
		test.That(t, err, test.ShouldBeNil)
	}
	exeBytes, err := os.ReadFile(exePath)
	test.That(t, err, test.ShouldBeNil)
	writeFile("testmodule", exeBytes, 0o755)
	meta := `{"entrypoint": "testmodule"}`
	if firstRunScript != "" {
		meta = `{"entrypoint": "testmodule", "first_run": "first_run.sh"}`
		writeFile("first_run.sh", []byte(firstRunScript), 0o755)
	}
	writeFile("meta.json", []byte(meta), 0o644)

	test.That(t, tarWriter.Close(), test.ShouldBeNil)
	test.That(t, gzWriter.Close(), test.ShouldBeNil)
	test.That(t, tarball.Close(), test.ShouldBeNil)
	return tarballPath
}

func TestMachineStatusPackages(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	fakePackageServer, err := putils.NewFakePackageServer(ctx, logger)
	test.That(t, err, test.ShouldBeNil)
	defer utils.UncheckedErrorFunc(fakePackageServer.Shutdown)

	viamHomeDir := t.TempDir()

	robotConfig := &config.Config{
		Packages: []config.PackageConfig{
			{
				Name:    "some-name-1",
				Package: "package-1",
				Version: "v1",
				Type:    "ml_model",
			},
			{
				Name:    "some-name-2",
				Package: "package-2",
				Version: "v2",
				Type:    "slam_map",
			},
			{
				Name:    "some-name-3",
				Package: "package-3",
				Version: "v3",
				Type:    "module",
			},
		},
		Modules: []config.Module{
			{
				Name:    "tarball-module",
				Type:    config.ModuleTypeLocal,
				ExePath: createTarballModule(t, ""),
			},
		},
		Cloud: &config.Cloud{
			AppAddress: fmt.Sprintf("http://%s", fakePackageServer.Addr().String()),
		},
	}
	fakePackageServer.StorePackage(robotConfig.Packages...)

	r := setupLocalRobot(t, ctx, robotConfig, logger, WithViamHomeDir(viamHomeDir))

	// The three cloud packages downloaded successfully and the local tarball module was
	// unpacked as a synthetic package; expect a Ready status with fully-populated fields
	// for each.
	mStatus, err := r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(mStatus.Packages), test.ShouldEqual, 4)

	pkgStatuses := make(map[string]packages.PackageStatus, len(mStatus.Packages))
	for _, pkgStatus := range mStatus.Packages {
		pkgStatuses[pkgStatus.Name] = pkgStatus
	}

	for _, exp := range []struct {
		name    string
		version string
		pkgType config.PackageType
	}{
		{"some-name-1", "v1", config.PackageTypeMlModel},
		{"some-name-2", "v2", config.PackageTypeSlamMap},
		{"some-name-3", "v3", config.PackageTypeModule},
		// Local modules with no explicit version get a default synthetic version.
		{"synthetic-tarball-module", "0.0.0", config.PackageTypeModule},
	} {
		pkgStatus, ok := pkgStatuses[exp.name]
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, pkgStatus.State, test.ShouldEqual, packages.PackageStateReady)
		test.That(t, pkgStatus.Type, test.ShouldEqual, exp.pkgType)
		test.That(t, pkgStatus.Version, test.ShouldEqual, exp.version)
		test.That(t, pkgStatus.Error, test.ShouldBeEmpty)
		test.That(t, pkgStatus.LastUpdated.IsZero(), test.ShouldBeFalse)
		// Local tarball modules report the on-disk tarball size as already fully
		// "downloaded"; cloud packages report their download progress. Both should
		// show a complete download here.
		test.That(t, pkgStatus.TotalBytes, test.ShouldBeGreaterThan, 0)
		test.That(t, pkgStatus.BytesDownloaded, test.ShouldEqual, pkgStatus.TotalBytes)
	}

	// Reconfigure with an additional package whose download will fail its checksum;
	// its status should report the failure while the healthy packages stay Ready.
	robotConfig2 := &config.Config{
		Packages: append(robotConfig.Packages, config.PackageConfig{
			Name:    "some-name-4",
			Package: "package-4",
			Version: "v4",
			Type:    "ml_model",
		}),
		Modules: robotConfig.Modules,
		Cloud:   robotConfig.Cloud,
	}
	fakePackageServer.StorePackage(robotConfig2.Packages...)
	fakePackageServer.SetInvalidChecksum(true)

	r.Reconfigure(ctx, robotConfig2)

	mStatus, err = r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(mStatus.Packages), test.ShouldEqual, 5)

	pkgStatuses = make(map[string]packages.PackageStatus, len(mStatus.Packages))
	for _, pkgStatus := range mStatus.Packages {
		pkgStatuses[pkgStatus.Name] = pkgStatus
	}

	for _, name := range []string{"some-name-1", "some-name-2", "some-name-3", "synthetic-tarball-module"} {
		pkgStatus, ok := pkgStatuses[name]
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, pkgStatus.State, test.ShouldEqual, packages.PackageStateReady)
		test.That(t, pkgStatus.Error, test.ShouldBeEmpty)
	}

	failedStatus, ok := pkgStatuses["some-name-4"]
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, failedStatus.State, test.ShouldEqual, packages.PackageStateFailed)
	test.That(t, failedStatus.Error, test.ShouldContainSubstring, "failed to decode expected checksum")
	test.That(t, failedStatus.Version, test.ShouldEqual, "v4")

	// The checksum failure is transient: once the server serves valid checksums again, the
	// next sync retries the download. The package should become Ready with its error cleared.
	fakePackageServer.SetInvalidChecksum(false)
	r.Reconfigure(ctx, robotConfig2)

	mStatus, err = r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(mStatus.Packages), test.ShouldEqual, 5)

	pkgStatuses = make(map[string]packages.PackageStatus, len(mStatus.Packages))
	for _, pkgStatus := range mStatus.Packages {
		pkgStatuses[pkgStatus.Name] = pkgStatus
	}

	recoveredStatus, ok := pkgStatuses["some-name-4"]
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, recoveredStatus.State, test.ShouldEqual, packages.PackageStateReady)
	test.That(t, recoveredStatus.Error, test.ShouldBeEmpty)
	test.That(t, recoveredStatus.TotalBytes, test.ShouldBeGreaterThan, 0)
	test.That(t, recoveredStatus.BytesDownloaded, test.ShouldEqual, recoveredStatus.TotalBytes)

	// Reconfigure with no packages or modules; all statuses should be pruned.
	robotConfig3 := &config.Config{
		Cloud: robotConfig.Cloud,
	}
	r.Reconfigure(ctx, robotConfig3)

	mStatus, err = r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mStatus.Packages, test.ShouldBeEmpty)
}

func TestMachineStatusPackageFirstRun(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// The first_run script connects to this listener and blocks until the test writes a
	// line back, holding the module's package in the first-run state.
	//nolint: noctx
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	defer listener.Close()
	listenerPort := listener.Addr().(*net.TCPAddr).Port
	firstRunScript := fmt.Sprintf(`#!/usr/bin/env bash
exec 3<>/dev/tcp/127.0.0.1/%d
read <&3
exit 0
`, listenerPort)

	r := setupLocalRobot(t, ctx, &config.Config{}, logger, WithViamHomeDir(t.TempDir()))

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "tarball-module",
				Type:    config.ModuleTypeLocal,
				ExePath: createTarballModule(t, firstRunScript),
			},
		},
	}

	// Reconfigure in a goroutine so the package's first-run state is observable while the
	// first_run script blocks.
	reconfigureDone := make(chan struct{})
	go func() {
		defer close(reconfigureDone)
		r.Reconfigure(ctx, cfg)
	}()

	// Accepting a connection means the first_run script is executing.
	conn, err := listener.Accept()
	test.That(t, err, test.ShouldBeNil)

	mStatus, err := r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(mStatus.Packages), test.ShouldEqual, 1)
	test.That(t, mStatus.Packages[0].Name, test.ShouldEqual, "synthetic-tarball-module")
	test.That(t, mStatus.Packages[0].State, test.ShouldEqual, packages.PackageStateFirstRun)
	test.That(t, mStatus.Packages[0].Error, test.ShouldBeEmpty)

	// Release the first_run script and let reconfiguration finish; the package should
	// transition to the ready state.
	_, err = conn.Write([]byte("done\n"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, conn.Close(), test.ShouldBeNil)
	<-reconfigureDone

	mStatus, err = r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(mStatus.Packages), test.ShouldEqual, 1)
	test.That(t, mStatus.Packages[0].Name, test.ShouldEqual, "synthetic-tarball-module")
	test.That(t, mStatus.Packages[0].State, test.ShouldEqual, packages.PackageStateReady)
	test.That(t, mStatus.Packages[0].Error, test.ShouldBeEmpty)
}

func TestMachineStatusPackageFirstRunFailure(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	// The first_run script reports in, waits for the test, then exits with the status the
	// test sends, so each attempt's in-progress state can be observed.
	//nolint: noctx
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	defer listener.Close()
	firstRunScript := fmt.Sprintf(`#!/usr/bin/env bash
exec 3<>/dev/tcp/127.0.0.1/%d
read code <&3
exit "$code"
`, listener.Addr().(*net.TCPAddr).Port)
	tarballPath := createTarballModule(t, firstRunScript)

	fakePackageServer, err := putils.NewFakePackageServer(ctx, logger)
	test.That(t, err, test.ShouldBeNil)
	defer utils.UncheckedErrorFunc(fakePackageServer.Shutdown)
	test.That(t, fakePackageServer.SetPackageTarball(tarballPath), test.ShouldBeNil)

	for _, tc := range []struct {
		name string
		cfg  func() *config.Config
	}{
		{
			name: "local tarball",
			cfg: func() *config.Config {
				return &config.Config{Modules: []config.Module{
					{Name: "tarball-module", Type: config.ModuleTypeLocal, ExePath: tarballPath},
				}}
			},
		},
		{
			name: "registry",
			cfg: func() *config.Config {
				pkg := config.PackageConfig{Name: "m_org_test", Package: "org/test", Version: "0.0.1", Type: config.PackageTypeModule}
				fakePackageServer.StorePackage(pkg)
				pkgDir := pkg.LocalDataDirectory(config.DefaultPackagesDir())
				return &config.Config{
					Packages: []config.PackageConfig{pkg},
					Modules: []config.Module{
						{Name: "org_test", Type: config.ModuleTypeRegistry, ExePath: filepath.Join(pkgDir, "testmodule")},
					},
					Cloud: &config.Cloud{AppAddress: fmt.Sprintf("http://%s", fakePackageServer.Addr().String())},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Registry modules are matched to packages under the global packages dir, so point
			// it at this robot's home.
			homeDir := t.TempDir()
			origViamDotDir := rutils.ViamDotDir
			rutils.ViamDotDir = homeDir
			t.Cleanup(func() { rutils.ViamDotDir = origViamDotDir })
			cfg := tc.cfg()
			r := setupLocalRobot(t, ctx, &config.Config{Cloud: cfg.Cloud}, logger, WithViamHomeDir(homeDir))

			packageStatus := func() packages.PackageStatus {
				t.Helper()
				mStatus, err := r.MachineStatus(ctx)
				test.That(t, err, test.ShouldBeNil)
				test.That(t, len(mStatus.Packages), test.ShouldEqual, 1)
				return mStatus.Packages[0]
			}

			// attempt runs one reconfigure; check sees the status while first run is executing.
			attempt := func(exitCode string, check func(packages.PackageStatus)) {
				t.Helper()
				reconfigureDone := make(chan struct{})
				go func() {
					defer close(reconfigureDone)
					r.Reconfigure(ctx, cfg)
				}()
				conn, err := listener.Accept()
				test.That(t, err, test.ShouldBeNil)
				// Closing unblocks the script if check fails, so the test fails instead of hanging.
				defer conn.Close()
				check(packageStatus())
				_, err = conn.Write([]byte(exitCode + "\n"))
				test.That(t, err, test.ShouldBeNil)
				<-reconfigureDone
			}

			attempt("1", func(s packages.PackageStatus) {
				test.That(t, s.State, test.ShouldEqual, packages.PackageStateFirstRun)
				test.That(t, s.ConsecutiveFailures, test.ShouldEqual, 0)
			})
			s := packageStatus()
			test.That(t, s.State, test.ShouldEqual, packages.PackageStateFailed)
			test.That(t, s.Error, test.ShouldContainSubstring, "exit status 1")
			test.That(t, s.ConsecutiveFailures, test.ShouldEqual, 1)

			// The retry keeps the previous error while first run executes.
			attempt("1", func(s packages.PackageStatus) {
				test.That(t, s.State, test.ShouldEqual, packages.PackageStateFirstRun)
				test.That(t, s.Error, test.ShouldContainSubstring, "exit status 1")
				test.That(t, s.ConsecutiveFailures, test.ShouldEqual, 1)
			})
			test.That(t, packageStatus().ConsecutiveFailures, test.ShouldEqual, 2)

			attempt("0", func(packages.PackageStatus) {})
			s = packageStatus()
			test.That(t, s.State, test.ShouldEqual, packages.PackageStateReady)
			test.That(t, s.Error, test.ShouldBeEmpty)
			test.That(t, s.ConsecutiveFailures, test.ShouldEqual, 0)
		})
	}
}

// removeDefaultServices removes default services and returns the removed
// services for testing purposes.
func removeDefaultServices(cfg *config.Config) []resource.Config {
	if cfg == nil {
		return nil
	}

	// Make a set of registered default services.
	registeredDefaultSvcs := make(map[resource.Name]bool)
	for _, name := range resource.DefaultServices() {
		registeredDefaultSvcs[name] = true
	}

	var defaultSvcs, nonDefaultSvcs []resource.Config
	for _, svc := range cfg.Services {
		if registeredDefaultSvcs[svc.ResourceName()] {
			defaultSvcs = append(defaultSvcs, svc)
			continue
		}
		nonDefaultSvcs = append(nonDefaultSvcs, svc)
	}

	cfg.Services = nonDefaultSvcs
	return defaultSvcs
}

func TestConfigMethod(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile complex module to avoid timeout issues when building takes too long.
	complexPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")

	r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)

	// Assert that Config method returns the default motion service.
	actualCfg := r.Config()
	defaultSvcs := removeDefaultServices(actualCfg)
	test.That(t, len(defaultSvcs), test.ShouldEqual, 0)
	for _, svc := range defaultSvcs {
		test.That(t, svc.API.SubtypeName, test.ShouldEqual,
			motion.API.SubtypeName)
	}
	test.That(t, actualCfg, test.ShouldResemble, &config.Config{})

	// Use a remote with components and services to ensure none of its resources
	// will be returned by Config.
	remoteCfg, err := config.Read(context.Background(), "data/remote_fake.json", logger, nil)
	test.That(t, err, test.ShouldBeNil)
	remoteRobot := setupLocalRobot(t, ctx, remoteCfg, logger)

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = remoteRobot.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	// Manually define mybase model, as importing it can cause double registration.
	myBaseModel := resource.NewModel("acme", "demo", "mybase")

	cfg := &config.Config{
		Cloud: &config.Cloud{},
		Modules: []config.Module{
			{
				Name:     "mod",
				ExePath:  complexPath,
				LogLevel: "info",
			},
		},
		Remotes: []config.Remote{
			{
				Name:    "foo",
				Address: addr,
			},
		},
		Components: []resource.Config{
			{
				Name:  "myBase",
				API:   base.API,
				Model: myBaseModel,
				Attributes: rutils.AttributeMap{
					"motorL": "motor1",
					"motorR": "motor2",
				},
			},
			{
				Name:                "motor1",
				API:                 motor.API,
				Model:               fakeModel,
				ConvertedAttributes: &fakemotor.Config{},
				ImplicitDependsOn:   []string{"builtin:sensors"},
			},
			{
				Name:                "motor2",
				API:                 motor.API,
				Model:               fakeModel,
				ConvertedAttributes: &fakemotor.Config{},
			},
		},
		Services: []resource.Config{
			{
				Name:                "fake1",
				API:                 datamanager.API,
				Model:               resource.DefaultServiceModel,
				ConvertedAttributes: &builtin.Config{},
				ImplicitDependsOn:   []string{"foo:builtin:data_manager"},
			},
			{
				Name:  "nav1",
				API:   navigation.API,
				Model: resource.DefaultServiceModel,
			},
		},
		Packages: []config.PackageConfig{
			{
				Name:    "some-name-1",
				Package: "package-1",
				Version: "v1",
			},
		},
		Network: config.NetworkConfig{},
		Auth:    config.AuthConfig{},
		Debug:   true,
	}

	// Create copy of expectedCfg since Reconfigure modifies cfg.
	expectedCfg := *cfg
	r.Reconfigure(ctx, cfg)

	// Assert that Config method returns expected value.
	actualCfg = r.Config()

	// Assert that default motion and sensor services are still present, but data
	// manager default service has been replaced by the "fake1" data manager service.
	defaultSvcs = removeDefaultServices(actualCfg)
	test.That(t, len(defaultSvcs), test.ShouldEqual, 0)
	for _, svc := range defaultSvcs {
		test.That(t, svc.API.SubtypeName, test.ShouldResemble, motion.API.SubtypeName)
	}

	// Manually inspect remaining service resources as ordering of config is
	// non-deterministic within slices.
	test.That(t, len(actualCfg.Services), test.ShouldEqual, 2)
	for _, svc := range actualCfg.Services {
		isFake1DM := svc.Equals(expectedCfg.Services[0])
		isBuiltinNav := svc.Equals(expectedCfg.Services[1])
		test.That(t, isFake1DM || isBuiltinNav, test.ShouldBeTrue)
	}
	actualCfg.Services = nil
	expectedCfg.Services = nil

	// Manually inspect component resources as ordering of config is
	// non-deterministic within slices
	test.That(t, len(actualCfg.Components), test.ShouldEqual, 3)
	for _, comp := range actualCfg.Components {
		isMyBase := comp.Equals(expectedCfg.Components[0])
		isMotor1 := comp.Equals(expectedCfg.Components[1])
		isMotor2 := comp.Equals(expectedCfg.Components[2])
		test.That(t, isMyBase || isMotor1 || isMotor2, test.ShouldBeTrue)
	}
	actualCfg.Components = nil
	expectedCfg.Components = nil

	// Manually inspect remote resources, modules, and processes as Equals should be used
	// (alreadyValidated will have been set to true).
	test.That(t, len(actualCfg.Remotes), test.ShouldEqual, 1)
	test.That(t, actualCfg.Remotes[0].Equals(expectedCfg.Remotes[0]), test.ShouldBeTrue)
	actualCfg.Remotes = nil
	expectedCfg.Remotes = nil
	test.That(t, len(actualCfg.Modules), test.ShouldEqual, 1)
	test.That(t, actualCfg.Modules[0].Equals(expectedCfg.Modules[0]), test.ShouldBeTrue)
	actualCfg.Modules = nil
	expectedCfg.Modules = nil

	test.That(t, actualCfg, test.ShouldResemble, &expectedCfg)
}

// The max allowed datamanager services is 1 so only one of the datamanager services
// from this config should build.
func TestCheckMaxInstanceInvalid(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	cfg := &config.Config{
		Services: []resource.Config{
			{
				Name:                "fake1",
				Model:               resource.DefaultServiceModel,
				API:                 datamanager.API,
				ConvertedAttributes: &builtin.Config{},
				DependsOn:           []string{internalcloud.InternalServiceName.String()},
			},
			{
				Name:                "fake2",
				Model:               resource.DefaultServiceModel,
				API:                 datamanager.API,
				ConvertedAttributes: &builtin.Config{},
				DependsOn:           []string{internalcloud.InternalServiceName.String()},
			},
			{
				Name:                "fake3",
				Model:               resource.DefaultServiceModel,
				API:                 datamanager.API,
				ConvertedAttributes: &builtin.Config{},
				DependsOn:           []string{internalcloud.InternalServiceName.String()},
			},
		},
		Components: []resource.Config{
			{
				// Distinct from the data_manager service names above: resource names must be
				// unique across the machine regardless of type.
				Name:                "fakeArm1",
				Model:               fake.Model,
				API:                 arm.API,
				ConvertedAttributes: &fake.Config{},
			},
			{
				Name:                "fakeArm2",
				Model:               fake.Model,
				API:                 arm.API,
				ConvertedAttributes: &fake.Config{},
			},
		},
	}
	r := setupLocalRobot(t, context.Background(), cfg, logger)
	maxInstance := 0
	for _, name := range r.ResourceNames() {
		if name.API == datamanager.API {
			maxInstance++
		}
	}
	test.That(t, maxInstance, test.ShouldEqual, 1)
	numInstances := 0
	for _, name := range r.ResourceNames() {
		if name.API == arm.API {
			numInstances++
		}
	}
	test.That(t, numInstances, test.ShouldEqual, 2)
}

func TestCheckMaxInstanceSkipRemote(t *testing.T) {
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)

	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	remoteConfig := setupLocalRobot(t, ctx, &config.Config{
		Services: []resource.Config{
			{
				Name:                "fake1",
				Model:               resource.DefaultServiceModel,
				API:                 datamanager.API,
				ConvertedAttributes: &builtin.Config{},
				DependsOn:           []string{internalcloud.InternalServiceName.String()},
			},
		},
	}, logger)

	err := remoteConfig.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	otherConfig := &config.Config{
		Services: []resource.Config{
			{
				Name:                "fake2",
				Model:               resource.DefaultServiceModel,
				API:                 datamanager.API,
				ConvertedAttributes: &builtin.Config{},
				DependsOn:           []string{internalcloud.InternalServiceName.String()},
			},
		},
		Remotes: []config.Remote{
			{
				Name:                      "remote",
				Address:                   addr,
				AssociatedResourceConfigs: []resource.AssociatedResourceConfig{},
			},
		},
	}

	r := setupLocalRobot(t, ctx, otherConfig, logger)

	maxInstance := 0
	for _, name := range r.ResourceNames() {
		if name.API == datamanager.API {
			maxInstance++
		}
	}
	test.That(t, maxInstance, test.ShouldEqual, 2)

	_, err = r.ResourceByName(datamanager.Named("fake1"))
	test.That(t, err, test.ShouldBeNil)
}

func TestDependentResources(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	cfg := &config.Config{
		Components: []resource.Config{
			{
				Name:  "b",
				Model: fakeModel,
				API:   base.API,
			},
			{
				Name:                "m",
				Model:               fakeModel,
				API:                 motor.API,
				DependsOn:           []string{"b"},
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:                "m1",
				Model:               fakeModel,
				API:                 motor.API,
				DependsOn:           []string{"m"},
				ConvertedAttributes: &fakemotor.Config{},
			},
		},
		Services: []resource.Config{
			{
				Name:      "s",
				Model:     fakeModel,
				API:       slam.API,
				DependsOn: []string{"b"},
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// Assert that removing base 'b' removes motors 'm' and 'm1' and slam service 's'.
	cfg2 := &config.Config{
		Components: []resource.Config{
			{
				Name:                "m",
				Model:               fakeModel,
				API:                 motor.API,
				DependsOn:           []string{"b"},
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:                "m1",
				Model:               fakeModel,
				API:                 motor.API,
				DependsOn:           []string{"m"},
				ConvertedAttributes: &fakemotor.Config{},
			},
		},
		Services: []resource.Config{
			{
				Name:      "s",
				Model:     fakeModel,
				API:       slam.API,
				DependsOn: []string{"b"},
			},
		},
	}
	r.Reconfigure(ctx, cfg2)

	res, err := r.ResourceByName(base.Named("b"))
	test.That(t, err, test.ShouldBeError,
		nodeNotFoundError("b", base.API))
	test.That(t, res, test.ShouldBeNil)
	res, err = r.ResourceByName(motor.Named("m"))
	test.That(t, err, test.ShouldBeError,
		nodeNotFoundError("m", motor.API))
	test.That(t, res, test.ShouldBeNil)
	res, err = r.ResourceByName(motor.Named("m1"))
	test.That(t, err, test.ShouldBeError,
		nodeNotFoundError("m1", motor.API))
	test.That(t, res, test.ShouldBeNil)
	res, err = r.ResourceByName(slam.Named("s"))
	test.That(t, err, test.ShouldBeError,
		nodeNotFoundError("s", slam.API))
	test.That(t, res, test.ShouldBeNil)

	// Assert that adding base 'b' back re-adds 'm' and 'm1' and slam service 's'.
	r.Reconfigure(ctx, cfg)

	_, err = r.ResourceByName(base.Named("b"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(motor.Named("m"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(motor.Named("m1"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(slam.Named("s"))
	test.That(t, err, test.ShouldBeNil)
}

func TestSlowShutdownTicker(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	t.Setenv("VIAM_TESTMODULE_SLOW_CLOSE", "5s")
	slowModel := resource.NewModel("rdk", "test", "slow")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")
	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: slowModel,
				API:   generic.API,
				Attributes: rutils.AttributeMap{
					"config_duration": "5s",
				},
			},
		},
	}

	r, err := New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)

	r.Close(ctx)

	// Assert that if a module is taking a while to close, we will see slow logger messages.
	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Waiting for resource to close").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 1)
		test.That(tb, logs.FilterMessage("Waiting for module to complete shutdown").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 1)
	})
}

func TestOrphanedResources(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	complexPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")
	simplePath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	gizmoModel := resource.NewModel("acme", "demo", "mygizmo")
	summationModel := resource.NewModel("acme", "demo", "mysum")
	gizmoAPI := resource.APINamespace("acme").WithComponentType("gizmo")
	summationAPI := resource.APINamespace("acme").WithServiceType("summation")
	helperModel := resource.NewModel("rdk", "test", "helper")

	r := setupLocalRobot(t, ctx, &config.Config{}, logger)

	t.Run("manual reconfiguration", func(t *testing.T) {
		cfg := &config.Config{
			Modules: []config.Module{
				{
					Name:    "mod",
					ExePath: complexPath,
				},
			},
			Components: []resource.Config{
				{
					Name:  "g",
					Model: gizmoModel,
					API:   gizmoAPI,
					Attributes: rutils.AttributeMap{
						"arg1": "foo",
					},
				},
			},
			Services: []resource.Config{
				{
					Name:  "s",
					Model: summationModel,
					API:   summationAPI,
				},
			},
		}
		r.Reconfigure(ctx, cfg)

		// Assert that reconfiguring module 'mod' to a new module that does not
		// handle old resources removes modular component 'g' and modular service
		// 's'.
		cfg2 := &config.Config{
			Modules: []config.Module{
				{
					Name:    "mod",
					ExePath: simplePath,
				},
			},
			Components: []resource.Config{
				{
					Name:  "g",
					Model: gizmoModel,
					API:   gizmoAPI,
					Attributes: rutils.AttributeMap{
						"arg1": "foo",
					},
				},
			},
			Services: []resource.Config{
				{
					Name:  "s",
					Model: summationModel,
					API:   summationAPI,
				},
			},
		}
		r.Reconfigure(ctx, cfg2)

		res, err := r.ResourceByName(gizmoapi.Named("g"))
		test.That(t, err, test.ShouldBeError,
			resource.NewNotAvailableError(
				gizmoapi.Named("g"),
				errors.New(`resource build error: unknown resource type: API acme:component:gizmo with model acme:demo:mygizmo not registered; `+
					`There may be no module in config that provides this model`),
			),
		)
		test.That(t, res, test.ShouldBeNil)
		res, err = r.ResourceByName(summationapi.Named("s"))
		test.That(t, err, test.ShouldBeError,
			resource.NewNotAvailableError(
				summationapi.Named("s"),
				errors.New(`resource build error: unknown resource type: API acme:service:summation with model acme:demo:mysum not registered; `+
					`There may be no module in config that provides this model`),
			),
		)
		test.That(t, res, test.ShouldBeNil)

		// Remove module entirely.
		cfg3 := &config.Config{
			Components: []resource.Config{
				{
					Name:  "g",
					Model: gizmoModel,
					API:   gizmoAPI,
					Attributes: rutils.AttributeMap{
						"arg1": "foo",
					},
				},
			},
			Services: []resource.Config{
				{
					Name:  "s",
					Model: summationModel,
					API:   summationAPI,
				},
			},
		}
		r.Reconfigure(ctx, cfg3)

		// Assert that adding module 'mod' back with original executable path re-adds
		// modular component 'g' and modular service 's'.
		r.Reconfigure(ctx, cfg)

		_, err = r.ResourceByName(gizmoapi.Named("g"))
		test.That(t, err, test.ShouldBeNil)
		_, err = r.ResourceByName(summationapi.Named("s"))
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("automatic reconfiguration", func(t *testing.T) {
		cfg := &config.Config{
			Modules: []config.Module{
				{
					Name:    "mod",
					ExePath: testPath,
				},
			},
			Components: []resource.Config{
				{
					Name:  "h",
					Model: helperModel,
					API:   generic.API,
				},
			},
		}
		r.Reconfigure(ctx, cfg)

		h, err := r.ResourceByName(generic.Named("h"))
		test.That(t, err, test.ShouldBeNil)

		// Assert that removing testmodule binary and killing testmodule orphans
		// helper 'h' after the first restart attempt
		err = os.Rename(testPath, testPath+".disabled")
		test.That(t, err, test.ShouldBeNil)
		_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

		// Wait for restart attempt in logs.
		testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessage("Error while restarting crashed module").Len(),
				test.ShouldBeGreaterThanOrEqualTo, 1)
		})

		// Check that h is still present but commands fail
		h, err = r.ResourceByName(generic.Named("h"))
		test.That(t, err, test.ShouldBeNil)
		_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
		test.That(t, err, test.ShouldNotBeNil)

		// Assert that restoring the testmodule binary makes h start working again
		// after the auto-restart code succeeds. This can take a while: the restart
		// loop only retries every oueRestartInterval (5s), and a freshly-forked
		// module process can be slow to start listening on its socket when the CI
		// machine is under load, so allow a generous window here to avoid flakiness.
		err = os.Rename(testPath+".disabled", testPath)
		test.That(t, err, test.ShouldBeNil)
		testutils.WaitForAssertionWithSleep(t, time.Second, 100, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessage("Module resources to be re-added after module restart").Len(),
				test.ShouldEqual, 1)
		})

		// The log above is emitted before the orphaned resources are actually
		// re-added, so poll until 'h' is usable again.
		testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
			tb.Helper()
			res, err := r.ResourceByName(generic.Named("h"))
			test.That(tb, err, test.ShouldBeNil)
			if err != nil {
				return
			}
			h = res
			_, err = res.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
			test.That(tb, err, test.ShouldBeNil)
		})

		// Assert that replacing testmodule binary with disguised simplemodule
		// binary and killing testmodule orphans helper 'h' (not reachable), as
		// simplemodule binary cannot manage helper 'h'.
		tmpPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
		err = os.Rename(tmpPath, testPath)
		test.That(t, err, test.ShouldBeNil)
		_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

		// Wait for the new restart attempt in logs. This is the second such log:
		// the first came from the successful testmodule restart above, so we must
		// wait for the count to reach 2 to know the disguised-simplemodule restart
		// has actually happened. As above, this restart can take tens of seconds
		// on a loaded CI machine, so keep the window generous.
		testutils.WaitForAssertionWithSleep(t, time.Second, 100, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessage("Module resources to be re-added after module restart").Len(),
				test.ShouldBeGreaterThanOrEqualTo, 2)
		})

		// simplemodule cannot manage helper 'h', so the reconfigure triggered by
		// the restart should orphan it and make it unavailable. Poll until this
		// happens rather than relying on a fixed sleep.
		testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
			tb.Helper()
			_, err := r.ResourceByName(generic.Named("h"))
			test.That(tb, err, test.ShouldNotBeNil)
			if err == nil {
				return
			}
			test.That(tb, err.Error(), test.ShouldContainSubstring, `resource rdk:component:generic/h not available`)
		})

		// Also assert that testmodule's resources were deregistered.
		_, ok := resource.LookupRegistration(generic.API, helperModel)
		test.That(t, ok, test.ShouldBeFalse)
		testMotorModel := resource.NewModel("rdk", "test", "motor")
		_, ok = resource.LookupRegistration(motor.API, testMotorModel)
		test.That(t, ok, test.ShouldBeFalse)
	})
}

func TestCrashedModuleModelReregisteredAfterRecovery(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	helperModel := resource.NewModel("rdk", "test", "helper")

	r := setupLocalRobot(t, ctx, &config.Config{}, logger)

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
		},
	}
	r.Reconfigure(ctx, cfg)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)

	// Assert that removing testmodule binary and killing testmodule orphans
	// helper 'h' after the first restart attempt
	err = os.Rename(testPath, testPath+".disabled")
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	// Wait for restart attempt in logs.
	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Error while restarting crashed module").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 1)
	})

	// Also assert that testmodule's resources were deregistered.
	_, ok := resource.LookupRegistration(generic.API, helperModel)
	test.That(t, ok, test.ShouldBeFalse)

	// Check that h is still present but commands fail
	h, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldNotBeNil)

	// Assert that restoring the testmodule binary makes h start working again
	// after the auto-restart code succeeds. This can take a while: the restart
	// loop only retries every oueRestartInterval (5s), and a freshly-forked
	// module process can be slow to start listening on its socket when the CI
	// machine is under load, so allow a generous window here to avoid flakiness.
	err = os.Rename(testPath+".disabled", testPath)
	test.That(t, err, test.ShouldBeNil)
	testutils.WaitForAssertionWithSleep(t, time.Second, 100, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Module resources to be re-added after module restart").Len(),
			test.ShouldEqual, 1)
	})

	h, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	// Also assert that testmodule's resources were reregistered and
	// test that a new resource in the config gets built successfully.
	_, ok = resource.LookupRegistration(generic.API, helperModel)
	test.That(t, ok, test.ShouldBeTrue)

	cfg2 := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h2",
				Model: helperModel,
				API:   generic.API,
			},
		},
	}
	r.Reconfigure(ctx, cfg2)
	h, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
}

var (
	doodadModel = resource.DefaultModelFamily.WithModel("mydoodad")
	doodadAPI   = resource.APINamespaceRDK.WithComponentType("doodad")
)

// doodad is an RDK-built component that depends on a modular gizmo.
type doodad struct {
	resource.Named
	resource.AlwaysRebuild
	resource.TriviallyCloseable
	gizmo gizmoapi.Gizmo
}

// doThroughGizmo calls the underlying gizmo's DoCommand.
func (d *doodad) doThroughGizmo(ctx context.Context,
	cmd map[string]interface{},
) (map[string]interface{}, error) {
	return d.gizmo.DoCommand(ctx, cmd)
}

func TestDependentAndOrphanedResources(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	complexPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")
	simplePath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")

	// Manually define gizmo model, as importing it from mygizmo can cause double
	// registration.
	gizmoModel := resource.NewModel("acme", "demo", "mygizmo")

	// Register a doodad constructor and defer its deregistration.
	resource.RegisterComponent(doodadAPI, doodadModel, resource.Registration[resource.Resource, resource.NoNativeConfig]{
		Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (resource.Resource, error) {
			newDoodad := &doodad{
				Named: conf.ResourceName().AsNamed(),
			}
			for rName, res := range deps {
				if rName.API == gizmoapi.API {
					gizmo, ok := res.(gizmoapi.Gizmo)
					if !ok {
						return nil, fmt.Errorf("resource %s is not a gizmo", rName.Name)
					}
					newDoodad.gizmo = gizmo
				}
			}
			if newDoodad.gizmo == nil {
				return nil, fmt.Errorf("doodad %s must depend on a gizmo", conf.Name)
			}
			return newDoodad, nil
		},
	})
	defer func() {
		resource.Deregister(doodadAPI, doodadModel)
	}()

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: complexPath,
			},
		},
		Components: []resource.Config{
			{
				Name:      "g",
				API:       resource.APINamespace("acme").WithComponentType("gizmo"),
				Model:     gizmoModel,
				DependsOn: []string{"m"},
				Attributes: rutils.AttributeMap{
					"arg1": "foo",
				},
			},
			{
				Name:                "m",
				Model:               fakeModel,
				API:                 motor.API,
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:      "d",
				API:       resource.APINamespaceRDK.WithComponentType("doodad"),
				Model:     doodadModel,
				DependsOn: []string{"g"},
			},
		},
	}
	test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
	r := setupLocalRobot(t, ctx, cfg, logger)

	// Assert that reconfiguring module 'mod' to a new module that does not handle
	// 'g' removes modular component 'g' and its dependent 'd' and leaves 'm' as-is.
	cfg2 := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: simplePath,
			},
		},
		Components: []resource.Config{
			{
				Name:      "g",
				API:       resource.APINamespace("acme").WithComponentType("gizmo"),
				Model:     gizmoModel,
				DependsOn: []string{"m"},
				Attributes: rutils.AttributeMap{
					"arg1": "foo",
				},
			},
			{
				Name:                "m",
				Model:               fakeModel,
				API:                 motor.API,
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:      "d",
				API:       resource.APINamespaceRDK.WithComponentType("doodad"),
				Model:     doodadModel,
				DependsOn: []string{"g"},
			},
		},
	}
	r.Reconfigure(ctx, cfg2)

	res, err := r.ResourceByName(gizmoapi.Named("g"))
	test.That(t, err, test.ShouldBeError,
		resource.NewNotAvailableError(
			gizmoapi.Named("g"),
			errors.New(`resource build error: unknown resource type: API acme:component:gizmo with model acme:demo:mygizmo not registered; `+
				`There may be no module in config that provides this model`),
		),
	)
	test.That(t, res, test.ShouldBeNil)
	res, err = r.ResourceByName(resource.NewName(doodadAPI, "d"))
	test.That(
		t, err.Error(), test.ShouldContainSubstring,
		`resource rdk:component:doodad/d not available; reason=resource build error: dependency g is not ready yet`,
	)
	test.That(t, res, test.ShouldBeNil)
	_, err = r.ResourceByName(motor.Named("m"))
	test.That(t, err, test.ShouldBeNil)

	// Remove module entirely.
	cfg3 := &config.Config{
		Components: []resource.Config{
			{
				Name:      "g",
				API:       resource.APINamespace("acme").WithComponentType("gizmo"),
				Model:     gizmoModel,
				DependsOn: []string{"m"},
				Attributes: rutils.AttributeMap{
					"arg1": "foo",
				},
			},
			{
				Name:                "m",
				Model:               fakeModel,
				API:                 motor.API,
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:      "d",
				API:       resource.APINamespaceRDK.WithComponentType("doodad"),
				Model:     doodadModel,
				DependsOn: []string{"g"},
			},
		},
	}
	r.Reconfigure(ctx, cfg3)

	// Assert that adding module 'mod' back with original executable path re-adds
	// modular component 'd' and its dependent 'd', and that 'm' is still present.
	r.Reconfigure(ctx, cfg)

	_, err = r.ResourceByName(gizmoapi.Named("g"))
	test.That(t, err, test.ShouldBeNil)
	d, err := r.ResourceByName(resource.NewName(doodadAPI, "d"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(motor.Named("m"))
	test.That(t, err, test.ShouldBeNil)

	// Assert that doodad 'd' can make gRPC calls through underlying 'g'.
	doodadD, ok := d.(*doodad)
	test.That(t, ok, test.ShouldBeTrue)
	cmd := map[string]interface{}{"foo": "bar"}
	resp, err := doodadD.doThroughGizmo(ctx, cmd)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, resp, test.ShouldResemble, cmd)
}

func TestModuleDebugReconfigure(t *testing.T) {
	ctx := context.Background()
	// We must use an Info level observed test logger to avoid testmodule
	// inheriting debug mode from the module manager.
	logger, logs := rtestutils.NewInfoObservedTestLogger(t)

	// Precompile module to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Create robot with testmodule with LogLevel unset and assert that after two
	// seconds, "debug mode enabled" debug log is not output by testmodule.
	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	time.Sleep(2 * time.Second)
	test.That(t, logs.FilterMessageSnippet("debug mode enabled").Len(),
		test.ShouldEqual, 0)

	// Reconfigure testmodule to have a "debug" LogLevel and assert that "debug
	// mode enabled" debug log is eventually output by testmodule.
	cfg2 := &config.Config{
		Modules: []config.Module{
			{
				Name:     "mod",
				ExePath:  testPath,
				LogLevel: "debug",
			},
		},
	}
	r.Reconfigure(ctx, cfg2)

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		test.That(tb, logs.FilterMessageSnippet("debug mode enabled").Len(),
			test.ShouldEqual, 1)
	})
}

func TestResourcelessModuleRemove(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	// Precompile module to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// Reconfigure to an empty config and assert that the testmodule process
	// is stopped.
	r.Reconfigure(ctx, &config.Config{})

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		test.That(tb, logs.FilterMessageSnippet("Shutting down gracefully").Len(),
			test.ShouldEqual, 1)
	})
}

func TestKill(t *testing.T) {
	// RSDK-9722: this test will not pass in CI as the managed process's manage goroutine
	// will not return from Wait() and thus fail the goroutine leak detection.
	t.Skip()
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	// Precompile module to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	r.Kill()

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		test.That(tb, logs.FilterMessageSnippet("Killing module").Len(),
			test.ShouldEqual, 1)
	})
}

func TestCrashedModuleReconfigure(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define model, as importing it can cause double registration.
	helperModel := resource.NewModel("rdk", "test", "helper")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	_, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)

	t.Run("reconfiguration timeout", func(t *testing.T) {
		// Lower timeouts to avoid waiting for 60 seconds for reconfig and module.
		defer func() {
			test.That(t, os.Unsetenv(rutils.ResourceConfigurationTimeoutEnvVar),
				test.ShouldBeNil)
			test.That(t, os.Unsetenv(rutils.ModuleStartupTimeoutEnvVar),
				test.ShouldBeNil)
		}()
		t.Setenv(rutils.ResourceConfigurationTimeoutEnvVar, "500ms")
		t.Setenv(rutils.ModuleStartupTimeoutEnvVar, "500ms")

		// Reconfigure module to a malformed module (does not start listening).
		// Assert that "h" is removed after reconfiguration error.
		cfg.Modules[0].ExePath = rutils.ResolveFile("module/testmodule/fakemodule.sh")
		r.Reconfigure(ctx, cfg)

		testutils.WaitForAssertion(t, func(tb testing.TB) {
			test.That(t, logs.FilterMessage("error reconfiguring module").Len(), test.ShouldEqual, 1)
		})

		_, err = r.ResourceByName(generic.Named("h"))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err, test.ShouldBeError,
			resource.NewNotAvailableError(
				generic.Named("h"),
				errors.New(`resource build error: unknown resource type: API rdk:component:generic with model rdk:test:helper not registered; `+
					`May be in failing module: [mod]; There may be no module in config that provides this model`),
			),
		)
	})

	// Reconfigure module back to testmodule. Assert that 'h' is eventually
	// added back to the resource manager (the module recovers).
	cfg.Modules[0].ExePath = testPath
	r.Reconfigure(ctx, cfg)

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		_, err = r.ResourceByName(generic.Named("h"))
		test.That(tb, err, test.ShouldBeNil)
	})
}

func TestReconfigureActivityEvents(t *testing.T) {
	logger := logging.NewTestLogger(t)
	activityLogs := logging.NewObservedActivityLogger(t, logger)
	ctx := context.Background()

	cfg := &config.Config{
		Initial: true,
		Components: []resource.Config{
			{
				Name:  "b1",
				API:   base.API,
				Model: fakeModel,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger, WithDisableCompleteConfigWorker())

	// reconfigureEvents returns (event, reconfigure_type) pairs in emission order.
	reconfigureEvents := func() [][2]string {
		var events [][2]string
		for _, entry := range activityLogs.All() {
			fields := entry.ContextMap()
			if fields["activity"] != "reconfigure" {
				continue
			}
			events = append(events, [2]string{fmt.Sprint(fields["event"]), fmt.Sprint(fields["reconfigure_type"])})
		}
		return events
	}

	// The Initial config pass is a construction, even though r.initializing is not yet
	// set at pass entry (the flag lags by one pass; labels derive from newConfig.Initial).
	test.That(t, reconfigureEvents(), test.ShouldResemble, [][2]string{
		{"start", "construction"},
		{"complete", "construction"},
	})

	cfg2 := &config.Config{
		Components: []resource.Config{
			{
				Name:  "b1",
				API:   base.API,
				Model: fakeModel,
			},
			{
				Name:  "b2",
				API:   base.API,
				Model: fakeModel,
			},
		},
	}
	r.Reconfigure(ctx, cfg2)

	test.That(t, reconfigureEvents(), test.ShouldResemble, [][2]string{
		{"start", "construction"},
		{"complete", "construction"},
		{"start", "reconfiguration"},
		{"complete", "reconfiguration"},
	})

	// Terminal events carry a duration.
	for _, entry := range activityLogs.All() {
		fields := entry.ContextMap()
		if fields["activity"] == "reconfigure" && fields["event"] == "complete" {
			test.That(t, fields["duration"], test.ShouldNotBeEmpty)
			test.That(t, fields["duration_us"], test.ShouldBeGreaterThan, 0)
		}
	}
}

func TestResourceActivityEvents(t *testing.T) {
	logger := logging.NewTestLogger(t)
	activityLogs := logging.NewObservedActivityLogger(t, logger)
	ctx := context.Background()

	errMockBuild := errors.New("build failed")
	resource.RegisterComponent(
		mockAPI,
		mockModel,
		resource.Registration[resource.Resource, *mockConfig]{
			Constructor: func(
				ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
			) (resource.Resource, error) {
				if conf.ConvertedAttributes.(*mockConfig).Value < 0 {
					return nil, errMockBuild
				}
				return newMock(ctx, deps, conf, logger)
			},
		},
	)
	defer resource.Deregister(mockAPI, mockModel)

	// resourceEvents returns (activity, event, stage) triples for "m" in emission order.
	resourceEvents := func() [][3]string {
		var events [][3]string
		for _, entry := range activityLogs.All() {
			fields := entry.ContextMap()
			if fields["resource"] != mockNamed("m").String() {
				continue
			}
			stage, _ := fields["stage"].(string)
			events = append(events, [3]string{fmt.Sprint(fields["activity"]), fmt.Sprint(fields["event"]), stage})
		}
		return events
	}

	r := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{newMockConfig("m", 0, false, "")},
	}, logger, WithDisableCompleteConfigWorker())
	expected := [][3]string{
		{"resource_construct", "start", ""},
		{"resource_construct", "complete", ""},
	}
	test.That(t, resourceEvents(), test.ShouldResemble, expected)

	r.Reconfigure(ctx, &config.Config{
		Components: []resource.Config{newMockConfig("m", 0, true, "")},
	})
	expected = append(expected,
		[3]string{"resource_rebuild", "start", ""},
		[3]string{"resource_rebuild", "fail", "validate"},
	)
	test.That(t, resourceEvents(), test.ShouldResemble, expected)

	r.Reconfigure(ctx, &config.Config{
		Components: []resource.Config{newMockConfig("m", -1, false, "")},
	})
	expected = append(expected,
		[3]string{"resource_rebuild", "start", ""},
		[3]string{"resource_rebuild", "fail", "build"},
	)
	test.That(t, resourceEvents(), test.ShouldResemble, expected)
}

func TestModularResourceReconfigurationCount(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)
	activityLogs := logging.NewObservedActivityLogger(t, logger)

	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	helperModel := resource.NewModel("rdk", "test", "helper")
	otherModel := resource.NewModel("rdk", "test", "other")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
		},
		Services: []resource.Config{
			{
				Name:  "o",
				Model: otherModel,
				API:   genericservice.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// Assert that helper and other have not yet `Reconfigure`d (only constructed).
	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: h.Name()}).Len(),
		test.ShouldEqual, 1)
	o, err := r.ResourceByName(genericservice.Named("o"))
	test.That(t, err, test.ShouldBeNil)
	resp, err = o.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: o.Name()}).Len(),
		test.ShouldEqual, 1)

	cfg2 := &config.Config{
		Modules: []config.Module{
			{
				Name:     "mod",
				ExePath:  testPath,
				LogLevel: "debug",
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
		},
		Services: []resource.Config{
			{
				Name:  "o",
				Model: otherModel,
				API:   genericservice.API,
			},
		},
	}
	r.Reconfigure(ctx, cfg2)

	// Assert that helper and other have still not `Reconfigure`d after their
	// module did (only constructed in the restarted module).
	resp, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: h.Name()}).Len(),
		test.ShouldEqual, 2)
	resp, err = o.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: o.Name()}).Len(),
		test.ShouldEqual, 2)

	cfg3 := &config.Config{
		Modules: []config.Module{
			{
				Name:     "mod",
				ExePath:  testPath,
				LogLevel: "debug",
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
				Attributes: rutils.AttributeMap{
					"foo": "bar",
				},
			},
		},
		Services: []resource.Config{
			{
				Name:  "o",
				Model: otherModel,
				API:   genericservice.API,
				Attributes: rutils.AttributeMap{
					"foo": "bar",
				},
			},
		},
	}
	r.Reconfigure(ctx, cfg3)

	// Assert that helper and other `Reconfigure` once when their attributes are
	// changed.
	resp, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: h.Name()}).Len(),
		test.ShouldEqual, 2)
	resp, err = o.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: o.Name()}).Len(),
		test.ShouldEqual, 2)

	cfg4 := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
				Attributes: rutils.AttributeMap{
					"bar": "baz",
				},
			},
		},
		Services: []resource.Config{
			{
				Name:  "o",
				Model: otherModel,
				API:   genericservice.API,
				Attributes: rutils.AttributeMap{
					"bar": "baz",
				},
			},
		},
	}
	r.Reconfigure(ctx, cfg4)

	// Assert that if module is reconfigured (`LogLevel` removed), _and_ helper
	// and other are reconfigured (attributes changed), helper and other are only
	// constructed in new module process and not `Reconfigure`d.
	resp, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: h.Name()}).Len(),
		test.ShouldEqual, 3)
	resp, err = o.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: o.Name()}).Len(),
		test.ShouldEqual, 3)

	test.That(t, countActivityEvents(activityLogs, "resource_construct", "complete"), test.ShouldEqual, 6)

	// Assert that helper and other are only constructed after module
	// crash/successful restart and not `Reconfigure`d.
	_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessageSnippet("Module resources to be re-added after module restart").Len(), test.ShouldEqual, 1)
	})

	testutils.WaitForAssertionWithSleep(t, time.Second, 100, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, countActivityEvents(activityLogs, "resource_construct", "complete"), test.ShouldEqual, 8)
	})

	resp, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: h.Name()}).Len(),
		test.ShouldEqual, 4)
	resp, err = o.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldNotBeNil)
	test.That(t, logs.FilterMessageSnippet("Now constructing resource").
		FilterField(zapcore.Field{Key: "resource", Type: zapcore.StringerType, Interface: o.Name()}).Len(),
		test.ShouldEqual, 4)
}

func TestImplicitDepsAcrossModules(t *testing.T) {
	ctx := context.Background()
	logger, _ := logging.NewObservedTestLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	complexPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	myBaseModel := resource.NewModel("acme", "demo", "mybase")
	testMotorModel := resource.NewModel("rdk", "test", "motor")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "complex-module",
				ExePath: complexPath,
			},
			{
				Name:    "test-module",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "b",
				Model: myBaseModel,
				API:   base.API,
				Attributes: rutils.AttributeMap{
					"motorL": "m1",
					"motorR": "m2",
				},
			},
			{
				Name:  "m1",
				Model: testMotorModel,
				API:   motor.API,
			},
			{
				Name:  "m2",
				Model: testMotorModel,
				API:   motor.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	_, err := r.ResourceByName(base.Named("b"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(motor.Named("m1"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(motor.Named("m2"))
	test.That(t, err, test.ShouldBeNil)
}

func TestResourceByNameAcrossRemotes(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Setup a robot1 -> robot2 -> robot3 -> robot4 remote chain. Ensure that if
	// robot4 has an encoder "e", all robots in the chain can retrieve it by
	// simple name "e". Also ensure that a motor "m1" on robot1 and a motor "m2"
	// on robot2 can depend on "e".

	startWeb := func(r robot.LocalRobot) string {
		var boundAddress string
		for i := 0; i < 10; i++ {
			port, err := utils.TryReserveRandomPort()
			test.That(t, err, test.ShouldBeNil)

			options := weboptions.New()
			boundAddress = fmt.Sprintf("localhost:%v", port)
			options.Network.BindAddress = boundAddress
			if err := r.StartWeb(ctx, options); err != nil {
				r.StopWeb()
				if strings.Contains(err.Error(), "address already in use") {
					logger.Infow("port in use; restarting on new port", "port", port, "err", err)
					continue
				}
				t.Fatalf("StartWeb error: %v", err)
			}
			break
		}
		return boundAddress
	}

	cfg4 := &config.Config{
		Components: []resource.Config{
			{
				Name:                "e",
				Model:               resource.DefaultModelFamily.WithModel("fake"),
				API:                 encoder.API,
				ConvertedAttributes: &fakeencoder.Config{},
			},
		},
	}
	robot4 := setupLocalRobot(t, ctx, cfg4, logger)
	addr4 := startWeb(robot4)
	test.That(t, addr4, test.ShouldNotBeBlank)

	cfg3 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot4",
				Address: addr4,
			},
		},
	}
	robot3 := setupLocalRobot(t, ctx, cfg3, logger)
	addr3 := startWeb(robot3)
	test.That(t, addr3, test.ShouldNotBeBlank)

	cfg2 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot3",
				Address: addr3,
			},
		},
		Components: []resource.Config{
			{
				Name:                "m2",
				Model:               resource.DefaultModelFamily.WithModel("fake"),
				API:                 motor.API,
				ConvertedAttributes: &fakemotor.Config{},
				// ensure DependsOn works with simple name (implicit remotes)
				DependsOn: []string{"e"},
			},
		},
	}
	robot2 := setupLocalRobot(t, ctx, cfg2, logger)
	addr2 := startWeb(robot2)
	test.That(t, addr2, test.ShouldNotBeBlank)

	cfg1 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot2",
				Address: addr2,
			},
		},
		Components: []resource.Config{
			{
				Name:                "m1",
				Model:               resource.DefaultModelFamily.WithModel("fake"),
				API:                 motor.API,
				ConvertedAttributes: &fakemotor.Config{},
				// ensure DependsOn works with short name (explicit remotes)
				DependsOn: []string{"e"},
			},
		},
	}
	robot1 := setupLocalRobot(t, ctx, cfg1, logger)

	// Ensure that "e" can be retrieved by short and simple names from all
	// robots. Also ensure "m1" and "m2" can be retrieved from robot1 and robot2
	// (they built properly).

	_, err := robot4.ResourceByName(encoder.Named("e"))
	test.That(t, err, test.ShouldBeNil)

	_, err = robot3.ResourceByName(encoder.Named("e"))
	test.That(t, err, test.ShouldBeNil)

	_, err = robot2.ResourceByName(encoder.Named("e"))
	test.That(t, err, test.ShouldBeNil)
	_, err = robot2.ResourceByName(motor.Named("m2"))
	test.That(t, err, test.ShouldBeNil)

	_, err = robot1.ResourceByName(encoder.Named("e"))
	test.That(t, err, test.ShouldBeNil)
	_, err = robot1.ResourceByName(motor.Named("m1"))
	test.That(t, err, test.ShouldBeNil)
}

func TestModuleDependencyToRemotes(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Setup a robot1 -> robot2 -> robot3 -> robot4 remote chain. Ensure that if
	// robot4 has an sensor "s4", ensure that a modular sensor "s1" on robot1,
	// a modular sensor "s2" on robot2, and a modular sensor "s3" on robot3
	// can depend on "s4".

	startWeb := func(r robot.LocalRobot) string {
		var boundAddress string
		for range 10 {
			port, err := utils.TryReserveRandomPort()
			test.That(t, err, test.ShouldBeNil)

			options := weboptions.New()
			boundAddress = fmt.Sprintf("localhost:%v", port)
			options.Network.BindAddress = boundAddress
			if err := r.StartWeb(ctx, options); err != nil {
				r.StopWeb()
				if strings.Contains(err.Error(), "address already in use") {
					logger.Infow("port in use; restarting on new port", "port", port, "err", err)
					continue
				}
				t.Fatalf("StartWeb error: %v", err)
			}
			break
		}
		return boundAddress
	}

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	sensorModel := resource.NewModel("rdk", "test", "sensordep")

	cfg4 := &config.Config{
		Components: []resource.Config{
			{
				Name:  "s4",
				Model: fakeModel,
				API:   sensor.API,
			},
		},
	}
	robot4 := setupLocalRobot(t, ctx, cfg4, logger.Sublogger("robot4"))
	addr4 := startWeb(robot4)
	test.That(t, addr4, test.ShouldNotBeBlank)

	cfg3 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot4",
				Address: addr4,
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "s3",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "s4"},
			},
		},
	}
	robot3 := setupLocalRobot(t, ctx, cfg3, logger.Sublogger("robot3"))
	addr3 := startWeb(robot3)
	test.That(t, addr3, test.ShouldNotBeBlank)

	cfg2 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot3",
				Address: addr3,
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "s2",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "s4"},
			},
		},
	}
	robot2 := setupLocalRobot(t, ctx, cfg2, logger.Sublogger("robot2"))
	addr2 := startWeb(robot2)
	test.That(t, addr2, test.ShouldNotBeBlank)

	cfg1 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot2",
				Address: addr2,
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "s1",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "s4"},
			},
		},
	}
	robot1 := setupLocalRobot(t, ctx, cfg1, logger.Sublogger("robot1"))

	// Ensure "s1", "s2", and "s3" can all be retrieved from their
	// respective robots and can use their dependency.
	s3, err := sensor.FromProvider(robot3, "s3")
	test.That(t, err, test.ShouldBeNil)
	resp, err := s3.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	s2, err := sensor.FromProvider(robot2, "s2")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s2.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	s1, err := sensor.FromProvider(robot1, "s1")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s1.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})
}

func TestModuleDependencyToRemotesWithPrefix(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Setup a robot1 -> robot2 -> robot3 -> robot4 remote chain. Ensure that if
	// robot4 has an sensor "s4", ensure that a modular sensor "s1" on robot1,
	// a modular sensor "s2" on robot2, and a modular sensor "s3" on robot3
	// can depend on "s4", even with prefixes.

	startWeb := func(r robot.LocalRobot) string {
		var boundAddress string
		for range 10 {
			port, err := utils.TryReserveRandomPort()
			test.That(t, err, test.ShouldBeNil)

			options := weboptions.New()
			boundAddress = fmt.Sprintf("localhost:%v", port)
			options.Network.BindAddress = boundAddress
			if err := r.StartWeb(ctx, options); err != nil {
				r.StopWeb()
				if strings.Contains(err.Error(), "address already in use") {
					logger.Infow("port in use; restarting on new port", "port", port, "err", err)
					continue
				}
				t.Fatalf("StartWeb error: %v", err)
			}
			break
		}
		return boundAddress
	}

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	sensorModel := resource.NewModel("rdk", "test", "sensordep")

	cfg4 := &config.Config{
		Components: []resource.Config{
			{
				Name:  "s4",
				Model: fakeModel,
				API:   sensor.API,
			},
		},
	}
	robot4 := setupLocalRobot(t, ctx, cfg4, logger.Sublogger("robot4"))
	addr4 := startWeb(robot4)
	test.That(t, addr4, test.ShouldNotBeBlank)
	cfg3 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot4",
				Address: addr4,
				Prefix:  "r4-",
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "s3",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "r4-s4"},
			},
		},
	}
	robot3 := setupLocalRobot(t, ctx, cfg3, logger.Sublogger("robot3"))
	addr3 := startWeb(robot3)
	test.That(t, addr3, test.ShouldNotBeBlank)

	cfg2 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot3",
				Address: addr3,
				Prefix:  "r3-",
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "s2",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "r3-r4-s4"},
			},
		},
	}
	robot2 := setupLocalRobot(t, ctx, cfg2, logger.Sublogger("robot2"))
	addr2 := startWeb(robot2)
	test.That(t, addr2, test.ShouldNotBeBlank)

	cfg1 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "robot2",
				Address: addr2,
				Prefix:  "r2-",
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "s1",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "r2-r3-r4-s4"},
			},
		},
	}
	robot1 := setupLocalRobot(t, ctx, cfg1, logger.Sublogger("robot1"))

	// Ensure "s1", "s2", and "s3" can all be retrieved from their
	// respective robots and can use their dependency.
	s3, err := sensor.FromProvider(robot3, "s3")
	test.That(t, err, test.ShouldBeNil)
	resp, err := s3.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	s2, err := sensor.FromProvider(robot2, "s2")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s2.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	s1, err := sensor.FromProvider(robot1, "s1")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s1.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})
}

func TestCloudMetadata(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	t.Run("no cloud data", func(t *testing.T) {
		cfg := &config.Config{}
		robot := setupLocalRobot(t, ctx, cfg, logger)
		_, err := robot.CloudMetadata(ctx)
		test.That(t, err, test.ShouldBeError, errors.New("cloud metadata not available"))
	})
	t.Run("with cloud data", func(t *testing.T) {
		cfg := &config.Config{
			Cloud: &config.Cloud{
				ID:           "the-robot-part",
				LocationID:   "the-location",
				PrimaryOrgID: "the-primary-org",
				MachineID:    "the-machine",
			},
		}
		robot := setupLocalRobot(t, ctx, cfg, logger)
		md, err := robot.CloudMetadata(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, md, test.ShouldResemble, cloud.Metadata{
			PrimaryOrgID:  "the-primary-org",
			LocationID:    "the-location",
			MachineID:     "the-machine",
			MachinePartID: "the-robot-part",
		})
	})
}

func TestUploadDataFromPath(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	t.Run("no data manager configured", func(t *testing.T) {
		r := setupLocalRobot(t, ctx, &config.Config{}, logger)
		_, err := r.UploadDataFromPath(ctx, "/tmp/whatever", nil, nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "no data manager")
	})

	t.Run("data manager configured but not connected to cloud", func(t *testing.T) {
		cfg := &config.Config{
			Services: []resource.Config{
				{
					Name:                "dm",
					API:                 datamanager.API,
					Model:               resource.DefaultServiceModel,
					ConvertedAttributes: &builtin.Config{},
					DependsOn:           []string{internalcloud.InternalServiceName.String()},
				},
			},
		}
		r := setupLocalRobot(t, ctx, cfg, logger)
		_, err := r.UploadDataFromPath(ctx, "/tmp/whatever", nil, nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "not connected to the cloud")
	})
}

func TestReconfigureOnModuleRename(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile complex module to avoid timeout issues when building takes too long.
	complexPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")

	// Manually define mybase model, as importing it can cause double registration.
	myBaseModel := resource.NewModel("acme", "demo", "mybase")

	// Create config with at least one module and a component from that module
	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:     "mod",
				ExePath:  complexPath,
				LogLevel: "info",
			},
		},
		Components: []resource.Config{
			{
				Name:  "myBase",
				API:   base.API,
				Model: myBaseModel,
				Attributes: rutils.AttributeMap{
					"motorL": "motor1",
					"motorR": "motor2",
				},
			},
			{
				Name:                "motor1",
				API:                 motor.API,
				Model:               fakeModel,
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:                "motor2",
				API:                 motor.API,
				Model:               fakeModel,
				ConvertedAttributes: &fakemotor.Config{},
			},
		},
	}

	// Create copy of cfg since Reconfigure (called when setting up a robot) modifies cfg.
	cfgCopy := *cfg
	r := setupLocalRobot(t, ctx, cfg, logger)

	// Use copy to modify config by renaming module
	cfgCopy.Modules[0].Name = "mod-renamed"

	r.Reconfigure(ctx, &cfgCopy)

	// Verify resources
	robotResources := []resource.Name{
		cfg.Components[0].ResourceName(),
		cfg.Components[1].ResourceName(),
		cfg.Components[2].ResourceName(),
	}
	expectedResources := rtestutils.ConcatResourceNames(
		robotResources,
		resource.DefaultServices(),
	)
	rtestutils.VerifySameResourceNames(t, r.ResourceNames(), expectedResources)
}

func TestCustomResourceBuildsOnModuleAddition(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile complex module to avoid timeout issues when building takes too long.
	complexPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")

	// Manually define mygizmo model, as importing it can cause double registration, and its API
	gizmoModel := resource.NewModel("acme", "demo", "mygizmo")

	// Create config with a modular component from a custom API without its module
	cfg := &config.Config{
		Components: []resource.Config{
			{
				Name:       "myGizmo",
				API:        resource.NewAPI("acme", "component", "gizmo"),
				Model:      gizmoModel,
				Attributes: rutils.AttributeMap{"arg1": "arg1"},
			},
			{
				Name:                "motor1",
				API:                 motor.API,
				Model:               fakeModel,
				ConvertedAttributes: &fakemotor.Config{},
			},
			{
				Name:                "motor2",
				API:                 motor.API,
				Model:               fakeModel,
				ConvertedAttributes: &fakemotor.Config{},
			},
		},
	}

	// Create copy of cfg since Reconfigure (called when setting up a robot) modifies cfg.
	cfgCopy := *cfg
	r := setupLocalRobot(t, ctx, cfg, logger)

	// Verify resources to ensure myGizmo does not build without module
	builtResources := []resource.Name{
		cfg.Components[1].ResourceName(),
		cfg.Components[2].ResourceName(),
	}
	expectedResources := rtestutils.ConcatResourceNames(
		builtResources,
		resource.DefaultServices(),
	)
	rtestutils.VerifySameResourceNames(t, r.ResourceNames(), expectedResources)

	// Modify config so that it now has a module that supports myGizmo
	mod := []config.Module{
		{
			Name:     "mod",
			ExePath:  complexPath,
			LogLevel: "info",
		},
	}
	cfgCopy.Modules = mod

	r.Reconfigure(ctx, &cfgCopy)

	// Verify resources to ensure myGizmo does build
	expectedResources = rtestutils.ConcatResourceNames(
		[]resource.Name{cfg.Components[0].ResourceName()},
		expectedResources,
	)
	rtestutils.VerifySameResourceNames(t, r.ResourceNames(), expectedResources)
}

func TestSendTriggerConfig(t *testing.T) {
	// Tests that the triggerConfig channel buffers exactly 1 message and that
	// sendTriggerConfig does not block whether or not the channel has
	// capacity.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Set up local robot normally so that the triggerConfig channel is set up normally
	r := setupLocalRobot(t, ctx, &config.Config{}, logger, WithDisableCompleteConfigWorker())
	actualR := r.(*localRobot)

	// This pattern fails the test faster on deadlocks instead of having to wait for the full
	// test timeout.
	sentCh := make(chan bool)
	go func() {
		for i := 0; i < 5; i++ {
			actualR.sendTriggerConfig("remote1")
		}
		sentCh <- true
	}()
	select {
	case sent := <-sentCh:
		test.That(t, sent, test.ShouldBeTrue)
	case <-time.After(time.Second * 20):
		t.Fatal("took too long to send messages to triggerConfig channel, might be a deadlock")
	}
	test.That(t, len(actualR.triggerConfig), test.ShouldEqual, 1)
}

func assertContents(t *testing.T, path, expectedContents string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, contents, test.ShouldResemble, []byte(expectedContents))
}

func TestRestartModule(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	t.Run("isRunning=false", func(t *testing.T) {
		tmp := t.TempDir()
		badExePath := filepath.Join(tmp, "/nosuchexe")
		const bash = `#!/usr/bin/env bash
		echo STARTED > result.txt
		echo exiting right away
		`
		os.WriteFile(badExePath, []byte(bash), 0o700)
		mod := &config.Module{Name: "restartSingleModule-test", ExePath: badExePath, Type: config.ModuleTypeLocal}
		r := setupLocalRobot(t, ctx, &config.Config{Modules: []config.Module{*mod}}, logger)
		test.That(t, mod.LocalVersion, test.ShouldBeEmpty)

		// make sure this started + failed
		outputPath := filepath.Join(tmp, "result.txt")
		assertContents(t, outputPath, "STARTED\n")
		// clear this so the restart attempt writes it again
		test.That(t, os.Remove(outputPath), test.ShouldBeNil)

		// confirm that we don't error
		err := r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: mod.Name})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, r.(*localRobot).localModuleVersions[mod.Name].String(), test.ShouldResemble, "0.0.1")
		// make sure it really ran again
		assertContents(t, outputPath, "STARTED\n")

		err = r.Close(ctx)
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("isRunning=true", func(t *testing.T) {
		logger, _ := logging.NewObservedTestLogger(t)
		simplePath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
		mod := &config.Module{Name: "restartSingleModule-test", ExePath: simplePath, Type: config.ModuleTypeLocal}
		r := setupLocalRobot(t, ctx, &config.Config{Modules: []config.Module{*mod}}, logger)

		// test restart. note: we're not testing that the PID rolls over because we don't have access to
		// that state. 'no error' + 'version incremented' is a cheap proxy for that.
		err := r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: mod.Name})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, r.(*localRobot).localModuleVersions[mod.Name].String(), test.ShouldResemble, "0.0.1")
	})

	t.Run("blocked by maintenance window", func(t *testing.T) {
		logger, _ := logging.NewObservedTestLogger(t)
		maintModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
		resource.RegisterComponent(
			sensor.API, maintModel,
			resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
				ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
			) (sensor.Sensor, error) {
				return newValidSensor(), nil
			}},
		)
		defer resource.Deregister(sensor.API, maintModel)

		simplePath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
		mod := config.Module{Name: "restartSingleModule-test", ExePath: simplePath, Type: config.ModuleTypeLocal}
		sensorCfg := resource.Config{Name: "maint-sensor", Model: maintModel, API: sensor.API}

		r := setupLocalRobot(t, ctx, &config.Config{
			Modules:    []config.Module{mod},
			Components: []resource.Config{sensorCfg},
		}, logger)

		// Without a maintenance block, restart succeeds.
		err := r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: mod.Name})
		test.That(t, err, test.ShouldBeNil)

		// With a maintenance block, restart fails with codes.FailedPrecondition.
		r.Reconfigure(ctx, &config.Config{
			Modules:    []config.Module{mod},
			Components: []resource.Config{sensorCfg},
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/maint-sensor",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
		})

		err = r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: mod.Name})
		test.That(t, err, test.ShouldNotBeNil)
		st, ok := status.FromError(err)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, st.Code(), test.ShouldEqual, codes.FailedPrecondition)
		test.That(t, st.Message(), test.ShouldContainSubstring, "maintenance window")
	})
}

var mockModel = resource.DefaultModelFamily.WithModel("mockmodel")

type mockResource struct {
	resource.Named
	resource.TriviallyCloseable
	name  string
	value int
}

type mockConfig struct {
	Value int    `json:"value"`
	Fail  bool   `json:"fail"`
	Sleep string `json:"sleep"`
}

//nolint:unparam // the resource name is currently always "m" but this could easily change
func newMockConfig(name string, val int, fail bool, sleep string) resource.Config {
	return resource.Config{
		Name:  name,
		Model: mockModel,
		API:   mockAPI,
		// We need to specify both `Attributes` and `ConvertedAttributes`.
		// The former triggers a reconfiguration and the former is actually
		// used to reconfigure the component.
		Attributes:          rutils.AttributeMap{"value": val, "fail": fail, "sleep": sleep},
		ConvertedAttributes: &mockConfig{Value: val, Fail: fail, Sleep: sleep},
	}
}

var errMockValidation = errors.New("whoops")

func (cfg *mockConfig) Validate(path string) ([]string, []string, error) {
	if cfg.Fail {
		return nil, nil, errMockValidation
	}
	return []string{}, nil, nil
}

func newMock(
	ctx context.Context,
	deps resource.Dependencies,
	conf resource.Config,
	logger logging.Logger,
) (resource.Resource, error) {
	m := &mockResource{name: conf.Name}
	if err := m.reconfigure(ctx, deps, conf); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *mockResource) Name() resource.Name {
	return mockNamed(m.name)
}

func (m *mockResource) reconfigure(
	ctx context.Context,
	deps resource.Dependencies,
	conf resource.Config,
) error {
	mConf, err := resource.NativeConfig[*mockConfig](conf)
	if err != nil {
		return err
	}
	if mConf.Sleep != "" {
		if d, err := time.ParseDuration(mConf.Sleep); err == nil {
			log.Printf("sleeping for %s\n", d)
			time.Sleep(d)
		}
	}
	m.value = mConf.Value
	return nil
}

// getExpectedDefaultStatuses returns a slice of default [resource.Status] with a given
// revision and cloud metadata.
func getExpectedDefaultStatuses(_ string, md cloud.Metadata) []resource.Status {
	return []resource.Status{
		{
			NodeStatus: resource.NodeStatus{
				Name: resource.Name{
					API:  resource.APINamespaceRDKInternal.WithServiceType("frame_system"),
					Name: "$frame_system",
				},
				State: resource.NodeStateReady,
			},
			CloudMetadata: md,
		},
		{
			NodeStatus: resource.NodeStatus{
				Name: resource.Name{
					API:  resource.APINamespaceRDKInternal.WithServiceType("cloud_connection"),
					Name: "$cloud_connection",
				},
				State: resource.NodeStateReady,
			},
			CloudMetadata: md,
		},
		{
			NodeStatus: resource.NodeStatus{
				Name: resource.Name{
					API:  resource.APINamespaceRDKInternal.WithServiceType("packagemanager"),
					Name: "$packagemanager",
				},
				State: resource.NodeStateReady,
			},
			CloudMetadata: md,
		},
		{
			NodeStatus: resource.NodeStatus{
				Name: resource.Name{
					API:  resource.APINamespaceRDKInternal.WithServiceType("web"),
					Name: "$web",
				},
				State: resource.NodeStateReady,
			},
			CloudMetadata: md,
		},
	}
}

func TestMachineStatus(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	resource.RegisterComponent(
		mockAPI,
		mockModel,
		resource.Registration[resource.Resource, *mockConfig]{Constructor: newMock},
	)
	defer resource.Deregister(mockAPI, mockModel)

	t.Run("default resources", func(t *testing.T) {
		rev1 := "rev1"
		lr := setupLocalRobot(t, ctx, &config.Config{Revision: rev1}, logger)

		mStatus, err := lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev1)

		expectedStatuses := getExpectedDefaultStatuses(rev1, cloud.Metadata{})
		rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
	})

	t.Run("default resources with cloud metadata", func(t *testing.T) {
		rev1 := "rev1"
		partID := "the-robot-part"
		locID := "the-location"
		orgID := "the-org"
		machineID := "the-machine"
		cfg := &config.Config{
			Cloud: &config.Cloud{
				ID:           partID,
				LocationID:   locID,
				PrimaryOrgID: orgID,
				MachineID:    machineID,
			},
			Revision: rev1,
		}
		lr := setupLocalRobot(t, ctx, cfg, logger)

		mStatus, err := lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev1)

		md := cloud.Metadata{
			PrimaryOrgID:  orgID,
			LocationID:    locID,
			MachineID:     machineID,
			MachinePartID: partID,
		}
		expectedStatuses := getExpectedDefaultStatuses(rev1, md)
		rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
	})

	t.Run("poll after working and failing reconfigures", func(t *testing.T) {
		lr := setupLocalRobot(t, ctx, &config.Config{Revision: "rev1"}, logger)

		// Add a fake resource to the robot.
		rev2 := "rev2"
		lr.Reconfigure(ctx, &config.Config{
			Revision:   rev2,
			Components: []resource.Config{newMockConfig("m", 0, false, "")},
		})
		mStatus, err := lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev2)
		expectedStatuses := rtestutils.ConcatResourceStatuses(
			getExpectedDefaultStatuses(rev2, cloud.Metadata{}),
			[]resource.Status{
				{
					NodeStatus: resource.NodeStatus{
						Name:     mockNamed("m"),
						State:    resource.NodeStateReady,
						Revision: rev2,
					},
				},
			},
		)
		rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)

		// Update resource config to cause reconfiguration to fail.
		rev3 := "rev3"
		lr.Reconfigure(ctx, &config.Config{
			Revision:   rev3,
			Components: []resource.Config{newMockConfig("m", 0, true, "")},
		})
		mStatus, err = lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev3)

		expectedConfigError := fmt.Errorf("resource config validation error: %w", errMockValidation)
		expectedStatuses = rtestutils.ConcatResourceStatuses(
			getExpectedDefaultStatuses(rev3, cloud.Metadata{}),
			[]resource.Status{
				{
					NodeStatus: resource.NodeStatus{
						Name:     mockNamed("m"),
						State:    resource.NodeStateUnhealthy,
						Revision: rev2,
						Error:    expectedConfigError,
					},
				},
			},
		)
		rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)

		// Update resource with a working config.
		rev4 := "rev4"
		lr.Reconfigure(ctx, &config.Config{
			Revision:   rev4,
			Components: []resource.Config{newMockConfig("m", 200, false, "")},
		})
		mStatus, err = lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev4)
		expectedStatuses = rtestutils.ConcatResourceStatuses(
			getExpectedDefaultStatuses(rev4, cloud.Metadata{}),
			[]resource.Status{
				{
					NodeStatus: resource.NodeStatus{
						Name:     mockNamed("m"),
						State:    resource.NodeStateReady,
						Revision: rev4,
					},
				},
			},
		)
		rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
	})

	t.Run("poll during reconfiguration", func(t *testing.T) {
		rev1 := "rev1"
		lr := setupLocalRobot(t, ctx, &config.Config{
			Revision:   rev1,
			Components: []resource.Config{newMockConfig("m", 200, false, "")},
		}, logger)

		// update resource with a working config that is slow to reconfigure.
		rev2 := "rev2"
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			lr.Reconfigure(ctx, &config.Config{
				Revision:   rev2,
				Components: []resource.Config{newMockConfig("m", 300, false, "1s")},
			})
		}()
		// sleep for a short amount of time to allow the machine to receive a new
		// revision. this sleep should be shorter than the resource update duration
		// defined above so that updated resource is still in a "configuring" state.
		time.Sleep(time.Millisecond * 100)

		// get status while reconfiguring
		mStatus, err := lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev2)

		// the component whose config changed should be the only component in a
		// "configuring" state and associated with the original revision.
		filterConfiguring := rtestutils.FilterByStatus(t, mStatus.Resources, resource.NodeStateConfiguring)
		expectedConfiguring := []resource.Status{
			{
				NodeStatus: resource.NodeStatus{
					Name:     mockNamed("m"),
					State:    resource.NodeStateConfiguring,
					Revision: rev1,
				},
			},
		}
		rtestutils.VerifySameResourceStatuses(t, filterConfiguring, expectedConfiguring)

		// all other components should be in the "ready" state and associated with the
		// new revision.
		filterReady := rtestutils.FilterByStatus(t, mStatus.Resources, resource.NodeStateReady)
		expectedReady := getExpectedDefaultStatuses(rev2, cloud.Metadata{})
		rtestutils.VerifySameResourceStatuses(t, filterReady, expectedReady)

		wg.Wait()

		// get status after reconfigure finishes
		mStatus, err = lr.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Config.Revision, test.ShouldEqual, rev2)

		// now all components, including the one whose config changed, should all be in
		// the "ready" state and associated with the new revision.
		expectedStatuses := rtestutils.ConcatResourceStatuses(
			getExpectedDefaultStatuses(rev2, cloud.Metadata{}),
			[]resource.Status{
				{
					NodeStatus: resource.NodeStatus{
						Name:     mockNamed("m"),
						State:    resource.NodeStateReady,
						Revision: rev2,
					},
				},
			},
		)
		rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
	})
}

func TestMachineStatusWithRemotes(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)

	testCases := []struct {
		name          string
		localCloudMd  bool
		remoteCloudMd bool
	}{
		{
			name:          "local cloud metadata and remote cloud metadata",
			localCloudMd:  true,
			remoteCloudMd: true,
		},
		{
			name:          "local cloud metadata and no remote cloud metadata",
			localCloudMd:  true,
			remoteCloudMd: false,
		},
		{
			name:          "no local cloud metadata and remote cloud metadata",
			localCloudMd:  false,
			remoteCloudMd: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			resName1 := resource.NewName(resource.APINamespace("acme").WithComponentType("huwat"), "thing1")
			injectRemoteRobot := &inject.Robot{
				LoggerFunc:          func() logging.Logger { return logger },
				ResourceRPCAPIsFunc: func() []resource.RPCAPI { return nil },
				ResourceNamesFunc:   func() []resource.Name { return []resource.Name{resName1} },
			}
			remoteName := "remote1"
			injectRemoteRobot.ResourceByNameFunc = func(name resource.Name) (resource.Resource, error) {
				for _, rName := range injectRemoteRobot.ResourceNames() {
					if rName == name {
						return rgrpc.NewForeignResource(rName, nil), nil
					}
				}
				return nil, resource.NewNotFoundError(name)
			}

			remoteMd := cloud.Metadata{
				PrimaryOrgID:  "the-remote-org",
				LocationID:    "the-remote-location",
				MachineID:     "the-remote-machine",
				MachinePartID: "the-remote-part",
			}
			injectRemoteRobot.CloudMetadataFunc = func(context.Context) (cloud.Metadata, error) {
				if !tc.remoteCloudMd {
					return cloud.Metadata{}, errNoCloudMetadata
				}
				return remoteMd, nil
			}
			injectRemoteRobot.MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
				// check that a timeout is passed down from the caller.
				if _, ok := ctx.Deadline(); !ok {
					return robot.MachineStatus{}, errors.New("no timeout detected")
				}
				md := cloud.Metadata{}
				if tc.remoteCloudMd {
					md = remoteMd
				}
				return robot.MachineStatus{
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name: resName1, State: resource.NodeStateUnconfigured, Revision: "rev2",
							},
							CloudMetadata: md,
						},
					},
				}, nil
			}
			dRobot := newDummyRobot(t, injectRemoteRobot)
			md := cloud.Metadata{
				PrimaryOrgID:  "the-org",
				LocationID:    "the-location",
				MachineID:     "the-machine",
				MachinePartID: "the-robot-part",
			}
			rev1 := "rev1"
			cfg := &config.Config{}
			if tc.localCloudMd {
				cfg = &config.Config{
					Cloud: &config.Cloud{
						ID:           md.MachinePartID,
						LocationID:   md.LocationID,
						PrimaryOrgID: md.PrimaryOrgID,
						MachineID:    md.MachineID,
					},
					Revision: rev1,
				}
			}
			lr := setupLocalRobot(t, ctx, cfg, logger, WithDisableCompleteConfigWorker())
			lr.(*localRobot).manager.addRemote(
				context.Background(),
				dRobot,
				nil,
				config.Remote{Name: remoteName},
			)

			mStatus, err := lr.MachineStatus(ctx)
			test.That(t, err, test.ShouldBeNil)

			expectedRev := ""
			expectedMd := cloud.Metadata{}
			if tc.localCloudMd {
				expectedRev = rev1
				expectedMd = md
			}

			expectedRemoteMd := cloud.Metadata{}
			if tc.remoteCloudMd {
				expectedRemoteMd = remoteMd
			}
			test.That(t, mStatus.Config.Revision, test.ShouldEqual, expectedRev)

			expectedStatuses := rtestutils.ConcatResourceStatuses(
				getExpectedDefaultStatuses(expectedRev, expectedMd),
				[]resource.Status{
					{
						NodeStatus: resource.NodeStatus{
							Name:  resource.NewName(client.RemoteAPI, remoteName),
							State: resource.NodeStateReady,
						},
						CloudMetadata: expectedRemoteMd,
					},
					{
						NodeStatus: resource.NodeStatus{
							Name:  resName1.PrependRemote(remoteName),
							State: resource.NodeStateReady,
						},
						CloudMetadata: expectedRemoteMd,
					},
				},
			)
			rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
		})
	}
}

func TestMachineStatusWithTwoRemotes(t *testing.T) {
	// test that if one remote returns an error, MachineStatus returns correctly.
	// ResourceStatuses for the erroring remote should not have CloudMetadata while
	// ResourceStatuses for the non-erroring remote should have CloudMetadata.
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	resName1 := resource.NewName(resource.APINamespace("acme").WithComponentType("huwat"), "thing1")
	injectRemoteRobot1 := &inject.Robot{
		LoggerFunc:          func() logging.Logger { return logger },
		ResourceRPCAPIsFunc: func() []resource.RPCAPI { return nil },
		ResourceNamesFunc:   func() []resource.Name { return []resource.Name{resName1} },
	}
	remoteName1 := "remote1"
	injectRemoteRobot1.ResourceByNameFunc = func(name resource.Name) (resource.Resource, error) {
		for _, rName := range injectRemoteRobot1.ResourceNames() {
			if rName == name {
				return rgrpc.NewForeignResource(rName, nil), nil
			}
		}
		return nil, resource.NewNotFoundError(name)
	}
	injectRemoteRobot1.CloudMetadataFunc = func(context.Context) (cloud.Metadata, error) {
		return cloud.Metadata{}, errNoCloudMetadata
	}
	injectRemoteRobot1.MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
		// check that a timeout is passed down from the caller.
		if _, ok := ctx.Deadline(); !ok {
			return robot.MachineStatus{}, errors.New("no timeout detected")
		}
		return robot.MachineStatus{
			Resources: []resource.Status{
				{
					NodeStatus: resource.NodeStatus{
						Name: resName1, State: resource.NodeStateUnconfigured, Revision: "rev2",
					},
					CloudMetadata: cloud.Metadata{},
				},
			},
		}, nil
	}
	dRobot1 := newDummyRobot(t, injectRemoteRobot1)
	lr := setupLocalRobot(t, ctx, &config.Config{}, logger, WithDisableCompleteConfigWorker())
	lr.(*localRobot).manager.addRemote(
		context.Background(),
		dRobot1,
		nil,
		config.Remote{Name: remoteName1},
	)

	resName2 := resource.NewName(resource.APINamespace("acme").WithComponentType("huwat"), "thing2")
	injectRemoteRobot2 := &inject.Robot{
		LoggerFunc:          func() logging.Logger { return logger },
		ResourceRPCAPIsFunc: func() []resource.RPCAPI { return nil },
		ResourceNamesFunc:   func() []resource.Name { return []resource.Name{resName2} },
	}
	remoteName2 := "remote2"
	injectRemoteRobot2.ResourceByNameFunc = func(name resource.Name) (resource.Resource, error) {
		for _, rName := range injectRemoteRobot2.ResourceNames() {
			if rName == name {
				return rgrpc.NewForeignResource(rName, nil), nil
			}
		}
		return nil, resource.NewNotFoundError(name)
	}

	remoteMd := cloud.Metadata{
		PrimaryOrgID:  "the-remote-org",
		LocationID:    "the-remote-location",
		MachineID:     "the-remote-machine",
		MachinePartID: "the-remote-part",
	}
	injectRemoteRobot2.CloudMetadataFunc = func(context.Context) (cloud.Metadata, error) {
		return remoteMd, nil
	}
	injectRemoteRobot2.MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
		// check that a timeout is passed down from the caller.
		if _, ok := ctx.Deadline(); !ok {
			return robot.MachineStatus{}, errors.New("no timeout detected")
		}
		return robot.MachineStatus{
			Resources: []resource.Status{
				{
					NodeStatus: resource.NodeStatus{
						Name: resName2, State: resource.NodeStateUnconfigured, Revision: "rev2",
					},
					CloudMetadata: remoteMd,
				},
			},
		}, nil
	}
	dRobot2 := newDummyRobot(t, injectRemoteRobot2)
	lr.(*localRobot).manager.addRemote(
		context.Background(),
		dRobot2,
		nil,
		config.Remote{Name: remoteName2},
	)

	mStatus, err := lr.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, mStatus.Config.Revision, test.ShouldEqual, "")
	expectedStatuses := rtestutils.ConcatResourceStatuses(
		getExpectedDefaultStatuses("", cloud.Metadata{}),
		[]resource.Status{
			{
				NodeStatus: resource.NodeStatus{
					Name:  resource.NewName(client.RemoteAPI, remoteName1),
					State: resource.NodeStateReady,
				},
			},
			{
				NodeStatus: resource.NodeStatus{
					Name:  resName1.PrependRemote(remoteName1),
					State: resource.NodeStateReady,
				},
			},
			{
				NodeStatus: resource.NodeStatus{
					Name:  resource.NewName(client.RemoteAPI, remoteName2),
					State: resource.NodeStateReady,
				},
				CloudMetadata: remoteMd,
			},
			{
				NodeStatus: resource.NodeStatus{
					Name:  resName2.PrependRemote(remoteName2),
					State: resource.NodeStateReady,
				},
				CloudMetadata: remoteMd,
			},
		},
	)
	rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
}

func TestMachineStatusWithRemoteChain(t *testing.T) {
	// test that if MachineStatus returns correctly if the remote has a remote
	// The topography is local -> remote1 -> remote2
	// remote2 will always have cloud metadata, but this test will test behavior
	// depending on whether remote1 is online and has cloud metadata, and whether remote2 is online
	logger := logging.NewInMemoryLogger(t)

	testCases := []struct {
		name           string
		remoteOffline  bool
		remote2Offline bool
		remoteCloudMd  bool
		remotePrefix   string
	}{
		{
			name:           "remote2 is offline while remote1 is online",
			remote2Offline: true,
			remoteCloudMd:  true,
		},
		{
			name:          "remote1 is online and has cloud metadata",
			remoteOffline: false,
			remoteCloudMd: true,
		},
		{
			name:          "remote1 has a prefix is online and has cloud metadata",
			remoteOffline: false,
			remoteCloudMd: true,
			remotePrefix:  "rem1_",
		},
		{
			name:          "remote1 is offline and has cloud metadata",
			remoteOffline: true,
			remoteCloudMd: true,
		},
		{
			name:          "remote1 is online and does not have cloud metadata",
			remoteOffline: false,
			remoteCloudMd: false,
		},
		{
			name:          "remote1 is offline and does not have cloud metadata",
			remoteOffline: true,
			remoteCloudMd: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			// setup remote2
			resName1 := resource.NewName(resource.APINamespace("acme").WithComponentType("huwat"), "thing1")
			remote2 := &inject.Robot{
				LoggerFunc:          func() logging.Logger { return logger },
				ResourceRPCAPIsFunc: func() []resource.RPCAPI { return nil },
				ResourceNamesFunc:   func() []resource.Name { return []resource.Name{resName1} },
			}
			remoteName2 := "remote1"
			remote2.ResourceByNameFunc = func(name resource.Name) (resource.Resource, error) {
				for _, rName := range remote2.ResourceNames() {
					if rName == name {
						return rgrpc.NewForeignResource(rName, nil), nil
					}
				}
				return nil, resource.NewNotFoundError(name)
			}

			remote2Md := cloud.Metadata{
				PrimaryOrgID:  "the-remote-org",
				LocationID:    "the-remote-location",
				MachineID:     "the-remote-machine",
				MachinePartID: "the-remote-part",
			}
			remote2.CloudMetadataFunc = func(context.Context) (cloud.Metadata, error) {
				return remote2Md, nil
			}
			remote2.MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
				// check that a timeout is passed down from the caller.
				if _, ok := ctx.Deadline(); !ok {
					return robot.MachineStatus{}, errors.New("no timeout detected")
				}
				return robot.MachineStatus{
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name: resName1, State: resource.NodeStateUnconfigured, Revision: "rev1",
							},
							CloudMetadata: remote2Md,
						},
					},
				}, nil
			}
			remote2Dummy := newDummyRobot(t, remote2)

			// setup remote1
			cfg := &config.Config{}
			md := cloud.Metadata{
				PrimaryOrgID:  "the-org",
				LocationID:    "the-location",
				MachineID:     "the-machine",
				MachinePartID: "the-robot-part",
			}
			if tc.remoteCloudMd {
				cfg = &config.Config{
					Cloud: &config.Cloud{
						ID:           md.MachinePartID,
						LocationID:   md.LocationID,
						PrimaryOrgID: md.PrimaryOrgID,
						MachineID:    md.MachineID,
					},
				}
			}
			remote1 := setupLocalRobot(t, ctx, cfg, logger, WithDisableCompleteConfigWorker())
			remote1.(*localRobot).manager.addRemote(
				context.Background(),
				remote2Dummy,
				nil,
				config.Remote{Name: remoteName2},
			)

			// setup local
			remoteName1 := "remote1"
			remote1Dummy := newDummyRobot(t, remote1)
			lRobot := setupLocalRobot(t, ctx, &config.Config{}, logger, WithDisableCompleteConfigWorker())
			lRobot.(*localRobot).manager.addRemote(
				context.Background(),
				remote1Dummy,
				nil,
				config.Remote{Name: remoteName1, Prefix: tc.remotePrefix},
			)

			remote2Dummy.SetOffline(tc.remote2Offline)
			remote1.(*localRobot).manager.updateRemotesResourceNames(ctx)
			remote1Dummy.SetOffline(tc.remoteOffline)
			// even though the remote1 is now offline, resources will be kept in the resource graph
			// but marked unreachable
			anythingChanged := lRobot.(*localRobot).manager.updateRemotesResourceNames(ctx)
			test.That(t, anythingChanged, test.ShouldBeFalse)

			mStatus, err := lRobot.MachineStatus(ctx)
			test.That(t, err, test.ShouldBeNil)

			test.That(t, mStatus.Config.Revision, test.ShouldEqual, "")

			expectedMd := cloud.Metadata{}
			expectedRemote2Md := cloud.Metadata{}
			expectedReachability := resource.ReachabilityReachable
			expectedRemote2Reachability := resource.ReachabilityReachable
			if !tc.remoteOffline {
				if tc.remoteCloudMd {
					expectedMd = md
				}
				if !tc.remote2Offline {
					expectedRemote2Md = remote2Md
				}
			} else {
				expectedReachability = resource.ReachabilityRemoteDisconnected
			}
			if tc.remoteOffline || tc.remote2Offline {
				expectedRemote2Reachability = resource.ReachabilityRemoteDisconnected
			}
			expectedStatuses := rtestutils.ConcatResourceStatuses(
				getExpectedDefaultStatuses("", cloud.Metadata{}),
				[]resource.Status{
					{
						NodeStatus: resource.NodeStatus{
							Name:         resource.NewName(client.RemoteAPI, remoteName1),
							State:        resource.NodeStateReady,
							Reachability: expectedReachability,
						},
						CloudMetadata: expectedMd,
					},
					{
						NodeStatus: resource.NodeStatus{
							Name:         resName1.PrependRemote(remoteName2).WithPrefix(tc.remotePrefix),
							State:        resource.NodeStateReady,
							Reachability: expectedRemote2Reachability,
						},
						CloudMetadata: expectedRemote2Md,
					},
				},
			)
			rtestutils.VerifySameResourceStatuses(t, mStatus.Resources, expectedStatuses)
		})
	}
}

// assertDialFails reconnects an existing `RobotClient` with a small timeout value to keep tests
// fast.
func assertDialFails(t *testing.T, client *client.RobotClient) {
	t.Helper()
	ctx, done := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer done()
	err := client.Connect(ctx)
	test.That(t, err, test.ShouldNotBeNil)
}

// TestStickyWebRTCConnection ensures that once a RobotClient object makes a WebRTC connection, it
// will only make future WebRTC connections.
func TestStickyWebRTCConnection(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	// Start a robot and stand up its "web". Hold the port so every restart below can
	// reuse the exact same socket, with no window for another process to claim it.
	robot := setupLocalRobot(t, ctx, &config.Config{}, logger.Sublogger("robot"))
	options, lis, addr := robottestutils.CreateBaseOptionsAndListener(t)
	hold := rtestutils.HoldPort(t, lis)
	options.Network.Listener = hold
	err := robot.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)
	defer robot.StopWeb()

	// Connect to the robot with a client. This should be a WebRTC connection, but we do not assert
	// that.
	robotClient, connectionErr := client.New(ctx, addr, logger.Sublogger("client"))
	test.That(t, connectionErr, test.ShouldBeNil)
	defer robotClient.Close(ctx)

	// Stop the "web".
	robot.StopWeb()
	// Explicitly reconnect the RobotClient. The "web" is down therefore this client will time out
	// and error.
	assertDialFails(t, robotClient)

	// Re-arm the held listener and restart the "web" on the very same socket as
	// before. The port was never released, so there was no chance for it to be
	// claimed in the meantime.
	hold.Rearm(t)
	err = robot.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	// Explicitly reconnect with the robot client. Reconnecting will succeed, and this should be a
	// WebRTC connection. Because this reconnect should succeed, we do not pass in a timeout.
	connectionErr = robotClient.Connect(ctx)
	test.That(t, connectionErr, test.ShouldBeNil)

	// Stop the "web" again. Assert we can no longer connect.
	robot.StopWeb()
	assertDialFails(t, robotClient)

	// Restart the "web" on the same held socket but only accept direct gRPC connections.
	hold.Rearm(t)
	options.DisallowWebRTC = true
	err = robot.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	// Explicitly reconnect with the RobotClient. The RobotClient should only try creating a WebRTC
	// connection and thus fail this attempt.
	assertDialFails(t, robotClient)

	// However, a new RobotClient should happily create a direct gRPC connection.
	cleanClient, err := client.New(ctx, addr, logger.Sublogger("clean_client"))
	test.That(t, err, test.ShouldBeNil)
	cleanClient.Close(ctx)
}

var (
	fooModel = resource.DefaultModelFamily.WithModel("foo")
	barModel = resource.DefaultModelFamily.WithModel("bar")
)

// fooComponent is an RDK-built component that can output logs.
type fooComponent struct {
	resource.Named
	resource.AlwaysRebuild
	resource.TriviallyCloseable
	logger logging.Logger
}

// DoCommand accepts a "log" command.
func (fc *fooComponent) DoCommand(ctx context.Context, req map[string]interface{}) (map[string]interface{}, error) {
	return doCommand(ctx, req, fc.logger)
}

// barService is an RDK-built service that can output logs.
type barService struct {
	resource.Named
	resource.AlwaysRebuild
	resource.TriviallyCloseable
	logger logging.Logger
}

// DoCommand accepts a "log" command.
func (bs *barService) DoCommand(ctx context.Context, req map[string]interface{}) (map[string]interface{}, error) {
	return doCommand(ctx, req, bs.logger)
}

func doCommand(ctx context.Context, req map[string]interface{}, logger logging.Logger) (map[string]interface{}, error) {
	cmd, ok := req["command"]
	if !ok {
		return nil, errors.New("missing 'command' string")
	}

	switch req["command"] {
	case "log":
		level, err := logging.LevelFromString(req["level"].(string))
		if err != nil {
			return nil, err
		}

		msg := req["msg"].(string)
		switch level {
		case logging.DEBUG:
			logger.CDebugw(ctx, msg)
		case logging.INFO:
			logger.CInfow(ctx, msg)
		case logging.WARN:
			logger.CWarnw(ctx, msg)
		case logging.ERROR:
			logger.CErrorw(ctx, msg)
		}

		return map[string]any{}, nil
	default:
		return nil, fmt.Errorf("unknown command string %s", cmd)
	}
}

func TestModuleLogging(t *testing.T) {
	// Similar to, but slightly different from `TestLogPropagation` below. We
	// want to ensure that the RDK trusts modules to handle `log_configuration`
	// fields themselves. Even if the RDK is configured at INFO level, assert
	// that modular resources can log at their own, configured levels.

	ctx, span := trace.StartSpan(context.Background(), "TestModuleLogging")
	defer span.End()
	traceID := span.SpanContext().TraceID().String()
	test.That(t, traceID, test.ShouldNotBeEmpty)
	logger, observer, registry := logging.NewObservedTestLoggerWithRegistry(t, "rdk")
	logger.SetLevel(logging.INFO)
	helperModel := resource.NewModel("rdk", "test", "helper")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "helper",
				API:   generic.API,
				Model: helperModel,
				LogConfiguration: &resource.LogConfig{
					Level: logging.DEBUG,
				},
			},
		},
	}

	config.UpdateLoggerRegistryFromConfig(registry, cfg, logger)
	lr := setupLocalRobot(t, ctx, cfg, logger)

	startsAtDebugRes, err := lr.ResourceByName(generic.Named("helper"))
	test.That(t, err, test.ShouldBeNil)
	_, err = startsAtDebugRes.DoCommand(ctx,
		map[string]interface{}{"command": "log", "msg": "debug log line", "level": "DEBUG"})
	test.That(t, err, test.ShouldBeNil)
	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		test.That(t, observer.FilterMessageSnippet("debug log line").Len(), test.ShouldEqual, 1)
	})
	resp, err := startsAtDebugRes.DoCommand(ctx, map[string]interface{}{"command": "get_trace_id"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp["trace_id"], test.ShouldEqual, traceID)
	// verify that a new trace ID is returned when the context is not the same as the one used to start the span
	resp, err = startsAtDebugRes.DoCommand(context.Background(), map[string]interface{}{"command": "get_trace_id"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp["trace_id"], test.ShouldNotEqual, traceID)
}

func TestModuleCanGetViamClientInfo(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	logger.SetLevel(logging.INFO)
	helperModel := resource.NewModel("rdk", "test", "helper")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "helper",
				API:   generic.API,
				Model: helperModel,
				LogConfiguration: &resource.LogConfig{
					Level: logging.DEBUG,
				},
			},
		},
	}

	ctx := context.Background()
	lr := setupLocalRobot(t, ctx, cfg, logger)

	res, err := lr.ResourceByName(generic.Named("helper"))
	test.That(t, err, test.ShouldBeNil)

	md := make(metadata.MD)
	md.Append("viam_client", t.Name())
	ctx = metadata.NewOutgoingContext(ctx, md)
	resp, err := res.DoCommand(ctx, map[string]interface{}{"command": "get_viam_client_info"})
	test.That(t, resp["viam_client_info"], test.ShouldEqual, t.Name())
	test.That(t, err, test.ShouldBeNil)
}

func TestLogPropagation(t *testing.T) {
	// Mimic what entrypoint code does: use a config to update a registry, and
	// assert log levels are propagated to a robot. This means we call
	// `UpdateLoggerRegistryFromConfig` and _then_ `setupLocalRobot` or
	// `Reconfigure`.

	ctx := context.Background()
	logger, observer, registry := logging.NewObservedTestLoggerWithRegistry(t, "rdk")
	helperModel := resource.NewModel("rdk", "test", "helper")
	otherModel := resource.NewModel("rdk", "test", "other")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Register a foo component and defer its deregistration.
	resource.RegisterComponent(generic.API, fooModel, resource.Registration[resource.Resource,
		resource.NoNativeConfig]{
		Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (resource.Resource, error) {
			return &fooComponent{
				Named:  conf.ResourceName().AsNamed(),
				logger: logger,
			}, nil
		},
	})
	defer func() {
		resource.Deregister(generic.API, fooModel)
	}()

	// Register a bar service and defer its deregistration.
	resource.RegisterService(genericservice.API, barModel, resource.Registration[resource.Resource, resource.NoNativeConfig]{
		Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (resource.Resource, error) {
			return &barService{
				Named:  conf.ResourceName().AsNamed(),
				logger: logger,
			}, nil
		},
	})
	defer func() {
		resource.Deregister(genericservice.API, barModel)
	}()

	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "foo", // built-in component
				API:   generic.API,
				Model: fooModel,
			},
			{
				Name:  "helper", // modular component
				API:   generic.API,
				Model: helperModel,
			},
		},
		Services: []resource.Config{
			{
				Name:  "bar", // built-in service
				API:   genericservice.API,
				Model: barModel,
			},
			{
				Name:  "other", // modular service
				API:   genericservice.API,
				Model: otherModel,
			},
		},
		LogConfig: []logging.LoggerPatternConfig{
			{
				Pattern: "rdk.resource_manager.rdk:component:generic/foo",
				Level:   "INFO",
			},
			{
				Pattern: "rdk.TestModule.rdk:component:generic/helper",
				Level:   "INFO",
			},
			{
				Pattern: "rdk.resource_manager.rdk:service:generic/bar",
				Level:   "INFO",
			},
			{
				Pattern: "rdk.TestModule.rdk:service:generic/other",
				Level:   "INFO",
			},
		},
	}

	config.UpdateLoggerRegistryFromConfig(registry, cfg, logger)
	lr := setupLocalRobot(t, ctx, cfg, logger)

	resourceNames := []resource.Name{
		generic.Named("foo"),
		generic.Named("helper"),
		genericservice.Named("bar"),
		genericservice.Named("other"),
	}

	// Assert that all resources' loggers are configured at INFO level
	// (INFO level logs appear but DEBUG level logs do not) due to `LogConfig`
	// patterns.
	for i, name := range resourceNames {
		// Use index to differentiate logs from different resources.
		infoLogLine := fmt.Sprintf("INFO level log line %d", i)
		infoLogCmd := map[string]interface{}{"command": "log", "msg": infoLogLine, "level": "INFO"}
		debugLogLine := fmt.Sprintf("debug-level log line %d", i)
		debugLogCmd := map[string]interface{}{"command": "log", "msg": debugLogLine, "level": "DEBUG"}

		res, err := lr.ResourceByName(name)
		test.That(t, err, test.ShouldBeNil)
		_, err = res.DoCommand(ctx, infoLogCmd)
		test.That(t, err, test.ShouldBeNil)
		_, err = res.DoCommand(ctx, debugLogCmd)
		test.That(t, err, test.ShouldBeNil)

		// Each should output one INFO level log and no DEBUG level logs.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, observer.FilterMessageSnippet(infoLogLine).Len(), test.ShouldEqual, 1)
		})
		test.That(t, observer.FilterMessage(debugLogLine+"\n").Len(), test.ShouldEqual, 0)
	}

	// Mutate config to set `LogConfiguration` fields to DEBUG for all resources.
	debugLogConfiguration := &resource.LogConfig{Level: logging.DEBUG}
	cfg.Components[0].LogConfiguration = debugLogConfiguration
	cfg.Components[1].LogConfiguration = debugLogConfiguration
	cfg.Services[0].LogConfiguration = debugLogConfiguration
	cfg.Services[1].LogConfiguration = debugLogConfiguration

	config.UpdateLoggerRegistryFromConfig(registry, cfg, logger)
	lr.Reconfigure(ctx, cfg)

	// Assert that all resources' loggers are now configured at DEBUG level (INFO
	// level and DEBUG level logs appear). `LogConfiguration` fields should be
	// honored above `LogConfig` fields.
	//nolint:dupl
	for i, name := range resourceNames {
		// Use index (offset by 4 to account for previous logs) to differentiate
		// logs from different resources.
		infoLogLine := fmt.Sprintf("info-level log line %d", i+4)
		infoLogCmd := map[string]interface{}{"command": "log", "msg": infoLogLine, "level": "info"}
		debugLogLine := fmt.Sprintf("debug-level log line %d", i+4)
		debugLogCmd := map[string]interface{}{"command": "log", "msg": debugLogLine, "level": "debug"}

		res, err := lr.ResourceByName(name)
		test.That(t, err, test.ShouldBeNil)
		_, err = res.DoCommand(ctx, infoLogCmd)
		test.That(t, err, test.ShouldBeNil)
		_, err = res.DoCommand(ctx, debugLogCmd)
		test.That(t, err, test.ShouldBeNil)

		// Each should output both an INFO level log and a DEBUG level log.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, observer.FilterMessageSnippet(infoLogLine).Len(), test.ShouldEqual, 1)
			test.That(t, observer.FilterMessageSnippet(debugLogLine).Len(), test.ShouldEqual, 1)
		})
	}

	// Mutate config to remove all log configurations.
	cfg.Components[0].LogConfiguration = nil
	cfg.Components[1].LogConfiguration = nil
	cfg.Services[0].LogConfiguration = nil
	cfg.Services[1].LogConfiguration = nil
	cfg.LogConfig = nil

	config.UpdateLoggerRegistryFromConfig(registry, cfg, logger)
	lr.Reconfigure(ctx, cfg)

	// Assert that all resources' loggers are still configured at DEBUG level
	// (INFO level and DEBUG level logs appear). In the absence of any log
	// configuration, log levels should fall back to level of top-level logger
	// (DEBUG in this case, due to using a test logger).
	//nolint:dupl
	for i, name := range resourceNames {
		// Use index (offset by 8 to account for previous logs) to differentiate logs from different resources.
		infoLogLine := fmt.Sprintf("info-level log line %d", i+8)
		infoLogCmd := map[string]interface{}{"command": "log", "msg": infoLogLine, "level": "info"}
		debugLogLine := fmt.Sprintf("debug-level log line %d", i+8)
		debugLogCmd := map[string]interface{}{"command": "log", "msg": debugLogLine, "level": "debug"}

		res, err := lr.ResourceByName(name)
		test.That(t, err, test.ShouldBeNil)
		_, err = res.DoCommand(ctx, infoLogCmd)
		test.That(t, err, test.ShouldBeNil)
		_, err = res.DoCommand(ctx, debugLogCmd)
		test.That(t, err, test.ShouldBeNil)

		// Each should output both an INFO level log and a DEBUG level log.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, observer.FilterMessageSnippet(infoLogLine).Len(), test.ShouldEqual, 1)
			test.That(t, observer.FilterMessageSnippet(debugLogLine).Len(), test.ShouldEqual, 1)
		})
	}
}

func TestCheckMaintenanceSensorReadings(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	t.Run("Sensor reading errors out", func(t *testing.T) {
		r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)
		localRobot := r.(*localRobot)
		canReconfigure, err := localRobot.checkMaintenanceSensorReadings(context.Background(), "", newErrorSensor())

		test.That(t, canReconfigure, test.ShouldEqual, false)
		test.That(t, err.Error(), test.ShouldEqual, "error reading maintenance sensor readings. Wallet not found")
	})
	t.Run("maintenanceAllowedKey does not exist", func(t *testing.T) {
		r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)
		localRobot := r.(*localRobot)
		canReconfigure, err := localRobot.checkMaintenanceSensorReadings(context.Background(), "keyDoesNotExist", newValidSensor())

		test.That(t, canReconfigure, test.ShouldEqual, false)
		test.That(t, err.Error(), test.ShouldEqual, "error getting maintenance_allowed_key keyDoesNotExist from sensor reading")
	})
	t.Run("maintenanceAllowedKey is a number not a boolean", func(t *testing.T) {
		r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)
		localRobot := r.(*localRobot)
		canReconfigure, err := localRobot.checkMaintenanceSensorReadings(context.Background(), "ThatIsNotAWallet", newValidSensor())

		test.That(t, canReconfigure, test.ShouldEqual, false)
		test.That(t, err.Error(), test.ShouldEqual, "maintenance_allowed_key ThatIsNotAWallet is not a bool value")
	})
	t.Run("maintenanceAllowedKey is one not a boolean", func(t *testing.T) {
		r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)
		localRobot := r.(*localRobot)
		canReconfigure, err := localRobot.checkMaintenanceSensorReadings(context.Background(), "OneIsNotTrue", newValidSensor())

		test.That(t, canReconfigure, test.ShouldEqual, false)
		test.That(t, err.Error(), test.ShouldEqual, "maintenance_allowed_key OneIsNotTrue is not a bool value")
	})
	t.Run("maintenanceAllowedKey is string true not a boolean", func(t *testing.T) {
		r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)
		localRobot := r.(*localRobot)
		canReconfigure, err := localRobot.checkMaintenanceSensorReadings(context.Background(), "TrueIsNotTrue", newValidSensor())

		test.That(t, canReconfigure, test.ShouldEqual, false)
		test.That(t, err.Error(), test.ShouldEqual, "maintenance_allowed_key TrueIsNotTrue is not a bool value")
	})
}

func TestCheckMaintenanceSensorReadingsSuccess(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	testsValid := []struct {
		testName              string
		canReconfigure        bool
		maintenanceAllowedKey string
		sensor                resource.Sensor
	}{
		{
			testName:              "Sensor returns reading false",
			canReconfigure:        false,
			maintenanceAllowedKey: "ThatsMyWallet",
			sensor:                newValidSensor(),
		},
		{
			testName:              "Sensor returns reading true",
			canReconfigure:        true,
			maintenanceAllowedKey: "ThatsNotMyWallet",
			sensor:                newValidSensor(),
		},
	}
	for _, tc := range testsValid {
		t.Run("", func(t *testing.T) {
			r := setupLocalRobot(t, context.Background(), &config.Config{}, logger)
			localRobot := r.(*localRobot)
			canReconfigure, err := localRobot.checkMaintenanceSensorReadings(context.Background(), tc.maintenanceAllowedKey, tc.sensor)

			test.That(t, canReconfigure, test.ShouldEqual, tc.canReconfigure)
			test.That(t, err, test.ShouldBeNil)
		})
	}
}

func newValidSensor() sensor.Sensor {
	s := &inject.Sensor{}
	s.ReadingsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
		// We want to ensure that we get the same readings after convering to proto and back to go
		readings := map[string]any{
			"ThatsMyWallet": false, "ThatsNotMyWallet": true,
			"ThatIsNotAWallet": 5, "TrueIsNotTrue": "true", "OneIsNotTrue": 1,
		}
		readingsProto, _ := protoutils.ReadingGoToProto(readings)
		retReadings, _ := protoutils.ReadingProtoToGo(readingsProto)
		return retReadings, nil
	}
	s.CloseFunc = func(ctx context.Context) error { return nil }
	return s
}

func newErrorSensor() sensor.Sensor {
	s := &inject.Sensor{}
	s.ReadingsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
		return nil, errors.New("Wallet not found")
	}
	return s
}

func newInvalidSensor() sensor.Sensor {
	s := &inject.Sensor{}
	s.ReadingsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
		return map[string]any{"ThatsMyWallet": true, "ThatsNotMyWallet": false}, nil
	}
	return s
}

func TestMaintenanceConfig(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	modelErrorSensor := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	resource.RegisterComponent(
		sensor.API,
		model,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			return newValidSensor(), nil
		}},
	)
	resource.RegisterComponent(
		sensor.API,
		modelErrorSensor,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			return newInvalidSensor(), nil
		}},
	)
	defer func() {
		resource.Deregister(sensor.API, model)
		resource.Deregister(sensor.API, modelErrorSensor)
	}()
	remoteCfg := &config.Config{
		Components: []resource.Config{
			{
				Name:  "sensor",
				Model: model,
				API:   sensor.API,
			},
		},
	}
	sensor1 := []resource.Config{
		{
			Name:  "sensor",
			Model: model,
			API:   sensor.API,
		},
	}
	sensor2 := []resource.Config{
		{
			Name:  "sensor2",
			API:   sensor.API,
			Model: model,
		},
	}
	// This needs to share a name with sensor so name colisions can be tested
	errorSensor := []resource.Config{
		{
			Name:  "sensor",
			API:   sensor.API,
			Model: modelErrorSensor,
		},
	}
	cfgBlocked := &config.Config{
		MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
		Components:        sensor2,
	}

	t.Run("maintenanceConfig sensor blocks reconfigure, reconfigure reenabled when maintenanceConfig removed", func(t *testing.T) {
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Components:        sensor1,
		}
		cfgUnblock := &config.Config{
			Components: sensor2,
		}

		r := setupLocalRobot(t, context.Background(), cfg, logger)
		sensorResource, err := r.ResourceByName(sensor.Named("sensor"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, sensorResource, test.ShouldNotBeNil)

		// Maintenance sensor says no, but the config is unchanged so nothing is blocked
		r.Reconfigure(ctx, &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Components:        sensor1,
		})
		test.That(t, r.(*localRobot).reconfigureBlocked.Load(), test.ShouldBeFalse)

		// Maintenance sensor will block reconfig so sensor2 should not be added
		r.Reconfigure(ctx, cfgBlocked)
		sensorBlocked, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, sensorBlocked, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))
		test.That(t, r.(*localRobot).reconfigureBlocked.Load(), test.ShouldBeTrue)

		// removing maintenance config unblocks reconfig and allows sensor to be added
		r.Reconfigure(ctx, cfgUnblock)
		sensorBlocked, err = r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, sensorBlocked, test.ShouldNotBeNil)
		test.That(t, r.(*localRobot).reconfigureBlocked.Load(), test.ShouldBeFalse)
	})

	t.Run("default services don't count as a held-back change", func(t *testing.T) {
		defAPI := resource.APINamespaceRDK.WithServiceType("maintenance_default_" + utils.RandomAlphaString(5))
		resource.RegisterDefaultService(defAPI, resource.DefaultServiceModel,
			resource.Registration[resource.Resource, resource.NoNativeConfig]{
				Constructor: func(_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger) (resource.Resource, error) {
					return &fakeDefaultSvc{Named: conf.ResourceName().AsNamed()}, nil
				},
			})
		defer resource.Deregister(defAPI, resource.DefaultServiceModel)

		maintenance := &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"}
		r := setupLocalRobot(t, ctx, &config.Config{Components: sensor1}, logger)
		_, err := r.ResourceByName(resource.NewName(defAPI, resource.DefaultServiceName))
		test.That(t, err, test.ShouldBeNil)

		r.Reconfigure(ctx, &config.Config{MaintenanceConfig: maintenance, Components: sensor1})
		test.That(t, r.(*localRobot).reconfigureBlocked.Load(), test.ShouldBeFalse)

		r.Reconfigure(ctx, &config.Config{MaintenanceConfig: maintenance, Components: sensor1})
		test.That(t, r.(*localRobot).reconfigureBlocked.Load(), test.ShouldBeFalse)

		bothSensors := append(append([]resource.Config{}, sensor1...), sensor2...)
		r.Reconfigure(ctx, &config.Config{MaintenanceConfig: maintenance, Components: bothSensors})
		test.That(t, r.(*localRobot).reconfigureBlocked.Load(), test.ShouldBeTrue)
		_, err = r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("remote sensor successfully blocks reconfigure when remote name is specified and not specified", func(t *testing.T) {
		ctx := context.Background()
		// Setup remote with maintenance sensor
		remote := setupLocalRobot(t, context.Background(), remoteCfg, logger)
		options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		err := remote.StartWeb(ctx, options)
		test.That(t, err, test.ShouldBeNil)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Remotes: []config.Remote{
				{
					Name:     "remote",
					Insecure: true,
					Address:  addr,
				},
			},
		}
		cfgBlocked := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Components:        sensor2,
		}
		cfgBlockedWithRemoteSpecified := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/remote:sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Components:        sensor2,
		}

		// Setup robot pointing maintenanceConfig at the remote sensor
		r := setupLocalRobot(t, context.Background(), cfg, logger)

		// reconfig should be blocked ensure new resource is not added
		r.Reconfigure(ctx, cfgBlocked)
		sensorBlocked, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, sensorBlocked, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))

		// Attempt to reconfig again using remote:sensor name
		// Reconfig should still be blocked
		r.Reconfigure(ctx, cfgBlockedWithRemoteSpecified)
		sensorBlocked, err = r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, sensorBlocked, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))
	})

	t.Run("conflicting remote and main sensor names default to main", func(t *testing.T) {
		ctx := context.Background()
		// Setup remote with error maintenance sensor, if sensor is ever called it will error and reconfigure normally
		remoteErrConfig := &config.Config{
			Components: errorSensor,
		}
		remote := setupLocalRobot(t, context.Background(), remoteErrConfig, logger)
		options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		err := remote.StartWeb(ctx, options)
		test.That(t, err, test.ShouldBeNil)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Remotes: []config.Remote{
				{
					Name:     "remote",
					Insecure: true,
					Address:  addr,
				},
			},
			Components: sensor1,
		}

		// Setup robot pointing maintenanceConfig with conflicting sensors
		r := setupLocalRobot(t, context.Background(), cfg, logger)

		// reconfig should be blocked since the sensor on main if chosen instead of the remote
		r.Reconfigure(ctx, cfgBlocked)
		sensorBlocked, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, sensorBlocked, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))
	})
	t.Run("multiple remotes with conflicting names errors out", func(t *testing.T) {
		ctx := context.Background()
		//  setup two identical remotes
		remote := setupLocalRobot(t, context.Background(), remoteCfg, logger)
		options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		err := remote.StartWeb(ctx, options)
		test.That(t, err, test.ShouldBeNil)
		remote2 := setupLocalRobot(t, context.Background(), remoteCfg, logger)
		options2, _, addr2 := robottestutils.CreateBaseOptionsAndListener(t)
		err = remote2.StartWeb(ctx, options2)
		test.That(t, err, test.ShouldBeNil)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Remotes: []config.Remote{
				{
					Name:     "remote",
					Insecure: true,
					Address:  addr,
				},
				{
					Name:     "remote2",
					Insecure: true,
					Address:  addr2,
				},
			},
		}

		cfgUnblocked := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet"},
			Components:        sensor2,
		}

		// Setup robot pointing maintenanceConfig with conflicting remote sensors
		r := setupLocalRobot(t, context.Background(), cfg, logger)

		// reconfig should not be blocked because the two remotes will have conflicting resources resulting in reconfiguring
		r.Reconfigure(ctx, cfgUnblocked)
		sensorUnBlocked, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, sensorUnBlocked, test.ShouldNotBeNil)
	})
}

// TestMaintenanceConfigFollowPart exercises the `follow_part` path, where a subpart defers its
// reconfigure decision to another part.
func TestMaintenanceConfigFollowPart(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	resource.RegisterComponent(
		sensor.API,
		model,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			return newValidSensor(), nil
		}},
	)
	defer resource.Deregister(sensor.API, model)

	// A second sensor we can add to configs and check presence of to determine if
	// reconfigure went through.
	sensor2 := []resource.Config{{Name: "sensor2", API: sensor.API, Model: model}}

	// Shrink the maintenanceProbeTimeout for tests.
	origProbeTimeout := maintenanceProbeTimeout
	maintenanceProbeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { maintenanceProbeTimeout = origProbeTimeout })

	// Starts a main part with a maintenance config.
	startMain := func(t *testing.T, mCfg *config.MaintenanceConfig) string {
		t.Helper()
		mainCfg := &config.Config{
			MaintenanceConfig: mCfg,
			Components:        []resource.Config{{Name: "sensor", Model: model, API: sensor.API}},
		}
		main := setupLocalRobot(t, context.Background(), mainCfg, logger)
		options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		test.That(t, main.StartWeb(ctx, options), test.ShouldBeNil)
		return addr
	}

	// Creates a subpart config to follow part at `addr` and have components `comps`
	// itself.
	subpartFollowPartCfg := func(addr string, comps []resource.Config) *config.Config {
		return &config.Config{
			AllowInsecureCreds: true, // main doesn't have auth configured
			MaintenanceConfig: &config.MaintenanceConfig{
				FollowPart: &config.FollowPartRef{Address: addr},
			},
			Components: comps,
		}
	}

	t.Run("main allows → subpart reconfigure proceeds", func(t *testing.T) {
		// "ThatsNotMyWallet" reads true on the valid sensor → main reports allowed=true.
		addr := startMain(t, &config.MaintenanceConfig{
			SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsNotMyWallet",
		})

		subLogger, logs := logging.NewObservedTestLogger(t)
		r := setupLocalRobot(t, ctx, subpartFollowPartCfg(addr, nil), subLogger)
		r.Reconfigure(ctx, subpartFollowPartCfg(addr, sensor2))

		got, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, got, test.ShouldNotBeNil)
		test.That(t, logs.FilterMessage("Reconfigure allowed by followed part").Len(), test.ShouldBeGreaterThanOrEqualTo, 1)
	})

	t.Run("main blocks → subpart reconfigure blocked", func(t *testing.T) {
		// "ThatsMyWallet" reads false on the valid sensor → main reports allowed=false.
		addr := startMain(t, &config.MaintenanceConfig{
			SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsMyWallet",
		})

		r := setupLocalRobot(t, ctx, subpartFollowPartCfg(addr, nil), logger)
		r.Reconfigure(ctx, subpartFollowPartCfg(addr, sensor2))

		got, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, got, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))
	})

	t.Run("main with no maintenance config → subpart reconfigure proceeds", func(t *testing.T) {
		// Main has no maintenance config, so it reports Allowed=true. The subpart proceeds.
		addr := startMain(t, nil)

		r := setupLocalRobot(t, ctx, subpartFollowPartCfg(addr, nil), logger)
		r.Reconfigure(ctx, subpartFollowPartCfg(addr, sensor2))

		got, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, got, test.ShouldNotBeNil)
	})

	t.Run("main unreachable → subpart reconfigure blocked", func(t *testing.T) {
		// Pick an address nothing is listening on.
		cfg := subpartFollowPartCfg("bad-address", nil)
		r := setupLocalRobot(t, ctx, cfg, logger)

		cfgWithReconfig := subpartFollowPartCfg("bad-address", sensor2)
		r.Reconfigure(ctx, cfgWithReconfig)

		got, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, got, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))
	})

	t.Run("borked follow_part address self-heals on next config push", func(t *testing.T) {
		addr := startMain(t, &config.MaintenanceConfig{
			SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsNotMyWallet",
		})

		badAddrCfg := subpartFollowPartCfg("bad-address", nil)
		r := setupLocalRobot(t, ctx, badAddrCfg, logger)

		// Confirm the bad address blocks reconfigure.
		r.Reconfigure(ctx, subpartFollowPartCfg("bad-address", sensor2))
		got, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, got, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, nodeNotFoundError("sensor2", sensor.API))

		// Push a corrected config. The next reconfigure uses the new address.
		r.Reconfigure(ctx, subpartFollowPartCfg(addr, sensor2))
		got, err = r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, got, test.ShouldNotBeNil)
	})

	t.Run("main itself follows another part", func(t *testing.T) {
		// A machine whose own maintenance is follow_part reports Allowed=true with a
		// FollowingReasonPrefix so a reader can detect a chain.
		cfg := subpartFollowPartCfg("random-address", nil)
		r := setupLocalRobot(t, ctx, cfg, logger)

		status, err := r.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, status.MaintenanceStatus, test.ShouldNotBeNil)
		test.That(t, status.MaintenanceStatus.Allowed, test.ShouldBeTrue)
		test.That(t, status.MaintenanceStatus.Reason, test.ShouldStartWith, robot.FollowingReasonPrefix)
		test.That(t, status.MaintenanceStatus.Reason, test.ShouldContainSubstring, "random-address")
	})

	t.Run("follow chain is loud but not blocking", func(t *testing.T) {
		// When the followed part is itself a follower, the reader proceeds (it honors the
		// reported Allowed=true) but logs an error naming the chained address.
		obsLogger, logs := logging.NewObservedTestLogger(t)

		// Leaf main allows reconfigure.
		leafAddr := startMain(t, &config.MaintenanceConfig{
			SensorName: "rdk:component:sensor/sensor", MaintenanceAllowedKey: "ThatsNotMyWallet",
		})

		// Middle main follows the leaf. Its reported status is Allowed=true, Reason="following <leafAddr>".
		middleCfg := &config.Config{
			AllowInsecureCreds: true,
			MaintenanceConfig:  &config.MaintenanceConfig{FollowPart: &config.FollowPartRef{Address: leafAddr}},
		}
		middle := setupLocalRobot(t, context.Background(), middleCfg, obsLogger)
		options, _, middleAddr := robottestutils.CreateBaseOptionsAndListener(t)
		test.That(t, middle.StartWeb(ctx, options), test.ShouldBeNil)

		// Subpart follows the _middle_ main.
		r := setupLocalRobot(t, ctx, subpartFollowPartCfg(middleAddr, nil), obsLogger)
		r.Reconfigure(ctx, subpartFollowPartCfg(middleAddr, sensor2))

		// Reconfigure still proceeds: the middle main said Allowed=true.
		got, err := r.ResourceByName(sensor.Named("sensor2"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, got, test.ShouldNotBeNil)

		// Error logs fire naming the chained address.
		test.That(t, logs.FilterMessageSnippet("follow_part target is itself following another part").Len(), test.ShouldBeGreaterThanOrEqualTo, 1)
	})
}

func TestMaintenanceConfigLogs(t *testing.T) {
	ctx := context.Background()
	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	modelErrorSensor := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	resource.RegisterComponent(
		sensor.API,
		model,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			return newValidSensor(), nil
		}},
	)
	resource.RegisterComponent(
		sensor.API,
		modelErrorSensor,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			return newErrorSensor(), nil
		}},
	)
	defer func() {
		resource.Deregister(sensor.API, model)
		resource.Deregister(sensor.API, modelErrorSensor)
	}()

	sensor1 := []resource.Config{
		{Name: "sensor", Model: model, API: sensor.API},
	}
	sensor2 := []resource.Config{
		{Name: "sensor2", Model: model, API: sensor.API},
	}
	errorSensor1 := []resource.Config{
		{Name: "sensor", Model: modelErrorSensor, API: sensor.API},
	}

	t.Run("sensor allows reconfigure", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/sensor",
				MaintenanceAllowedKey: "ThatsNotMyWallet",
			},
			Components: sensor1,
		}
		r := setupLocalRobot(t, ctx, cfg, logger)

		cfgWithMore := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/sensor",
				MaintenanceAllowedKey: "ThatsNotMyWallet",
			},
			Components: append(sensor1, sensor2...),
		}
		r.Reconfigure(ctx, cfgWithMore)

		test.That(t, logs.FilterMessage("Reconfigure allowed by maintenance sensor").Len(), test.ShouldEqual, 1)
	})

	t.Run("sensor blocks reconfigure", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/sensor",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
			Components: sensor1,
		}
		r := setupLocalRobot(t, ctx, cfg, logger)

		cfgBlocked := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/sensor",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
			Components: append(sensor1, sensor2...),
		}
		r.Reconfigure(ctx, cfgBlocked)

		test.That(t, logs.FilterMessage("Reconfigure NOT allowed by maintenance sensor").Len(), test.ShouldEqual, 1)
	})

	t.Run("error sensor", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/sensor",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
			Components: errorSensor1,
		}
		r := setupLocalRobot(t, ctx, cfg, logger)

		cfgBlocked := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/sensor",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
			Components: append(errorSensor1, sensor2...),
		}
		r.Reconfigure(ctx, cfgBlocked)

		test.That(t, logs.FilterMessage("Reconfigure NOT allowed due to error").Len(), test.ShouldEqual, 1)
	})

	t.Run("sensor not found", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		cfg := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/nonexistent",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
			Components: sensor1,
		}
		r := setupLocalRobot(t, ctx, cfg, logger)

		cfgWithMore := &config.Config{
			MaintenanceConfig: &config.MaintenanceConfig{
				SensorName:            "rdk:component:sensor/nonexistent",
				MaintenanceAllowedKey: "ThatsMyWallet",
			},
			Components: append(sensor1, sensor2...),
		}
		r.Reconfigure(ctx, cfgWithMore)

		// Construction and reconfiguration should both log here (setupLocalRobot does not go
		// through the "initializing" state that robot constructed through entrypoint code
		// does), so expect 2 logs.
		test.That(t, logs.FilterMessage("Reconfigure allowed despite error while checking").Len(), test.ShouldEqual, 2)
	})
}

func TestMaintenanceSensorRecheckedAfterFirstRun(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	var allowed atomic.Bool
	allowed.Store(true)
	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	resource.RegisterComponent(
		sensor.API,
		model,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			s := &inject.Sensor{}
			s.ReadingsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
				return map[string]interface{}{"allowed": allowed.Load()}, nil
			}
			return s, nil
		}},
	)
	defer resource.Deregister(sensor.API, model)

	// The first_run script connects to this listener and blocks until the test writes a line back.
	//nolint: noctx
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	firstRunScript := fmt.Sprintf(`#!/usr/bin/env bash
exec 3<>/dev/tcp/127.0.0.1/%d
read <&3
exit 0
`, listener.Addr().(*net.TCPAddr).Port)

	tarballPath := createTarballModule(t, firstRunScript)
	newConfig := func(revision string, modules ...config.Module) *config.Config {
		return &config.Config{
			Revision:          revision,
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/maint", MaintenanceAllowedKey: "allowed"},
			Components:        []resource.Config{{Name: "maint", API: sensor.API, Model: model}},
			Modules:           modules,
		}
	}
	module := config.Module{Name: "tarball-module", Type: config.ModuleTypeLocal, ExePath: tarballPath}
	r := setupLocalRobot(t, ctx, newConfig("rev1"), logger, WithViamHomeDir(t.TempDir()))

	reconfigureDone := make(chan struct{})
	go func() {
		defer close(reconfigureDone)
		r.Reconfigure(ctx, newConfig("rev2", module))
	}()

	// The machine becomes busy while the first_run script is executing.
	conn, err := listener.Accept()
	test.That(t, err, test.ShouldBeNil)
	allowed.Store(false)
	_, err = conn.Write([]byte("done\n"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, conn.Close(), test.ShouldBeNil)
	<-reconfigureDone

	test.That(t, r.Config().Modules, test.ShouldBeEmpty)
	mStatus, err := r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mStatus.Config.Revision, test.ShouldEqual, "rev1")
	test.That(t, logs.FilterMessage("Reconfigure NOT allowed by maintenance sensor").Len(), test.ShouldEqual, 1)

	// A rerun of the first_run script would fail to connect and abort the reconfigure.
	test.That(t, listener.Close(), test.ShouldBeNil)
	allowed.Store(true)
	r.Reconfigure(ctx, newConfig("rev2", module))

	test.That(t, r.Config().Modules, test.ShouldHaveLength, 1)
	mStatus, err = r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mStatus.Config.Revision, test.ShouldEqual, "rev2")
}

func TestRemovingOfflineRemote(t *testing.T) {
	logger, _ := logging.NewObservedTestLogger(t)
	ctx := context.Background()

	motorName := "remoteMotorFoo"
	motorResourceName := resource.NewName(motor.API, motorName)

	remoteCfg := &config.Config{
		Components: []resource.Config{
			{
				Name:                motorName,
				Model:               resource.DefaultModelFamily.WithModel("fake"),
				API:                 motor.API,
				ConvertedAttributes: &fakemotor.Config{},
			},
		},
	}

	remoteRobot := setupLocalRobot(t, ctx, remoteCfg, logger.Sublogger("remote"))
	remoteOptions, _, remoteAddr := robottestutils.CreateBaseOptionsAndListener(t)
	err := remoteRobot.StartWeb(ctx, remoteOptions)
	test.That(t, err, test.ShouldBeNil)

	// Set up a local main robot which is connected to the remote.
	mainRobotCfg := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "remote",
				Address: remoteAddr,
				// These values dictate how quickly we'll observe the remote going offline. And how
				// quickly we'll observe it coming back online.
				ConnectionCheckInterval: 10 * time.Millisecond,
				ReconnectInterval:       10 * time.Millisecond,
			},
		},
	}
	mainRobotI := setupLocalRobot(t, ctx, mainRobotCfg, logger.Sublogger("main"))
	// We'll manually access the resource manager to move the test forward.
	mainRobot := mainRobotI.(*localRobot)

	// Grab the RobotClient resource graph node from the main robot that is connected to the
	// remote. We'll use this to know when the main robot observes the remote has gone offline.
	mainToRemoteClientRes, _ := mainRobot.RemoteByName("remote")
	test.That(t, mainToRemoteClientRes, test.ShouldNotBeNil)
	mainToRemoteClient := mainToRemoteClientRes.(*client.RobotClient)
	test.That(t, mainToRemoteClient.Connected(), test.ShouldBeTrue)

	// Stop the remote's web server. Wait for the main robot to observe there's a connection problem.
	logger.Info("Stopping web")
	remoteRobot.StopWeb()
	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, mainToRemoteClient.Connected(), test.ShouldBeFalse)
	})

	// Reconfigure the main robot with the offline remote removed
	mainRobot.Reconfigure(ctx, &config.Config{})

	// Ensure that the remote has been removed correctly
	findRemote, ok := mainRobot.RemoteByName("remote")
	test.That(t, findRemote, test.ShouldBeEmpty)
	test.That(t, ok, test.ShouldBeFalse)

	// Ensure that motor is removed
	names := mainRobot.ResourceNames()
	test.That(t, names, test.ShouldNotContain, motorResourceName)
}

// TestRemovingOfflineRemotes tests a case where a robot's reconfigure loop is modifying
// a resource graph node at the same time as the complete config loop. In this case the remote is
// marked to be removed by the reconfig loop and then changed to [NodeStateUnhealthy] by the complete config
// loop. This caused the remote that should have been removed to be stay on the robot
// and continue to try and reconnect. We recreate that scenario and ensure that our fix
// prevents that behavior and removes the remote correctly.
func TestRemovingOfflineRemotes(t *testing.T) {
	// Close the robot to stop the background workers from processing any messages to triggerConfig
	r := setupLocalRobot(t, context.Background(), &config.Config{}, logging.NewInMemoryLogger(t), WithDisableCompleteConfigWorker())
	localRobot := r.(*localRobot)

	// Create a context that we can cancel to similuate the remote connection timeout
	ctxCompleteConfig, cancelCompleteConfig := context.WithCancel(context.Background())
	defer cancelCompleteConfig()

	// This cancel is used to ensure the goroutine is cleaned up properly after the test
	ctxReconfig, cancelReconfig := context.WithCancel(context.Background())
	defer cancelReconfig()

	// Create a remote graph node and manually add it to the graph
	// This is to avoid calling reconfigure and blocking on trying to connect to the remote
	remoteName := fromRemoteNameToRemoteNodeName("remoteOffline")
	configRemote := config.Remote{
		Name:    "remoteOffline",
		Address: "123.123.123.123",
	}
	configRemote.Validate("")
	node := resource.NewConfiguredGraphNode(
		resource.Config{
			ConvertedAttributes: &configRemote,
		}, nil, builtinModel,
	)
	// Set node to [NodeStateUnhealthy]
	node.LogAndSetLastError(errors.New("Its so bad plz help"))
	localRobot.manager.resources.AddNode(remoteName, node)

	// Set up a wait group to ensure go routines do not leak after test ends
	var wg sync.WaitGroup
	// Spin up the two competing go routines
	wg.Add(1)
	go func() {
		defer wg.Done()
		// manually grab the lock as completeConfig doesn't grab a lock
		localRobot.reconfigurationLock.Lock()
		defer localRobot.reconfigurationLock.Unlock()
		localRobot.manager.completeConfig(ctxCompleteConfig, localRobot, false)
	}()

	// Ensure that complete config grabs the lock
	time.Sleep(1 * time.Second)
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.Reconfigure(ctxReconfig, &config.Config{})
	}()

	// Sleep needed to ensure reconfig is waiting on complete cofig to release the lock
	// and that complete config is hanging on trying to dial the remote
	time.Sleep(2 * time.Second)

	// Ensure that the remote is not marked for removal while trying to connect to the remote
	remote, ok := localRobot.manager.resources.Node(remoteName)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, remote.MarkedForRemoval(), test.ShouldBeFalse)

	// Simulate a timeout by canceling the context while trying to connect to the remote
	cancelCompleteConfig()

	// Ensure that the remote is removed from the robot
	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		remote, ok := r.RemoteByName("remoteOffline")
		test.That(tb, ok, test.ShouldBeFalse)
		test.That(tb, remote, test.ShouldBeNil)
	})

	// Wait for both goroutines to complete before finishing test
	cancelReconfig()
	wg.Wait()
}

// TestModuleNamePassing asserts that module names are passed from viam-server -> module
// properly. Such that incoming requests from module -> viam-server identify themselves. And can be
// observed on contexts via `[r]grpc.GetModuleName(ctx)`.
func TestModuleNamePassing(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)

	ctx := context.Background()

	// We will inject a `ReadingsFunc` handler. The request should come from the `testmodule` and
	// the interceptors should pass along a module name. Which will get captured in the
	// `moduleNameCh` that the end of the test will assert on.
	//
	// The channel must be buffered to such that the `ReadingsFunc` returns without waiting on a
	// reader of the channel.
	moduleNameCh := make(chan string, 1)
	callbackSensor := inject.NewSensor("foo")
	callbackSensor.ReadingsFunc = func(ctx context.Context, extra map[string]any) (map[string]any, error) {
		moduleNameCh <- rgrpc.GetModuleName(ctx)
		return map[string]any{
			"reading": 42,
		}, nil
	}
	callbackSensor.CloseFunc = func(ctx context.Context) error {
		return nil
	}

	// The resource registry is a global. We must use unique model names to avoid unexpected
	// collisions.
	callbackModelName := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	resource.RegisterComponent(
		sensor.API,
		callbackModelName,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			// Be lazy -- just return an a singleton object.
			return callbackSensor, nil
		}},
	)

	const moduleName = "fancy_module_name"
	localRobot := setupLocalRobot(t, ctx, &config.Config{
		Modules: []config.Module{
			{
				Name:    moduleName,
				ExePath: rtestutils.BuildTempModule(t, "module/testmodule"),
				Type:    config.ModuleTypeLocal,
			},
		},
		Components: []resource.Config{
			// We will invoke a special `DoCommand` on `modularComp`. It will expect its `DependsOn:
			// "foo"` to be a sensor. And call the `Readings` API on that sensor.
			{
				Name:      "modularComp",
				API:       generic.API,
				Model:     resource.NewModel("rdk", "test", "helper"),
				DependsOn: []string{"foo"},
			},
			// `foo` will be a sensor that we've instrumented with the injected `ReadingsFunc`.
			{
				Name:  "foo",
				API:   sensor.API,
				Model: callbackModelName,
			},
		},
	}, logger)

	res, err := localRobot.ResourceByName(generic.Named("modularComp"))
	test.That(t, err, test.ShouldBeNil)

	_, err = res.DoCommand(ctx, map[string]interface{}{"command": "do_readings_on_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, <-moduleNameCh, test.ShouldEqual, moduleName)
}

func TestListTunnels(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	trafficTunnelEndpoints := []config.TrafficTunnelEndpoint{
		{
			Port:              9090,
			ConnectionTimeout: 20 * time.Second,
		},
		{
			Port:              27017,
			ConnectionTimeout: 40 * time.Millisecond,
		},
		{
			Port: 23654,
		},
	}
	cfg := &config.Config{
		Network: config.NetworkConfig{
			NetworkConfigData: config.NetworkConfigData{
				TrafficTunnelEndpoints: trafficTunnelEndpoints,
			},
		},
	}

	r := setupLocalRobot(t, ctx, cfg, logger)

	ttes, err := r.ListTunnels(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ttes, test.ShouldResemble, trafficTunnelEndpoints)
}

func TestInternalPanicFromModuleDoesNotCrash(t *testing.T) {
	// Primarily a regression test for one of the issues described in RSDK-11230.
	logger, logs := logging.NewObservedTestLogger(t)
	ctx := context.Background()

	panickingSensorModel := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))
	resource.RegisterComponent(
		sensor.API,
		panickingSensorModel,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (sensor.Sensor, error) {
			s := inject.NewSensor(conf.Name)
			s.ReadingsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
				panic("oh no")
			}
			return s, nil
		}},
	)

	testPath := rtestutils.BuildTempModule(t, "module/testmodule")
	helperModel := resource.NewModel("rdk", "test", "helper")
	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "s",
				Model: panickingSensorModel,
				API:   sensor.API,
			},
			{
				Name:      "h",
				Model:     helperModel,
				API:       generic.API,
				DependsOn: []string{"s"},
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	helper, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)

	_, err = helper.DoCommand(ctx, map[string]interface{}{"command": "do_readings_on_dep"})
	s, isGRPCErr := status.FromError(err)
	test.That(t, isGRPCErr, test.ShouldBeTrue)
	test.That(t, s.Code(), test.ShouldEqual, codes.Internal)
	test.That(t, s.Message(), test.ShouldContainSubstring, "oh no")

	test.That(t, logs.FilterMessageSnippet("panicked while calling unary server method for module request").Len(),
		test.ShouldEqual, 1)
}

func TestWeakDependenciesWithPrefix(t *testing.T) {
	// This test tests that weak dependencies are properly populated in the dependencies map with the remote prefix
	// attached to any remote resources.
	//
	// In this case, the shell resource is constructed with the remote resource as a weak
	// dependency since it is available at the time of construction. Because the resolved
	// weak dep set is unchanged afterwards, updateWeakAndOptionalDependents does not
	// trigger a follow-up reconfigure.
	t.Parallel()
	logger, logs := logging.NewObservedTestLogger(t)
	model := resource.DefaultModelFamily.WithModel(utils.RandomAlphaString(8))

	successLog := "found remote-sensor"
	dummyShell := inject.NewShellService("sensor")
	dummyShell.ReconfigureFunc = func(ctx context.Context, deps resource.Dependencies, conf resource.Config) error {
		if _, err := sensor.FromProvider(deps, "remote-sensor"); err != nil {
			return err
		}
		logger.Info(successLog)
		return nil
	}
	resource.RegisterService(
		shell.API,
		model,
		resource.Registration[shell.Service, resource.NoNativeConfig]{
			Constructor: func(
				ctx context.Context,
				deps resource.Dependencies,
				conf resource.Config,
				logger logging.Logger,
			) (shell.Service, error) {
				if _, err := sensor.FromProvider(deps, "remote-sensor"); err != nil {
					return nil, err
				}
				logger.Info(successLog)
				return dummyShell, nil
			},
			WeakDependencies: []resource.Matcher{resource.TypeMatcher{resource.APITypeComponentName}},
		},
	)

	defer func() {
		resource.Deregister(shell.API, model)
	}()

	ctx := context.Background()
	startWeb := func(r robot.LocalRobot) string {
		var boundAddress string
		for range 10 {
			port, err := utils.TryReserveRandomPort()
			test.That(t, err, test.ShouldBeNil)

			options := weboptions.New()
			boundAddress = fmt.Sprintf("localhost:%v", port)
			options.Network.BindAddress = boundAddress
			if err := r.StartWeb(ctx, options); err != nil {
				r.StopWeb()
				if strings.Contains(err.Error(), "address already in use") {
					logger.Infow("port in use; restarting on new port", "port", port, "err", err)
					continue
				}
				t.Fatalf("StartWeb error: %v", err)
			}
			break
		}
		return boundAddress
	}

	remCfg := &config.Config{
		Components: []resource.Config{
			{
				Model: fakeModel,
				Name:  "sensor",
				API:   sensor.API,
			},
		},
	}
	remoteRobot := setupLocalRobot(t, ctx, remCfg, logger.Sublogger("remoteRobot"))
	addr := startWeb(remoteRobot)
	test.That(t, addr, test.ShouldNotBeBlank)

	cfg := &config.Config{
		Remotes: []config.Remote{
			{
				Name:    "remote",
				Address: addr,
				Prefix:  "remote-",
			},
		},
		Components: []resource.Config{
			{
				Model: model,
				Name:  "shell",
				API:   shell.API,
			},
		},
	}
	setupLocalRobot(t, ctx, cfg, logger.Sublogger("robot"))

	testutils.WaitForAssertionWithSleep(t, time.Second, 5, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage(successLog).Len(),
			test.ShouldEqual, 1)
	})
}

func TestReconfigureTracing(t *testing.T) {
	testReconfigureTracing := func(t *testing.T, cloudID string) {
		var cloudConfig *config.Cloud
		expectedTraceSubdir := localConfigPartID
		if cloudID != "" {
			cloudConfig = &config.Cloud{ID: cloudID}
			expectedTraceSubdir = cloudID
		}

		// First test: configure robot without any tracing enabled, make sure no
		// files are created and no clients are stored on localRobot.
		emptyCfg := &config.Config{
			Cloud: cloudConfig,
		}
		logger, _ := logging.NewObservedTestLogger(t)

		// localRobot.Close shuts down the global trace objects. Reset them here to
		// make sure tracing will work after the first test.
		trace.SetProvider(t.Context())

		r := setupLocalRobot(t, context.Background(), emptyCfg, logger).(*localRobot)
		viamHome := r.homeDir

		test.That(t, r.traceClients.Load(), test.ShouldBeNil)
		tracePath := filepath.Join(viamHome, "trace")
		_, err := os.Stat(tracePath)
		test.That(t, os.IsNotExist(err), test.ShouldBeTrue)

		// Second test: enable tracing. Check that clients are stored on localRobot
		// and the disk exporter exports spans to the expected location.
		cfgWithTracing := &config.Config{
			Cloud: cloudConfig,
			Tracing: config.TracingConfig{
				Enabled: true,
				Disk:    true,
				Console: true,
			},
		}
		r.reconfigureTracing(t.Context(), cfgWithTracing)
		// Expect 1 instead of 2 because we don't add the development exporter.
		test.That(t, *r.traceClients.Load(), test.ShouldHaveLength, 1)
		spanName := "test file exporter " + t.Name()
		_, span := trace.StartSpan(t.Context(), spanName)
		span.End()

		// The file exporter is the easiest to verify: make sure it has been created
		// and contains the span we just made.
		testutils.WaitForAssertionWithSleep(t, time.Millisecond*500, 20, func(t testing.TB) {
			tracesFilePath := filepath.Join(tracePath, expectedTraceSubdir, "traces")
			_, err := os.Stat(tracesFilePath)
			test.That(t, err, test.ShouldBeNil)
			if err != nil {
				return
			}
			tracesFile, err := os.Open(tracesFilePath)
			test.That(t, err, test.ShouldBeNil)
			if err != nil {
				return
			}
			defer tracesFile.Close()
			reader := protoutils.NewDelimitedProtoReader[v1.ResourceSpans](tracesFile)
			defer reader.Close()
			for resourceSpan := range reader.All() {
				for _, scopeSpan := range resourceSpan.ScopeSpans {
					for _, span := range scopeSpan.Spans {
						if span.Name == spanName {
							return
						}
					}
				}
			}
			t.Error("Trace export file did not contain expected span")
		})

		// Third test: leave all exporters enabled but disable tracing with
		// `Enabled: false`. Check that the clients are all removed from
		// localrobot.
		cfgWithDisabledTracing := &config.Config{
			Cloud: cloudConfig,
			Tracing: config.TracingConfig{
				Enabled:      false,
				Disk:         true,
				Console:      true,
				OTLPEndpoint: "localhost:4317",
			},
		}
		r.reconfigureTracing(t.Context(), cfgWithDisabledTracing)
		test.That(t, r.traceClients.Load(), test.ShouldBeNil)
	}

	t.Run("with local config", func(t *testing.T) {
		testReconfigureTracing(t, "")
	})

	t.Run("with cloud config", func(t *testing.T) {
		testReconfigureTracing(t, "fake-cloud-id")
	})
}

// TestDependentReconnectsAfterDependencyNodeReadded verifies that a dependent stays connected to
// a dependency whose graph node is torn down and re-added.
//
// The reader is a modular resource that declares a dependency on sensor "s". Adding a duplicate
// "s" triggers a name collision that removes the "s" node along with its dependents. The reader
// is added in the same reconfigure, but its edge to "s" is not built yet when the collision
// snapshots which dependents to remove, so the reader is not torn down. It would then resolve
// "s" moments before "s" is removed and would then stay resolved with no edge, however resolution
// skips a dependency that is already marked for removal, so the reader instead stays pending and
// links to the healthy "s" once the collision clears.
func TestDependentReconnectsAfterDependencyNodeReadded(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")
	// Manually define models, as importing them can cause double registration.
	sensorModel := resource.NewModel("rdk", "test", "sensordep")

	modCfg := config.Module{Name: "mod", ExePath: testPath}
	sCfg := resource.Config{Name: "s", Model: fakeModel, API: sensor.API}
	// reader's Validate returns ["s"] as an implicit required dependency.
	readerCfg := resource.Config{
		Name: "reader", Model: sensorModel, API: sensor.API,
		Attributes: rutils.AttributeMap{"sensor": "s"},
	}
	readerName := sensor.Named("reader")

	r := setupLocalRobot(t, ctx,
		&config.Config{Modules: []config.Module{modCfg}},
		logger, WithDisableCompleteConfigWorker())
	lr := r.(*localRobot)

	// Add the reader together with a duplicate "s": the reader would resolve an edge to "s" in
	// the same reconfigure that the collision marks "s" for removal.
	r.Reconfigure(ctx, &config.Config{Modules: []config.Module{modCfg}, Components: []resource.Config{sCfg, sCfg, readerCfg}})
	// The collision clears, leaving a single healthy "s".
	r.Reconfigure(ctx, &config.Config{Modules: []config.Module{modCfg}, Components: []resource.Config{sCfg, readerCfg}})

	// The dependency "s" is available ...
	_, err := r.ResourceByName(sensor.Named("s"))
	test.That(t, err, test.ShouldBeNil)
	// ... and the reader is connected to it, rather than left available-but-disconnected.
	test.That(t, lr.manager.resources.GetAllParentsOf(readerName), test.ShouldContain, sensor.Named("s"))
	// ... and the edge is actually usable. The reader's Readings implementation just forwards
	// the call to its sensor dependency "s" so this call travels test -> reader -> s (hop over
	// the reader->s edge). If that edge existed in the graph but the underlying client was
	// unusable, this would error even though the GetAllParentsOf check above passed.
	reader, err := r.ResourceByName(readerName)
	test.That(t, err, test.ShouldBeNil)
	_, err = reader.(sensor.Sensor).Readings(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
}

func TestUserPermissionsHotReconfiguration(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	r := setupLocalRobot(t, ctx, &config.Config{}, logger)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, r.StartWeb(ctx, options), test.ShouldBeNil)

	// Without user_permissions, an unauthenticated client is unrestricted.
	rc := robottestutils.NewRobotClient(t, logger, addr, time.Second)
	_, err := rc.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)

	// Reconfiguring with user_permissions applies to the EXISTING connection: no web
	// service restart, no disconnect, but the unauthenticated client is now fully
	// restricted (beyond the exempt connection plumbing).
	r.Reconfigure(ctx, &config.Config{
		Auth: config.AuthConfig{
			UserPermissions: []config.UserPermission{
				{
					User: config.User{Type: config.UserTypeAPIKeyID, ID: "some-key-id"},
					Permissions: []config.Permission{
						{
							Resources:      []string{"_machine"},
							AllowedMethods: []string{"/viam.robot.v1.RobotService/GetMachineStatus"},
						},
					},
				},
			},
		},
	})
	_, err = rc.MachineStatus(ctx)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "PermissionDenied")

	// Reconfiguring back to no user_permissions restores access on the same connection.
	r.Reconfigure(ctx, &config.Config{})
	_, err = rc.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
}

func TestPackageManagerForModule(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r := setupLocalRobot(t, ctx, &config.Config{}, logger, WithViamHomeDir(t.TempDir())).(*localRobot)

	// The app names registry module packages differently from the module itself.
	pkgs := []config.PackageConfig{
		{Name: "some-model", Package: "org/some-model", Version: "1.0.0", Type: config.PackageTypeMlModel},
		{Name: "m_org_foo", Package: "org/foo", Version: "1.0.0", Type: config.PackageTypeModule},
	}
	pkgDir := pkgs[1].LocalDataDirectory(config.DefaultPackagesDir())

	for _, tc := range []struct {
		name    string
		mod     config.Module
		expMgr  packages.ManagerSyncer
		expName packages.PackageName
		expNoop bool
	}{
		{
			name:    "registry",
			mod:     config.Module{Name: "org_foo", Type: config.ModuleTypeRegistry, ExePath: filepath.Join(pkgDir, "bin", "foo")},
			expMgr:  r.packageManager,
			expName: "m_org_foo",
		},
		{
			name:    "registry without package",
			mod:     config.Module{Name: "org_foo", Type: config.ModuleTypeRegistry, ExePath: pkgDir + "-other/foo"},
			expNoop: true,
		},
		{
			name:    "local tarball",
			mod:     config.Module{Name: "bar", Type: config.ModuleTypeLocal, ExePath: "/tmp/bar.tar.gz"},
			expMgr:  r.localPackages,
			expName: "synthetic-bar",
		},
		{
			name:    "local executable",
			mod:     config.Module{Name: "baz", Type: config.ModuleTypeLocal, ExePath: "/tmp/baz"},
			expNoop: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, name := r.packageManagerForModule(tc.mod, pkgs)
			if tc.expNoop {
				test.That(t, mgr, test.ShouldHaveSameTypeAs, packages.NewNoopManager())
				return
			}
			test.That(t, mgr, test.ShouldEqual, tc.expMgr)
			test.That(t, name, test.ShouldEqual, tc.expName)
		})
	}
}
