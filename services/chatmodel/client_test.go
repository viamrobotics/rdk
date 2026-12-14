package chatmodel_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"

	"go.viam.com/test"
	"go.viam.com/utils/rpc"

	viamgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/chatmodel"
	"go.viam.com/rdk/services/chatmodel/fake"
)

const testName = "llm"

func newTestClient(t *testing.T) chatmodel.Service {
	t.Helper()
	logger := logging.NewTestLogger(t)
	//nolint:noctx
	listener, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)
	rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
	test.That(t, err, test.ShouldBeNil)

	svc := fake.NewChatModel(chatmodel.Named(testName))
	coll, err := resource.NewAPIResourceCollection(chatmodel.API, map[resource.Name]chatmodel.Service{
		chatmodel.Named(testName): svc,
	})
	test.That(t, err, test.ShouldBeNil)
	reg, ok, err := resource.LookupAPIRegistration[chatmodel.Service](chatmodel.API)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, reg.RegisterRPCService(context.Background(), rpcServer, coll, logger), test.ShouldBeNil)
	go rpcServer.Serve(listener)
	t.Cleanup(func() { test.That(t, rpcServer.Stop(), test.ShouldBeNil) })

	conn, err := viamgrpc.Dial(context.Background(), listener.Addr().String(), logger)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, conn.Close(), test.ShouldBeNil) })
	client, err := chatmodel.NewClientFromConn(context.Background(), conn, "", chatmodel.Named(testName), logger)
	test.That(t, err, test.ShouldBeNil)
	return client
}

func TestClientServer(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)
	hello := []chatmodel.Message{
		chatmodel.TextMessage(chatmodel.RoleSystem, "be brief"),
		chatmodel.TextMessage(chatmodel.RoleUser, "hello there world"),
	}

	t.Run("Chat streams deltas", func(t *testing.T) {
		stream, err := client.Chat(ctx, chatmodel.ChatRequest{Messages: hello}, nil)
		test.That(t, err, test.ShouldBeNil)
		defer stream.Close()
		var deltas []string
		var last chatmodel.ChatChunk
		for {
			chunk, err := stream.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			test.That(t, err, test.ShouldBeNil)
			deltas = append(deltas, chunk.ContentDelta)
			last = chunk
		}
		test.That(t, deltas, test.ShouldResemble, []string{"hello", " there", " world", ""})
		test.That(t, last.FinishReason, test.ShouldEqual, chatmodel.FinishReasonStop)
		test.That(t, last.Usage, test.ShouldNotBeNil)
		test.That(t, last.Usage.CompletionTokens, test.ShouldEqual, 3)
	})

	t.Run("ChatAndCollect", func(t *testing.T) {
		res, err := chatmodel.ChatAndCollect(ctx, client, chatmodel.ChatRequest{Messages: hello}, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, res.Model, test.ShouldEqual, fake.ModelID)
		test.That(t, res.Message.Role, test.ShouldEqual, chatmodel.RoleAssistant)
		test.That(t, res.Message.Text(), test.ShouldEqual, "hello there world")
	})

	t.Run("Chat tool call", func(t *testing.T) {
		res, err := chatmodel.ChatAndCollect(ctx, client, chatmodel.ChatRequest{
			Messages: hello,
			Tools: []chatmodel.Tool{{
				Name:        "search_mail",
				Description: "search email",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{"input": map[string]any{"type": "string"}}},
			}},
			ToolChoice: &chatmodel.ToolChoice{ToolName: "search_mail"},
		}, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, res.FinishReason, test.ShouldEqual, chatmodel.FinishReasonToolCalls)
		test.That(t, res.Message.ToolCalls, test.ShouldResemble, []chatmodel.ToolCall{
			{ID: "call_0", Name: "search_mail", Arguments: `{"input":"hello there world"}`},
		})
	})

	t.Run("Chat error surfaces from Chat", func(t *testing.T) {
		_, err := client.Chat(ctx, chatmodel.ChatRequest{Model: "nope", Messages: hello}, nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `unknown model "nope"`)
	})

	t.Run("Adapters", func(t *testing.T) {
		test.That(t, client.LoadAdapter(ctx, chatmodel.Adapter{Name: "me", Path: "/adapters/me"}, nil), test.ShouldBeNil)
		models, err := client.ListModels(ctx, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(models), test.ShouldEqual, 2)
		test.That(t, models[0].IsDefault, test.ShouldBeTrue)
		test.That(t, models[1].ID, test.ShouldEqual, "me")
		test.That(t, models[1].BaseModel, test.ShouldEqual, fake.ModelID)

		res, err := chatmodel.ChatAndCollect(ctx, client, chatmodel.ChatRequest{Model: "me", Messages: hello}, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, res.Model, test.ShouldEqual, "me")

		test.That(t, client.UnloadAdapter(ctx, "me", nil), test.ShouldBeNil)
		err = client.UnloadAdapter(ctx, "me", nil)
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("CountTokens", func(t *testing.T) {
		count, err := client.CountTokens(ctx, "", hello, nil, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, count.Tokens, test.ShouldEqual, 7)
		test.That(t, count.ContextLength, test.ShouldEqual, 4096)
	})

	t.Run("Embed", func(t *testing.T) {
		dims := uint32(4)
		res, err := client.Embed(ctx, chatmodel.EmbedRequest{Inputs: []string{"a", "b c"}, Dimensions: &dims}, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(res.Embeddings), test.ShouldEqual, 2)
		test.That(t, len(res.Embeddings[0]), test.ShouldEqual, 4)
		test.That(t, res.Embeddings[0], test.ShouldNotResemble, res.Embeddings[1])
		test.That(t, res.Usage.PromptTokens, test.ShouldEqual, 3)
	})
}
