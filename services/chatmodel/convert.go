package chatmodel

import (
	"fmt"

	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/service/chatmodel/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"go.viam.com/rdk/utils"
)

var roleToProto = map[Role]pb.Role{
	RoleSystem:    pb.Role_ROLE_SYSTEM,
	RoleUser:      pb.Role_ROLE_USER,
	RoleAssistant: pb.Role_ROLE_ASSISTANT,
	RoleTool:      pb.Role_ROLE_TOOL,
}

var roleFromProto = map[pb.Role]Role{
	pb.Role_ROLE_SYSTEM:    RoleSystem,
	pb.Role_ROLE_USER:      RoleUser,
	pb.Role_ROLE_ASSISTANT: RoleAssistant,
	pb.Role_ROLE_TOOL:      RoleTool,
}

var finishToProto = map[FinishReason]pb.FinishReason{
	FinishReasonStop:          pb.FinishReason_FINISH_REASON_STOP,
	FinishReasonLength:        pb.FinishReason_FINISH_REASON_LENGTH,
	FinishReasonToolCalls:     pb.FinishReason_FINISH_REASON_TOOL_CALLS,
	FinishReasonContentFilter: pb.FinishReason_FINISH_REASON_CONTENT_FILTER,
}

var finishFromProto = map[pb.FinishReason]FinishReason{
	pb.FinishReason_FINISH_REASON_STOP:           FinishReasonStop,
	pb.FinishReason_FINISH_REASON_LENGTH:         FinishReasonLength,
	pb.FinishReason_FINISH_REASON_TOOL_CALLS:     FinishReasonToolCalls,
	pb.FinishReason_FINISH_REASON_CONTENT_FILTER: FinishReasonContentFilter,
}

var effortToProto = map[ReasoningEffort]pb.ReasoningEffort{
	"":                     pb.ReasoningEffort_REASONING_EFFORT_UNSPECIFIED,
	ReasoningEffortMinimal: pb.ReasoningEffort_REASONING_EFFORT_MINIMAL,
	ReasoningEffortLow:     pb.ReasoningEffort_REASONING_EFFORT_LOW,
	ReasoningEffortMedium:  pb.ReasoningEffort_REASONING_EFFORT_MEDIUM,
	ReasoningEffortHigh:    pb.ReasoningEffort_REASONING_EFFORT_HIGH,
}

var effortFromProto = map[pb.ReasoningEffort]ReasoningEffort{
	pb.ReasoningEffort_REASONING_EFFORT_MINIMAL: ReasoningEffortMinimal,
	pb.ReasoningEffort_REASONING_EFFORT_LOW:     ReasoningEffortLow,
	pb.ReasoningEffort_REASONING_EFFORT_MEDIUM:  ReasoningEffortMedium,
	pb.ReasoningEffort_REASONING_EFFORT_HIGH:    ReasoningEffortHigh,
}

func messagesToProto(msgs []Message) ([]*pb.Message, error) {
	out := make([]*pb.Message, 0, len(msgs))
	for i, m := range msgs {
		role, ok := roleToProto[m.Role]
		if !ok {
			return nil, fmt.Errorf("message %d: unknown role %q", i, m.Role)
		}
		pm := &pb.Message{Role: role, ToolCallId: m.ToolCallID, Name: m.Name, Reasoning: m.Reasoning}
		for _, p := range m.Content {
			if p.Image != nil {
				pm.Content = append(pm.Content, &pb.ContentPart{Part: &pb.ContentPart_Image{
					Image: &pb.Image{Data: p.Image.Data, MimeType: p.Image.MimeType},
				}})
				continue
			}
			if p.Audio != nil {
				pm.Content = append(pm.Content, &pb.ContentPart{Part: &pb.ContentPart_Audio{
					Audio: &pb.Audio{
						Data: p.Audio.Data, MimeType: p.Audio.MimeType, Transcript: p.Audio.Transcript,
						AudioInfo: audioInfoToProto(p.Audio.Info),
					},
				}})
				continue
			}
			pm.Content = append(pm.Content, &pb.ContentPart{Part: &pb.ContentPart_Text{Text: p.Text}})
		}
		for _, tc := range m.ToolCalls {
			pm.ToolCalls = append(pm.ToolCalls, &pb.ToolCall{Id: tc.ID, Name: tc.Name, Arguments: tc.Arguments})
		}
		out = append(out, pm)
	}
	return out, nil
}

