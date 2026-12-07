package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/urfave/cli/v3"
	"github.com/yosuke-furukawa/json5/encoding/json5"
	"go.mongodb.org/mongo-driver/bson"
	datapipelinespb "go.viam.com/api/app/datapipelines/v1"
)

// pipelineRunStatusMap maps pipeline run statuses to human-readable strings.
var pipelineRunStatusMap = map[datapipelinespb.DataPipelineRunStatus]string{
	datapipelinespb.DataPipelineRunStatus_DATA_PIPELINE_RUN_STATUS_UNSPECIFIED: "Unknown",
	datapipelinespb.DataPipelineRunStatus_DATA_PIPELINE_RUN_STATUS_SCHEDULED:   "Scheduled",
	datapipelinespb.DataPipelineRunStatus_DATA_PIPELINE_RUN_STATUS_STARTED:     "Running",
	datapipelinespb.DataPipelineRunStatus_DATA_PIPELINE_RUN_STATUS_COMPLETED:   "Success",
	datapipelinespb.DataPipelineRunStatus_DATA_PIPELINE_RUN_STATUS_FAILED:      "Failed",
}

// pipeline data sources do not allow pipeline sinks.
var pipelineDataSourceTypes = []string{standardDataSourceType, hotStorageDataSourceType}

type datapipelineListArgs struct {
	OrgID string
}

// DatapipelineListAction lists all data pipelines for an organization.
func DatapipelineListAction(ctx context.Context, cmd *cli.Command, args datapipelineListArgs) error {
	if args.OrgID == "" {
		return errors.New("must provide an organization ID to list data pipelines")
	}
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	resp, err := client.datapipelinesClient.ListDataPipelines(context.Background(), &datapipelinespb.ListDataPipelinesRequest{
		OrganizationId: args.OrgID,
	})
	if err != nil {
		return err
	}

	for _, pipeline := range resp.GetDataPipelines() {
		enabled := "Enabled"
		if !pipeline.Enabled {
			enabled = "Disabled"
		}
		dataSourceType := dataSourceTypeMap[*pipeline.DataSourceType]
		printf(cmd.Root().Writer, "\t%s (ID: %s) [%s] [Data Source Type: %s]", pipeline.Name, pipeline.Id, enabled, dataSourceType)
	}

	return nil
}

type datapipelineCreateArgs struct {
	OrgID          string
	Name           string
	Schedule       string
	MQL            string
	MqlPath        string
	DataSourceType string
	EnableBackfill bool
}

// DatapipelineCreateAction creates a new data pipeline.
func DatapipelineCreateAction(ctx context.Context, cmd *cli.Command, args datapipelineCreateArgs) error {
	if args.OrgID == "" {
		return errors.New("must provide an organization ID to create a data pipeline")
	}
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	mqlBinary, err := parseMQL(args.MQL, args.MqlPath)
	if err != nil {
		return err
	}

	dataSourceType, err := dataSourceTypeToProto(args.DataSourceType, pipelineDataSourceTypes)
	if err != nil {
		return err
	}

	resp, err := client.datapipelinesClient.CreateDataPipeline(context.Background(), &datapipelinespb.CreateDataPipelineRequest{
		OrganizationId: args.OrgID,
		Name:           args.Name,
		Schedule:       args.Schedule,
		MqlBinary:      mqlBinary,
		DataSourceType: &dataSourceType,
		EnableBackfill: &args.EnableBackfill,
	})
	if err != nil {
		return fmt.Errorf("error creating data pipeline: %w", err)
	}

	printf(cmd.Root().Writer, "%s (ID: %s) created.", args.Name, resp.GetId())

	return nil
}

type datapipelineRenameArgs struct {
	ID   string
	Name string
}

// DatapipelineRenameAction renames an existing data pipeline.
func DatapipelineRenameAction(ctx context.Context, cmd *cli.Command, args datapipelineRenameArgs) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	_, err = client.datapipelinesClient.RenameDataPipeline(context.Background(), &datapipelinespb.RenameDataPipelineRequest{
		Id:   args.ID,
		Name: args.Name,
	})
	if err != nil {
		return fmt.Errorf("error updating data pipeline: %w", err)
	}

	printf(cmd.Root().Writer, "%s (id: %s) renamed.", args.Name, args.ID)
	return nil
}

type datapipelineDeleteArgs struct {
	ID string
}

