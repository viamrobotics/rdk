package chatmodel_test

import (
	"io"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/services/chatmodel"
)

func TestAccumulator(t *testing.T) {
	var acc chatmodel.Accumulator
	acc.Add(chatmodel.ChatChunk{Model: "m", ReasoningDelta: "think"})
	acc.Add(chatmodel.ChatChunk{ContentDelta: "Let me "})
	acc.Add(chatmodel.ChatChunk{ContentDelta: "check."})
	acc.Add(chatmodel.ChatChunk{ToolCallDeltas: []chatmodel.ToolCallDelta{
		{Index: 0, ID: "a", Name: "search", ArgumentsDelta: `{"q":`},
		{Index: 1, ID: "b", Name: "read", ArgumentsDelta: `{}`},
	}})
	acc.Add(chatmodel.ChatChunk{ToolCallDeltas: []chatmodel.ToolCallDelta{{Index: 0, ArgumentsDelta: `"x"}`}}})
	acc.Add(chatmodel.ChatChunk{
		FinishReason: chatmodel.FinishReasonToolCalls,
		Usage:        &chatmodel.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	})

	res := acc.Result()
	test.That(t, res.Model, test.ShouldEqual, "m")
	test.That(t, res.FinishReason, test.ShouldEqual, chatmodel.FinishReasonToolCalls)
	test.That(t, res.Usage.TotalTokens, test.ShouldEqual, 15)
	test.That(t, res.Message.Role, test.ShouldEqual, chatmodel.RoleAssistant)
	test.That(t, res.Message.Text(), test.ShouldEqual, "Let me check.")
	test.That(t, res.Message.Reasoning, test.ShouldEqual, "think")
	test.That(t, res.Message.ToolCalls, test.ShouldResemble, []chatmodel.ToolCall{
		{ID: "a", Name: "search", Arguments: `{"q":"x"}`},
		{ID: "b", Name: "read", Arguments: `{}`},
	})
}

func TestAccumulatorRejectsHugeToolCallIndex(t *testing.T) {
	var acc chatmodel.Accumulator
	acc.Add(chatmodel.ChatChunk{ToolCallDeltas: []chatmodel.ToolCallDelta{{Index: 1 << 30, Name: "x"}, {Index: -1, Name: "y"}}})
	test.That(t, acc.Err(), test.ShouldNotBeNil)
	test.That(t, acc.Result().Message.ToolCalls, test.ShouldBeEmpty)

	stream := chatmodel.NewChatStream(func() func() (chatmodel.ChatChunk, error) {
		sent := false
		return func() (chatmodel.ChatChunk, error) {
			if sent {
				return chatmodel.ChatChunk{}, io.EOF
			}
			sent = true
			return chatmodel.ChatChunk{ToolCallDeltas: []chatmodel.ToolCallDelta{{Index: chatmodel.MaxToolCalls}}}, nil
		}
	}(), nil)
	_, err := stream.Collect()
	test.That(t, err, test.ShouldNotBeNil)
}