func messagesFromProto(msgs []*pb.Message) ([]Message, error) {
	out := make([]Message, 0, len(msgs))
	for i, pm := range msgs {
		role, ok := roleFromProto[pm.GetRole()]
		if !ok {
			return nil, fmt.Errorf("message %d: unknown role %v", i, pm.GetRole())
		}
		m := Message{Role: role, ToolCallID: pm.GetToolCallId(), Name: pm.GetName(), Reasoning: pm.GetReasoning()}
		for _, p := range pm.GetContent() {
			if img := p.GetImage(); img != nil {
				m.Content = append(m.Content, ContentPart{Image: &Image{Data: img.GetData(), MimeType: img.GetMimeType()}})
				continue
			}
			if a := p.GetAudio(); a != nil {
				m.Content = append(m.Content, ContentPart{Audio: &Audio{
					Data: a.GetData(), MimeType: a.GetMimeType(), Transcript: a.GetTranscript(),
					Info: audioInfoFromProto(a.GetAudioInfo()),
				}})
				continue
			}
			m.Content = append(m.Content, ContentPart{Text: p.GetText()})
		}
		for _, tc := range pm.GetToolCalls() {
			m.ToolCalls = append(m.ToolCalls, ToolCall{ID: tc.GetId(), Name: tc.GetName(), Arguments: tc.GetArguments()})
		}
		out = append(out, m)
	}
	return out, nil
}

func toolsToProto(tools []Tool) ([]*pb.Tool, error) {
	out := make([]*pb.Tool, 0, len(tools))
	for _, t := range tools {
		params, err := structpb.NewStruct(t.Parameters)
		if err != nil {
			return nil, fmt.Errorf("tool %q parameters: %w", t.Name, err)
		}
		out = append(out, &pb.Tool{Name: t.Name, Description: t.Description, Parameters: params})
	}
	return out, nil
}

func toolsFromProto(tools []*pb.Tool) []Tool {
	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		out = append(out, Tool{Name: t.GetName(), Description: t.GetDescription(), Parameters: t.GetParameters().AsMap()})
	}
	return out
}

func chatRequestToProto(name string, req ChatRequest) (*pb.ChatRequest, error) {
	msgs, err := messagesToProto(req.Messages)
	if err != nil {
		return nil, err
	}
	tools, err := toolsToProto(req.Tools)
	if err != nil {
		return nil, err
	}
	out := &pb.ChatRequest{Name: name, Model: req.Model, Messages: msgs, Tools: tools}
	if tc := req.ToolChoice; tc != nil {
		switch {
		case tc.ToolName != "":
			out.ToolChoice = &pb.ToolChoice{Choice: &pb.ToolChoice_ToolName{ToolName: tc.ToolName}}
		case tc.Mode == ToolChoiceNone:
			out.ToolChoice = &pb.ToolChoice{Choice: &pb.ToolChoice_Mode{Mode: pb.ToolChoiceMode_TOOL_CHOICE_MODE_NONE}}
		case tc.Mode == ToolChoiceRequired:
			out.ToolChoice = &pb.ToolChoice{Choice: &pb.ToolChoice_Mode{Mode: pb.ToolChoiceMode_TOOL_CHOICE_MODE_REQUIRED}}
		}
	}
	if s := req.Sampling; s != nil {
		out.Sampling = &pb.SamplingParams{
			Temperature:      s.Temperature,
			TopP:             s.TopP,
			TopK:             s.TopK,
			MaxTokens:        s.MaxTokens,
			Stop:             s.Stop,
			Seed:             s.Seed,
			PresencePenalty:  s.PresencePenalty,
			FrequencyPenalty: s.FrequencyPenalty,
		}
	}
	if rf := req.ResponseFormat; rf != nil {
		switch {
		case rf.JSONSchema != nil:
			schema, err := structpb.NewStruct(rf.JSONSchema)
			if err != nil {
				return nil, fmt.Errorf("response format schema: %w", err)
			}
			out.ResponseFormat = &pb.ResponseFormat{Format: &pb.ResponseFormat_JsonSchema{JsonSchema: schema}}
		case rf.JSONObject:
			out.ResponseFormat = &pb.ResponseFormat{Format: &pb.ResponseFormat_JsonObject{JsonObject: true}}
		}
	}
	if r := req.Reasoning; r != nil {
		effort, ok := effortToProto[r.Effort]
		if !ok {
			return nil, fmt.Errorf("unknown reasoning effort %q", r.Effort)
		}
		out.Reasoning = &pb.ReasoningParams{Enabled: r.Enabled, Effort: effort, BudgetTokens: r.BudgetTokens}
	}
	if ao := req.AudioOutput; ao != nil {
		out.AudioOutput = &pb.AudioOutputParams{Voice: ao.Voice, MimeType: ao.MimeType, AudioInfo: audioInfoToProto(ao.Info)}
	}
	return out, nil
}

