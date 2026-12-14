package chatmodel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"strconv"
	"strings"

	"go.viam.com/rdk/components/audioout"
	"go.viam.com/rdk/utils"
)

// Defaults for audio whose MIME type does not say its rate or channel count. They match the
// 24 kHz mono audio that OpenAI-compatible servers return.
const (
	DefaultAudioSampleRateHz = 24000
	DefaultAudioNumChannels  = 1
)

var mimeCodecs = map[string]string{
	"audio/pcm":        utils.CodecPCM16,
	"audio/pcm16":      utils.CodecPCM16,
	"audio/l16":        utils.CodecPCM16,
	"audio/pcm32":      utils.CodecPCM32,
	"audio/pcm32float": utils.CodecPCM32Float,
	"audio/mpeg":       utils.CodecMP3,
	"audio/mp3":        utils.CodecMP3,
	"audio/opus":       utils.CodecOpus,
	"audio/ogg":        utils.CodecOpus,
	"audio/aac":        utils.CodecAAC,
	"audio/flac":       utils.CodecFLAC,
	"audio/x-flac":     utils.CodecFLAC,
}

// AudioInfoFromMimeType maps the MIME type of chat audio to the AudioInfo an audioout.AudioOut
// needs. The "rate" and "channels" parameters (as in "audio/pcm;rate=16000;channels=2") override
// DefaultAudioSampleRateHz and DefaultAudioNumChannels. WAV is rejected because its header is not
// raw audio; ask for "audio/pcm" instead.
func AudioInfoFromMimeType(mimeType string) (*utils.AudioInfo, error) {
	mediaType, params, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return nil, fmt.Errorf("audio mime type %q: %w", mimeType, err)
	}
	codec, ok := mimeCodecs[mediaType]
	if !ok {
		return nil, fmt.Errorf("audio mime type %q has no matching audio codec", mimeType)
	}
	if mediaType == "audio/ogg" && params["codecs"] != "" && !strings.EqualFold(params["codecs"], "opus") {
		return nil, fmt.Errorf("audio mime type %q has no matching audio codec", mimeType)
	}
	info := &utils.AudioInfo{Codec: codec, SampleRateHz: DefaultAudioSampleRateHz, NumChannels: DefaultAudioNumChannels}
	if v, ok := params["rate"]; ok {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("audio mime type %q: invalid rate", mimeType)
		}
		info.SampleRateHz = int32(n)
	}
	if v, ok := params["channels"]; ok {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("audio mime type %q: invalid channels", mimeType)
		}
		info.NumChannels = int32(n)
	}
	return info, nil
}

// PlayChatAudio reads stream to the end, playing the spoken part of the reply on out as it
// arrives, and returns the complete reply. It closes stream. The audio format comes from the
// first AudioDelta's Info or, if the server did not set it, from its MimeType via
// AudioInfoFromMimeType. A reply with no audio plays nothing.
func PlayChatAudio(ctx context.Context, stream *ChatStream, out audioout.AudioOut, extra map[string]any) (*ChatResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		//nolint:errcheck
		stream.Close()
	}()

	var acc Accumulator
	var chunks chan []byte
	var playErr chan error
	stopPlaying := func() error {
		if chunks == nil {
			return nil
		}
		close(chunks)
		chunks = nil
		return <-playErr
	}
	for {
		c, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cancel()
			//nolint:errcheck
			stopPlaying()
			return nil, err
		}
		acc.Add(c)
		if d := c.AudioDelta; d != nil && len(d.Data) > 0 {
			if chunks == nil {
				info := d.Info
				if info == nil {
					var err error
					if info, err = AudioInfoFromMimeType(d.MimeType); err != nil {
						return nil, err
					}
				}
				chunks = make(chan []byte)
				playErr = make(chan error, 1)
				go func(ch <-chan []byte) { playErr <- out.PlayStream(ctx, info, ch, extra) }(chunks)
			}
			select {
			case chunks <- d.Data:
			case err := <-playErr:
				chunks = nil
				if err == nil {
					err = errors.New("audio output stopped before the reply ended")
				}
				return nil, fmt.Errorf("playing chat audio: %w", err)
			}
		}
	}
	if err := stopPlaying(); err != nil {
		return nil, fmt.Errorf("playing chat audio: %w", err)
	}
	if err := acc.Err(); err != nil {
		return nil, err
	}
	return acc.Result(), nil
}
