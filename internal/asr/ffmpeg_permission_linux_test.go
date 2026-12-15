//go:build linux

package asr_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/asr"
)

// A file that exists but has no execute bit is unavailable, not a generic
// conversion failure. This is the Linux permission shape the CI runner sees.
func TestFFmpeg_NonExecutableBinaryIsUnavailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatalf("write non-executable file: %v", err)
	}

	if err := asr.CheckFFmpeg(context.Background(), path); !errors.Is(err, asr.ErrFFmpegUnavailable) {
		t.Errorf("CheckFFmpeg() error = %v, want ErrFFmpegUnavailable", err)
	}

	conv := &asr.FFmpeg{BinaryPath: path, Timeout: 2 * time.Second}
	_, err := conv.Convert(context.Background(), asr.Audio{Data: []byte("audio"), MimeType: "audio/ogg"}, asr.Linear16Mono16k)
	if !errors.Is(err, asr.ErrFFmpegUnavailable) {
		t.Errorf("Convert() error = %v, want ErrFFmpegUnavailable", err)
	}
}
