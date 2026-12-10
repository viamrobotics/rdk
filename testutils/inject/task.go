package inject

import (
	"context"

	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/task"
)

// Task is an injected task service for testing.
type Task struct {
	task.Service
	name              resource.Name
	RunFunc           func(ctx context.Context, input, extra map[string]interface{}) (task.Result, error)
	GetTaskStatusFunc func(ctx context.Context, extra map[string]interface{}) (task.Status, error)
	StopFunc          func(ctx context.Context, extra map[string]interface{}) error
	DoFunc            func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)
	CloseFunc         func(ctx context.Context) error
}

// NewTask returns a new injected task service.
func NewTask(name string) *Task {
	return &Task{name: task.Named(name)}
}

// Name returns the name of the injected task.
func (t *Task) Name() resource.Name {
	return t.name
}

// Run calls the injected RunFunc or the real version.
func (t *Task) Run(ctx context.Context, input, extra map[string]interface{}) (task.Result, error) {
	if t.RunFunc == nil {
		return t.Service.Run(ctx, input, extra)
	}
	return t.RunFunc(ctx, input, extra)
}

// GetTaskStatus calls the injected GetTaskStatusFunc or the real version.
func (t *Task) GetTaskStatus(ctx context.Context, extra map[string]interface{}) (task.Status, error) {
	if t.GetTaskStatusFunc == nil {
		return t.Service.GetTaskStatus(ctx, extra)
	}
	return t.GetTaskStatusFunc(ctx, extra)
}

// Stop calls the injected StopFunc or the real version.
func (t *Task) Stop(ctx context.Context, extra map[string]interface{}) error {
	if t.StopFunc == nil {
		return t.Service.Stop(ctx, extra)
	}
	return t.StopFunc(ctx, extra)
}

// DoCommand calls the injected DoCommand or the real version.
func (t *Task) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	if t.DoFunc == nil {
		return t.Service.DoCommand(ctx, cmd)
	}
	return t.DoFunc(ctx, cmd)
}

// Status returns an empty status unless a Service is set.
func (t *Task) Status(ctx context.Context) (map[string]interface{}, error) {
	if t.Service != nil {
		return t.Service.Status(ctx)
	}
	return map[string]interface{}{}, nil
}

// Close calls the injected Close or the real version.
func (t *Task) Close(ctx context.Context) error {
	if t.CloseFunc == nil {
		if t.Service == nil {
			return nil
		}
		return t.Service.Close(ctx)
	}
	return t.CloseFunc(ctx)
}