// DatapipelineDeleteAction deletes a data pipeline.
func DatapipelineDeleteAction(ctx context.Context, cmd *cli.Command, args datapipelineDeleteArgs) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	_, err = client.datapipelinesClient.DeleteDataPipeline(context.Background(), &datapipelinespb.DeleteDataPipelineRequest{
		Id: args.ID,
	})
	if err != nil {
		return fmt.Errorf("error deleting data pipeline: %w", err)
	}

	printf(cmd.Root().Writer, "data pipeline (id: %s) deleted.", args.ID)
	return nil
}

type datapipelineDescribeArgs struct {
	ID string
}

// DatapipelineDescribeAction describes a data pipeline and its status.
func DatapipelineDescribeAction(ctx context.Context, cmd *cli.Command, args datapipelineDescribeArgs) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	resp, err := client.datapipelinesClient.GetDataPipeline(context.Background(), &datapipelinespb.GetDataPipelineRequest{
		Id: args.ID,
	})
	if err != nil {
		return fmt.Errorf("error getting data pipeline: %w", err)
	}
	pipeline := resp.GetDataPipeline()

	runsResp, err := client.datapipelinesClient.ListDataPipelineRuns(context.Background(), &datapipelinespb.ListDataPipelineRunsRequest{
		Id:       args.ID,
		PageSize: 1,
	})
	if err != nil {
		return fmt.Errorf("error getting list of pipeline runs: %w", err)
	}
	runs := runsResp.Runs

	mql, err := mqlJSON(pipeline.GetMqlBinary())
	if err != nil {
		warningf(cmd.Root().Writer, "error parsing MQL query: %s", err)
		mql = "(error parsing MQL query)"
	}

	printf(cmd.Root().Writer, "ID: %s", pipeline.GetId())
	printf(cmd.Root().Writer, "Name: %s", pipeline.GetName())
	printf(cmd.Root().Writer, "Enabled: %t", pipeline.GetEnabled())
	printf(cmd.Root().Writer, "Schedule: %s", pipeline.GetSchedule())
	printf(cmd.Root().Writer, "MQL query: %s", mql)
	printf(cmd.Root().Writer, "DataSourceType: %s", pipeline.GetDataSourceType())

	if len(runs) > 0 {
		r := runs[0]

		printf(cmd.Root().Writer, "Last run:")
		printf(cmd.Root().Writer, "  Status: %s", pipelineRunStatusMap[r.GetStatus()])
		printf(cmd.Root().Writer, "  Started: %s", r.GetStartTime().AsTime().Format(time.RFC3339))
		printf(cmd.Root().Writer, "  Data range: [%s, %s]",
			r.GetDataStartTime().AsTime().Format(time.RFC3339),
			r.GetDataEndTime().AsTime().Format(time.RFC3339))
		if r.GetEndTime() != nil {
			printf(cmd.Root().Writer, "  Ended: %s", r.GetEndTime().AsTime().Format(time.RFC3339))
		}
		if r.GetErrorMessage() != "" {
			printf(cmd.Root().Writer, "  Error: %s", r.GetErrorMessage())
		}
	} else {
		printf(cmd.Root().Writer, "Has not run yet.")
	}

	return nil
}

type datapipelineEnableArgs struct {
	ID string
}

// DatapipelineEnableAction enables a data pipeline.
func DatapipelineEnableAction(ctx context.Context, cmd *cli.Command, args datapipelineEnableArgs) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	_, err = client.datapipelinesClient.EnableDataPipeline(context.Background(), &datapipelinespb.EnableDataPipelineRequest{
		Id: args.ID,
	})
	if err != nil {
		return fmt.Errorf("error enabling data pipeline: %w", err)
	}

	printf(cmd.Root().Writer, "data pipeline (id: %s) enabled.", args.ID)
	return nil
}

type datapipelineDisableArgs struct {
	ID string
}

// DatapipelineDisableAction disables a data pipeline.
func DatapipelineDisableAction(ctx context.Context, cmd *cli.Command, args datapipelineDisableArgs) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	_, err = client.datapipelinesClient.DisableDataPipeline(context.Background(), &datapipelinespb.DisableDataPipelineRequest{
		Id: args.ID,
	})
	if err != nil {
		return fmt.Errorf("error disabling data pipeline: %w", err)
	}

	printf(cmd.Root().Writer, "data pipeline (id: %s) disabled.", args.ID)
	return nil
}

