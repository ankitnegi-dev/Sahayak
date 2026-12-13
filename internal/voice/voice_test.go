package voice_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/asr"
	"github.com/ankitnegi-dev/Sahayak/internal/voice"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
	"github.com/stretchr/testify/require"
)

type fakeMedia struct {
	url     string
	data    []byte
	getErr  error
	downErr error
	calls   int
}

func (m *fakeMedia) GetMediaURL(context.Context, string) (string, error) {
	m.calls++
	if m.getErr != nil {
		return "", m.getErr
	}
	return m.url, nil
}

func (m *fakeMedia) DownloadMedia(context.Context, string) ([]byte, error) {
	m.calls++
	if m.downErr != nil {
		return nil, m.downErr
	}
	return m.data, nil
}

type fakeConverter struct {
	out    []byte
	err    error
	source []byte
}

func (c *fakeConverter) Convert(_ context.Context, audio asr.Audio, _ asr.TargetFormat) (asr.Audio, error) {
	c.source = audio.Data
	if c.err != nil {
		return asr.Audio{}, c.err
	}
	return asr.Audio{Data: c.out, MimeType: "audio/wav", Format: "wav", SampleRate: 16000}, nil
}

type fakeTranscriber struct {
	result asr.Result
	err    error
}

func (t fakeTranscriber) Transcribe(context.Context, asr.Audio) (asr.Result, error) {
	return t.result, t.err
}

func (t fakeTranscriber) Name() string { return "fake" }

func oneSecondPCM() []byte { return make([]byte, 16000*2) }

func newPipeline(t *testing.T, media voice.Media, conv asr.Converter, trans asr.Transcriber) *voice.Pipeline {
	t.Helper()
	p, err := voice.New(voice.Options{
		Media:             media,
		Converter:         conv,
		Transcriber:       trans,
		MinConfidence:     0.6,
		DownloadTimeout:   time.Second,
		ConvertTimeout:    time.Second,
		TranscribeTimeout: time.Second,
	})
	require.NoError(t, err)
	return p
}

func TestPipeline_TranscribesAndWipesAudio(t *testing.T) {
	media := &fakeMedia{url: "https://cdn.example/audio", data: []byte("OGG")}
	conv := &fakeConverter{out: oneSecondPCM()}
	trans := fakeTranscriber{result: asr.Result{Text: " ghar se mandir ", Confidence: asr.ConfidenceUnknown}}

	text, err := newPipeline(t, media, conv, trans).Transcribe(context.Background(), "MEDIA1", "audio/ogg; codecs=opus")
	require.NoError(t, err)
	require.Equal(t, "ghar se mandir", text)
	require.Equal(t, 2, media.calls)

	for i, b := range media.data {
		require.Zero(t, b, "downloaded audio byte %d must be wiped", i)
	}
}

func TestPipeline_LowConfidenceIsUnusable(t *testing.T) {
	media := &fakeMedia{url: "u", data: []byte("OGG")}
	trans := fakeTranscriber{result: asr.Result{Text: "ghar", Confidence: 0.2}}

	_, err := newPipeline(t, media, &fakeConverter{out: oneSecondPCM()}, trans).Transcribe(context.Background(), "M", "audio/ogg")
	require.ErrorIs(t, err, voice.ErrUnusable)
}

func TestPipeline_NoSpeechIsUnusable(t *testing.T) {
	media := &fakeMedia{url: "u", data: []byte("OGG")}
	trans := fakeTranscriber{err: asr.ErrNoSpeech}

	_, err := newPipeline(t, media, &fakeConverter{out: oneSecondPCM()}, trans).Transcribe(context.Background(), "M", "audio/ogg")
	require.ErrorIs(t, err, voice.ErrUnusable)
}

func TestPipeline_RejectsLongAudioBeforeTranscribing(t *testing.T) {
	media := &fakeMedia{url: "u", data: []byte("OGG")}
	long := make([]byte, 16000*2*121) // 121 seconds of 16 kHz mono PCM
	trans := fakeTranscriber{result: asr.Result{Text: "never called"}}

	_, err := newPipeline(t, media, &fakeConverter{out: long}, trans).Transcribe(context.Background(), "M", "audio/ogg")
	require.ErrorIs(t, err, voice.ErrRejected)
}

func TestPipeline_RejectsNonAudioAndOversize(t *testing.T) {
	p := newPipeline(t, &fakeMedia{url: "u"}, &fakeConverter{}, fakeTranscriber{})
	_, err := p.Transcribe(context.Background(), "M", "image/jpeg")
	require.ErrorIs(t, err, voice.ErrRejected)

	tooBig := &fakeMedia{downErr: whatsapp.ErrMediaTooLarge}
	_, err = newPipeline(t, tooBig, &fakeConverter{}, fakeTranscriber{}).Transcribe(context.Background(), "M", "audio/ogg")
	require.ErrorIs(t, err, voice.ErrRejected)

	_, err = p.Transcribe(context.Background(), "", "audio/ogg")
	require.ErrorIs(t, err, voice.ErrRejected)
}

func TestNew_RequiresCollaborators(t *testing.T) {
	_, err := voice.New(voice.Options{})
	require.Error(t, err)
	_, err = voice.New(voice.Options{Media: &fakeMedia{}})
	require.Error(t, err)
	_, err = voice.New(voice.Options{Media: &fakeMedia{}, Converter: &fakeConverter{}})
	require.Error(t, err)
}

func TestPipeline_ConvertErrorIsTransientUnlessUnsupported(t *testing.T) {
	media := &fakeMedia{url: "u", data: []byte("OGG")}
	_, err := newPipeline(t, media, &fakeConverter{err: errors.New("ffmpeg crashed")}, fakeTranscriber{}).
		Transcribe(context.Background(), "M", "audio/ogg")
	require.Error(t, err)
	require.NotErrorIs(t, err, voice.ErrRejected)

	_, err = newPipeline(t, media, &fakeConverter{err: asr.ErrUnsupportedAudio}, fakeTranscriber{}).
		Transcribe(context.Background(), "M", "audio/ogg")
	require.ErrorIs(t, err, voice.ErrRejected)
}
