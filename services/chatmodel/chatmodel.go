// Package chatmodel defines the chat model service, which serves large language models:
// streaming chat completion with tool calling, token counting, embeddings, and
// hot-swappable LoRA adapters.
//
// The types mirror the OpenAI Chat Completions API so that an implementation wrapping an
// OpenAI-compatible server (vLLM, llama.cpp, Ollama, SGLang) can be a thin pass-through.
package chatmodel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	pb "go.viam.com/api/service/chatmodel/v1"

	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/utils"
)

func init() {
	resource.RegisterAPI(API, resource.APIRegistration[Service]{
		RPCServiceServerConstructor: NewRPCServiceServer,
		RPCServiceHandler:           pb.RegisterChatModelServiceHandlerFromEndpoint,
		RPCServiceDesc:              &pb.ChatModelService_ServiceDesc,
		RPCClient:                   NewClientFromConn,
	})
}

// SubtypeName is the name of the type of service.
const SubtypeName = "chat_model"

// API is a variable that identifies the chat model resource API.
var API = resource.APINamespaceRDK.WithServiceType(SubtypeName)

// Named is a helper for getting the named service's typed resource name.
func Named(name string) resource.Name {
	return resource.NewName(API, name)
}

// FromProvider is a helper for getting the named chat model service from a resource
// Provider (collection of Dependencies or a Robot).
func FromProvider(provider resource.Provider, name string) (Service, error) {
	return resource.FromProvider[Service](provider, Named(name))
}

// Service serves one or more large language models.
//
// Chat example:
//
//	stream, err := myChatModel.Chat(ctx, chatmodel.ChatRequest{
//		Messages: []chatmodel.Message{chatmodel.TextMessage(chatmodel.RoleUser, "Hello!")},
//	}, nil)
//	if err != nil {
//		logger.Fatal(err)
//	}
//	defer stream.Close()
//	for {
//		chunk, err := stream.Next()
//		if errors.Is(err, io.EOF) {
//			break
//		}
//		if err != nil {
//			logger.Fatal(err)
//		}
//		fmt.Print(chunk.ContentDelta)
//	}
//
// Or, without streaming:
//
//	result, err := chatmodel.ChatAndCollect(ctx, myChatModel, req, nil)
//	fmt.Println(result.Message.Text())
type Service interface {
	resource.Resource
	// Chat generates the next assistant message for a conversation, streamed as deltas.
	// The caller must Close the stream.
	Chat(ctx context.Context, req ChatRequest, extra map[string]any) (*ChatStream, error)
	// ListModels returns the models this service can serve, including loaded adapters.
	ListModels(ctx context.Context, extra map[string]any) ([]ModelInfo, error)
	// CountTokens returns how many prompt tokens the conversation would use, after the
	// model's chat template is applied. An empty model means the default model.
	CountTokens(ctx context.Context, model string, messages []Message, tools []Tool, extra map[string]any) (TokenCount, error)
	// Embed returns an embedding vector for each input.
	Embed(ctx context.Context, req EmbedRequest, extra map[string]any) (EmbedResult, error)
	// LoadAdapter loads a LoRA adapter, which then is addressable as a model by its name.
	LoadAdapter(ctx context.Context, adapter Adapter, extra map[string]any) error
	// UnloadAdapter unloads a previously loaded LoRA adapter.
	UnloadAdapter(ctx context.Context, name string, extra map[string]any) error
}

// Role is the author of a message.
type Role string

// The roles a message can have.
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// FinishReason is why the model stopped generating.
type FinishReason string

// The reasons a model can stop generating.
const (
	FinishReasonStop          FinishReason = "stop"
	FinishReasonLength        FinishReason = "length"
	FinishReasonToolCalls     FinishReason = "tool_calls"
	FinishReasonContentFilter FinishReason = "content_filter"
)

// Image is an image passed to a vision-capable model.
type Image struct {
	Data     []byte
	MimeType string
}

// Audio is a clip of audio passed to or returned by an audio-capable model.
type Audio struct {
	Data     []byte
	MimeType string
	// Transcript is an optional transcription of the audio or text that goes with it.
	Transcript string
	// Info is the codec, sample rate and channel count of Data, as audio components use. It takes
	// precedence over MimeType when set.
	Info *utils.AudioInfo
}

