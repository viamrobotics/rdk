package cli

import (
	"encoding/json"
	"time"

	"github.com/pkg/errors"
	"github.com/urfave/cli/v3"
	apppb "go.viam.com/api/app/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	outputFormatText = "text"
	outputFormatJSON = "json"
)

// outputFormatFlag returns a new --format flag. Each command needs its own instance.
func outputFormatFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:  generalFlagFormat,
		Usage: formatAcceptedValues("output format", outputFormatText, outputFormatJSON),
		Value: outputFormatText,
	}
}

// wantsJSON validates a --format value and reports whether it asks for JSON.
func wantsJSON(format string) (bool, error) {
	switch format {
	case "", outputFormatText:
		return false, nil
	case outputFormatJSON:
		return true, nil
	default:
		return false, errors.Errorf("invalid --%s %q: must be %s or %s",
			generalFlagFormat, format, outputFormatText, outputFormatJSON)
	}
}

func printJSON(cmd *cli.Command, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	printf(cmd.Root().Writer, "%s", b)
	return nil
}

func jsonTimestamp(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	return ts.AsTime().UTC().Format(time.RFC3339)
}

func jsonOnlineState(state apppb.OnlineState) string {
	switch state {
	case apppb.OnlineState_ONLINE_STATE_ONLINE:
		return "online"
	case apppb.OnlineState_ONLINE_STATE_OFFLINE:
		return "offline"
	case apppb.OnlineState_ONLINE_STATE_AWAITING_SETUP:
		return "awaiting_setup"
	case apppb.OnlineState_ONLINE_STATE_UNSPECIFIED:
		return ""
	default:
		return ""
	}
}

type organizationJSON struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	PublicNamespace string `json:"public_namespace,omitempty"`
}

type locationJSON struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	ParentLocationID string `json:"parent_location_id,omitempty"`
	OrganizationID   string `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
}

type machineJSON struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	LocationID       string `json:"location_id"`
	LocationName     string `json:"location_name"`
	OrganizationID   string `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	MainPartID       string `json:"main_part_id,omitempty"`
	LastAccess       string `json:"last_access,omitempty"`
	OnlineState      string `json:"online_state,omitempty"`
}

type partJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	MainPart    bool   `json:"main_part"`
	LastAccess  string `json:"last_access,omitempty"`
	OnlineState string `json:"online_state,omitempty"`
}

type machineStatusJSON struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	LocationID  string     `json:"location_id"`
	LastAccess  string     `json:"last_access,omitempty"`
	OnlineState string     `json:"online_state,omitempty"`
	Parts       []partJSON `json:"parts"`
}

func partsJSON(parts []*apppb.RobotPart) []partJSON {
	out := make([]partJSON, 0, len(parts))
	for _, p := range parts {
		out = append(out, partJSON{
			ID:          p.Id,
			Name:        p.Name,
			MainPart:    p.MainPart,
			LastAccess:  jsonTimestamp(p.LastAccess),
			OnlineState: jsonOnlineState(p.OnlineState),
		})
	}
	return out
}
