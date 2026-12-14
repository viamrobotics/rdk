package chatmodel_test

import (
	"context"
	"errors"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/services/chatmodel"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/utils"
)

func TestAudioInfoFromMimeType(t *testing.T) {
	info, err := chatmodel.AudioInfoFromMimeType("audio/pcm")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, info, test.ShouldResemble, &utils.AudioInfo{Codec: utils.CodecPCM16, SampleRateHz: 24000, NumChannels: 1})

	info, err = chatmodel.AudioInfoFromMimeType("audio/L16; rate=16000; channels=2")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, info, test.ShouldResemble, &utils.AudioInfo{Codec: utils.CodecPCM16, SampleRateHz: 16000, NumChannels: 2})

	info, err = chatmodel.AudioInfoFromMimeType("audio/mpeg")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, info.Codec, test.ShouldEqual, utils.CodecMP3)

	info, err = chatmodel.AudioInfoFromMimeType("audio/ogg; codecs=opus")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, info.Codec, test.ShouldEqual, utils.CodecOpus)

	for _, bad := range []string{"audio/wav", "audio/ogg; codecs=vorbis", "audio/pcm; rate=x", "", "text/plain"} {
		_, err = chatmodel.AudioInfoFromMimeType(bad)
		test.That(t, err, test.ShouldNotBeNil)
	}
}

func chunkStream(chunks ...chatmodel.ChatChunk) *chatmodel.ChatStream {
	ch := make(chan chatmodel.ChatChunk, len(chunks))
	for _, c := range chunks {
		ch <- c
	}
	close(ch)
	return chatmodel.NewChatStreamFromChannel(context.Background(), ch)
}

func TestPlayChatAudio(t *testing.T) {
	out := inject.NewAudioOut("speaker")
	var played []byte
	var gotInfo *utils.AudioInfo
	out.PlayStreamFunc = func(ctx context.Context, info *utils.AudioInfo, chunks <-chan []byte, extra map[string]interface{}) error {
		gotInfo = info
		for c := range chunks {
			played = append(played, c...)
		}
		return nil
	}
	stream := chunkStream(
		chatmodel.ChatChunk{Model: "m", ContentDelta: "hi", AudioDelta: &chatmodel.AudioDelta{Data: []byte{1, 2}, MimeType: "audio/pcm"}},
		chatmodel.ChatChunk{AudioDelta: &chatmodel.AudioDelta{Data: []byte{3}, TranscriptDelta: "hi"}},
		chatmodel.ChatChunk{FinishReason: chatmodel.FinishReasonStop},
	)
	res, err := chatmodel.PlayChatAudio(context.Background(), stream, out, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, played, test.ShouldResemble, []byte{1, 2, 3})
	test.That(t, gotInfo.Codec, test.ShouldEqual, utils.CodecPCM16)
	test.That(t, res.FinishReason, test.ShouldEqual, chatmodel.FinishReasonStop)
	test.That(t, res.Message.Content[1].Audio.Transcript, test.ShouldEqual, "hi")

	served := &utils.AudioInfo{Codec: utils.CodecPCM16, SampleRateHz: 16000, NumChannels: 2}
	played = nil
	stream = chunkStream(
		chatmodel.ChatChunk{AudioDelta: &chatmodel.AudioDelta{Data: []byte{9}, MimeType: "audio/wav", Info: served}},
	)
	_, err = chatmodel.PlayChatAudio(context.Background(), stream, out, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, gotInfo, test.ShouldResemble, served)
	test.That(t, played, test.ShouldResemble, []byte{9})

	out.PlayStreamFunc = func(ctx context.Context, info *utils.AudioInfo, chunks <-chan []byte, extra map[string]interface{}) error {
		return errors.New("speaker unplugged")
	}
	stream = chunkStream(
		chatmodel.ChatChunk{AudioDelta: &chatmodel.AudioDelta{Data: []byte{1}, MimeType: "audio/pcm"}},
		chatmodel.ChatChunk{AudioDelta: &chatmodel.AudioDelta{Data: []byte{2}}},
	)
	_, err = chatmodel.PlayChatAudio(context.Background(), stream, out, nil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "speaker unplugged")

	played = nil
	out.PlayStreamFunc = func(ctx context.Context, info *utils.AudioInfo, chunks <-chan []byte, extra map[string]interface{}) error {
		t.Fatal("PlayStream called for a reply with no audio")
		return nil
	}
	res, err = chatmodel.PlayChatAudio(context.Background(), chunkStream(chatmodel.ChatChunk{ContentDelta: "text only"}), out, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, res.Message.Content[0].Text, test.ShouldEqual, "text only")
}