// ContentPart is one piece of a message's content. At most one of Image and Audio is set;
// if neither is, the part is Text.
type ContentPart struct {
	Text  string
	Image *Image
	Audio *Audio
}

// ToolCall is a request from the model to run a tool.
type ToolCall struct {
	ID   string
	Name string
	// Arguments is the JSON-encoded arguments object, exactly as the model produced it.
	Arguments string
}

// Message is one turn in a conversation.
type Message struct {
	Role       Role
	Content    []ContentPart
	ToolCalls  []ToolCall
	ToolCallID string
	Name       string
	Reasoning  string
}

// TextMessage returns a message with a single text part.
func TextMessage(role Role, text string) Message {
	return Message{Role: role, Content: []ContentPart{{Text: text}}}
}

// ToolResultMessage returns a tool message answering the tool call with the given id.
func ToolResultMessage(toolCallID, result string) Message {
	return Message{Role: RoleTool, ToolCallID: toolCallID, Content: []ContentPart{{Text: result}}}
}

// Text returns the concatenation of the message's text parts.
func (m Message) Text() string {
	var sb strings.Builder
	for _, p := range m.Content {
		sb.WriteString(p.Text)
	}
	return sb.String()
}

// Tool is a function the model may call.
type Tool struct {
	Name        string
	Description string
	// Parameters is the JSON Schema of the tool's arguments object.
	Parameters map[string]any
}

// ToolChoiceMode controls whether the model calls tools.
type ToolChoiceMode string

// The tool choice modes. The zero value lets the model decide.
const (
	ToolChoiceAuto     ToolChoiceMode = ""
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceRequired ToolChoiceMode = "required"
)

// ToolChoice controls which tools the model may call. If ToolName is set, the model must
// call that tool and Mode is ignored.
type ToolChoice struct {
	Mode     ToolChoiceMode
	ToolName string
}

// SamplingParams control token sampling. Nil fields use the model's defaults.
type SamplingParams struct {
	Temperature      *float64
	TopP             *float64
	TopK             *uint32
	MaxTokens        *uint32
	Stop             []string
	Seed             *int64
	PresencePenalty  *float64
	FrequencyPenalty *float64
}

// ReasoningEffort is a coarse level of how much a reasoning model should think before replying.
type ReasoningEffort string

// The reasoning effort levels. The empty string means the model's default.
const (
	ReasoningEffortMinimal ReasoningEffort = "minimal"
	ReasoningEffortLow     ReasoningEffort = "low"
	ReasoningEffortMedium  ReasoningEffort = "medium"
	ReasoningEffortHigh    ReasoningEffort = "high"
)

// ReasoningParams control a reasoning ("thinking") model. Nil or empty fields use the model's
// defaults. Implementations ignore fields their backend cannot honor.
type ReasoningParams struct {
	// Enabled turns thinking on or off for models that support both modes.
	Enabled *bool
	Effort  ReasoningEffort
	// BudgetTokens caps tokens spent thinking, for backends that support a budget.
	BudgetTokens *uint32
}

// AudioOutputParams ask an audio-capable model to speak its reply. Empty fields use the model's
// defaults.
type AudioOutputParams struct {
	Voice    string
	MimeType string
	// Info requests a codec, sample rate and channel count, such as an AudioOut's properties. It
	// takes precedence over MimeType when set.
	Info *utils.AudioInfo
}

// ResponseFormat constrains the shape of the model's reply. If JSONSchema is set the reply
// must match it; otherwise JSONObject asks for any valid JSON object.
type ResponseFormat struct {
	JSONObject bool
	JSONSchema map[string]any
}

// ChatRequest is the input to Chat.
type ChatRequest struct {
	// Model is a model id from ListModels. Empty means the service's default model.
	Model          string
	Messages       []Message
	Tools          []Tool
	ToolChoice     *ToolChoice
	Sampling       *SamplingParams
	ResponseFormat *ResponseFormat
	Reasoning      *ReasoningParams
	// AudioOutput, when set, asks for a spoken reply, which streams as ChatChunk.AudioDelta.
	AudioOutput *AudioOutputParams
}

