package chatmodel

import (
	"context"
	"errors"
	"io"

	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/service/chatmodel/v1"
	"go.viam.com/utils/trace"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/resource"
)

type serviceServer struct {
	pb.UnimplementedChatModelServiceServer
	coll resource.APIResourceGetter[Service]
}

// NewRPCServiceServer constructs a chat model gRPC service server.
func NewRPCServiceServer(coll resource.APIResourceGetter[Service], logger logging.Logger) interface{} {
	return &serviceServer{coll: coll}
}

// Chat streams the reply to a conversation.
func (server *serviceServer) Chat(req *pb.ChatRequest, stream pb.ChatModelService_ChatServer) error {
	ctx, span := trace.StartSpan(stream.Context(), "chatmodel::server::Chat")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return err
	}
	chatReq, err := chatRequestFromProto(req)
	if err != nil {
		return err
	}
	chatStream, err := svc.Chat(ctx, chatReq, req.GetExtra().AsMap())
	if err != nil {
		return err
	}
	defer func() {
		//nolint:errcheck
		chatStream.Close()
	}()
	for {
		chunk, err := chatStream.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(chunkToProto(chunk)); err != nil {
			return err
		}
	}
}

// ListModels returns the models the service can serve.
func (server *serviceServer) ListModels(ctx context.Context, req *pb.ListModelsRequest) (*pb.ListModelsResponse, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::server::ListModels")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	models, err := svc.ListModels(ctx, req.GetExtra().AsMap())
	if err != nil {
		return nil, err
	}
	resp := &pb.ListModelsResponse{}
	for _, m := range models {
		resp.Models = append(resp.Models, modelInfoToProto(m))
	}
	return resp, nil
}

// CountTokens counts the prompt tokens of a conversation.
func (server *serviceServer) CountTokens(ctx context.Context, req *pb.CountTokensRequest) (*pb.CountTokensResponse, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::server::CountTokens")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	msgs, err := messagesFromProto(req.GetMessages())
	if err != nil {
		return nil, err
	}
	count, err := svc.CountTokens(ctx, req.GetModel(), msgs, toolsFromProto(req.GetTools()), req.GetExtra().AsMap())
	if err != nil {
		return nil, err
	}
	return &pb.CountTokensResponse{
		TokenCount:    uint32(count.Tokens),
		ContextLength: uint32(count.ContextLength),
	}, nil
}

// Embed returns embeddings for the inputs.
func (server *serviceServer) Embed(ctx context.Context, req *pb.EmbedRequest) (*pb.EmbedResponse, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::server::Embed")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	res, err := svc.Embed(ctx, EmbedRequest{
		Model: req.GetModel(), Inputs: req.GetInputs(), Dimensions: req.Dimensions,
	}, req.GetExtra().AsMap())
	if err != nil {
		return nil, err
	}
	resp := &pb.EmbedResponse{Usage: usageToProto(res.Usage)}
	for _, e := range res.Embeddings {
		resp.Embeddings = append(resp.Embeddings, &pb.Embedding{Values: e})
	}
	return resp, nil
}

// LoadAdapter loads a LoRA adapter.
func (server *serviceServer) LoadAdapter(ctx context.Context, req *pb.LoadAdapterRequest) (*pb.LoadAdapterResponse, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::server::LoadAdapter")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	adapter := Adapter{Name: req.GetAdapterName(), Path: req.GetPath(), BaseModel: req.GetBaseModel()}
	if err := svc.LoadAdapter(ctx, adapter, req.GetExtra().AsMap()); err != nil {
		return nil, err
	}
	return &pb.LoadAdapterResponse{}, nil
}

// UnloadAdapter unloads a LoRA adapter.
func (server *serviceServer) UnloadAdapter(ctx context.Context, req *pb.UnloadAdapterRequest) (*pb.UnloadAdapterResponse, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::server::UnloadAdapter")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	if err := svc.UnloadAdapter(ctx, req.GetAdapterName(), req.GetExtra().AsMap()); err != nil {
		return nil, err
	}
	return &pb.UnloadAdapterResponse{}, nil
}

// DoCommand receives arbitrary commands.
func (server *serviceServer) DoCommand(ctx context.Context, req *commonpb.DoCommandRequest) (*commonpb.DoCommandResponse, error) {
	ctx, span := trace.StartSpan(ctx, "chatmodel::server::DoCommand")
	defer span.End()
	svc, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	return protoutils.DoFromResourceServer(ctx, svc, req)
}

// GetStatus returns the status of the chat model service.
func (server *serviceServer) GetStatus(ctx context.Context, req *commonpb.GetStatusRequest) (*commonpb.GetStatusResponse, error) {
	res, err := server.coll.Resource(req.GetName())
	if err != nil {
		return nil, err
	}
	return protoutils.GetStatusFromResourceServer(ctx, res, req)
}
