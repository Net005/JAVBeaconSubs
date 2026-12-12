package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"context"

	"javbeaconsubs/internal/config"
	"javbeaconsubs/internal/subtitle"
)

const (
	cohereGapSplitMS  = 700
	cohereMaxSegChars = 42
)

type cohereDocument struct {
	Transcription []struct {
		Offsets struct {
			From int64 `json:"from"`
			To   int64 `json:"to"`
		} `json:"offsets"`
		Text  string `json:"text"`
		Words []struct {
			Text    string `json:"text"`
			Offsets struct {
				From int64 `json:"from"`
				To   int64 `json:"to"`
			} `json:"offsets"`
		} `json:"words"`
	} `json:"transcription"`
}

func (r *Runner) cohereIdentity() string {
	return "cohere-transcribe-2:" + filepath.Base(r.cfg.Whisper.CohereModel)
}

func cohereArgs(c config.WhisperConfig, wav, base string, useGPU bool) []string {
	args := []string{"--backend", "cohere_v2", "-m", c.CohereModel, "-f", wav, "-l", c.Language, "-ojf", "-of", base, "-pp", "-t", strconv.Itoa(c.Threads)}
	if _, err := os.Stat(c.VADModel); err == nil && c.CohereVAD {
		// Permissive settings: keep quiet, breathy and music-backed speech.
		args = append(args, "--vad", "-vm", c.VADModel, "-vt", "0.2", "-vsd", "500", "-vp", "250")
	}
	if !useGPU {
		args = append(args, "--gpu-backend", "cpu")
	}
	return args
}

// transcribeCohere runs Cohere Transcribe 2 through CrispASR and turns its
// word timestamps into subtitle-sized segments.
func (r *Runner) transcribeCohere(ctx context.Context, wav, prefix string, useGPU bool, report func(int)) ([]subtitle.Segment, error) {
	c := r.cfg.Whisper
	base := prefix + ".cohere"
	output := base + ".json"
	_ = os.Remove(output)
	err := runWithProgress(ctx, report, c.CohereBinary, cohereArgs(c, wav, base, useGPU)...)
	if err != nil && useGPU && c.GPUFallbackCPU {
		r.log.Warn("Cohere Transcribe GPU inference failed; retrying this file on CPU", "error", err)
		_ = os.Remove(output)
		report(0)
		err = runWithProgress(ctx, report, c.CohereBinary, cohereArgs(c, wav, base, false)...)
	}
	if err != nil {
		return nil, fmt.Errorf("Cohere Transcribe inference: %w", err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return nil, fmt.Errorf("read Cohere JSON: %w", err)
	}
	var doc cohereDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("decode Cohere JSON: %w", err)
	}
	segments := cohereSegments(doc)
	segments = r.splitOversizedSegments(segments, int64(c.MaxSegmentSec)*1000, "Cohere")
	if err := validateSegments(segments, 0, int64(c.MaxSegmentSec)*1000); err != nil {
		return nil, fmt.Errorf("validate Cohere output: %w", err)
	}
	return segments, nil
}

// cohereSegments groups word tokens into cues, breaking at silence gaps and
// when a cue grows past a comfortable length. Japanese tokens join unspaced.
func cohereSegments(doc cohereDocument) []subtitle.Segment {
	var out []subtitle.Segment
	for _, item := range doc.Transcription {
		if len(item.Words) == 0 {
			text := strings.TrimSpace(item.Text)
			if text != "" && item.Offsets.To > item.Offsets.From {
				out = append(out, subtitle.Segment{StartMS: item.Offsets.From, EndMS: item.Offsets.To, Text: text})
			}
			continue
		}
		var builder strings.Builder
		var start, last int64
		open := false
		flush := func() {
			text := strings.TrimSpace(builder.String())
			if open && text != "" && last > start {
				out = append(out, subtitle.Segment{StartMS: start, EndMS: last, Text: text})
			}
			builder.Reset()
			open = false
		}
		for _, word := range item.Words {
			text := word.Text
			if strings.TrimSpace(text) == "" {
				continue
			}
			if open && (word.Offsets.From-last >= cohereGapSplitMS || utf8.RuneCountInString(builder.String()) >= cohereMaxSegChars) {
				flush()
			}
			if !open {
				start = word.Offsets.From
				open = true
			}
			builder.WriteString(text)
			last = word.Offsets.To
		}
		flush()
	}
	return out
}
