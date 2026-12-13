package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"javbeaconsubs/internal/buildinfo"
	"javbeaconsubs/internal/config"
	catalog "javbeaconsubs/internal/profile"
	"javbeaconsubs/internal/subtitle"
)

type ProgressFunc func(phase string, percent int, message string)

type ProcessOptions struct {
	ASRMode                       string
	ASRProfile                    string
	DebugMode                     bool
	OverwriteIfModelNewer         bool
	OverwriteUnverifiedProvenance bool
	// Title is the catalog/release-identity key used for both recognition
	// vocabulary and translation glossary title_or_series_overrides lookups.
	Title string
	// ReleaseTitle and ReleaseStory are optional release metadata (see
	// internal/release) fed into the translation prompt as background-only
	// context, and used as a secondary title_or_series_overrides lookup key
	// for translation only. Neither ever reaches speech recognition.
	ReleaseTitle string
	ReleaseStory string
	// ReleaseContext carries lookup provenance for compact result diagnostics.
	// It deliberately contains no title/story body; those remain translation-
	// only inputs above and are never exposed as a duplicated prompt dump.
	ReleaseContext ReleaseContextDiagnostics
	// WriteASS overrides Output.WriteASS for one job when non-nil.
	WriteASS *bool
}

// ReleaseContextDiagnostics proves which release metadata was resolved and
// whether it was actually supplied to the contextual translation model. It is
// intentionally compact: title/story presence is recorded, never their text.
type ReleaseContextDiagnostics struct {
	ReleaseExternalID  string `json:"release_external_id,omitempty"`
	JAVBeaconReleaseID *int64 `json:"javbeacon_release_id,omitempty"`
	TitlePresent       bool   `json:"title_present"`
	StoryPresent       bool   `json:"story_present"`
	TitleSource        string `json:"title_source,omitempty"`
	StorySource        string `json:"story_source,omitempty"`
	LookupMethod       string `json:"lookup_method,omitempty"`
	LookupMatched      bool   `json:"lookup_matched"`
	UsedForTranslation bool   `json:"used_for_translation"`
}

type Result struct {
	Input                                    string                     `json:"input"`
	EnglishSRT                               string                     `json:"english_srt,omitempty"`
	JapaneseSRT                              string                     `json:"japanese_srt,omitempty"`
	EnglishSRTProvenance                     string                     `json:"english_srt_provenance,omitempty"`
	JapaneseSRTProvenance                    string                     `json:"japanese_srt_provenance,omitempty"`
	EnglishASS                               string                     `json:"english_ass,omitempty"`
	JapaneseASS                              string                     `json:"japanese_ass,omitempty"`
	ProjectJSON                              string                     `json:"project_json,omitempty"`
	Segments                                 int                        `json:"segments"`
	Skipped                                  bool                       `json:"skipped,omitempty"`
	SkipReason                               string                     `json:"skip_reason,omitempty"`
	TranslationInputTokens                   int                        `json:"translation_input_tokens,omitempty"`
	TranslationOutputTokens                  int                        `json:"translation_output_tokens,omitempty"`
	TranslationTotalTokens                   int                        `json:"translation_total_tokens,omitempty"`
	TranslationBatches                       int                        `json:"translation_batches,omitempty"`
	TranslationRows                          int                        `json:"translation_rows,omitempty"`
	TranslationContextRows                   int                        `json:"translation_context_rows,omitempty"`
	TranslationReusedRows                    int                        `json:"translation_reused_rows,omitempty"`
	TranslationTokensPerMinute               float64                    `json:"translation_tokens_per_source_minute,omitempty"`
	TranslationCostEstimateUSD               float64                    `json:"translation_cost_estimate_usd,omitempty"`
	TranslationCostPerSourceHour             float64                    `json:"translation_cost_per_source_hour_usd,omitempty"`
	Profile                                  string                     `json:"profile,omitempty"`
	ASRMode                                  string                     `json:"asr_mode,omitempty"`
	RecognitionVocabularyVersion             int                        `json:"recognition_vocabulary_version,omitempty"`
	RecognitionVocabularyScopes              []string                   `json:"recognition_vocabulary_scopes,omitempty"`
	TranslationGlossaryVersion               int                        `json:"translation_glossary_version,omitempty"`
	TranslationGlossaryScopes                []string                   `json:"translation_glossary_scopes,omitempty"`
	TranslationReleaseTitleContextUsed       bool                       `json:"translation_release_title_context_used,omitempty"`
	TranslationReleaseStoryContextUsed       bool                       `json:"translation_release_story_context_used,omitempty"`
	TranslationRowsWithJapaneseScript        int                        `json:"translation_rows_with_japanese_script,omitempty"`
	TranslationRowsRetranslatedForValidation int                        `json:"translation_rows_retranslated_for_validation,omitempty"`
	TranslationRetranslationSuccess          int                        `json:"translation_retranslation_success,omitempty"`
	TranslationRowsUntranslated              int                        `json:"translation_rows_untranslated,omitempty"`
	CanonicalDensityAnomalyRows              int                        `json:"canonical_rows_over_extreme_cps,omitempty"`
	CanonicalDensityAnomalies                []subtitle.DensityAnomaly  `json:"canonical_density_anomalies,omitempty"`
	TranslationProperNameVariantsDetected    int                        `json:"translation_proper_name_variants_detected,omitempty"`
	TranslationProperNameVariants            []ProperNameVariant        `json:"translation_proper_name_variants,omitempty"`
	ReleaseContext                           *ReleaseContextDiagnostics `json:"release_context,omitempty"`
	PipelineVersion                          string                     `json:"pipeline_version,omitempty"`
	Models                                   map[string]string          `json:"models,omitempty"`
	DiagnosticSummary                        map[string]any             `json:"diagnostic_summary,omitempty"`
	SubtitleProvenance                       []ProvenanceArtifact       `json:"subtitle_provenance,omitempty"`
	Warnings                                 []string                   `json:"warnings,omitempty"`
	AudioRecoveryUsed                        bool                       `json:"audio_recovery_used,omitempty"`
}

type ProvenanceArtifact struct {
	SubtitlePath string                    `json:"subtitle_path"`
	SidecarPath  string                    `json:"sidecar_path,omitempty"`
	Status       subtitle.ProvenanceStatus `json:"status"`
	Metadata     subtitle.Provenance       `json:"metadata"`
}

type Runner struct {
	mu                            sync.RWMutex
	cfg                           config.Config
	log                           *slog.Logger
	client                        *http.Client
	recognitionVocabulary         *catalog.RecognitionVocabulary
	translationGlossary           *catalog.TranslationGlossary
	activeTitle                   string
	activeReleaseTitle            string
	activeReleaseStory            string
	activeReleaseContext          ReleaseContextDiagnostics
	overwriteIfModelNewer         bool
	overwriteUnverifiedProvenance bool
}

func New(cfg config.Config, log *slog.Logger) *Runner {
	runner := &Runner{cfg: cfg, log: log, client: &http.Client{Timeout: time.Duration(cfg.Translation.TimeoutSec) * time.Second}}
	if cfg.RecognitionVocabularyPath != "" {
		if value, err := catalog.LoadRecognition(cfg.RecognitionVocabularyPath); err != nil {
			log.Warn("load Japanese recognition vocabulary", "error", err)
		} else {
			runner.recognitionVocabulary = &value
		}
	}
	if cfg.TranslationGlossaryPath != "" {
		if value, err := catalog.LoadTranslationGlossary(cfg.TranslationGlossaryPath); err != nil {
			log.Warn("load translation glossary", "error", err)
		} else {
			runner.translationGlossary = &value
		}
	}
	return runner
}

