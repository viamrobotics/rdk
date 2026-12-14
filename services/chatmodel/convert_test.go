package chatmodel

import (
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/utils"
)

func TestChatRequestReasoningRoundTrip(t *testing.T) {
	enabled := true
	budget := uint32(512)
	req := ChatRequest{
		Messages:  []Message{TextMessage(RoleUser, "hi")},
		Reasoning: &ReasoningParams{Enabled: &enabled, Effort: ReasoningEffortHigh, BudgetTokens: &budget},
	}
	pbReq, err := chatRequestToProto("svc", req)
	test.That(t, err, test.ShouldBeNil)
	got, err := chatRequestFromProto(pbReq)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got.Reasoning, test.ShouldResemble, req.Reasoning)

	req.Reasoning = &ReasoningParams{Effort: "extreme"}
	_, err = chatRequestToProto("svc", req)
	test.That(t, err, test.ShouldNotBeNil)
}

func TestUsageAndModelInfoRoundTrip(t *testing.T) {
	u := Usage{PromptTokens: 3, CompletionTokens: 10, TotalTokens: 13, CachedPromptTokens: 1, ReasoningTokens: 7}
	test.That(t, usageFromProto(usageToProto(u)), test.ShouldResemble, u)

	m := ModelInfo{ID: "m", ContextLength: 32768, SupportsReasoning: true, MaxOutputTokens: 8192}
	test.That(t, modelInfoFromProto(modelInfoToProto(m)), test.ShouldResemble, m)
}

func TestAudioRoundTrip(t *testing.T) {
	msgs := []Message{{Role: RoleUser, Content: []ContentPart{
		{Text: "what is this sound?"},
		{Audio: &Audio{
			Data: []byte{1, 2, 3}, MimeType: "audio/wav", Transcript: "beep",
			Info: &utils.AudioInfo{Codec: utils.CodecPCM16, SampleRateHz: 16000, NumChannels: 1},
		}},
	}}}
	pbMsgs, err := messagesToProto(msgs)
	test.That(t, err, test.ShouldBeNil)
	got, err := messagesFromProto(pbMsgs)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldResemble, msgs)

	req := ChatRequest{Messages: msgs, AudioOutput: &AudioOutputParams{
		Voice: "alloy", MimeType: "audio/pcm", Info: &utils.AudioInfo{Codec: utils.CodecPCM16, SampleRateHz: 48000, NumChannels: 2},
	}}
	pbReq, err := chatRequestToProto("svc", req)
	test.That(t, err, test.ShouldBeNil)
	gotReq, err := chatRequestFromProto(pbReq)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, gotReq.AudioOutput, test.ShouldResemble, req.AudioOutput)

	chunk := ChatChunk{AudioDelta: &AudioDelta{
		Data: []byte{4}, MimeType: "audio/pcm", TranscriptDelta: "hi",
		Info: &utils.AudioInfo{Codec: utils.CodecPCM16, SampleRateHz: 24000, NumChannels: 1},
	}}
	test.That(t, chunkFromProto(chunkToProto(chunk)), test.ShouldResemble, chunk)

	m := ModelInfo{ID: "m", SupportsAudioInput: true, SupportsAudioOutput: true, SupportsAudioStreaming: true}
	test.That(t, modelInfoFromProto(modelInfoToProto(m)), test.ShouldResemble, m)
}

func TestAccumulatorAudio(t *testing.T) {
	var acc Accumulator
	acc.Add(ChatChunk{ContentDelta: "hello", AudioDelta: &AudioDelta{Data: []byte{1, 2}, MimeType: "audio/pcm", TranscriptDelta: "hel"}})
	acc.Add(ChatChunk{AudioDelta: &AudioDelta{Data: []byte{3}, TranscriptDelta: "lo"}})
	res := acc.Result()
	test.That(t, res.Message.Content, test.ShouldResemble, []ContentPart{
		{Text: "hello"},
		{Audio: &Audio{Data: []byte{1, 2, 3}, MimeType: "audio/pcm", Transcript: "hello"}},
	})
}