// Usage reports tokens consumed by a request.
type Usage struct {
	PromptTokens       int
	CompletionTokens   int
	TotalTokens        int
	CachedPromptTokens int
	// ReasoningTokens are completion tokens spent thinking. They are included in CompletionTokens.
	ReasoningTokens int
}

// ToolCallDelta is a fragment of a tool call. Fragments with the same Index belong to the
// same tool call: ID and Name arrive once and ArgumentsDelta fragments are concatenated.
type ToolCallDelta struct {
	Index          int
	ID             string
	Name           string
	ArgumentsDelta string
}

// AudioDelta is a fragment of a spoken reply. Data fragments are concatenated in order.
type AudioDelta struct {
	Data []byte
	// MimeType is set on the first fragment.
	MimeType        string
	TranscriptDelta string
	// Info is the codec, sample rate and channel count of Data, set on the first fragment.
	Info *utils.AudioInfo
}

// ChatChunk is one piece of a streamed reply. FinishReason and Usage are set only on the
// last chunk.
type ChatChunk struct {
	Model          string
	ContentDelta   string
	ReasoningDelta string
	ToolCallDeltas []ToolCallDelta
	FinishReason   FinishReason
	Usage          *Usage
	AudioDelta     *AudioDelta
}

// ChatResult is a complete reply.
type ChatResult struct {
	Model        string
	Message      Message
	FinishReason FinishReason
	Usage        Usage
}

// ChatStream is a streamed reply. Call Next until it returns io.EOF, then Close.
type ChatStream struct {
	next  func() (ChatChunk, error)
	close func() error
}

// NewChatStream returns a ChatStream whose chunks come from next, which must return io.EOF
// once the reply is complete. close, which may be nil, releases the stream's resources and
// is called at most once.
func NewChatStream(next func() (ChatChunk, error), closeFn func() error) *ChatStream {
	return &ChatStream{next: next, close: closeFn}
}

// NewChatStreamFromChannel wraps a channel of chunks as a ChatStream. The stream ends when
// ch is closed. When ctx is done, Next returns ctx.Err().
func NewChatStreamFromChannel(ctx context.Context, ch <-chan ChatChunk) *ChatStream {
	return NewChatStream(func() (ChatChunk, error) {
		select {
		case <-ctx.Done():
			return ChatChunk{}, ctx.Err()
		case c, ok := <-ch:
			if !ok {
				return ChatChunk{}, io.EOF
			}
			return c, nil
		}
	}, nil)
}

// Next returns the next chunk, or io.EOF when the reply is complete.
func (s *ChatStream) Next() (ChatChunk, error) {
	if s == nil || s.next == nil {
		return ChatChunk{}, io.EOF
	}
	return s.next()
}

// Close releases the stream's resources. It is safe to call more than once.
func (s *ChatStream) Close() error {
	if s == nil || s.close == nil {
		return nil
	}
	closeFn := s.close
	s.close = nil
	return closeFn()
}

// Collect reads the stream to the end, closes it, and returns the complete reply.
func (s *ChatStream) Collect() (*ChatResult, error) {
	defer func() {
		//nolint:errcheck
		s.Close()
	}()
	var acc Accumulator
	for {
		chunk, err := s.Next()
		if errors.Is(err, io.EOF) {
			return acc.Result(), nil
		}
		if err != nil {
			return nil, err
		}
		acc.Add(chunk)
		if err := acc.Err(); err != nil {
			return nil, err
		}
	}
}

// ChatAndCollect calls Chat and waits for the complete reply.
func ChatAndCollect(ctx context.Context, svc Service, req ChatRequest, extra map[string]any) (*ChatResult, error) {
	stream, err := svc.Chat(ctx, req, extra)
	if err != nil {
		return nil, err
	}
	return stream.Collect()
}

// MaxToolCalls bounds the tool calls one reply may hold. ToolCallDelta.Index comes off the wire,
// so the Accumulator rejects larger indexes rather than growing its slice to fit them.
const MaxToolCalls = 1024