func (r *Runner) Translation() config.TranslationConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Translation
}

// Compute reports the effective GPU switch and accelerator backend.
func (r *Runner) Compute() (useGPU bool, backend string, fallbackCPU bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Whisper.UseGPU, backendName(r.cfg.Whisper.GPUBackend), r.cfg.Whisper.GPUFallbackCPU
}

func (r *Runner) UpdateCompute(useGPU bool, asrBackend string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.Whisper.UseGPU = useGPU
	if asrBackend != "" {
		r.cfg.Whisper.Backend = asrBackend
	}
}

// ASRBackends lists selectable recognizers and whether each is usable in this container.
func (r *Runner) ASRBackends() (current string, options []map[string]any) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c := r.cfg.Whisper
	_, qwenPy := exec.LookPath(c.QwenPython)
	_, qwenScript := os.Stat(c.QwenScript)
	_, cohereBin := exec.LookPath(c.CohereBinary)
	_, cohereModel := os.Stat(c.CohereModel)
	options = []map[string]any{
		{"id": "qwen", "label": "Qwen3-ASR 1.7B + forced aligner", "available": qwenPy == nil && qwenScript == nil},
		{"id": "cohere", "label": "Cohere Transcribe 2 (CrispASR)", "available": cohereBin == nil && cohereModel == nil},
		{"id": "whisper", "label": "Whisper large-v3", "available": true},
	}
	return c.Backend, options
}

func (r *Runner) UpdateTranslation(value config.TranslationConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.Translation = value
	r.client = &http.Client{Timeout: time.Duration(value.TimeoutSec) * time.Second}
}

func (r *Runner) Catalogs() (*catalog.RecognitionVocabulary, *catalog.TranslationGlossary) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.recognitionVocabulary, r.translationGlossary
}

func (r *Runner) UpdateCatalogs(recognition *catalog.RecognitionVocabulary, glossary *catalog.TranslationGlossary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recognitionVocabulary, r.translationGlossary = recognition, glossary
}

func (r *Runner) Check() map[string]any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	whisperPath, whisperErr := exec.LookPath(r.cfg.Whisper.Binary)
	ffmpegPath, ffmpegErr := exec.LookPath("ffmpeg")
	_, modelErr := os.Stat(r.cfg.Whisper.Model)
	result := map[string]any{"ready": whisperErr == nil && ffmpegErr == nil && modelErr == nil, "translation_mode": r.cfg.Translation.Mode, "version": buildinfo.Version}
	result["asr_backend"] = r.cfg.Whisper.Backend
	if r.cfg.Whisper.Backend == "qwen" {
		pythonPath, pythonErr := exec.LookPath(r.cfg.Whisper.QwenPython)
		_, scriptErr := os.Stat(r.cfg.Whisper.QwenScript)
		if pythonErr != nil || scriptErr != nil {
			result["ready"] = false
		}
		result["asr_mode"] = r.cfg.Whisper.Mode
		result["qwen_model"] = r.cfg.Whisper.QwenModel
		result["aligner_model"] = r.cfg.Whisper.AlignerModel
		if pythonErr == nil {
			result["qwen_python"] = pythonPath
		} else {
			result["qwen_python_error"] = pythonErr.Error()
		}
		if scriptErr != nil {
			result["qwen_script_error"] = scriptErr.Error()
		}
	}
	if r.cfg.Whisper.Backend == "cohere" {
		_, binErr := exec.LookPath(r.cfg.Whisper.CohereBinary)
		_, modelErr := os.Stat(r.cfg.Whisper.CohereModel)
		if binErr != nil || modelErr != nil {
			result["ready"] = false
		}
		result["cohere_model"] = r.cfg.Whisper.CohereModel
	}
	if r.cfg.Whisper.Backend == "reazon" {
		pythonPath, pythonErr := exec.LookPath(r.cfg.Whisper.ReazonPython)
		_, scriptErr := os.Stat(r.cfg.Whisper.ReazonScript)
		if pythonErr != nil || scriptErr != nil {
			result["ready"] = false
		}
		if pythonErr == nil {
			result["reazon_python"] = pythonPath
		} else {
			result["reazon_python_error"] = pythonErr.Error()
		}
		if scriptErr == nil {
			result["reazon_model"] = r.cfg.Whisper.ReazonModel
		} else {
			result["reazon_script_error"] = scriptErr.Error()
		}
	}
	if whisperErr == nil {
		result["whisper"] = whisperPath
	} else {
		result["whisper_error"] = whisperErr.Error()
	}
	if ffmpegErr == nil {
		result["ffmpeg"] = ffmpegPath
	} else {
		result["ffmpeg_error"] = ffmpegErr.Error()
	}
	if modelErr != nil {
		result["model_error"] = modelErr.Error()
	} else {
		result["model"] = r.cfg.Whisper.Model
	}
	if r.cfg.Whisper.VAD {
		if _, err := os.Stat(r.cfg.Whisper.VADModel); err != nil {
			result["vad_model_error"] = err.Error()
			result["ready"] = false
		}
	}
	return result
}

func (r *Runner) Process(ctx context.Context, input string, overwrite bool, progress ProgressFunc) (Result, error) {
	r.mu.RLock()
	keepJapanese := r.cfg.Output.KeepJapanese
	r.mu.RUnlock()
	return r.ProcessWithMemory(ctx, input, overwrite, keepJapanese, progress, NewTranslationMemory())
}

func (r *Runner) ProcessWithMemory(ctx context.Context, input string, overwrite, keepJapanese bool, progress ProgressFunc, memory *TranslationMemory) (Result, error) {
	return r.ProcessWithOptions(ctx, input, overwrite, keepJapanese, ProcessOptions{}, progress, memory)
}

func (r *Runner) ProcessWithOptions(ctx context.Context, input string, overwrite, keepJapanese bool, options ProcessOptions, progress ProgressFunc, memory *TranslationMemory) (Result, error) {
	r.mu.RLock()
	worker := &Runner{cfg: r.cfg, log: r.log, client: r.client, recognitionVocabulary: r.recognitionVocabulary, translationGlossary: r.translationGlossary}
	r.mu.RUnlock()
	if options.ASRMode != "" {
		worker.cfg.Whisper.Mode = options.ASRMode
	}
	if options.ASRProfile != "" {
		worker.cfg.Whisper.Profile = options.ASRProfile
	}
	if options.DebugMode {
		worker.cfg.Whisper.DebugMode = true
	}
	if options.WriteASS != nil {
		worker.cfg.Output.WriteASS = *options.WriteASS
	}
	worker.applyCatalogs(options.Title, options.ReleaseTitle)
	worker.activeTitle = options.Title
	worker.activeReleaseTitle = options.ReleaseTitle
	worker.activeReleaseStory = options.ReleaseStory
	worker.activeReleaseContext = options.ReleaseContext
	worker.overwriteIfModelNewer = options.OverwriteIfModelNewer
	worker.overwriteUnverifiedProvenance = options.OverwriteUnverifiedProvenance
	return worker.process(ctx, input, overwrite, keepJapanese, progress, memory)
}

func releaseContextDiagnostics(seed ReleaseContextDiagnostics, title, story string) *ReleaseContextDiagnostics {
	seed.ReleaseExternalID = strings.TrimSpace(seed.ReleaseExternalID)
	seed.TitlePresent = strings.TrimSpace(title) != ""
	seed.StoryPresent = strings.TrimSpace(story) != ""
	seed.UsedForTranslation = false
	if seed.ReleaseExternalID == "" && seed.JAVBeaconReleaseID == nil && !seed.TitlePresent && !seed.StoryPresent &&
		seed.TitleSource == "" && seed.StorySource == "" && seed.LookupMethod == "" && !seed.LookupMatched {
		return nil
	}
	return &seed
}

