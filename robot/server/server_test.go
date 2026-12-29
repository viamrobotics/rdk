package server_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"github.com/google/uuid"
	"github.com/jhump/protoreflect/grpcreflect"
	"go.uber.org/zap/zapcore"
	datasyncpb "go.viam.com/api/app/datasync/v1"
	packagespb "go.viam.com/api/app/packages/v1"
	commonpb "go.viam.com/api/common/v1"
	armpb "go.viam.com/api/component/arm/v1"
	pb "go.viam.com/api/robot/v1"
	"go.viam.com/test"
	utilsproto "go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.viam.com/rdk/cloud"
	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/operation"
	"go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/robot/packages"
	"go.viam.com/rdk/robot/server"
	"go.viam.com/rdk/session"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
)

var emptyResources = &pb.ResourceNamesResponse{
	Resources: []*commonpb.ResourceName{},
}

var serverNewResource = arm.Named("")

var serverOneResourceResponse = []*commonpb.ResourceName{
	{
		Namespace: string(serverNewResource.API.Type.Namespace),
		Type:      serverNewResource.API.Type.Name,
		Subtype:   serverNewResource.API.SubtypeName,
		Name:      serverNewResource.Name,
	},
}

func TestServer(t *testing.T) {
	t.Run("Metadata", func(t *testing.T) {
		injectRobot := &inject.Robot{}
		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return []resource.Name{} }
		server := server.New(injectRobot)

		resourceResp, err := server.ResourceNames(context.Background(), &pb.ResourceNamesRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resourceResp, test.ShouldResemble, emptyResources)

		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return []resource.Name{serverNewResource} }

		resourceResp, err = server.ResourceNames(context.Background(), &pb.ResourceNamesRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resourceResp.Resources, test.ShouldResemble, serverOneResourceResponse)
	})

	t.Run("GetMachineStatus", func(t *testing.T) {
		testCases := []struct {
			name                     string
			injectMachineStatus      robot.MachineStatus
			expConfig                *pb.ConfigStatus
			expResources             []*pb.ResourceStatus
			expState                 pb.GetMachineStatusResponse_State
			expBadResourceStateCount int
			expBadMachineStateCount  int
		}{
			{
				"no resources",
				robot.MachineStatus{
					Config:    config.Revision{Revision: "rev1"},
					Resources: []resource.Status{},
					State:     robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				0,
				0,
			},
			{
				"resource with unknown status",
				robot.MachineStatus{
					Config: config.Revision{Revision: "rev1"},
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("badArm"),
								Revision: "rev0",
							},
						},
					},
					State: robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("badArm")),
						State:    pb.ResourceStatus_STATE_UNSPECIFIED,
						Revision: "rev0",
					},
				},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				1,
				0,
			},
			{
				"resource with valid status",
				robot.MachineStatus{
					Config: config.Revision{Revision: "rev1"},
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("goodArm"),
								State:    resource.NodeStateConfiguring,
								Revision: "rev1",
							},
						},
					},
					State: robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("goodArm")),
						State:    pb.ResourceStatus_STATE_CONFIGURING,
						Revision: "rev1",
					},
				},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				0,
				0,
			},
			{
				"resource with empty cloud metadata",
				robot.MachineStatus{
					Config: config.Revision{Revision: "rev1"},
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("goodArm"),
								State:    resource.NodeStateConfiguring,
								Revision: "rev1",
							},
							CloudMetadata: cloud.Metadata{},
						},
					},
					State: robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{
					{
						Name:          protoutils.ResourceNameToProto(arm.Named("goodArm")),
						State:         pb.ResourceStatus_STATE_CONFIGURING,
						Revision:      "rev1",
						CloudMetadata: &pb.GetCloudMetadataResponse{},
					},
				},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				0,
				0,
			},
			{
				"resource with cloud metadata",
				robot.MachineStatus{
					Config: config.Revision{Revision: "rev1"},
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("arm1"),
								State:    resource.NodeStateConfiguring,
								Revision: "rev1",
							},
							CloudMetadata: cloud.Metadata{
								PrimaryOrgID:  "org1",
								LocationID:    "loc1",
								MachineID:     "mac1",
								MachinePartID: "part1",
							},
						},
						{
							NodeStatus: resource.NodeStatus{
								Name:  arm.Named("arm2").PrependRemote("remote1"),
								State: resource.NodeStateReady,
							},
							CloudMetadata: cloud.Metadata{
								PrimaryOrgID:  "org2",
								LocationID:    "loc2",
								MachineID:     "mac2",
								MachinePartID: "part2",
							},
						},
					},
					State: robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("arm1")),
						State:    pb.ResourceStatus_STATE_CONFIGURING,
						Revision: "rev1",
						CloudMetadata: protoutils.MetadataToProto(
							cloud.Metadata{
								PrimaryOrgID:  "org1",
								LocationID:    "loc1",
								MachineID:     "mac1",
								MachinePartID: "part1",
							},
						),
					},
					{
						Name:  protoutils.ResourceNameToProto(arm.Named("arm2").PrependRemote("remote1")),
						State: pb.ResourceStatus_STATE_READY,
						CloudMetadata: protoutils.MetadataToProto(
							cloud.Metadata{
								PrimaryOrgID:  "org2",
								LocationID:    "loc2",
								MachineID:     "mac2",
								MachinePartID: "part2",
							},
						),
					},
				},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				0,
				0,
			},
			{
				"resources with mixed valid and invalid statuses",
				robot.MachineStatus{
					Config: config.Revision{Revision: "rev1"},
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("goodArm"),
								State:    resource.NodeStateConfiguring,
								Revision: "rev1",
							},
						},
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("badArm"),
								Revision: "rev0",
							},
						},
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("anotherBadArm"),
								Revision: "rev-1",
							},
						},
					},
					State: robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("goodArm")),
						State:    pb.ResourceStatus_STATE_CONFIGURING,
						Revision: "rev1",
					},
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("badArm")),
						State:    pb.ResourceStatus_STATE_UNSPECIFIED,
						Revision: "rev0",
					},
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("anotherBadArm")),
						State:    pb.ResourceStatus_STATE_UNSPECIFIED,
						Revision: "rev-1",
					},
				},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				2,
				0,
			},
			{
				"unhealthy status",
				robot.MachineStatus{
					Config: config.Revision{Revision: "rev1"},
					Resources: []resource.Status{
						{
							NodeStatus: resource.NodeStatus{
								Name:     arm.Named("brokenArm"),
								Revision: "rev1",
								State:    resource.NodeStateUnhealthy,
								Error:    errors.New("bad configuration"),
							},
						},
					},
					State: robot.StateRunning,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{
					{
						Name:     protoutils.ResourceNameToProto(arm.Named("brokenArm")),
						State:    pb.ResourceStatus_STATE_UNHEALTHY,
						Revision: "rev1",
						Error:    "bad configuration",
					},
				},
				pb.GetMachineStatusResponse_STATE_RUNNING,
				0,
				0,
			},
			{
				"initializing machine state",
				robot.MachineStatus{
					Config:    config.Revision{Revision: "rev1"},
					Resources: []resource.Status{},
					State:     robot.StateInitializing,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{},
				pb.GetMachineStatusResponse_STATE_INITIALIZING,
				0,
				0,
			},
			{
				"unknown machine state",
				robot.MachineStatus{
					Config:    config.Revision{Revision: "rev1"},
					Resources: []resource.Status{},
					State:     robot.StateUnknown,
				},
				&pb.ConfigStatus{Revision: "rev1"},
				[]*pb.ResourceStatus{},
				pb.GetMachineStatusResponse_STATE_UNSPECIFIED,
				0,
				1,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				logger, logs := logging.NewObservedTestLogger(t)
				injectRobot := &inject.Robot{}
				server := server.New(injectRobot)
				req := pb.GetMachineStatusRequest{}
				injectRobot.LoggerFunc = func() logging.Logger {
					return logger
				}
				injectRobot.MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
					return tc.injectMachineStatus, nil
				}
				resp, err := server.GetMachineStatus(context.Background(), &req)
				test.That(t, err, test.ShouldBeNil)
				test.That(t, resp.GetConfig().GetRevision(), test.ShouldEqual, tc.expConfig.Revision)
				for i, res := range resp.GetResources() {
					test.That(t, res.GetName(), test.ShouldResemble, tc.expResources[i].Name)
					test.That(t, res.GetState(), test.ShouldResemble, tc.expResources[i].State)
					test.That(t, res.GetRevision(), test.ShouldEqual, tc.expResources[i].Revision)
				}

				test.That(t, resp.GetState(), test.ShouldEqual, tc.expState)

				const badResourceStateMsg = "resource in an unknown state"
				badResourceStateCount := logs.FilterLevelExact(zapcore.ErrorLevel).FilterMessageSnippet(badResourceStateMsg).Len()
				test.That(t, badResourceStateCount, test.ShouldEqual, tc.expBadResourceStateCount)

				const badMachineStateMsg = "machine in an unknown state"
				badMachineStateCount := logs.FilterLevelExact(zapcore.ErrorLevel).FilterMessageSnippet(badMachineStateMsg).Len()
				test.That(t, badMachineStateCount, test.ShouldEqual, tc.expBadMachineStateCount)
			})
		}
	})

	t.Run("GetMachineStatus with packages", func(t *testing.T) {
		lastUpdated := time.Date(2026, 7, 10, 12, 30, 0, 0, time.UTC)

		testCases := []struct {
			name           string
			injectPackages []packages.PackageStatus
			expPackages    []*pb.PackageStatus
		}{
			{
				"no packages",
				nil,
				nil,
			},
			{
				"package statuses in every state",
				[]packages.PackageStatus{
					{
						Name:            "downloading-module",
						Type:            config.PackageTypeModule,
						State:           packages.PackageStateDownloading,
						LastUpdated:     lastUpdated,
						Version:         "1.2.3",
						BytesDownloaded: 512,
						TotalBytes:      2048,
					},
					{
						Name:            "loading-ml-model",
						Type:            config.PackageTypeMlModel,
						State:           packages.PackageStateLoading,
						LastUpdated:     lastUpdated,
						Version:         "0.0.9",
						BytesDownloaded: 4096,
						TotalBytes:      4096,
					},
					{
						Name:        "first-run-module",
						Type:        config.PackageTypeModule,
						State:       packages.PackageStateFirstRun,
						LastUpdated: lastUpdated,
						Version:     "2.0.0",
					},
					{
						Name:            "ready-slam-map",
						Type:            config.PackageTypeSlamMap,
						State:           packages.PackageStateReady,
						LastUpdated:     lastUpdated,
						Version:         "3.4.5",
						BytesDownloaded: 1024,
						TotalBytes:      1024,
					},
					{
						Name:        "failed-module",
						Type:        config.PackageTypeModule,
						State:       packages.PackageStateFailed,
						Error:       "download failed",
						LastUpdated: lastUpdated,
						Version:     "0.1.0",
					},
					{
						Name:        "unknown-state-module",
						Type:        config.PackageTypeModule,
						State:       packages.PackageStateUnknown,
						LastUpdated: lastUpdated,
						Version:     "0.1.0",
					},
				},
				[]*pb.PackageStatus{
					{
						Name:            "downloading-module",
						Type:            packagespb.PackageType_PACKAGE_TYPE_MODULE,
						State:           pb.PackageStatus_STATE_DOWNLOADING,
						LastUpdated:     timestamppb.New(lastUpdated),
						Version:         "1.2.3",
						BytesDownloaded: 512,
						TotalBytes:      2048,
					},
					{
						Name:            "loading-ml-model",
						Type:            packagespb.PackageType_PACKAGE_TYPE_ML_MODEL,
						State:           pb.PackageStatus_STATE_LOADING,
						LastUpdated:     timestamppb.New(lastUpdated),
						Version:         "0.0.9",
						BytesDownloaded: 4096,
						TotalBytes:      4096,
					},
					{
						Name:        "first-run-module",
						Type:        packagespb.PackageType_PACKAGE_TYPE_MODULE,
						State:       pb.PackageStatus_STATE_FIRST_RUN,
						LastUpdated: timestamppb.New(lastUpdated),
						Version:     "2.0.0",
					},
					{
						Name:            "ready-slam-map",
						Type:            packagespb.PackageType_PACKAGE_TYPE_SLAM_MAP,
						State:           pb.PackageStatus_STATE_READY,
						LastUpdated:     timestamppb.New(lastUpdated),
						Version:         "3.4.5",
						BytesDownloaded: 1024,
						TotalBytes:      1024,
					},
					{
						Name:        "failed-module",
						Type:        packagespb.PackageType_PACKAGE_TYPE_MODULE,
						State:       pb.PackageStatus_STATE_FAILED,
						Error:       "download failed",
						LastUpdated: timestamppb.New(lastUpdated),
						Version:     "0.1.0",
					},
					{
						Name:        "unknown-state-module",
						Type:        packagespb.PackageType_PACKAGE_TYPE_MODULE,
						State:       pb.PackageStatus_STATE_UNSPECIFIED,
						LastUpdated: timestamppb.New(lastUpdated),
						Version:     "0.1.0",
					},
				},
			},
			{
				"package with invalid type",
				[]packages.PackageStatus{
					{
						Name:        "bad-type-package",
						Type:        config.PackageType("not-a-real-type"),
						State:       packages.PackageStateReady,
						LastUpdated: lastUpdated,
						Version:     "1.0.0",
					},
				},
				[]*pb.PackageStatus{
					{
						Name:        "bad-type-package",
						Type:        packagespb.PackageType_PACKAGE_TYPE_UNSPECIFIED,
						State:       pb.PackageStatus_STATE_READY,
						LastUpdated: timestamppb.New(lastUpdated),
						Version:     "1.0.0",
					},
				},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				logger := logging.NewTestLogger(t)
				injectRobot := &inject.Robot{}
				server := server.New(injectRobot)
				injectRobot.LoggerFunc = func() logging.Logger {
					return logger
				}
				injectRobot.MachineStatusFunc = func(ctx context.Context) (robot.MachineStatus, error) {
					return robot.MachineStatus{
						Config:   config.Revision{Revision: "rev1"},
						State:    robot.StateRunning,
						Packages: tc.injectPackages,
					}, nil
				}

				resp, err := server.GetMachineStatus(context.Background(), &pb.GetMachineStatusRequest{})
				test.That(t, err, test.ShouldBeNil)
				test.That(t, len(resp.GetPackages()), test.ShouldEqual, len(tc.expPackages))
				for i, pkg := range resp.GetPackages() {
					exp := tc.expPackages[i]
					test.That(t, pkg.GetName(), test.ShouldEqual, exp.Name)
					test.That(t, pkg.GetType(), test.ShouldEqual, exp.Type)
					test.That(t, pkg.GetState(), test.ShouldEqual, exp.State)
					test.That(t, pkg.GetError(), test.ShouldEqual, exp.Error)
					test.That(t, pkg.GetLastUpdated().AsTime(), test.ShouldEqual, exp.LastUpdated.AsTime())
					test.That(t, pkg.GetVersion(), test.ShouldEqual, exp.Version)
					test.That(t, pkg.GetBytesDownloaded(), test.ShouldEqual, exp.BytesDownloaded)
					test.That(t, pkg.GetTotalBytes(), test.ShouldEqual, exp.TotalBytes)
				}
			})
		}
	})

	t.Run("GetCloudMetadata", func(t *testing.T) {
		injectRobot := &inject.Robot{}
		server := server.New(injectRobot)
		req := pb.GetCloudMetadataRequest{}
		injectRobot.CloudMetadataFunc = func(ctx context.Context) (cloud.Metadata, error) {
			return cloud.Metadata{
				PrimaryOrgID:  "the-primary-org",
				LocationID:    "the-location",
				MachineID:     "the-machine",
				MachinePartID: "the-robot-part",
			}, nil
		}
		resp, err := server.GetCloudMetadata(context.Background(), &req)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetLocationId(), test.ShouldEqual, "the-location")
		test.That(t, resp.GetPrimaryOrgId(), test.ShouldEqual, "the-primary-org")
		test.That(t, resp.GetMachineId(), test.ShouldEqual, "the-machine")
		test.That(t, resp.GetMachinePartId(), test.ShouldEqual, "the-robot-part")
	})

	t.Run("GetModelsFromModules", func(t *testing.T) {
		injectRobot := &inject.Robot{}
		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return []resource.Name{} }
		server := server.New(injectRobot)

		expectedModels := []resource.ModuleModel{
			{
				ModuleName:      "simple-module",
				API:             resource.NewAPI("rdk", "component", "generic"),
				Model:           resource.NewModel("acme", "demo", "mycounter"),
				FromLocalModule: false,
			},
			{
				ModuleName:      "simple-module2",
				API:             resource.NewAPI("rdk", "component", "generic"),
				Model:           resource.NewModel("acme", "demo", "mycounter"),
				FromLocalModule: true,
			},
		}
		injectRobot.GetModelsFromModulesFunc = func(context.Context) ([]resource.ModuleModel, error) {
			return expectedModels, nil
		}
		expectedProto := []*pb.ModuleModel{expectedModels[0].ToProto(), expectedModels[1].ToProto()}

		req := &pb.GetModelsFromModulesRequest{}
		resp, err := server.GetModelsFromModules(context.Background(), req)
		test.That(t, err, test.ShouldBeNil)
		protoModels := resp.GetModels()
		test.That(t, len(protoModels), test.ShouldEqual, 2)
		test.That(t, protoModels, test.ShouldResemble, expectedProto)
		for index, protoModel := range protoModels {
			test.That(t, protoModel.ModuleName, test.ShouldEqual, expectedProto[index].ModuleName)
			test.That(t, protoModel.ModuleName, test.ShouldEqual, expectedModels[index].ModuleName)
			test.That(t, protoModel.Model, test.ShouldEqual, expectedProto[index].Model)
			test.That(t, protoModel.Model, test.ShouldEqual, expectedModels[index].Model.String())
			test.That(t, protoModel.Api, test.ShouldEqual, expectedProto[index].Api)
			test.That(t, protoModel.Api, test.ShouldEqual, expectedModels[index].API.String())
			test.That(t, protoModel.FromLocalModule, test.ShouldEqual, expectedProto[index].FromLocalModule)
			test.That(t, protoModel.FromLocalModule, test.ShouldEqual, expectedModels[index].FromLocalModule)
		}
	})

	t.Run("ResourceRPCSubtypes", func(t *testing.T) {
		injectRobot := &inject.Robot{}
		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return nil }
		server := server.New(injectRobot)

		typesResp, err := server.ResourceRPCSubtypes(context.Background(), &pb.ResourceRPCSubtypesRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, typesResp, test.ShouldResemble, &pb.ResourceRPCSubtypesResponse{
			ResourceRpcSubtypes: []*pb.ResourceRPCSubtype{},
		})

		desc1, err := grpcreflect.LoadServiceDescriptor(&pb.RobotService_ServiceDesc)
		test.That(t, err, test.ShouldBeNil)

		desc2, err := grpcreflect.LoadServiceDescriptor(&armpb.ArmService_ServiceDesc)
		test.That(t, err, test.ShouldBeNil)

		otherAPI := resource.NewAPI("acme", "component", "wat")
		respWith := []resource.RPCAPI{
			{
				API:  serverNewResource.API,
				Desc: desc1,
			},
			{
				API:  resource.NewAPI("acme", "component", "wat"),
				Desc: desc2,
			},
		}

		expectedResp := []*pb.ResourceRPCSubtype{
			{
				Subtype: &commonpb.ResourceName{
					Namespace: string(serverNewResource.API.Type.Namespace),
					Type:      serverNewResource.API.Type.Name,
					Subtype:   serverNewResource.API.SubtypeName,
				},
				ProtoService: desc1.GetFullyQualifiedName(),
			},
			{
				Subtype: &commonpb.ResourceName{
					Namespace: string(otherAPI.Type.Namespace),
					Type:      otherAPI.Type.Name,
					Subtype:   otherAPI.SubtypeName,
				},
				ProtoService: desc2.GetFullyQualifiedName(),
			},
		}

		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return respWith }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return nil }

		typesResp, err = server.ResourceRPCSubtypes(context.Background(), &pb.ResourceRPCSubtypesRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, typesResp.ResourceRpcSubtypes, test.ShouldResemble, expectedResp)
	})

	t.Run("GetOperations", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		injectRobot := &inject.Robot{}
		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return nil }
		injectRobot.LoggerFunc = func() logging.Logger {
			return logger
		}
		server := server.New(injectRobot)

		opsResp, err := server.GetOperations(context.Background(), &pb.GetOperationsRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, opsResp, test.ShouldResemble, &pb.GetOperationsResponse{
			Operations: []*pb.Operation{},
		})

		sess1 := session.New(context.Background(), "owner1", time.Minute, nil)
		sess2 := session.New(context.Background(), "owner2", time.Minute, nil)
		sess1Ctx := session.ToContext(context.Background(), sess1)
		sess2Ctx := session.ToContext(context.Background(), sess2)
		op1, cancel1 := injectRobot.OperationManager().Create(context.Background(), "something1", nil)
		defer cancel1()

		op2, cancel2 := injectRobot.OperationManager().Create(sess1Ctx, "something2", nil)
		defer cancel2()

		op3, cancel3 := injectRobot.OperationManager().Create(sess2Ctx, "something3", nil)
		defer cancel3()

		opsResp, err = server.GetOperations(context.Background(), &pb.GetOperationsRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, opsResp.Operations, test.ShouldHaveLength, 3)

		for idx, searchFor := range []struct {
			opID   uuid.UUID
			sessID uuid.UUID
		}{
			{operation.Get(op1).ID, uuid.Nil},
			{operation.Get(op2).ID, sess1.ID()},
			{operation.Get(op3).ID, sess2.ID()},
		} {
			t.Run(fmt.Sprintf("check op=%d", idx), func(t *testing.T) {
				for _, op := range opsResp.Operations {
					if op.Id == searchFor.opID.String() {
						if searchFor.sessID == uuid.Nil {
							test.That(t, op.SessionId, test.ShouldBeNil)
							return
						}
						test.That(t, op.SessionId, test.ShouldNotBeNil)
						test.That(t, *op.SessionId, test.ShouldEqual, searchFor.sessID.String())
						return
					}
				}
				t.Fail()
			})
		}
	})

	t.Run("GetSessions", func(t *testing.T) {
		sessMgr := &sessionManager{}
		injectRobot := &inject.Robot{SessMgr: sessMgr}
		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return nil }
		server := server.New(injectRobot)

		sessResp, err := server.GetSessions(context.Background(), &pb.GetSessionsRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, sessResp, test.ShouldResemble, &pb.GetSessionsResponse{
			Sessions: []*pb.Session{},
		})

		ownerID1 := "owner1"
		remoteAddr1 := &net.TCPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 5}
		ctx1 := peer.NewContext(context.Background(), &peer.Peer{
			Addr: remoteAddr1,
		})
		remoteAddr2 := &net.TCPAddr{IP: net.IPv4(2, 2, 3, 8), Port: 9}
		ctx2 := peer.NewContext(context.Background(), &peer.Peer{
			Addr: remoteAddr2,
		})

		ownerID2 := "owner2"
		dur := time.Second

		sessions := []*session.Session{
			session.New(ctx1, ownerID1, dur, nil),
			session.New(ctx2, ownerID2, dur, nil),
		}

		sessMgr.mu.Lock()
		sessMgr.sessions = sessions
		sessMgr.mu.Unlock()

		sessResp, err = server.GetSessions(context.Background(), &pb.GetSessionsRequest{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, sessResp, test.ShouldResemble, &pb.GetSessionsResponse{
			Sessions: []*pb.Session{
				{
					Id:                 sessions[0].ID().String(),
					PeerConnectionInfo: sessions[0].PeerConnectionInfo(),
				},
				{
					Id:                 sessions[1].ID().String(),
					PeerConnectionInfo: sessions[1].PeerConnectionInfo(),
				},
			},
		})
	})

	t.Run("Shutdown", func(t *testing.T) {
		injectRobot := &inject.Robot{}
		injectRobot.ResourceRPCAPIsFunc = func() []resource.RPCAPI { return nil }
		injectRobot.ResourceNamesFunc = func() []resource.Name { return nil }
		shutdownCalled := false
		injectRobot.ShutdownFunc = func(ctx context.Context) error {
			shutdownCalled = true
			return nil
		}

		server := server.New(injectRobot)
		req := pb.ShutdownRequest{}

		_, err := server.Shutdown(context.Background(), &req)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, shutdownCalled, test.ShouldBeTrue)
	})

	t.Run("GetVersion", func(t *testing.T) {
		injectRobot := &inject.Robot{}
		req := pb.GetVersionRequest{}

		server := server.New(injectRobot)
		resp, err := server.GetVersion(context.Background(), &req)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetPlatform(), test.ShouldEqual, "rdk")
		test.That(t, resp.GetVersion(), test.ShouldEqual, "dev-unknown")
		test.That(t, resp.GetApiVersion(), test.ShouldEqual, "?")
	})

	t.Run("UploadDataFromPath", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		activityLogs := logging.NewObservedActivityLogger(t, logger)
		injectRobot := &inject.Robot{LoggerFunc: func() logging.Logger { return logger }}
		server := server.New(injectRobot)
		ctx := rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{Entity: "key-1"})

		ext, err := utilsproto.StructToStructPb(map[string]interface{}{"foo": "bar"})
		test.That(t, err, test.ShouldBeNil)

		// success: request fields (incl. extra) reach the robot, and counts/ids map back through.
		injectRobot.UploadDataFromPathFunc = func(
			ctx context.Context, path string, md *datasyncpb.UploadMetadata, extra map[string]interface{},
		) (robot.UploadDataFromPathResult, error) {
			test.That(t, path, test.ShouldEqual, "/data/foo")
			test.That(t, md.GetTags(), test.ShouldResemble, []string{"tag1"})
			test.That(t, extra, test.ShouldResemble, map[string]interface{}{"foo": "bar"})
			return robot.UploadDataFromPathResult{
				FilesUploaded: 2,
				FilesFailed:   0,
				BytesUploaded: 512,
				BytesTotal:    512,
				IDs:           []string{"a", "b"},
			}, nil
		}

		resp, err := server.UploadDataFromPath(ctx, &pb.UploadDataFromPathRequest{
			Path:           "/data/foo",
			UploadMetadata: &datasyncpb.UploadMetadata{Tags: []string{"tag1"}},
			Extra:          ext,
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetFilesUploaded(), test.ShouldEqual, uint64(2))
		test.That(t, resp.GetFilesFailed(), test.ShouldEqual, uint64(0))
		test.That(t, resp.GetBytesUploaded(), test.ShouldEqual, uint64(512))
		test.That(t, resp.GetBytesTotal(), test.ShouldEqual, uint64(512))
		test.That(t, resp.GetIds(), test.ShouldResemble, []string{"a", "b"})

		// the request is logged with its caller, on the diagnostic audit logger and not as activity.
		audits := logs.FilterMessage("data upload from path requested").All()
		test.That(t, audits, test.ShouldHaveLength, 1)
		test.That(t, audits[0].LoggerName, test.ShouldEndWith, ".networking.audit")
		fields := audits[0].ContextMap()
		test.That(t, fields["path"], test.ShouldEqual, "/data/foo")
		test.That(t, fields["auth_type"], test.ShouldEqual, "api-key-id")
		test.That(t, fields["auth_id"], test.ShouldEqual, "key-1")
		test.That(t, activityLogs.All(), test.ShouldBeEmpty)

		// error is surfaced to the caller.
		injectRobot.UploadDataFromPathFunc = func(
			ctx context.Context, path string, md *datasyncpb.UploadMetadata, extra map[string]interface{},
		) (robot.UploadDataFromPathResult, error) {
			return robot.UploadDataFromPathResult{}, errors.New("no data manager service configured")
		}
		_, err = server.UploadDataFromPath(ctx, &pb.UploadDataFromPathRequest{Path: "/data/foo"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "no data manager")
	})
}