// Accumulator merges streamed chunks into a complete reply.
type Accumulator struct {
	model     string
	content   strings.Builder
	reasoning strings.Builder
	calls     []ToolCall
	finish    FinishReason
	usage     Usage
	err       error
	audio     *Audio
}

// Add merges a chunk into the reply.
func (a *Accumulator) Add(c ChatChunk) {
	if c.Model != "" {
		a.model = c.Model
	}
	a.content.WriteString(c.ContentDelta)
	a.reasoning.WriteString(c.ReasoningDelta)
	for _, d := range c.ToolCallDeltas {
		if d.Index < 0 || d.Index >= MaxToolCalls {
			if a.err == nil {
				a.err = fmt.Errorf("tool call index %d out of range [0, %d)", d.Index, MaxToolCalls)
			}
			continue
		}
		for len(a.calls) <= d.Index {
			a.calls = append(a.calls, ToolCall{})
		}
		tc := &a.calls[d.Index]
		if d.ID != "" {
			tc.ID = d.ID
		}
		if d.Name != "" {
			tc.Name = d.Name
		}
		tc.Arguments += d.ArgumentsDelta
	}
	if c.FinishReason != "" {
		a.finish = c.FinishReason
	}
	if c.Usage != nil {
		a.usage = *c.Usage
	}
	if d := c.AudioDelta; d != nil {
		if a.audio == nil {
			a.audio = &Audio{}
		}
		a.audio.Data = append(a.audio.Data, d.Data...)
		if d.MimeType != "" {
			a.audio.MimeType = d.MimeType
		}
		if d.Info != nil {
			a.audio.Info = d.Info
		}
		a.audio.Transcript += d.TranscriptDelta
	}
}

// Err reports the first malformed chunk Add skipped, such as a tool call index of MaxToolCalls or
// more.
func (a *Accumulator) Err() error { return a.err }

// Result returns the reply merged so far.
func (a *Accumulator) Result() *ChatResult {
	msg := Message{Role: RoleAssistant, Reasoning: a.reasoning.String(), ToolCalls: a.calls}
	if a.content.Len() > 0 {
		msg.Content = []ContentPart{{Text: a.content.String()}}
	}
	if a.audio != nil {
		msg.Content = append(msg.Content, ContentPart{Audio: a.audio})
	}
	return &ChatResult{Model: a.model, Message: msg, FinishReason: a.finish, Usage: a.usage}
}

// ModelInfo describes a model the service can serve.
type ModelInfo struct {
	ID string
	// BaseModel is, for an adapter, the id of the model it runs on. Empty for base models.
	BaseModel          string
	ContextLength      int
	SupportsTools      bool
	SupportsImages     bool
	SupportsEmbeddings bool
	SupportsReasoning  bool
	IsDefault          bool
	// MaxOutputTokens caps one reply's length. Zero means unknown or bounded only by ContextLength.
	MaxOutputTokens int
	// SupportsAudioInput reports whether messages may include audio content parts.
	SupportsAudioInput bool
	// SupportsAudioOutput reports whether the model can reply with audio.
	SupportsAudioOutput bool
	// SupportsAudioStreaming reports whether audio replies stream incrementally rather than
	// arriving in one final AudioDelta.
	SupportsAudioStreaming bool
}

// TokenCount is the result of CountTokens.
type TokenCount struct {
	Tokens        int
	ContextLength int
}

// EmbedRequest is the input to Embed.
type EmbedRequest struct {
	// Model is an embedding model id. Empty means the service's default embedding model.
	Model  string
	Inputs []string
	// Dimensions truncates output vectors, for models that support it.
	Dimensions *uint32
}

// EmbedResult holds one embedding per input, in input order.
type EmbedResult struct {
	Embeddings [][]float32
	Usage      Usage
}

// Adapter identifies a LoRA adapter to load.
type Adapter struct {
	// Name is the model id the adapter will be served as.
	Name string
	// Path locates the adapter weights, as understood by the implementation.
	Path string
	// BaseModel is the model to apply the adapter to. Empty means the default model.
	BaseModel string
}