func (r *Runner) logReleaseContext(result Result) {
	if result.ReleaseContext == nil {
		return
	}
	context := result.ReleaseContext
	r.log.Info("release context diagnostics",
		"release_external_id", context.ReleaseExternalID,
		"javbeacon_release_id_present", context.JAVBeaconReleaseID != nil,
		"title_present", context.TitlePresent,
		"story_present", context.StoryPresent,
		"title_source", context.TitleSource,
		"story_source", context.StorySource,
		"lookup_method", context.LookupMethod,
		"lookup_matched", context.LookupMatched,
		"used_for_translation", context.UsedForTranslation,
	)
}

// applyCatalogs resolves the translation glossary (recognition vocabulary is
// resolved separately, from catalogID alone, in process()). catalogID is the
// release's own catalog/DVD code; releaseTitle is tried as a secondary
// title_or_series_overrides key only when catalogID doesn't match one
// (catalog.TranslationGlossary.ResolveOverrideKey), per TODO Part 20.
func (r *Runner) applyCatalogs(catalogID, releaseTitle string) {
	if r.translationGlossary != nil {
		key := catalogID
		if override := r.translationGlossary.ResolveOverrideKey(catalogID, releaseTitle); override != "" {
			key = override
		}
		resolved, _ := r.translationGlossary.Resolve(r.cfg.Whisper.Profile, key)
		custom := r.cfg.Translation.StructuredGlossary
		if custom != nil {
			resolved.Style = append(resolved.Style, custom.Style...)
			for source, target := range custom.Terms {
				resolved.Terms[source] = target
			}
		}
		r.cfg.Translation.StructuredGlossary = resolved
	}
}