func chatRequestFromProto(req *pb.ChatRequest) (ChatRequest, error) {
	msgs, err := messagesFromProto(req.GetMessages())
	if err != nil {
		return ChatRequest{}, err
	}
	out := ChatRequest{Model: req.GetModel(), Messages: msgs, Tools: toolsFromProto(req.GetTools())}
	if tc := req.GetToolChoice(); tc != nil {
		switch c := tc.GetChoice().(type) {
		case *pb.ToolChoice_ToolName:
			out.ToolChoice = &ToolChoice{ToolName: c.ToolName}
		case *pb.ToolChoice_Mode:
			switch c.Mode {
			case pb.ToolChoiceMode_TOOL_CHOICE_MODE_NONE:
				out.ToolChoice = &ToolChoice{Mode: ToolChoiceNone}
			case pb.ToolChoiceMode_TOOL_CHOICE_MODE_REQUIRED:
				out.ToolChoice = &ToolChoice{Mode: ToolChoiceRequired}
			case pb.ToolChoiceMode_TOOL_CHOICE_MODE_UNSPECIFIED:
			}
		}
	}
	if s := req.GetSampling(); s != nil {
		out.Sampling = &SamplingParams{
			Temperature:      s.Temperature,
			TopP:             s.TopP,
			TopK:             s.TopK,
			MaxTokens:        s.MaxTokens,
			Stop:             s.GetStop(),
			Seed:             s.Seed,
			PresencePenalty:  s.PresencePenalty,
			FrequencyPenalty: s.FrequencyPenalty,
		}
	}
	if rf := req.GetResponseFormat(); rf != nil {
		switch f := rf.GetFormat().(type) {
		case *pb.ResponseFormat_JsonSchema:
			out.ResponseFormat = &ResponseFormat{JSONSchema: f.JsonSchema.AsMap()}
		case *pb.ResponseFormat_JsonObject:
			out.ResponseFormat = &ResponseFormat{JSONObject: f.JsonObject}
		}
	}
	if r := req.GetReasoning(); r != nil {
		out.Reasoning = &ReasoningParams{Enabled: r.Enabled, Effort: effortFromProto[r.GetEffort()], BudgetTokens: r.BudgetTokens}
	}
	if ao := req.GetAudioOutput(); ao != nil {
		out.AudioOutput = &AudioOutputParams{
			Voice: ao.GetVoice(), MimeType: ao.GetMimeType(), Info: audioInfoFromProto(ao.GetAudioInfo()),
		}
	}
	return out, nil
}

func usageToProto(u Usage) *pb.Usage {
	return &pb.Usage{
		PromptTokens:       uint32(u.PromptTokens),
		CompletionTokens:   uint32(u.CompletionTokens),
		TotalTokens:        uint32(u.TotalTokens),
		CachedPromptTokens: uint32(u.CachedPromptTokens),
		ReasoningTokens:    uint32(u.ReasoningTokens),
	}
}

func usageFromProto(u *pb.Usage) Usage {
	return Usage{
		PromptTokens:       int(u.GetPromptTokens()),
		CompletionTokens:   int(u.GetCompletionTokens()),
		TotalTokens:        int(u.GetTotalTokens()),
		CachedPromptTokens: int(u.GetCachedPromptTokens()),
		ReasoningTokens:    int(u.GetReasoningTokens()),
	}
}