func TestModuleLogTimestamp(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)
	injectRobot := &inject.Robot{}
	injectRobot.LoggerFunc = func() logging.Logger { return logger }
	srv := server.New(injectRobot)

	// Piggy back this test for roundtripping of the `Caller` field.
	caller, err := utilsproto.StructToStructPb(logging.WrapEntryCaller(zapcore.EntryCaller{
		Defined:  true,
		PC:       0,
		File:     "some_filename.go",
		Line:     67,
		Function: "TestModuleLogTimestamp",
	}))
	test.That(t, err, test.ShouldBeNil)

	_, err = srv.Log(context.Background(), &pb.LogRequest{
		Logs: []*commonpb.LogEntry{{
			Level:   "info",
			Time:    timestamppb.New(time.Now().Add(-2 * time.Hour)),
			Message: "old log contains `log_ts`",
			Caller:  caller,
		}},
	})
	test.That(t, err, test.ShouldBeNil)
	// Dan: This half of the test works "in the favor" of a race. If this fails, there's a real
	// bug/change in expected behavior.
	logsWithTS := logs.FilterFieldKey("log_ts")
	test.That(t, logsWithTS.Len(), test.ShouldEqual, 1)

	// Assert that the caller roundtripped.
	deserializedCaller := logsWithTS.All()[0].Caller
	test.That(t, deserializedCaller.Defined, test.ShouldBeTrue)
	test.That(t, deserializedCaller.File, test.ShouldEqual, "some_filename.go")
	test.That(t, deserializedCaller.Line, test.ShouldEqual, 67)
	test.That(t, deserializedCaller.Function, test.ShouldEqual, "TestModuleLogTimestamp")

	logs.TakeAll() // clear logs

	_, err = srv.Log(context.Background(), &pb.LogRequest{
		Logs: []*commonpb.LogEntry{{
			Level:   "info",
			Time:    timestamppb.New(time.Now()),
			Message: "recent log does not contain `log_ts`",
		}},
	})
	test.That(t, err, test.ShouldBeNil)
	// Dan: Technically a race given the web server calls `time.Now`. This test isn't critical, can
	// remove if it becomes a problem.
	test.That(t, logs.FilterFieldKey("log_ts").Len(), test.ShouldEqual, 0)
}