func (r *Runner) process(ctx context.Context, input string, overwrite, keepJapanese bool, progress ProgressFunc, memory *TranslationMemory) (Result, error) {
	result := Result{Input: input, Profile: r.cfg.Whisper.Profile, ASRMode: r.cfg.Whisper.Mode, PipelineVersion: "qwen-first-v2.5", Models: map[string]string{
		"asr_primary":      modelIdentity(r.cfg.Whisper.QwenModel, r.cfg.Whisper.QwenRevision),
		"asr_retry_engine": modelIdentity(r.cfg.Whisper.QwenModel, r.cfg.Whisper.QwenRevision),
		"aligner":          modelIdentity(r.cfg.Whisper.AlignerModel, r.cfg.Whisper.AlignerRevision),
		"asr_secondary":    r.cfg.Whisper.Model,
		"asr_experimental": r.cfg.Whisper.ReazonModel,
		"asr_cohere":       r.cohereIdentity(),
		"translator":       r.cfg.Translation.Model,
	}}
	result.Models["asr_primary"] = r.primaryASRIdentity()
	result.ReleaseContext = releaseContextDiagnostics(r.activeReleaseContext, r.activeReleaseTitle, r.activeReleaseStory)
	if r.recognitionVocabulary != nil {
		_, result.RecognitionVocabularyScopes = r.recognitionVocabulary.Terms(r.cfg.Whisper.Profile, r.activeTitle, 0)
		result.RecognitionVocabularyVersion = catalog.RecognitionVersion
	}
	if r.translationGlossary != nil {
		key := r.activeTitle
		if override := r.translationGlossary.ResolveOverrideKey(r.activeTitle, r.activeReleaseTitle); override != "" {
			key = override
		}
		_, result.TranslationGlossaryScopes = r.translationGlossary.Resolve(r.cfg.Whisper.Profile, key)
		result.TranslationGlossaryVersion = catalog.GlossaryVersion
	}
	base := strings.TrimSuffix(input, filepath.Ext(input))
	englishPath := base + r.cfg.Output.EnglishSuffix
	japanesePath := base + r.cfg.Output.JapaneseSuffix
	englishASSPath := base + r.cfg.Output.EnglishASS
	japaneseASSPath := base + r.cfg.Output.JapaneseASS
	projectPath := base + r.cfg.Output.ProjectJSON
	if !overwrite && !r.cfg.Output.Overwrite {
		if _, err := os.Stat(englishPath); err == nil {
			if replace, reason := r.existingModelReplacement(englishPath, projectPath); r.overwriteIfModelNewer && replace {
				r.log.Info("replacing existing subtitles", "file", englishPath, "reason", reason, "model", r.translationBackend())
			} else {
				result.EnglishSRT = existingArtifact(englishPath)
				result.EnglishASS = existingArtifact(englishASSPath)
				result.JapaneseSRT = existingArtifact(japanesePath)
				result.JapaneseASS = existingArtifact(japaneseASSPath)
				result.ProjectJSON = existingArtifact(projectPath)
				result.loadExistingProvenance(projectPath, englishPath, japanesePath)
				result.Skipped = true
				result.SkipReason = "English subtitles already exist; enable Replace existing subtitles to rerun recognition or change accuracy"
				if r.overwriteIfModelNewer {
					result.SkipReason = "English subtitles already exist; no verified older translation model found (use Replace existing subtitles to force a rerun)"
				}
				r.alignArtifactTimes(input, &result)
				return result, nil
			}
		}
	}

	if err := checkOutputDirectory(input); err != nil {
		return result, err
	}
	tmpDir, err := os.MkdirTemp("", "javbeaconsubs-*")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tmpDir)
	wav := filepath.Join(tmpDir, "audio.wav")
	progress("audio", 5, "Extracting and normalizing speech audio")
	recovered, err := extractAudio(ctx, input, wav, run)
	if err != nil {
		return result, fmt.Errorf("extract audio: %w", err)
	}
	result.AudioRecoveryUsed = recovered
	if recovered {
		result.Warnings = append(result.Warnings, "The source audio contained damaged packets; FFmpeg recovered the usable audio before recognition.")
		r.log.Warn("recovered damaged source audio", "input", input)
		progress("audio", 8, "Recovered damaged audio; continuing with recognition")
	}

	progress("transcription", 15, "Transcribing Japanese speech")
	useGPU, err := r.prepareGPU(ctx)
	if err != nil {
		return result, err
	}
	transcriptPrefix := filepath.Join(tmpDir, "transcript")
	segments, err := r.transcribe(ctx, wav, transcriptPrefix, false, useGPU, func(pct int) {
		progress("transcription", 15+pct*55/100, fmt.Sprintf("Transcribing Japanese speech — %d%%", pct))
	})
	if err != nil {
		return result, err
	}
	segments = subtitle.Clean(segments)
	if len(segments) == 0 {
		return result, errors.New("no speech segments were recognized")
	}
	if raw, readErr := os.ReadFile(transcriptPrefix + ".qwen.json"); readErr == nil {
		var metadata struct {
			PipelineVersion string            `json:"pipeline_version"`
			ModelVersions   map[string]string `json:"model_versions"`
			Metrics         map[string]any    `json:"metrics"`
		}
		if json.Unmarshal(raw, &metadata) == nil {
			if metadata.PipelineVersion != "" {
				result.PipelineVersion = metadata.PipelineVersion
			}
			for role, identity := range metadata.ModelVersions {
				result.Models[role] = identity
			}
			result.DiagnosticSummary = metadata.Metrics
		}
	}
	japaneseOutput, err := r.normalizeSubtitles("Japanese", input, segments)
	if err != nil {
		return result, err
	}
	if anomalies := subtitle.DetectDensityAnomalies(japaneseOutput, r.cfg.Output.ExtremeCPS); len(anomalies) > 0 {
		result.CanonicalDensityAnomalyRows = len(anomalies)
		result.CanonicalDensityAnomalies = anomalies
	}
	transcriptionBackend := r.transcriptionBackend(result)

	if keepJapanese {
		progress("subtitle", 72, "Writing Japanese transcript")
		if err := r.writeSRT(&result, japanesePath, "ja", transcriptionBackend, "", japaneseOutput); err != nil {
			return result, err
		}
		result.JapaneseSRT = japanesePath
		if r.cfg.Output.WriteASS {
			if err := atomicWrite(japaneseASSPath, subtitle.RenderASS(japaneseOutput, r.cfg.Output.MaxLineChars, r.cfg.Output.MaxLines, filepath.Base(input)+" Japanese")); err != nil {
				return result, err
			}
			result.JapaneseASS = japaneseASSPath
		}
	}

	english := segments
	switch r.cfg.Translation.Mode {
	case "direct":
		progress("translation", 74, "Running legacy local speech translation")
		english, err = r.transcribeWhisper(ctx, wav, filepath.Join(tmpDir, "translation-direct"), true, useGPU, func(pct int) {
			progress("translation", 74+pct*18/100, fmt.Sprintf("Local translation — %d%%", pct))
		})
		if err != nil {
			return result, err
		}
	case "contextual":
		progress("translation", 74, "Translating with surrounding dialogue context")
		var usage tokenUsage
		english, usage, err = r.translate(ctx, segments, progress, memory)
		if err != nil {
			return result, err
		}
		result.TranslationInputTokens = usage.PromptTokens
		result.TranslationOutputTokens = usage.CompletionTokens
		result.TranslationTotalTokens = usage.TotalTokens
		result.TranslationBatches = usage.Batches
		result.TranslationRows = usage.TranslatedRows
		result.TranslationContextRows = usage.ContextRows
		result.TranslationReusedRows = usage.ReusedRows
		result.TranslationRowsWithJapaneseScript = usage.RowsWithJapaneseScript
		result.TranslationRowsRetranslatedForValidation = usage.RowsWithJapaneseScript
		result.TranslationRetranslationSuccess = usage.RowsRepaired
		result.TranslationRowsUntranslated = usage.RowsUntranslated
		result.TranslationProperNameVariantsDetected = len(usage.ProperNameVariants)
		result.TranslationProperNameVariants = usage.ProperNameVariants
		result.TranslationReleaseTitleContextUsed = usage.ReleaseContextUsed && strings.TrimSpace(r.activeReleaseTitle) != ""
		result.TranslationReleaseStoryContextUsed = usage.ReleaseContextUsed && strings.TrimSpace(r.activeReleaseStory) != ""
		if result.ReleaseContext != nil {
			result.ReleaseContext.UsedForTranslation = usage.ReleaseContextUsed
		}
		durationSeconds, _ := result.DiagnosticSummary["source_duration_seconds"].(float64)
		if durationSeconds > 0 {
			result.TranslationTokensPerMinute = float64(usage.TotalTokens) / (durationSeconds / 60)
		}
		result.TranslationCostEstimateUSD = float64(usage.PromptTokens)*r.cfg.Translation.InputCostPerMillion/1_000_000 + float64(usage.CompletionTokens)*r.cfg.Translation.OutputCostPerMillion/1_000_000
		if durationSeconds > 0 && result.TranslationCostEstimateUSD > 0 {
			result.TranslationCostPerSourceHour = result.TranslationCostEstimateUSD / (durationSeconds / 3600)
		}
	case "none":
		result.JapaneseSRT = japanesePath
		if !keepJapanese {
			if err := r.writeSRT(&result, japanesePath, "ja", transcriptionBackend, "", japaneseOutput); err != nil {
				return result, err
			}
			if r.cfg.Output.WriteASS {
				if err := atomicWrite(japaneseASSPath, subtitle.RenderASS(japaneseOutput, r.cfg.Output.MaxLineChars, r.cfg.Output.MaxLines, filepath.Base(input)+" Japanese")); err != nil {
					return result, err
				}
			}
		}
		if r.cfg.Output.WriteASS {
			result.JapaneseASS = japaneseASSPath
		}
		project := map[string]any{
			"generator_version": buildinfo.Version, "pipeline_version": result.PipelineVersion, "input": input, "language": "ja", "japanese": japaneseOutput, "profile": r.cfg.Whisper.Profile, "asr_mode": r.cfg.Whisper.Mode,
			"models":                 result.Models,
			"subtitle_provenance":    result.SubtitleProvenance,
			"diagnostic_summary":     result.DiagnosticSummary,
			"recognition_vocabulary": map[string]any{"format": catalog.RecognitionFormat, "version": result.RecognitionVocabularyVersion, "active_scopes": result.RecognitionVocabularyScopes},
			"translation_glossary":   map[string]any{"format": catalog.GlossaryFormat, "version": result.TranslationGlossaryVersion, "active_scopes": result.TranslationGlossaryScopes},
		}
		if result.ReleaseContext != nil {
			project["release_context"] = result.ReleaseContext
		}
		if r.cfg.Whisper.DebugMode {
			if raw, readErr := os.ReadFile(transcriptPrefix + ".qwen.json"); readErr == nil {
				var diagnostics any
				if json.Unmarshal(raw, &diagnostics) == nil {
					project["diagnostics"] = diagnostics
				}
			}
		}
		projectJSON, marshalErr := json.MarshalIndent(project, "", "  ")
		if marshalErr != nil {
			return result, marshalErr
		}
		if err := atomicWrite(projectPath, string(projectJSON)+"\n"); err != nil {
			return result, err
		}
		result.ProjectJSON = projectPath
		result.Segments = len(japaneseOutput)
		r.logReleaseContext(result)
		r.alignArtifactTimes(input, &result)
		return result, nil
	}

	progress("subtitle", 95, "Writing English subtitles")
	englishOutput, err := r.normalizeSubtitles("English", input, subtitle.Clean(english))
	if err != nil {
		return result, err
	}
	if err := r.writeSRT(&result, englishPath, "en", transcriptionBackend, r.translationBackend(), englishOutput); err != nil {
		return result, err
	}
	if r.cfg.Output.WriteASS {
		if err := atomicWrite(englishASSPath, subtitle.RenderASS(englishOutput, r.cfg.Output.MaxLineChars, r.cfg.Output.MaxLines, filepath.Base(input)+" English")); err != nil {
			return result, err
		}
	}
	project := map[string]any{
		"generator_version": buildinfo.Version, "pipeline_version": result.PipelineVersion, "input": input, "language": "ja", "profile": r.cfg.Whisper.Profile, "asr_mode": r.cfg.Whisper.Mode,
		"japanese": japaneseOutput, "english": englishOutput,
		"models":                 result.Models,
		"subtitle_provenance":    result.SubtitleProvenance,
		"diagnostic_summary":     result.DiagnosticSummary,
		"recognition_vocabulary": map[string]any{"format": catalog.RecognitionFormat, "version": result.RecognitionVocabularyVersion, "active_scopes": result.RecognitionVocabularyScopes},
		"translation_glossary":   map[string]any{"format": catalog.GlossaryFormat, "version": result.TranslationGlossaryVersion, "active_scopes": result.TranslationGlossaryScopes},
		"translation_usage": map[string]any{
			"input_tokens": result.TranslationInputTokens, "output_tokens": result.TranslationOutputTokens, "total_tokens": result.TranslationTotalTokens,
			"batches": result.TranslationBatches, "rows": result.TranslationRows, "context_rows": result.TranslationContextRows, "reused_rows": result.TranslationReusedRows,
			"tokens_per_source_minute": result.TranslationTokensPerMinute, "cost_estimate_usd": result.TranslationCostEstimateUSD, "cost_per_source_hour_usd": result.TranslationCostPerSourceHour,
			"release_title_context_used": result.TranslationReleaseTitleContextUsed, "release_story_context_used": result.TranslationReleaseStoryContextUsed,
			"rows_with_japanese_script": result.TranslationRowsWithJapaneseScript, "rows_retranslated_for_validation": result.TranslationRowsRetranslatedForValidation,
			"retranslation_success": result.TranslationRetranslationSuccess, "proper_name_variants_detected": result.TranslationProperNameVariantsDetected,
			"rows_untranslated": result.TranslationRowsUntranslated,
		},
	}
	if result.ReleaseContext != nil {
		project["release_context"] = result.ReleaseContext
	}
	if r.cfg.Whisper.DebugMode {
		if raw, readErr := os.ReadFile(transcriptPrefix + ".qwen.json"); readErr == nil {
			var diagnostics any
			if json.Unmarshal(raw, &diagnostics) == nil {
				project["diagnostics"] = diagnostics
			}
		}
	}
	projectJSON, err := json.MarshalIndent(project, "", "  ")
	if err != nil {
		return result, err
	}
	if err := atomicWrite(projectPath, string(projectJSON)+"\n"); err != nil {
		return result, err
	}
	result.EnglishSRT = englishPath
	if r.cfg.Output.WriteASS {
		result.EnglishASS = englishASSPath
	}
	result.ProjectJSON = projectPath
	result.Segments = len(englishOutput)
	r.logReleaseContext(result)
	r.alignArtifactTimes(input, &result)
	progress("complete", 100, "Subtitle generation complete")
	return result, nil
}