func chunkToProto(c ChatChunk) *pb.ChatResponse {
	out := &pb.ChatResponse{
		Model:          c.Model,
		ContentDelta:   c.ContentDelta,
		ReasoningDelta: c.ReasoningDelta,
		FinishReason:   finishToProto[c.FinishReason],
	}
	for _, d := range c.ToolCallDeltas {
		out.ToolCallDeltas = append(out.ToolCallDeltas, &pb.ToolCallDelta{
			Index:          uint32(d.Index),
			Id:             d.ID,
			Name:           d.Name,
			ArgumentsDelta: d.ArgumentsDelta,
		})
	}
	if c.Usage != nil {
		out.Usage = usageToProto(*c.Usage)
	}
	if d := c.AudioDelta; d != nil {
		out.AudioDelta = &pb.AudioDelta{
			Data: d.Data, MimeType: d.MimeType, TranscriptDelta: d.TranscriptDelta, AudioInfo: audioInfoToProto(d.Info),
		}
	}
	return out
}

func chunkFromProto(r *pb.ChatResponse) ChatChunk {
	out := ChatChunk{
		Model:          r.GetModel(),
		ContentDelta:   r.GetContentDelta(),
		ReasoningDelta: r.GetReasoningDelta(),
		FinishReason:   finishFromProto[r.GetFinishReason()],
	}
	for _, d := range r.GetToolCallDeltas() {
		out.ToolCallDeltas = append(out.ToolCallDeltas, ToolCallDelta{
			Index:          int(d.GetIndex()),
			ID:             d.GetId(),
			Name:           d.GetName(),
			ArgumentsDelta: d.GetArgumentsDelta(),
		})
	}
	if r.GetUsage() != nil {
		u := usageFromProto(r.GetUsage())
		out.Usage = &u
	}
	if d := r.GetAudioDelta(); d != nil {
		out.AudioDelta = &AudioDelta{
			Data: d.GetData(), MimeType: d.GetMimeType(), TranscriptDelta: d.GetTranscriptDelta(),
			Info: audioInfoFromProto(d.GetAudioInfo()),
		}
	}
	return out
}

func modelInfoToProto(m ModelInfo) *pb.ModelInfo {
	return &pb.ModelInfo{
		Id:                     m.ID,
		BaseModel:              m.BaseModel,
		ContextLength:          uint32(m.ContextLength),
		SupportsTools:          m.SupportsTools,
		SupportsImages:         m.SupportsImages,
		SupportsEmbeddings:     m.SupportsEmbeddings,
		SupportsReasoning:      m.SupportsReasoning,
		IsDefault:              m.IsDefault,
		MaxOutputTokens:        uint32(m.MaxOutputTokens),
		SupportsAudioInput:     m.SupportsAudioInput,
		SupportsAudioOutput:    m.SupportsAudioOutput,
		SupportsAudioStreaming: m.SupportsAudioStreaming,
	}
}

func modelInfoFromProto(m *pb.ModelInfo) ModelInfo {
	return ModelInfo{
		ID:                     m.GetId(),
		BaseModel:              m.GetBaseModel(),
		ContextLength:          int(m.GetContextLength()),
		SupportsTools:          m.GetSupportsTools(),
		SupportsImages:         m.GetSupportsImages(),
		SupportsEmbeddings:     m.GetSupportsEmbeddings(),
		SupportsReasoning:      m.GetSupportsReasoning(),
		IsDefault:              m.GetIsDefault(),
		MaxOutputTokens:        int(m.GetMaxOutputTokens()),
		SupportsAudioInput:     m.GetSupportsAudioInput(),
		SupportsAudioOutput:    m.GetSupportsAudioOutput(),
		SupportsAudioStreaming: m.GetSupportsAudioStreaming(),
	}
}

func audioInfoToProto(info *utils.AudioInfo) *commonpb.AudioInfo {
	if info == nil {
		return nil
	}
	return utils.AudioInfoStructToPb(info)
}

func audioInfoFromProto(info *commonpb.AudioInfo) *utils.AudioInfo {
	if info == nil {
		return nil
	}
	return utils.AudioInfoPBToStruct(info)
}
