package chatmodel

import (
	"context"
	"errors"
	"io"

	pb "go.viam.com/api/service/chatmodel/v1"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/trace"

	"go.viam.com/rdk/logging"
	rprotoutils "go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/resource"
)

type client struct {
	resource.Named
	resource.TriviallyReconfigurable
	resource.TriviallyCloseable
	name   string
	client pb.ChatModelServiceClient
	logger logging.Logger
}

// NewClientFromConn constructs a new Client from the connection passed in.
func NewClientFromConn(
	ctx context.Context,
	conn rpc.ClientConn,
	remoteName string,
	name resource.Name,
	logger logging.Logger,
) (Service, error) {
	return &client{
		Named:  name.PrependRemote(remoteName).AsNamed(),
		name:   name.Name,
		client: pb.NewChatModelServiceClient(conn),
		logger: logger,
	}, nil
}

func (c *client) Chat(ctx context.Context, req ChatRequest, extra map[string]any) (*ChatStream, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	pbReq, err := chatRequestToProto(c.name, req)
	if err != nil {
		return nil, err
	}
	pbReq.Extra = ext

	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := c.client.Chat(streamCtx, pbReq)
	if err != nil {
		cancel()
		return nil, err
	}
	// Receive the first chunk now so request errors surface from Chat rather than Next.
	first, err := stream.Recv()
	if err != nil && !errors.Is(err, io.EOF) {
		cancel()
		return nil, err
	}
	pending, done := first, errors.Is(err, io.EOF)
	return NewChatStream(func() (ChatChunk, error) {
		if pending != nil {
			r := pending
			pending = nil
			return chunkFromProto(r), nil
		}
		if done {
			return ChatChunk{}, io.EOF
		}
		r, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				done = true
				return ChatChunk{}, io.EOF
			}
			if ctx.Err() != nil {
				return ChatChunk{}, ctx.Err()
			}
			return ChatChunk{}, err
		}
		return chunkFromProto(r), nil
	}, func() error {
		cancel()
		return nil
	}), nil
}

func (c *client) ListModels(ctx context.Context, extra map[string]any) ([]ModelInfo, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::client::ListModels")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.ListModels(ctx, &pb.ListModelsRequest{Name: c.name, Extra: ext})
	if err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(resp.GetModels()))
	for _, m := range resp.GetModels() {
		out = append(out, modelInfoFromProto(m))
	}
	return out, nil
}

func (c *client) CountTokens(
	ctx context.Context, model string, messages []Message, tools []Tool, extra map[string]any,
) (TokenCount, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::client::CountTokens")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return TokenCount{}, err
	}
	msgs, err := messagesToProto(messages)
	if err != nil {
		return TokenCount{}, err
	}
	pbTools, err := toolsToProto(tools)
	if err != nil {
		return TokenCount{}, err
	}
	resp, err := c.client.CountTokens(ctx, &pb.CountTokensRequest{
		Name: c.name, Model: model, Messages: msgs, Tools: pbTools, Extra: ext,
	})
	if err != nil {
		return TokenCount{}, err
	}
	return TokenCount{Tokens: int(resp.GetTokenCount()), ContextLength: int(resp.GetContextLength())}, nil
}

func (c *client) Embed(ctx context.Context, req EmbedRequest, extra map[string]any) (EmbedResult, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::client::Embed")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return EmbedResult{}, err
	}
	resp, err := c.client.Embed(ctx, &pb.EmbedRequest{
		Name: c.name, Model: req.Model, Inputs: req.Inputs, Dimensions: req.Dimensions, Extra: ext,
	})
	if err != nil {
		return EmbedResult{}, err
	}
	out := EmbedResult{Usage: usageFromProto(resp.GetUsage())}
	for _, e := range resp.GetEmbeddings() {
		out.Embeddings = append(out.Embeddings, e.GetValues())
	}
	return out, nil
}

func (c *client) LoadAdapter(ctx context.Context, adapter Adapter, extra map[string]any) error {
	ctx, span := trace.StartSpan(ctx, "chatmodel::client::LoadAdapter")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return err
	}
	_, err = c.client.LoadAdapter(ctx, &pb.LoadAdapterRequest{
		Name: c.name, AdapterName: adapter.Name, Path: adapter.Path, BaseModel: adapter.BaseModel, Extra: ext,
	})
	return err
}

func (c *client) UnloadAdapter(ctx context.Context, name string, extra map[string]any) error {
	ctx, span := trace.StartSpan(ctx, "chatmodel::client::UnloadAdapter")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return err
	}
	_, err = c.client.UnloadAdapter(ctx, &pb.UnloadAdapterRequest{Name: c.name, AdapterName: name, Extra: ext})
	return err
}

func (c *client) DoCommand(ctx context.Context, cmd map[string]any) (map[string]any, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::client::DoCommand")
	defer span.End()
	return rprotoutils.DoFromResourceClient(ctx, c.client, c.name, cmd)
}

func (c *client) Status(ctx context.Context) (map[string]any, error) {
	return rprotoutils.GetStatusFromResourceClient(ctx, c.client, c.name)
}
