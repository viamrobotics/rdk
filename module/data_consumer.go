package module

import (
	"context"
	"os"
	"sync"
	"time"

	"go.viam.com/rdk/app"
	"go.viam.com/rdk/utils"
)

// QueryTabularDataOptions provides additional input for QueryTabularDataForResource.
type QueryTabularDataOptions struct {
	TimeBack         time.Duration
	AdditionalStages []map[string]any

	app.TabularDataByMQLOptions
}

type queryBackend interface {
	TabularDataByMQL(context.Context, string, []map[string]interface{}, *app.TabularDataByMQLOptions) ([]map[string]interface{}, error)
}

// newQueryBackend creates the data client used by ResourceDataConsumer. It is a variable so tests can replace it.
var newQueryBackend = func(ctx context.Context) (queryBackend, error) {
	viamClient, err := app.CreateViamClientFromEnvVars(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	return viamClient.DataClient(), nil
}

// ResourceDataConsumer can be added as an anonymous struct member to a resource to enable historical module data queries.
// The resource must be used through a pointer, so that the data client created on the first query is reused.
type ResourceDataConsumer struct {
	mu         sync.Mutex
	dataClient queryBackend
}

func (r *ResourceDataConsumer) getDataClient(ctx context.Context) (queryBackend, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dataClient != nil {
		return r.dataClient, nil
	}

	client, err := newQueryBackend(ctx)
	if err != nil {
		return nil, err
	}
	r.dataClient = client
	return client, nil
}

// QueryTabularDataForResource will return historical data for a resource.
func (r *ResourceDataConsumer) QueryTabularDataForResource(
	ctx context.Context, resourceName string, opts *QueryTabularDataOptions,
) ([]map[string]any, error) {
	dataClient, err := r.getDataClient(ctx)
	if err != nil {
		return nil, err
	}

	orgID := os.Getenv(utils.PrimaryOrgIDEnvVar)
	partID := os.Getenv(utils.MachinePartIDEnvVar)

	timeBack := -24 * time.Hour
	if opts != nil && opts.TimeBack != 0 {
		timeBack = opts.TimeBack
	}
	if timeBack > 0 {
		timeBack = -timeBack
	}

	query := []map[string]any{
		{
			"$match": map[string]any{
				"part_id":        partID,
				"component_name": resourceName,
				"time_received": map[string]any{
					"$gte": time.Now().Add(timeBack),
				},
			},
		},
	}
	var queryOpts *app.TabularDataByMQLOptions
	if opts != nil {
		query = append(query, opts.AdditionalStages...)
		queryOpts = &opts.TabularDataByMQLOptions
	}

	return dataClient.TabularDataByMQL(ctx, orgID, query, queryOpts)
}