func existingArtifact(path string) string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

// alignArtifactTimes sets the modification time of every non-empty
// subtitle/provenance/diagnostic sidecar path recorded on result to match
// the source video's modification time. Folders sorted by date then keep
// each video and its generated files grouped together. Runs for freshly
// generated files as well as files that already existed and were only
// discovered (the "skip — already exists" path), so a rescan realigns
// older files too. Best-effort: stat/chtimes failures are logged, never
// fatal to the job.
func (r *Runner) alignArtifactTimes(input string, result *Result) {
	info, err := os.Stat(input)
	if err != nil {
		return
	}
	modTime := info.ModTime()
	for _, path := range []string{result.EnglishSRT, result.JapaneseSRT, result.EnglishASS, result.JapaneseASS, result.ProjectJSON, result.EnglishSRTProvenance, result.JapaneseSRTProvenance} {
		if path == "" {
			continue
		}
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			r.log.Warn("align subtitle file time with video", "file", path, "error", err)
		}
	}
}

func (r *Runner) normalizeSubtitles(track, input string, segments []subtitle.Segment) ([]subtitle.Segment, error) {
	options := subtitle.NormalizeOptions{
		Enabled: r.cfg.Output.NormalizeSubtitles, TargetCharsPerLine: r.cfg.Output.TargetLineChars,
		MaxCharsPerLine: r.cfg.Output.MaxLineChars, MaxLines: r.cfg.Output.MaxLines,
		TargetCharsPerCue: r.cfg.Output.TargetCueChars, MaxCueDurationMS: r.cfg.Output.MaxCueDurationMS,
		MinCueDurationMS: r.cfg.Output.MinCueDurationMS, TargetCPS: r.cfg.Output.TargetCPS,
	}
	normalized, changes, err := subtitle.NormalizeSubtitles(segments, options)
	if err != nil {
		return nil, fmt.Errorf("normalize %s subtitles for %s: %w", track, input, err)
	}
	if r.cfg.Whisper.DebugMode {
		for _, change := range changes {
			r.log.Debug("subtitle normalizer", "track", track, "source_index", change.SourceIndex,
				"duration_ms", change.DurationMS, "characters", change.Characters,
				"output_cues", change.OutputCues, "skipped", change.Skipped, "method", change.Method,
				"punctuation_repaired", change.PunctuationRepaired)
		}
		summary := summarizeNormalization(normalized, changes, options)
		r.log.Debug("subtitle normalizer summary", "track", track,
			"cues", len(normalized),
			"lines_over_target", summary.linesOverTarget,
			"lines_over_hard_target", summary.linesOverHardTarget,
			"max_line_chars", summary.maxLineChars,
			"alignment_anchor_splits", summary.alignmentAnchorSplits,
			"proportional_fallback_splits", summary.proportionalFallbackSplits,
			"skipped_splits", summary.skippedSplits,
			"punctuation_repairs", summary.punctuationRepairs,
		)
	}
	return normalized, nil
}

// normalizationSummary holds diagnostic-only aggregate counters over one
// track's normalization pass. These never influence splitting or wrapping
// behavior; they exist purely to make regressions (an unusually high
// over-target line count, an unexpected surge in proportional-fallback
// splits) visible in debug logs without re-deriving them by hand.
type normalizationSummary struct {
	linesOverTarget            int
	linesOverHardTarget        int
	maxLineChars               int
	alignmentAnchorSplits      int
	proportionalFallbackSplits int
	skippedSplits              int
	punctuationRepairs         int
}

func summarizeNormalization(segments []subtitle.Segment, changes []subtitle.NormalizationChange, options subtitle.NormalizeOptions) normalizationSummary {
	var summary normalizationSummary
	for _, segment := range segments {
		for _, line := range strings.Split(segment.Text, "\n") {
			chars := 0
			for _, r := range line {
				if !unicode.IsSpace(r) {
					chars++
				}
			}
			if chars > summary.maxLineChars {
				summary.maxLineChars = chars
			}
			if chars > options.TargetCharsPerLine {
				summary.linesOverTarget++
			}
			if chars > options.MaxCharsPerLine {
				summary.linesOverHardTarget++
			}
		}
	}
	for _, change := range changes {
		switch change.Method {
		case "alignment_anchors":
			summary.alignmentAnchorSplits++
		case "proportional_fallback":
			summary.proportionalFallbackSplits++
		}
		if change.Skipped != "" {
			summary.skippedSplits++
		}
		if change.PunctuationRepaired {
			summary.punctuationRepairs++
		}
	}
	return summary
}

func (r *Runner) writeSRT(result *Result, path, language, transcriptionBackend, translationBackend string, segments []subtitle.Segment) error {
	content := []byte(subtitle.RenderSRT(segments, r.cfg.Output.MaxLineChars, r.cfg.Output.MaxLines))
	if err := atomicWrite(path, string(content)); err != nil {
		return err
	}
	metadata := subtitle.NewProvenance(
		buildinfo.Version, language, transcriptionBackend, translationBackend, path, content,
	)
	artifact := ProvenanceArtifact{SubtitlePath: path, Status: subtitle.ProvenanceValid, Metadata: metadata}
	if r.cfg.Output.WriteProvenance {
		if err := subtitle.WriteProvenanceSidecar(path, metadata); err != nil {
			message := fmt.Sprintf("write subtitle provenance for %s: %v", filepath.Base(path), err)
			result.Warnings = append(result.Warnings, message)
			r.log.Warn("subtitle provenance sidecar failed", "file", path, "error", err)
		} else {
			artifact.SidecarPath = subtitle.SidecarPath(path)
			if language == "en" {
				result.EnglishSRTProvenance = artifact.SidecarPath
			} else if language == "ja" {
				result.JapaneseSRTProvenance = artifact.SidecarPath
			}
			r.log.Debug("subtitle provenance", "file", path, "sha256", metadata.SubtitleSHA256, "sidecar", artifact.SidecarPath)
		}
	}
	result.SubtitleProvenance = append(result.SubtitleProvenance, artifact)
	return nil
}