func parseMQL(mql, mqlFile string) ([][]byte, error) {
	if mqlFile != "" && mql != "" {
		return nil, errors.New("MQL and MQL file cannot both be provided")
	}

	if mqlFile != "" {
		//nolint:gosec // mqlFile is a user-provided path for reading MQL query files
		content, err := os.ReadFile(mqlFile)
		if err != nil {
			return nil, fmt.Errorf("error reading MQL file: %w", err)
		}
		mql = string(content)
	}

	if mql == "" {
		return nil, errors.New("missing MQL query")
	}

	// Parse the MQL stages JSON (using JSON5 for unquoted keys + comments).
	var stages []orderedJSON5
	if err := json5.Unmarshal([]byte(mql), &stages); err != nil {
		return nil, fmt.Errorf("unable to parse MQL argument: %w", err)
	}

	mqlBinary := make([][]byte, 0, len(stages))
	for _, stage := range stages {
		doc, isDoc := stage.value.(bson.D)
		if !isDoc {
			return nil, errors.New("unable to parse MQL argument: each stage must be an object")
		}
		stageBytes, err := bson.Marshal(doc)
		if err != nil {
			return nil, fmt.Errorf("error converting MQL stage to BSON: %w", err)
		}
		mqlBinary = append(mqlBinary, stageBytes)
	}

	return mqlBinary, nil
}

// json5DecodeSeq numbers JSON5 values in the order the decoder visits them, which is source order.
// The decoder only hands back an object's members as a Go map, so this is how their order is recovered.
var json5DecodeSeq atomic.Uint64

// orderedJSON5 decodes a JSON5 value with objects as bson.D in source key order. Key order carries
// meaning in MQL: it is the priority of a multi-key $sort.
type orderedJSON5 struct {
	seq   uint64
	value any
}

func (o *orderedJSON5) UnmarshalJSON(raw []byte) error {
	o.seq = json5DecodeSeq.Add(1)
	switch value := bytes.TrimSpace(raw); {
	case len(value) > 0 && value[0] == '{':
		var members map[string]orderedJSON5
		if err := json5.Unmarshal(value, &members); err != nil {
			return err
		}
		keys := make([]string, 0, len(members))
		for key := range members {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(members[a].seq, members[b].seq) })
		doc := make(bson.D, len(keys))
		for i, key := range keys {
			doc[i] = bson.E{Key: key, Value: members[key].value}
		}
		o.value = doc
	case len(value) > 0 && value[0] == '[':
		var items []orderedJSON5
		if err := json5.Unmarshal(value, &items); err != nil {
			return err
		}
		arr := make(bson.A, len(items))
		for i, item := range items {
			arr[i] = item.value
		}
		o.value = arr
	default:
		return json5.Unmarshal(value, &o.value)
	}
	return nil
}

// resolvePipelineIDByName looks up a data pipeline by name within the given org and returns its ID.
// Pipeline names are unique within an org, so the first match is the only match.
func (c *viamClient) resolvePipelineIDByName(ctx context.Context, orgID, name string) (string, error) {
	resp, err := c.datapipelinesClient.ListDataPipelines(ctx, &datapipelinespb.ListDataPipelinesRequest{
		OrganizationId: orgID,
	})
	if err != nil {
		return "", fmt.Errorf("failed to list data pipelines: %w", err)
	}
	for _, p := range resp.GetDataPipelines() {
		if p.GetName() == name {
			return p.GetId(), nil
		}
	}
	return "", fmt.Errorf("no data pipeline found with name %q", name)
}

func mqlJSON(mql [][]byte) (string, error) {
	stages := make([]json.RawMessage, 0, len(mql))
	for _, bsonBytes := range mql {
		// Extended JSON of the raw stage keeps its key order; encoding/json would sort a map's keys.
		stage, err := bson.MarshalExtJSON(bson.Raw(bsonBytes), false, false)
		if err != nil {
			return "", fmt.Errorf("error converting BSON stage to JSON: %w", err)
		}
		stages = append(stages, stage)
	}

	jsonBytes, err := json.MarshalIndent(stages, "", "  ")
	if err != nil {
		return "", fmt.Errorf("error marshaling stages to JSON: %w", err)
	}

	return string(jsonBytes), nil
}
