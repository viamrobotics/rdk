package chatmodel

import (
	"testing"

	"go.viam.com/test"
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
