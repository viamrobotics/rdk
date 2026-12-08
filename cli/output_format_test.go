package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	apppb "go.viam.com/api/app/v1"
	"go.viam.com/test"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.viam.com/rdk/testutils/inject"
)

var fleetLastAccess = time.Date(2026, 11, 25, 14, 2, 11, 0, time.UTC)

// fleetOrgID is a UUID because the CLI only matches an organization by ID when it is one.
const fleetOrgID = "3f6b8a52-1c4e-4d2a-9b7f-0e5d6c8a1b23"

const fleetSecret = "do-not-print-this-secret"

// fleetAppClient fakes one org with one location holding one online machine that has a main part
// and a second part. The location and parts carry secrets that JSON output must leave out.
func fleetAppClient() *inject.AppServiceClient {
	org := &apppb.Organization{Id: fleetOrgID, Name: "jedi", PublicNamespace: "anakin"}
	loc := &apppb.Location{
		Id: "loc-1", Name: "naboo", ParentLocationId: "loc-0", RobotCount: 1,
		Auth: &apppb.LocationAuth{Secret: fleetSecret, Secrets: []*apppb.SharedSecret{{Id: "s-1", Secret: fleetSecret}}},
	}
	robot := &apppb.Robot{
		Id: "robot-1", Name: "r2d2", Location: "loc-1",
		LastAccess: timestamppb.New(fleetLastAccess), OnlineState: apppb.OnlineState_ONLINE_STATE_ONLINE,
	}
	parts := []*apppb.RobotPart{
		{
			Id: "part-main", Name: "r2d2-main", MainPart: true, Secret: fleetSecret,
			Secrets:    []*apppb.SharedSecret{{Id: "s-2", Secret: fleetSecret}},
			LastAccess: timestamppb.New(fleetLastAccess), OnlineState: apppb.OnlineState_ONLINE_STATE_ONLINE,
		},
		{Id: "part-arm", Name: "r2d2-arm", Secret: fleetSecret, OnlineState: apppb.OnlineState_ONLINE_STATE_OFFLINE},
	}
	return &inject.AppServiceClient{
		ListOrganizationsFunc: func(ctx context.Context, in *apppb.ListOrganizationsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListOrganizationsResponse, error) {
			return &apppb.ListOrganizationsResponse{Organizations: []*apppb.Organization{org}}, nil
		},
		ListLocationsFunc: func(ctx context.Context, in *apppb.ListLocationsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListLocationsResponse, error) {
			return &apppb.ListLocationsResponse{Locations: []*apppb.Location{loc}}, nil
		},
		ListRobotsFunc: func(ctx context.Context, in *apppb.ListRobotsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListRobotsResponse, error) {
			return &apppb.ListRobotsResponse{Robots: []*apppb.Robot{robot}}, nil
		},
		GetRobotPartsFunc: func(ctx context.Context, in *apppb.GetRobotPartsRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartsResponse, error) {
			return &apppb.GetRobotPartsResponse{Parts: parts}, nil
		},
	}
}

func decodeJSONOutput[T any](t *testing.T, out *testWriter) T {
	t.Helper()
	raw := strings.Join(out.messages, "")
	test.That(t, raw, test.ShouldNotContainSubstring, fleetSecret)
	var v T
	test.That(t, json.Unmarshal([]byte(raw), &v), test.ShouldBeNil)
	return v
}

var wantParts = []any{
	jsonObject{
		"id": "part-main", "name": "r2d2-main", "main_part": true,
		"last_access": "2026-11-25T14:02:11Z", "online_state": "ONLINE_STATE_ONLINE",
	},
	jsonObject{"id": "part-arm", "name": "r2d2-arm", "online_state": "ONLINE_STATE_OFFLINE"},
}

var wantMachines = []any{jsonObject{
	"id": "robot-1", "name": "r2d2", "location": "loc-1", "location_name": "naboo",
	"organization_id": fleetOrgID, "organization_name": "jedi",
	"main_part_id": "part-main", "last_access": "2026-11-25T14:02:11Z", "online_state": "ONLINE_STATE_ONLINE",
}}

