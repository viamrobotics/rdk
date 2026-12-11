package cli

import (
	"encoding/json"

	"github.com/pkg/errors"
	"github.com/urfave/cli/v3"
	apppb "go.viam.com/api/app/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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

type jsonObject = map[string]any

// Only these fields are printed: RobotPart.secret(s) and Location.auth hold credentials, so new
// proto fields stay hidden until added here.
var (
	organizationJSONFields = []protoreflect.Name{"id", "name", "public_namespace"}
	locationJSONFields     = []protoreflect.Name{"id", "name", "parent_location_id"}
	robotJSONFields        = []protoreflect.Name{"id", "name", "location", "last_access", "online_state"}
	partJSONFields         = []protoreflect.Name{"id", "name", "main_part", "last_access", "online_state"}
)

// protoJSONObject marshals only the named fields of m with protojson.
func protoJSONObject(m proto.Message, fields []protoreflect.Name) (jsonObject, error) {
	src := m.ProtoReflect()
	picked := src.New()
	descs := src.Descriptor().Fields()
	for _, name := range fields {
		fd := descs.ByName(name)
		if fd == nil {
			return nil, errors.Errorf("%s has no field %q", src.Descriptor().FullName(), name)
		}
		if src.Has(fd) {
			picked.Set(fd, src.Get(fd))
		}
	}
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(picked.Interface())
	if err != nil {
		return nil, err
	}
	var obj jsonObject
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func partsJSON(parts []*apppb.RobotPart) ([]jsonObject, error) {
	out := make([]jsonObject, 0, len(parts))
	for _, p := range parts {
		obj, err := protoJSONObject(p, partJSONFields)
		if err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, nil
}
