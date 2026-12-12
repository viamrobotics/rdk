// Package fake implements a fake chat model service that echoes the last user message,
// for testing clients without a real model.
package fake

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"strings"
	"sync"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/chatmodel"
)

// ModelID is the id of the fake's base model.
const ModelID = "fake"

const (
	contextLength = 4096
	embedDims     = 8
)

func init() {
	resource.RegisterService(
		chatmodel.API,
		resource.DefaultModelFamily.WithModel("fake"),
		resource.Registration[chatmodel.Service, resource.NoNativeConfig]{Constructor: func(
			ctx context.Context,
			deps resource.Dependencies,
			conf resource.Config,
			logger logging.Logger,
		) (chatmodel.Service, error) {
			return NewChatModel(conf.ResourceName()), nil
		}},
	)
}

// ChatModel is a fake chat model. Chat streams the last user message back one word at a
// time. When the request forces a tool, it calls that tool with the last user message as
// the "input" argument instead.
type ChatModel struct {
	resource.Named
	resource.TriviallyReconfigurable
	resource.TriviallyCloseable

	mu       sync.Mutex
	adapters map[string]chatmodel.Adapter
}

// NewChatModel returns a fake chat model.
func NewChatModel(name resource.Name) *ChatModel {
	return &ChatModel{Named: name.AsNamed(), adapters: map[string]chatmodel.Adapter{}}
}

func (f *ChatModel) resolve(model string) (string, error) {
	if model == "" || model == ModelID {
		return ModelID, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.adapters[model]; ok {
		return model, nil
	}
	return "", fmt.Errorf("unknown model %q", model)
}

// Chat echoes the last user message.
func (f *ChatModel) Chat(ctx context.Context, req chatmodel.ChatRequest, extra map[string]any) (*chatmodel.ChatStream, error) {
	model, err := f.resolve(req.Model)
	if err != nil {
		return nil, err
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("no messages")
	}
	var last string
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == chatmodel.RoleUser {
			last = req.Messages[i].Text()
			break
		}
	}
	prompt := countWords(req.Messages)
	var chunks []chatmodel.ChatChunk
	if req.ToolChoice != nil && req.ToolChoice.ToolName != "" {
		chunks = append(chunks, chatmodel.ChatChunk{
			Model: model,
			ToolCallDeltas: []chatmodel.ToolCallDelta{{
				ID: "call_0", Name: req.ToolChoice.ToolName, ArgumentsDelta: fmt.Sprintf("{\"input\":%q}", last),
			}},
		}, chatmodel.ChatChunk{
			FinishReason: chatmodel.FinishReasonToolCalls,
			Usage:        &chatmodel.Usage{PromptTokens: prompt, CompletionTokens: 1, TotalTokens: prompt + 1},
		})
	} else {
		words := strings.Fields(last)
		for i, w := range words {
			if i > 0 {
				w = " " + w
			}
			c := chatmodel.ChatChunk{ContentDelta: w}
			if i == 0 {
				c.Model = model
			}
			chunks = append(chunks, c)
		}
		chunks = append(chunks, chatmodel.ChatChunk{
			Model:        model,
			FinishReason: chatmodel.FinishReasonStop,
			Usage:        &chatmodel.Usage{PromptTokens: prompt, CompletionTokens: len(words), TotalTokens: prompt + len(words)},
		})
	}
	i := 0
	return chatmodel.NewChatStream(func() (chatmodel.ChatChunk, error) {
		if err := ctx.Err(); err != nil {
			return chatmodel.ChatChunk{}, err
		}
		if i >= len(chunks) {
			return chatmodel.ChatChunk{}, io.EOF
		}
		i++
		return chunks[i-1], nil
	}, nil), nil
}

// ListModels returns the fake base model and any loaded adapters.
func (f *ChatModel) ListModels(ctx context.Context, extra map[string]any) ([]chatmodel.ModelInfo, error) {
	out := []chatmodel.ModelInfo{{
		ID: ModelID, ContextLength: contextLength, SupportsTools: true, SupportsEmbeddings: true, IsDefault: true,
	}}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.adapters {
		out = append(out, chatmodel.ModelInfo{ID: a.Name, BaseModel: ModelID, ContextLength: contextLength, SupportsTools: true})
	}
	return out, nil
}

// CountTokens counts whitespace-separated words as tokens.
func (f *ChatModel) CountTokens(
	ctx context.Context, model string, messages []chatmodel.Message, tools []chatmodel.Tool, extra map[string]any,
) (chatmodel.TokenCount, error) {
	if _, err := f.resolve(model); err != nil {
		return chatmodel.TokenCount{}, err
	}
	n := countWords(messages)
	for _, t := range tools {
		n += 1 + len(strings.Fields(t.Description))
	}
	return chatmodel.TokenCount{Tokens: n, ContextLength: contextLength}, nil
}

// Embed returns a deterministic vector derived from a hash of each input.
func (f *ChatModel) Embed(ctx context.Context, req chatmodel.EmbedRequest, extra map[string]any) (chatmodel.EmbedResult, error) {
	dims := embedDims
	if req.Dimensions != nil && int(*req.Dimensions) < dims {
		dims = int(*req.Dimensions)
	}
	out := chatmodel.EmbedResult{}
	for _, in := range req.Inputs {
		vec := make([]float32, dims)
		for d := range vec {
			h := fnv.New32a()
			if _, err := fmt.Fprintf(h, "%d:%s", d, in); err != nil {
				return chatmodel.EmbedResult{}, err
			}
			vec[d] = float32(h.Sum32()%2000)/1000 - 1
		}
		out.Embeddings = append(out.Embeddings, vec)
		out.Usage.PromptTokens += len(strings.Fields(in))
	}
	out.Usage.TotalTokens = out.Usage.PromptTokens
	return out, nil
}

// LoadAdapter records the adapter so it is listed and accepted as a model.
func (f *ChatModel) LoadAdapter(ctx context.Context, adapter chatmodel.Adapter, extra map[string]any) error {
	if adapter.Name == "" || adapter.Name == ModelID {
		return fmt.Errorf("invalid adapter name %q", adapter.Name)
	}
	if adapter.BaseModel != "" && adapter.BaseModel != ModelID {
		return fmt.Errorf("unknown base model %q", adapter.BaseModel)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adapters[adapter.Name] = adapter
	return nil
}

// UnloadAdapter forgets a loaded adapter.
func (f *ChatModel) UnloadAdapter(ctx context.Context, name string, extra map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.adapters[name]; !ok {
		return fmt.Errorf("adapter %q is not loaded", name)
	}
	delete(f.adapters, name)
	return nil
}

func countWords(msgs []chatmodel.Message) int {
	n := 0
	for _, m := range msgs {
		n += 1 + len(strings.Fields(m.Text()))
	}
	return n
}