func TestServerFrameSystemConfig(t *testing.T) {
	injectRobot := &inject.Robot{}

	o1 := &spatialmath.R4AA{Theta: math.Pi / 2, RZ: 1}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	// test working config function
	t.Run("test working config function", func(t *testing.T) {
		l1 := &referenceframe.LinkConfig{
			ID:          "frame1",
			Parent:      referenceframe.World,
			Translation: r3.Vector{X: 1, Y: 2, Z: 3},
			Orientation: o1Cfg,
			Geometry:    &spatialmath.GeometryConfig{Type: "box", X: 1, Y: 2, Z: 1},
		}
		lif1, err := l1.ParseConfig()
		test.That(t, err, test.ShouldBeNil)
		l2 := &referenceframe.LinkConfig{
			ID:          "frame2",
			Parent:      "frame1",
			Translation: r3.Vector{X: 1, Y: 2, Z: 3},
			Geometry:    &spatialmath.GeometryConfig{Type: "box", X: 1, Y: 2, Z: 1},
		}
		lif2, err := l2.ParseConfig()
		test.That(t, err, test.ShouldBeNil)
		fsConfigs := []*referenceframe.FrameSystemPart{
			{
				FrameConfig: lif1,
			},
			{
				FrameConfig: lif2,
			},
		}

		injectRobot.FrameSystemConfigFunc = func(ctx context.Context) (*framesystem.Config, error) {
			return &framesystem.Config{Parts: fsConfigs}, nil
		}
		server := server.New(injectRobot)
		req := &pb.FrameSystemConfigRequest{}
		resp, err := server.FrameSystemConfig(context.Background(), req)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(resp.FrameSystemConfigs), test.ShouldEqual, len(fsConfigs))
		test.That(t, resp.FrameSystemConfigs[0].Frame.ReferenceFrame, test.ShouldEqual, fsConfigs[0].FrameConfig.Name())
		test.That(
			t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.ReferenceFrame,
			test.ShouldEqual,
			fsConfigs[0].FrameConfig.Parent(),
		)
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.X,
			test.ShouldAlmostEqual,
			fsConfigs[0].FrameConfig.Pose().Point().X,
		)
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.Y,
			test.ShouldAlmostEqual,
			fsConfigs[0].FrameConfig.Pose().Point().Y,
		)
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.Z,
			test.ShouldAlmostEqual,
			fsConfigs[0].FrameConfig.Pose().Point().Z,
		)
		pose := fsConfigs[0].FrameConfig.Pose()
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.OX,
			test.ShouldAlmostEqual,
			pose.Orientation().OrientationVectorDegrees().OX,
		)
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.OY,
			test.ShouldAlmostEqual,
			pose.Orientation().OrientationVectorDegrees().OY,
		)
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.OZ,
			test.ShouldAlmostEqual,
			pose.Orientation().OrientationVectorDegrees().OZ,
		)
		test.That(t,
			resp.FrameSystemConfigs[0].Frame.PoseInObserverFrame.Pose.Theta,
			test.ShouldAlmostEqual,
			pose.Orientation().OrientationVectorDegrees().Theta,
		)
	})

	t.Run("test failing config function", func(t *testing.T) {
		expectedErr := errors.New("failed to retrieve config")
		injectRobot.FrameSystemConfigFunc = func(ctx context.Context) (*framesystem.Config, error) {
			return nil, expectedErr
		}
		req := &pb.FrameSystemConfigRequest{}
		server := server.New(injectRobot)
		resp, err := server.FrameSystemConfig(context.Background(), req)
		test.That(t, resp, test.ShouldBeNil)
		test.That(t, err, test.ShouldBeError, expectedErr)
	})

	injectRobot = &inject.Robot{}

	t.Run("test failing on nonexistent server", func(t *testing.T) {
		req := &pb.FrameSystemConfigRequest{}
		server := server.New(injectRobot)
		test.That(t, func() { server.FrameSystemConfig(context.Background(), req) }, test.ShouldPanic)
	})
}

type sessionManager struct {
	mu       sync.Mutex
	sessions []*session.Session
}

func (mgr *sessionManager) Start(ctx context.Context, ownerID string) (*session.Session, error) {
	panic("unimplemented")
}

func (mgr *sessionManager) All() []*session.Session {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return mgr.sessions
}

func (mgr *sessionManager) FindByID(ctx context.Context, id uuid.UUID, ownerID string) (*session.Session, error) {
	panic("unimplemented")
}

func (mgr *sessionManager) AssociateResource(id uuid.UUID, resourceName resource.Name) {
	panic("unimplemented")
}

func (mgr *sessionManager) Close() {
}

func (mgr *sessionManager) ServerInterceptors() session.ServerInterceptors {
	panic("unimplemented")
}
