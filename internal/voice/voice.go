// Package voice turns a WhatsApp voice note into text without storing it.
//
// The pipeline resolves a media ID, downloads the encrypted bytes through the
// Graph client, converts them in memory with ffmpeg, sends them to the
// configured ASR provider, and wipes every buffer on the way out. Audio is
// never written to disk and never placed in the job payload.
package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/asr"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
)

var (
	// ErrUnusable means the audio could not be turned into a trustworthy
	// transcript. The parent should be asked to repeat.
	ErrUnusable = errors.New("voice: transcript unusable")

	// ErrRejected means the media is too large, too long or not audio. It is
	// permanent: retrying the same file cannot help.
	ErrRejected = errors.New("voice: audio rejected")
)

// Media is the subset of the WhatsApp client the pipeline needs.
type Media interface {
	GetMediaURL(ctx context.Context, mediaID string) (string, error)
	DownloadMedia(ctx context.Context, mediaURL string) ([]byte, error)
}

// Options configures the voice pipeline.
type Options struct {
	Media       Media
	Converter   asr.Converter
	Transcriber asr.Transcriber

	// MinConfidence is passed to asr.Result.IsUsable.
	MinConfidence float64

	// MaxDuration rejects long recordings before they reach the provider.
	// Voice notes longer than two minutes are almost always a pocket
	// recording, and they cost real ASR money.
	MaxDuration time.Duration

	// Per-step budgets. The caller keeps the sum below the worker job timeout.
	DownloadTimeout   time.Duration
	ConvertTimeout    time.Duration
	TranscribeTimeout time.Duration
}

// Pipeline is the production voice-note path.
type Pipeline struct {
	media         Media
	converter     asr.Converter
	transcriber   asr.Transcriber
	minConfidence float64
	maxDuration   time.Duration
	download      time.Duration
	convert       time.Duration
	transcribe    time.Duration
}

// New returns a Pipeline. Every collaborator is required: a pipeline with a
// missing converter or transcriber would fail every voice note at runtime.
func New(opts Options) (*Pipeline, error) {
	switch {
	case opts.Media == nil:
		return nil, errors.New("voice: media client is required")
	case opts.Converter == nil:
		return nil, errors.New("voice: converter is required")
	case opts.Transcriber == nil:
		return nil, errors.New("voice: transcriber is required")
	}
	if opts.MaxDuration <= 0 {
		opts.MaxDuration = 2 * time.Minute
	}
	if opts.DownloadTimeout <= 0 {
		opts.DownloadTimeout = 20 * time.Second
	}
	if opts.ConvertTimeout <= 0 {
		opts.ConvertTimeout = 15 * time.Second
	}
	if opts.TranscribeTimeout <= 0 {
		opts.TranscribeTimeout = 30 * time.Second
	}
	return &Pipeline{
		media:         opts.Media,
		converter:     opts.Converter,
		transcriber:   opts.Transcriber,
		minConfidence: opts.MinConfidence,
		maxDuration:   opts.MaxDuration,
		download:      opts.DownloadTimeout,
		convert:       opts.ConvertTimeout,
		transcribe:    opts.TranscribeTimeout,
	}, nil
}

// Transcribe converts one voice note into text.
//
// The returned text is the only thing the caller may keep. Every audio buffer
// is wiped before this function returns, including error paths.
func (p *Pipeline) Transcribe(ctx context.Context, mediaID, mimeType string) (string, error) {
	if strings.TrimSpace(mediaID) == "" {
		return "", fmt.Errorf("%w: media id is missing", ErrRejected)
	}
	if mimeType != "" && !strings.HasPrefix(strings.ToLower(mimeType), "audio/") {
		return "", fmt.Errorf("%w: mime type %q is not audio", ErrRejected, mimeType)
	}

	downloadCtx, downloadCancel := context.WithTimeout(ctx, p.download)
	defer downloadCancel()

	url, err := p.media.GetMediaURL(downloadCtx, mediaID)
	if err != nil {
		if errors.Is(err, whatsapp.ErrMediaTooLarge) {
			return "", fmt.Errorf("%w: %v", ErrRejected, err)
		}
		return "", fmt.Errorf("voice: resolve media: %w", err)
	}
	data, err := p.media.DownloadMedia(downloadCtx, url)
	if err != nil {
		if errors.Is(err, whatsapp.ErrMediaTooLarge) {
			return "", fmt.Errorf("%w: %v", ErrRejected, err)
		}
		return "", fmt.Errorf("voice: download media: %w", err)
	}
	source := asr.Audio{Data: data, MimeType: mimeType, Format: formatFromMime(mimeType)}
	defer source.Wipe()
	if len(source.Data) == 0 {
		return "", fmt.Errorf("%w: empty audio", ErrUnusable)
	}

	convertCtx, convertCancel := context.WithTimeout(ctx, p.convert)
	defer convertCancel()

	converted, err := p.converter.Convert(convertCtx, source, asr.Linear16Mono16k)
	if err != nil {
		if errors.Is(err, asr.ErrUnsupportedAudio) || errors.Is(err, asr.ErrNoAudio) {
			return "", fmt.Errorf("%w: %v", ErrRejected, err)
		}
		return "", fmt.Errorf("voice: convert audio: %w", err)
	}
	defer converted.Wipe()

	if err := p.checkDuration(converted); err != nil {
		return "", err
	}

	transcribeCtx, transcribeCancel := context.WithTimeout(ctx, p.transcribe)
	defer transcribeCancel()

	result, err := p.transcriber.Transcribe(transcribeCtx, converted)
	if err != nil {
		if errors.Is(err, asr.ErrNoSpeech) || errors.Is(err, asr.ErrLowConfidence) {
			return "", fmt.Errorf("%w: %v", ErrUnusable, err)
		}
		return "", fmt.Errorf("voice: transcribe: %w", err)
	}
	if !result.IsUsable(p.minConfidence) {
		return "", fmt.Errorf("%w: low confidence or blank transcript", ErrUnusable)
	}
	return strings.TrimSpace(result.Text), nil
}

// checkDuration rejects a converted recording above MaxDuration. The
// converter target is linear 16-bit PCM, so the duration follows from the
// byte count without decoding a WAV header.
func (p *Pipeline) checkDuration(audio asr.Audio) error {
	if audio.SampleRate <= 0 || len(audio.Data) == 0 {
		return nil
	}
	const bytesPerSample = 2
	seconds := float64(len(audio.Data)) / float64(audio.SampleRate*bytesPerSample)
	if seconds > p.maxDuration.Seconds() {
		return fmt.Errorf("%w: %.1fs exceeds %s", ErrRejected, seconds, p.maxDuration)
	}
	return nil
}

func formatFromMime(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch mimeType {
	case "audio/ogg", "audio/opus":
		return "ogg"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return "m4a"
	case "audio/wav", "audio/x-wav":
		return "wav"
	default:
		return ""
	}
}