func (result *Result) loadExistingProvenance(projectPath string, paths ...string) {
	projectRecords := make(map[string]ProvenanceArtifact)
	if data, err := os.ReadFile(projectPath); err == nil {
		var project struct {
			SubtitleProvenance []ProvenanceArtifact `json:"subtitle_provenance"`
		}
		if json.Unmarshal(data, &project) == nil {
			for _, artifact := range project.SubtitleProvenance {
				projectRecords[filepath.Clean(artifact.SubtitlePath)] = artifact
			}
		}
	}
	for _, path := range paths {
		if existingArtifact(path) == "" {
			continue
		}
		if artifact, ok := projectRecords[filepath.Clean(path)]; ok {
			status, err := subtitle.VerifyProvenanceRecord(path, artifact.Metadata)
			if err == nil {
				artifact.Status = status
				if existingArtifact(subtitle.SidecarPath(path)) == "" {
					artifact.SidecarPath = ""
				}
				result.addExistingProvenance(path, artifact)
				continue
			}
		}
		status, metadata, err := subtitle.VerifyProvenance(path)
		if err != nil || metadata == nil {
			continue
		}
		sidecar := ""
		if existingArtifact(subtitle.SidecarPath(path)) != "" {
			sidecar = subtitle.SidecarPath(path)
		}
		result.addExistingProvenance(path, ProvenanceArtifact{
			SubtitlePath: path, SidecarPath: sidecar, Status: status, Metadata: *metadata,
		})
	}
}

func (result *Result) addExistingProvenance(path string, artifact ProvenanceArtifact) {
	result.SubtitleProvenance = append(result.SubtitleProvenance, artifact)
	if strings.HasSuffix(path, ".en.srt") {
		result.EnglishSRTProvenance = artifact.SidecarPath
	} else if strings.HasSuffix(path, ".ja.srt") {
		result.JapaneseSRTProvenance = artifact.SidecarPath
	}
}

func (r *Runner) transcriptionBackend(result Result) string {
	if value := result.Models["asr_primary"]; value != "" {
		return value
	}
	return r.cfg.Whisper.Backend
}

func (r *Runner) translationBackend() string {
	switch r.cfg.Translation.Mode {
	case "contextual":
		return r.cfg.Translation.Model
	case "direct":
		return "whisper.cpp:" + filepath.Base(r.cfg.Whisper.Model)
	default:
		return ""
	}
}

// Backends reports the transcription and translation backend identities
// that a new job started right now would write into a completed
// subtitle's provenance sidecar (transcription_backend/translation_backend
// in <video>.en.srt.json) - the same identity process() sets at the very
// start of every job (result.Models["asr_primary"]), before any runtime
// override the ASR pipeline itself may report from its own metadata once
// a job actually runs. It intentionally does not call transcriptionBackend
// (which reads a completed Result's possibly-overridden Models map) -
// there is no Result here, and this is meant to answer "what would a
// fresh job use," not "what did a specific past job end up using."
// Exposed for external tooling (the JAVBeacon Stash plugin) to check
// whether a scene's existing subtitles are stale relative to what
// JAVBeaconSubs is currently configured to produce.
func (r *Runner) Backends() (transcription, translation string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.primaryASRIdentity(), r.translationBackend()
}

// primaryASRIdentity names the recognizer a job actually uses, so provenance
// sidecars and the staleness check agree.
func (r *Runner) primaryASRIdentity() string {
	if r.cfg.Whisper.Backend == "cohere" {
		return r.cohereIdentity()
	}
	return modelIdentity(r.cfg.Whisper.QwenModel, r.cfg.Whisper.QwenRevision)
}

func (r *Runner) transcribe(ctx context.Context, wav, prefix string, translate, useGPU bool, report func(int)) ([]subtitle.Segment, error) {
	if r.cfg.Whisper.Backend == "qwen" && !translate {
		segments, err := r.transcribeQwen(ctx, wav, prefix, useGPU, report)
		if err == nil {
			return segments, nil
		}
		if !r.cfg.Whisper.FallbackWhisper {
			return nil, err
		}
		r.log.Warn("Qwen pipeline failed; using whole-file compatibility fallback", "error", err)
	}
	if r.cfg.Whisper.Backend == "cohere" && !translate {
		segments, err := r.transcribeCohere(ctx, wav, prefix, useGPU, report)
		if err == nil {
			return segments, nil
		}
		if !r.cfg.Whisper.FallbackWhisper {
			return nil, err
		}
		r.log.Warn("Cohere Transcribe failed; falling back to validated Whisper transcription", "error", err)
	}
	if r.cfg.Whisper.Backend == "reazon" && !translate {
		segments, err := r.transcribeReazon(ctx, wav, prefix, useGPU, report)
		if err == nil {
			return segments, nil
		}
		if !r.cfg.Whisper.FallbackWhisper {
			return nil, err
		}
		r.log.Warn("ReazonSpeech failed; falling back to validated Whisper transcription", "error", err)
	}
	return r.transcribeWhisper(ctx, wav, prefix, translate, useGPU, report)
}

func (r *Runner) transcribeQwen(ctx context.Context, wav, prefix string, useGPU bool, report func(int)) ([]subtitle.Segment, error) {
	c := r.cfg.Whisper
	output := prefix + ".qwen.json"
	device := "cpu"
	if useGPU {
		device = "cuda"
	}
	args := []string{
		c.QwenScript, "--input", wav, "--output", output, "--device", device,
		"--mode", c.Mode, "--profile", c.Profile, "--qwen-model", c.QwenModel,
		"--qwen-revision", c.QwenRevision,
		"--context", c.Prompt,
		"--aligner-model", c.AlignerModel, "--aligner-revision", c.AlignerRevision,
		"--whisper-binary", c.Binary, "--whisper-model", c.Model,
		"--whisper-device", c.WhisperDevice,
		"--whisper-cpu-timeout", strconv.Itoa(c.WhisperCPUTimeout),
		"--whisper-threads", strconv.Itoa(c.Threads),
		"--whisper-beam-size", strconv.Itoa(c.BeamSize),
		"--whisper-best-of", strconv.Itoa(c.BestOf),
		"--whisper-cuda-safe-minimum-mb", strconv.Itoa(c.WhisperCUDAMinMB),
		"--whisper-runtime-status", c.WhisperStatusPath,
		"--batch-size", strconv.Itoa(c.ASRBatchSize),
		"--vad-threshold", fmt.Sprintf("%.3f", c.VADEnergyFactor),
		"--vad-min-speech-ms", strconv.Itoa(c.MinSpeechMS),
		"--vad-merge-silence-ms", strconv.Itoa(c.MinSilenceMS),
		"--vad-pre-roll-ms", strconv.Itoa(c.VADPreRollMS),
		"--vad-post-roll-ms", strconv.Itoa(c.VADPostRollMS),
		"--max-segment-seconds", strconv.Itoa(c.MaxSegmentSec),
		"--disable-reazon",
	}
	if !c.GPUFallbackCPU {
		args = append(args, "--disable-whisper-cpu-fallback")
	}
	if r.cfg.RecognitionVocabularyPath != "" {
		args = append(args, "--recognition-vocabulary", r.cfg.RecognitionVocabularyPath)
	}
	if r.activeTitle != "" {
		args = append(args, "--title", r.activeTitle)
	}
	if !c.WhisperEnabled || !c.FallbackWhisper {
		args = append(args, "--disable-whisper")
	}
	if c.DebugMode {
		args = append(args, "--debug")
	}
	err := runWithProgress(ctx, report, c.QwenPython, args...)
	if err != nil && useGPU && c.GPUFallbackCPU {
		r.log.Warn("Qwen CUDA pipeline failed; retrying this file in CPU mode", "error", err)
		_ = os.Remove(output)
		for index := range args {
			if args[index] == "cuda" && index > 0 && args[index-1] == "--device" {
				args[index] = "cpu"
			}
		}
		report(0)
		err = runWithProgress(ctx, report, c.QwenPython, args...)
	}
	if err != nil {
		return nil, fmt.Errorf("Qwen Japanese ASR pipeline: %w", err)
	}
	r.logGPUStatus(ctx, "after Qwen Japanese ASR pipeline")
	data, err := os.ReadFile(output)
	if err != nil {
		return nil, fmt.Errorf("read Qwen pipeline JSON: %w", err)
	}
	var doc qwenDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("decode Qwen pipeline JSON: %w", err)
	}
	if doc.Language != "ja" {
		return nil, fmt.Errorf("Qwen pipeline returned unexpected language %q", doc.Language)
	}
	if doc.DurationMS <= 0 || doc.ProcessedMS < doc.DurationMS-1000 {
		return nil, fmt.Errorf("Qwen pipeline coverage incomplete: processed %dms of %dms", doc.ProcessedMS, doc.DurationMS)
	}
	segments := make([]subtitle.Segment, 0, len(doc.Segments))
	for _, item := range doc.Segments {
		segments = append(segments, subtitle.Segment{StartMS: item.StartMS, EndMS: item.EndMS, Text: item.Text, TimingAnchors: item.TimingAnchors})
	}
	segments = r.splitOversizedSegments(segments, int64(c.MaxSegmentSec)*1000, "Qwen")
	if err := validateSegments(segments, doc.DurationMS, int64(c.MaxSegmentSec)*1000); err != nil {
		return nil, fmt.Errorf("validate Qwen pipeline output: %w", err)
	}
	return segments, nil
}