func TestWantsJSON(t *testing.T) {
	for _, format := range []string{"", "text"} {
		asJSON, err := wantsJSON(format)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, asJSON, test.ShouldBeFalse)
	}
	asJSON, err := wantsJSON("json")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, asJSON, test.ShouldBeTrue)

	_, err = wantsJSON("yaml")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `invalid --format "yaml"`)
}

func TestListOrganizationsJSON(t *testing.T) {
	cCtx, ac, out, errOut := setup(fleetAppClient(), nil, nil, nil, "token")
	test.That(t, ac.listOrganizationsAction(context.Background(), cCtx, true), test.ShouldBeNil)
	test.That(t, errOut.messages, test.ShouldBeEmpty)
	test.That(t, decodeJSONOutput[[]any](t, out), test.ShouldResemble,
		[]any{jsonObject{"id": fleetOrgID, "name": "jedi", "public_namespace": "anakin"}})
}

func TestListLocationsJSON(t *testing.T) {
	want := []any{jsonObject{
		"id": "loc-1", "name": "naboo", "parent_location_id": "loc-0",
		"organization_id": fleetOrgID, "organization_name": "jedi",
	}}
	t.Run("every organization", func(t *testing.T) {
		cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
		test.That(t, ac.listLocationsAction(context.Background(), cCtx, listLocationsArgs{}, true), test.ShouldBeNil)
		test.That(t, decodeJSONOutput[[]any](t, out), test.ShouldResemble, want)
	})
	t.Run("one organization", func(t *testing.T) {
		cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
		args := listLocationsArgs{Organization: fleetOrgID}
		test.That(t, ac.listLocationsAction(context.Background(), cCtx, args, true), test.ShouldBeNil)
		test.That(t, decodeJSONOutput[[]any](t, out), test.ShouldResemble, want)
	})
}

func TestListMachinesJSON(t *testing.T) {
	t.Run("one location", func(t *testing.T) {
		cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
		test.That(t, ac.listLocationRobots(context.Background(), cCtx, "", "", true), test.ShouldBeNil)
		test.That(t, decodeJSONOutput[[]any](t, out), test.ShouldResemble, wantMachines)
	})
	t.Run("all locations", func(t *testing.T) {
		cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
		test.That(t, ac.listAllRobotsInOrg(context.Background(), cCtx, "", true), test.ShouldBeNil)
		test.That(t, decodeJSONOutput[[]any](t, out), test.ShouldResemble, wantMachines)
	})
	t.Run("text output is unchanged", func(t *testing.T) {
		cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
		test.That(t, ac.listLocationRobots(context.Background(), cCtx, "", "", false), test.ShouldBeNil)
		test.That(t, out.messages, test.ShouldResemble, []string{
			"jedi -> naboo\n",
			"r2d2 (id: robot-1) (main part id: part-main)\n",
		})
	})
}

func TestMachinesPartListJSON(t *testing.T) {
	cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
	args := machinesPartListArgs{Machine: "r2d2"}
	test.That(t, ac.machinesPartListAction(context.Background(), cCtx, args, true), test.ShouldBeNil)
	test.That(t, decodeJSONOutput[[]any](t, out), test.ShouldResemble, wantParts)
}

func TestMachineStatusJSON(t *testing.T) {
	cCtx, ac, out, _ := setup(fleetAppClient(), nil, nil, nil, "token")
	args := robotsStatusArgs{Machine: "r2d2"}
	test.That(t, ac.robotsStatusAction(context.Background(), cCtx, args, true), test.ShouldBeNil)
	test.That(t, decodeJSONOutput[jsonObject](t, out), test.ShouldResemble, jsonObject{
		"id": "robot-1", "name": "r2d2", "location": "loc-1",
		"last_access": "2026-11-25T14:02:11Z", "online_state": "ONLINE_STATE_ONLINE",
		"parts": wantParts,
	})
}