type qwenDocument struct {
	DurationMS  int64  `json:"duration_ms"`
	ProcessedMS int64  `json:"processed_ms"`
	Language    string `json:"language"`
	Segments    []struct {
		StartMS       int64   `json:"start_ms"`
		EndMS         int64   `json:"end_ms"`
		Text          string  `json:"text"`
		TimingAnchors []int64 `json:"timing_anchors_ms,omitempty"`
	} `json:"segments"`
}

func (r *Runner) transcribeReazon(ctx context.Context, wav, prefix string, useGPU bool, report func(int)) ([]subtitle.Segment, error) {
	c := r.cfg.Whisper
	output := prefix + ".reazon.json"
	device := "cpu"
	if useGPU {
		device = "cuda"
	}
	args := reazonArgs(c, wav, output, device)
	err := runWithProgress(ctx, report, c.ReazonPython, args...)
	if err != nil && useGPU && c.GPUFallbackCPU {
		r.log.Warn("ReazonSpeech CUDA inference failed; retrying this file on CPU", "error", err)
		_ = os.Remove(output)
		args = reazonArgs(c, wav, output, "cpu")
		report(0)
		err = runWithProgress(ctx, report, c.ReazonPython, args...)
	}
	if err != nil {
		return nil, fmt.Errorf("ReazonSpeech inference: %w", err)
	}
	r.logGPUStatus(ctx, "after ReazonSpeech inference")
	data, err := os.ReadFile(output)
	if err != nil {
		return nil, fmt.Errorf("read ReazonSpeech JSON: %w", err)
	}
	var doc reazonDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("decode ReazonSpeech JSON: %w", err)
	}
	if doc.DurationMS <= 0 || doc.ProcessedMS < doc.DurationMS-1000 {
		return nil, fmt.Errorf("ReazonSpeech coverage incomplete: processed %dms of %dms", doc.ProcessedMS, doc.DurationMS)
	}
	segments := make([]subtitle.Segment, 0, len(doc.Segments))
	for _, item := range doc.Segments {
		segments = append(segments, subtitle.Segment{StartMS: item.StartMS, EndMS: item.EndMS, Text: item.Text})
	}
	segments = r.splitOversizedSegments(segments, int64(c.MaxSegmentSec)*1000, "ReazonSpeech")
	if err := validateSegments(segments, doc.DurationMS, int64(c.MaxSegmentSec)*1000); err != nil {
		return nil, fmt.Errorf("validate ReazonSpeech output: %w", err)
	}
	return segments, nil
}

func reazonArgs(c config.WhisperConfig, wav, output, device string) []string {
	return []string{c.ReazonScript, "--input", wav, "--output", output, "--model", c.ReazonModel, "--device", device, "--chunk-seconds", strconv.Itoa(c.ChunkSeconds), "--overlap-seconds", strconv.Itoa(c.OverlapSeconds), "--max-segment-seconds", strconv.Itoa(c.MaxSegmentSec)}
}

type reazonDocument struct {
	DurationMS  int64 `json:"duration_ms"`
	ProcessedMS int64 `json:"processed_ms"`
	Segments    []struct {
		StartMS int64  `json:"start_ms"`
		EndMS   int64  `json:"end_ms"`
		Text    string `json:"text"`
	} `json:"segments"`
}

func (r *Runner) transcribeWhisper(ctx context.Context, wav, prefix string, translate, useGPU bool, report func(int)) ([]subtitle.Segment, error) {
	c := r.cfg.Whisper
	args := []string{"-m", c.Model, "-f", wav, "-l", c.Language, "-ojf", "-of", prefix, "-t", strconv.Itoa(c.Threads), "-bs", strconv.Itoa(c.BeamSize), "-bo", strconv.Itoa(c.BeamSize), "-sow", "-ml", "42", "-sns", "-pp"}
	if c.Prompt != "" {
		args = append(args, "--prompt", c.Prompt)
	}
	if translate {
		args = append(args, "-tr")
	}
	if !useGPU {
		args = append(args, "-ng")
	}
	if c.VAD {
		args = append(args, "--vad", "-vm", c.VADModel, "-vt", fmt.Sprintf("%.2f", c.VADThreshold), "-vspd", strconv.Itoa(c.MinSpeechMS), "-vsd", strconv.Itoa(c.MinSilenceMS), "-vp", strconv.Itoa(c.SpeechPadMS))
	}
	if err := runWithProgress(ctx, report, c.Binary, args...); err != nil {
		originalErr := err
		if useGPU && c.GPUAutoReset && isCUDAFailure(err) {
			r.log.Warn("CUDA inference failed; attempting a guarded GPU reset", "error", err)
			if resetErr := r.resetGPU(ctx); resetErr == nil {
				r.log.Info("GPU reset succeeded; retrying whisper inference once")
				if retryErr := runWithProgress(ctx, report, c.Binary, args...); retryErr == nil {
					originalErr = nil
				} else {
					originalErr = retryErr
				}
			} else {
				r.log.Warn("GPU reset was unavailable; continuing with configured fallback", "error", resetErr)
			}
		}
		if originalErr != nil && useGPU && c.GPUFallbackCPU && isCUDAFailure(originalErr) {
			r.log.Warn("CUDA inference failed; retrying this file on CPU", "error", originalErr)
			report(0)
			cpuArgs := append(append([]string{}, args...), "-ng")
			if cpuErr := runWithProgress(ctx, report, c.Binary, cpuArgs...); cpuErr != nil {
				return nil, fmt.Errorf("whisper CUDA inference failed (%v); CPU fallback also failed: %w", originalErr, cpuErr)
			}
		} else if originalErr != nil {
			return nil, fmt.Errorf("whisper inference: %w", originalErr)
		}
	}
	r.logGPUStatus(ctx, "after inference")
	data, err := os.ReadFile(prefix + ".json")
	if err != nil {
		return nil, fmt.Errorf("read whisper JSON: %w", err)
	}
	var doc whisperDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("decode whisper JSON: %w", err)
	}
	out := make([]subtitle.Segment, 0, len(doc.Transcription))
	for _, item := range doc.Transcription {
		start, end := item.Offsets.From, item.Offsets.To
		if end == 0 {
			start, _ = parseClock(item.Timestamps.From)
			end, _ = parseClock(item.Timestamps.To)
		}
		out = append(out, subtitle.Segment{StartMS: start, EndMS: end, Text: item.Text})
	}
	out = r.splitOversizedSegments(out, whisperSegmentSafetyLimit(int64(c.MaxSegmentSec)*1000), "whisper fallback")
	if err := validateSegments(out, 0, whisperSegmentSafetyLimit(int64(c.MaxSegmentSec)*1000)); err != nil {
		return nil, fmt.Errorf("validate whisper output: %w", err)
	}
	return out, nil
}

// whisperSegmentSafetyLimit allows a small amount of timestamp drift from
// whisper.cpp's whole-file compatibility output. Token timestamps can extend
// a valid cue a few seconds beyond the ASR region target; downstream subtitle
// normalization still splits the cue for presentation. The bounded allowance
// remains far below the multi-minute collapsed-tail failures this validation
// is intended to reject.
func whisperSegmentSafetyLimit(configured int64) int64 {
	if configured <= 0 {
		return configured
	}
	allowance := configured / 3
	if allowance > 10_000 {
		allowance = 10_000
	}
	return configured + allowance
}

// splitOversizedSegments breaks any segment whose span exceeds maxSegmentMS
// into consecutive sub-segments that each fit within the limit, so a single
// collapsed ASR segment (usually a stretch of non-speech audio the
// transcription engine failed to break up on its own) no longer fails the
// whole job. Logs once per call when a split actually happens, naming the
// source ASR path for operational visibility.
func (r *Runner) splitOversizedSegments(segments []subtitle.Segment, maxSegmentMS int64, source string) []subtitle.Segment {
	if maxSegmentMS <= 0 {
		return segments
	}
	split := 0
	out := make([]subtitle.Segment, 0, len(segments))
	for _, segment := range segments {
		if segment.EndMS-segment.StartMS <= maxSegmentMS {
			out = append(out, segment)
			continue
		}
		split++
		out = append(out, splitOversizedSegment(segment, maxSegmentMS)...)
	}
	if split == 0 {
		return segments
	}
	r.log.Warn("collapsed ASR segment split into sub-cues instead of failing the job", "source", source, "segments_split", split, "original_count", len(segments), "resulting_count", len(out))
	return out
}

// splitOversizedSegment divides one oversized segment into consecutive
// sub-segments of at most maxSegmentMS each, distributing its text across
// them in proportion to word count and reassigning any TimingAnchors that
// fall within each sub-segment's range. This is a best-effort recovery for
// what is already a degenerate ASR result: text boundaries here are not
// real sentence breaks, only an even split across the available time.
// Downstream cue normalization re-paces the result using the project's
// usual chunking rules.
func splitOversizedSegment(segment subtitle.Segment, maxSegmentMS int64) []subtitle.Segment {
	total := segment.EndMS - segment.StartMS
	parts := int((total + maxSegmentMS - 1) / maxSegmentMS)
	if parts < 2 {
		return []subtitle.Segment{segment}
	}
	words := strings.Fields(segment.Text)
	out := make([]subtitle.Segment, 0, parts)
	start := segment.StartMS
	for i := 0; i < parts; i++ {
		end := start + maxSegmentMS
		if i == parts-1 || end > segment.EndMS {
			end = segment.EndMS
		}
		wordStart := i * len(words) / parts
		wordEnd := (i + 1) * len(words) / parts
		if i == parts-1 {
			wordEnd = len(words)
		}
		var anchors []int64
		for _, anchor := range segment.TimingAnchors {
			if anchor >= start && anchor < end {
				anchors = append(anchors, anchor)
			}
		}
		out = append(out, subtitle.Segment{
			StartMS:       start,
			EndMS:         end,
			Text:          strings.Join(words[wordStart:wordEnd], " "),
			TimingAnchors: anchors,
		})
		start = end
	}
	return out
}

func validateSegments(segments []subtitle.Segment, durationMS, maxSegmentMS int64) error {
	var previousStart int64 = -1
	for index, segment := range segments {
		if segment.StartMS < 0 || segment.EndMS <= segment.StartMS {
			return fmt.Errorf("segment %d has invalid timestamps %d-%dms", index+1, segment.StartMS, segment.EndMS)
		}
		if previousStart > segment.StartMS {
			return fmt.Errorf("segment %d starts before the previous segment", index+1)
		}
		if maxSegmentMS > 0 && segment.EndMS-segment.StartMS > maxSegmentMS {
			return fmt.Errorf("segment %d spans %dms, exceeding the %dms safety limit", index+1, segment.EndMS-segment.StartMS, maxSegmentMS)
		}
		if durationMS > 0 && segment.EndMS > durationMS+1000 {
			return fmt.Errorf("segment %d ends beyond the %dms recording", index+1, durationMS)
		}
		previousStart = segment.StartMS
	}
	return nil
}

type whisperDocument struct {
	Transcription []struct {
		Timestamps struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"timestamps"`
		Offsets struct {
			From int64 `json:"from"`
			To   int64 `json:"to"`
		} `json:"offsets"`
		Text string `json:"text"`
	} `json:"transcription"`
}

func parseClock(value string) (int64, error) {
	value = strings.ReplaceAll(value, ",", ".")
	var h, m int64
	var sec float64
	if _, err := fmt.Sscanf(value, "%d:%d:%f", &h, &m, &sec); err != nil {
		return 0, err
	}
	return h*3_600_000 + m*60_000 + int64(sec*1000), nil
}

func run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if len(message) > 2000 {
			message = message[len(message)-2000:]
		}
		return fmt.Errorf("%s: %w: %s", name, err, message)
	}
	return nil
}

var whisperProgress = regexp.MustCompile(`(?i)progress\s*=\s*([0-9]{1,3})%`)

func runWithProgress(ctx context.Context, report func(int), name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var captured bytes.Buffer
	scanner := bufio.NewScanner(stderr)
	scanner.Split(splitLinesAndCarriageReturns)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	last := -1
	for scanner.Scan() {
		line := scanner.Text()
		if captured.Len()+len(line)+1 > 8000 {
			content := captured.String()
			captured.Reset()
			if len(content) > 4000 {
				captured.WriteString(content[len(content)-4000:])
			}
		}
		captured.WriteString(line)
		captured.WriteByte('\n')
		match := whisperProgress.FindStringSubmatch(line)
		if len(match) == 2 {
			pct, _ := strconv.Atoi(match[1])
			if pct > 100 {
				pct = 100
			}
			if pct != last {
				last = pct
				report(pct)
			}
		}
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		message := strings.TrimSpace(captured.String())
		if len(message) > 2000 {
			message = message[len(message)-2000:]
		}
		return fmt.Errorf("%s: %w: %s", name, waitErr, message)
	}
	return scanner.Err()
}

func splitLinesAndCarriageReturns(data []byte, atEOF bool) (advance int, token []byte, err error) {
	for i, value := range data {
		if value == '\n' || value == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func atomicWrite(path, content string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".javbeaconsubs-*.tmp")
	if err != nil {
		return fmt.Errorf("create subtitle beside %s: %w", path, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = io.WriteString(f, content); err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = f.Chmod(0o664)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return nil
}

func modelIdentity(name, revision string) string {
	if revision == "" {
		return name
	}
	return name + "@" + revision
}
