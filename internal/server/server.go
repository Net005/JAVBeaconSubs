package server

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"javbeaconsubs/internal/auth"
	"javbeaconsubs/internal/config"
	"javbeaconsubs/internal/engine"
	"javbeaconsubs/internal/jobs"
	"javbeaconsubs/internal/models"
	profilecatalog "javbeaconsubs/internal/profile"
	"javbeaconsubs/internal/release"
)

//go:embed web/*
var assets embed.FS

const maxSettingsBodyBytes = 32 << 20

type Server struct {
	cfg      config.Config
	jobs     *jobs.Manager
	runner   *engine.Runner
	auth     *auth.Manager
	post     *jobs.PostProcessor
	settings SettingsStore
	log      *slog.Logger
	models   *models.Registry
}

type SettingsStore interface {
	SaveTranslation(config.TranslationConfig) error
	SavePostProcessing(config.PostProcessingConfig) error
	SaveProfiles(config.ProfilesConfig) error
	SaveCompute(config.ComputeConfig) error
	SaveJAVBeacon(config.JAVBeaconConfig) error
	SaveRecognitionVocabulary(profilecatalog.RecognitionVocabulary) error
	SaveTranslationGlossary(profilecatalog.TranslationGlossary) error
}

func New(cfg config.Config, manager *jobs.Manager, runner *engine.Runner, authManager *auth.Manager, post *jobs.PostProcessor, settings SettingsStore, log *slog.Logger) *Server {
	return &Server{cfg: cfg, jobs: manager, runner: runner, auth: authManager, post: post, settings: settings, log: log, models: models.New(cfg)}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	assetFS, err := fs.Sub(assets, "web/assets")
	if err != nil {
		panic(fmt.Sprintf("embedded web assets: %v", err))
	}
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(assetFS))))
	mux.HandleFunc("GET /", s.index)
	mux.HandleFunc("GET /api/v1/session", s.sessionStatus)
	mux.HandleFunc("POST /api/v1/session", s.login)
	mux.HandleFunc("POST /api/v1/session/setup", s.setupAccount)
	mux.HandleFunc("DELETE /api/v1/session", s.logout)
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("GET /api/v1/backends", s.backends)
	mux.HandleFunc("GET /api/v1/settings", s.getSettings)
	mux.HandleFunc("PUT /api/v1/settings", s.updateSettings)
	mux.HandleFunc("POST /api/v1/javbeacon/test", s.testJAVBeacon)
	mux.HandleFunc("GET /api/v1/profiles", s.getProfiles)
	mux.HandleFunc("PUT /api/v1/profiles", s.updateProfiles)
	mux.HandleFunc("GET /api/v1/profiles/catalogs", s.getCatalogs)
	mux.HandleFunc("PUT /api/v1/profiles/catalogs", s.updateCatalogs)
	mux.HandleFunc("GET /api/v1/models", s.listModels)
	mux.HandleFunc("POST /api/v1/models/{id}/check", s.checkModel)
	mux.HandleFunc("GET /api/v1/schedules", s.listSchedules)
	mux.HandleFunc("POST /api/v1/schedules", s.createSchedule)
	mux.HandleFunc("PUT /api/v1/schedules/{id}", s.updateSchedule)
	mux.HandleFunc("DELETE /api/v1/schedules/{id}", s.deleteSchedule)
	mux.HandleFunc("POST /api/v1/schedules/{id}/run", s.runSchedule)
	mux.HandleFunc("GET /api/v1/jobs", s.listJobs)
	mux.HandleFunc("GET /api/v1/covers/{id}", s.releaseCover)
	mux.HandleFunc("POST /api/v1/jobs", s.createJob)
	mux.HandleFunc("POST /api/v1/jobs/upload", s.uploadJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.getJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}/outputs/{index}/{language}", s.downloadOutput)
	mux.HandleFunc("POST /api/v1/jobs/export", s.exportJobs)
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", s.cancelJob)
	mux.HandleFunc("GET /api/v1/events", s.events)
	return s.middleware(mux)
}

type translationSettingsResponse struct {
	Mode                 string                     `json:"mode"`
	BaseURL              string                     `json:"base_url"`
	Model                string                     `json:"model"`
	BatchSize            int                        `json:"batch_size"`
	TimeoutSec           int                        `json:"timeout_seconds"`
	ContextGapMS         int64                      `json:"context_gap_ms"`
	TranslationMemory    bool                       `json:"translation_memory"`
	InputCostPerMillion  float64                    `json:"input_cost_per_million,omitempty"`
	OutputCostPerMillion float64                    `json:"output_cost_per_million,omitempty"`
	Glossary             string                     `json:"glossary"`
	StructuredGlossary   *config.StructuredGlossary `json:"structured_glossary,omitempty"`
	APIKeySet            bool                       `json:"api_key_set"`
}

type translationSettingsRequest struct {
	Mode                 string                     `json:"mode"`
	BaseURL              string                     `json:"base_url"`
	APIKey               string                     `json:"api_key"`
	ClearAPIKey          bool                       `json:"clear_api_key"`
	Model                string                     `json:"model"`
	BatchSize            int                        `json:"batch_size"`
	TimeoutSec           int                        `json:"timeout_seconds"`
	ContextGapMS         int64                      `json:"context_gap_ms"`
	TranslationMemory    bool                       `json:"translation_memory"`
	InputCostPerMillion  float64                    `json:"input_cost_per_million,omitempty"`
	OutputCostPerMillion float64                    `json:"output_cost_per_million,omitempty"`
	Glossary             string                     `json:"glossary"`
	StructuredGlossary   *config.StructuredGlossary `json:"structured_glossary"`
}

type postProcessingSettingsResponse struct {
	Mode           string `json:"mode"`
	ShellScript    string `json:"shell_script"`
	WebhookURL     string `json:"webhook_url"`
	TimeoutSec     int    `json:"timeout_seconds"`
	BearerTokenSet bool   `json:"bearer_token_set"`
}

type postProcessingSettingsRequest struct {
	Mode               string `json:"mode"`
	ShellScript        string `json:"shell_script"`
	WebhookURL         string `json:"webhook_url"`
	WebhookBearerToken string `json:"webhook_bearer_token"`
	ClearBearerToken   bool   `json:"clear_bearer_token"`
	TimeoutSec         int    `json:"timeout_seconds"`
}

type javBeaconSettingsResponse struct {
	BaseURL    string `json:"base_url"`
	TimeoutSec int    `json:"timeout_seconds"`
	APIKeySet  bool   `json:"api_key_set"`
}

type javBeaconSettingsRequest struct {
	BaseURL     string `json:"base_url"`
	APIKey      string `json:"api_key"`
	ClearAPIKey bool   `json:"clear_api_key"`
	TimeoutSec  int    `json:"timeout_seconds"`
}

type settingsRequest struct {
	Translation    translationSettingsRequest    `json:"translation"`
	PostProcessing postProcessingSettingsRequest `json:"post_processing"`
	Profiles       *config.ProfilesConfig        `json:"profiles,omitempty"`
	// JAVBeacon is a pointer so a caller that omits it (or an older client
	// unaware of this field) never wipes the saved JAVBeacon settings back
	// to zero values - the same "only touch it if present" precedent as
	// Profiles above.
	JAVBeacon *javBeaconSettingsRequest `json:"javbeacon,omitempty"`
	// Compute is optional for the same reason as JAVBeacon above.
	Compute *config.ComputeConfig `json:"compute,omitempty"`
}

func (s *Server) computeResponse() map[string]any {
	useGPU, backend, fallback := s.runner.Compute()
	asrCurrent, asrOptions := s.runner.ASRBackends()
	label, present := "NVIDIA CUDA", false
	if backend == "xpu" {
		label = "Intel Arc (XPU)"
		if entries, err := filepath.Glob("/dev/dri/renderD*"); err == nil && len(entries) > 0 {
			present = true
		}
	} else if _, err := exec.LookPath("nvidia-smi"); err == nil {
		present = true
	}
	return map[string]any{"use_gpu": useGPU, "backend": backend, "backend_label": label, "device_present": present, "fallback_cpu": fallback, "asr_backend": asrCurrent, "asr_options": asrOptions}
}

func settingsResponse(value config.TranslationConfig) translationSettingsResponse {
	return translationSettingsResponse{Mode: value.Mode, BaseURL: value.BaseURL, Model: value.Model, BatchSize: value.BatchSize, TimeoutSec: value.TimeoutSec, ContextGapMS: value.ContextGapMS, TranslationMemory: value.TranslationMemory, InputCostPerMillion: value.InputCostPerMillion, OutputCostPerMillion: value.OutputCostPerMillion, Glossary: value.Glossary, StructuredGlossary: value.StructuredGlossary, APIKeySet: value.APIKey != ""}
}

func javBeaconResponse(value config.JAVBeaconConfig) javBeaconSettingsResponse {
	return javBeaconSettingsResponse{BaseURL: value.BaseURL, TimeoutSec: value.TimeoutSec, APIKeySet: value.APIKey != ""}
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) {
	post := s.post.Config()
	writeJSON(w, 200, map[string]any{"translation": settingsResponse(s.runner.Translation()), "post_processing": postProcessingSettingsResponse{Mode: post.Mode, ShellScript: post.ShellScript, WebhookURL: post.WebhookURL, TimeoutSec: post.TimeoutSec, BearerTokenSet: post.WebhookBearerToken != ""}, "profiles": s.profileSettings(), "javbeacon": javBeaconResponse(s.javBeaconSettings()), "compute": s.computeResponse()})
}

func (s *Server) profileSettings() config.ProfilesConfig {
	if s.jobs != nil {
		return s.jobs.Profiles()
	}
	return s.cfg.Profiles
}

// javBeaconSettings returns the current JAVBeacon lookup client
// configuration, falling back to the static startup config when no
// jobs.Manager is wired up (mirrors profileSettings() above; some tests
// construct a Server with a nil manager).
func (s *Server) javBeaconSettings() config.JAVBeaconConfig {
	if s.jobs != nil {
		return s.jobs.JAVBeacon()
	}
	return s.cfg.JAVBeacon
}

func (s *Server) getProfiles(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.profileSettings())
}

func (s *Server) updateProfiles(w http.ResponseWriter, r *http.Request) {
	var value config.ProfilesConfig
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid profile settings: " + err.Error()})
		return
	}
	if err := config.NormalizeProfiles(&value); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := s.settings.SaveProfiles(value); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save profile settings"})
		return
	}
	s.jobs.UpdateProfiles(value)
	writeJSON(w, 200, value)
}

func (s *Server) getCatalogs(w http.ResponseWriter, _ *http.Request) {
	recognition, glossary := s.runner.Catalogs()
	writeJSON(w, 200, map[string]any{"recognition_vocabulary": recognition, "translation_glossary": glossary})
}

type catalogsRequest struct {
	RecognitionVocabulary profilecatalog.RecognitionVocabulary `json:"recognition_vocabulary"`
	TranslationGlossary   profilecatalog.TranslationGlossary   `json:"translation_glossary"`
}

func (s *Server) updateCatalogs(w http.ResponseWriter, r *http.Request) {
	var value catalogsRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSettingsBodyBytes))
	if err := decoder.Decode(&value); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid catalog data: " + err.Error()})
		return
	}
	if err := profilecatalog.ValidateRecognition(value.RecognitionVocabulary); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := profilecatalog.ValidateTranslationGlossary(value.TranslationGlossary); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := s.settings.SaveRecognitionVocabulary(value.RecognitionVocabulary); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save recognition vocabulary"})
		return
	}
	if err := s.settings.SaveTranslationGlossary(value.TranslationGlossary); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save translation glossary"})
		return
	}
	s.runner.UpdateCatalogs(&value.RecognitionVocabulary, &value.TranslationGlossary)
	s.getCatalogs(w, r)
}

func (s *Server) listModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"models": s.models.List()})
}

func (s *Server) checkModel(w http.ResponseWriter, r *http.Request) {
	value, err := s.models.Check(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, value)
}

func (s *Server) updateSettings(w http.ResponseWriter, r *http.Request) {
	var request settingsRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSettingsBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid settings: " + err.Error()})
		return
	}
	current := s.runner.Translation()
	t := request.Translation
	value := config.TranslationConfig{Mode: t.Mode, BaseURL: t.BaseURL, Model: t.Model, BatchSize: t.BatchSize, TimeoutSec: t.TimeoutSec, ContextGapMS: t.ContextGapMS, TranslationMemory: t.TranslationMemory, InputCostPerMillion: t.InputCostPerMillion, OutputCostPerMillion: t.OutputCostPerMillion, Glossary: t.Glossary, StructuredGlossary: t.StructuredGlossary, APIKey: current.APIKey}
	if t.ClearAPIKey {
		value.APIKey = ""
	} else if strings.TrimSpace(t.APIKey) != "" {
		value.APIKey = strings.TrimSpace(t.APIKey)
	}
	if err := config.NormalizeTranslation(&value); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	currentPost := s.post.Config()
	p := request.PostProcessing
	postValue := config.PostProcessingConfig{Mode: p.Mode, ShellScript: p.ShellScript, WebhookURL: p.WebhookURL, TimeoutSec: p.TimeoutSec, WebhookBearerToken: currentPost.WebhookBearerToken}
	if p.ClearBearerToken {
		postValue.WebhookBearerToken = ""
	} else if strings.TrimSpace(p.WebhookBearerToken) != "" {
		postValue.WebhookBearerToken = strings.TrimSpace(p.WebhookBearerToken)
	}
	if err := config.NormalizePostProcessing(&postValue); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if s.settings == nil {
		writeJSON(w, 500, map[string]string{"error": "settings storage is unavailable"})
		return
	}
	if err := s.settings.SaveTranslation(value); err != nil {
		s.log.Error("save translation settings", "error", err)
		writeJSON(w, 500, map[string]string{"error": "could not save settings"})
		return
	}
	if err := s.settings.SavePostProcessing(postValue); err != nil {
		s.log.Error("save post-processing settings", "error", err)
		writeJSON(w, 500, map[string]string{"error": "could not save post-processing settings"})
		return
	}
	profilesValue := s.profileSettings()
	if request.Profiles != nil {
		profilesValue = *request.Profiles
		if err := config.NormalizeProfiles(&profilesValue); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if err := s.settings.SaveProfiles(profilesValue); err != nil {
			s.log.Error("save profile settings", "error", err)
			writeJSON(w, 500, map[string]string{"error": "could not save profile settings"})
			return
		}
		if s.jobs != nil {
			s.jobs.UpdateProfiles(profilesValue)
		}
	}
	javBeaconValue := s.javBeaconSettings()
	if request.JAVBeacon != nil {
		jb := *request.JAVBeacon
		javBeaconValue = config.JAVBeaconConfig{BaseURL: jb.BaseURL, TimeoutSec: jb.TimeoutSec, APIKey: javBeaconValue.APIKey}
		if jb.ClearAPIKey {
			javBeaconValue.APIKey = ""
		} else if strings.TrimSpace(jb.APIKey) != "" {
			javBeaconValue.APIKey = strings.TrimSpace(jb.APIKey)
		}
		if err := config.NormalizeJAVBeacon(&javBeaconValue); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if err := s.settings.SaveJAVBeacon(javBeaconValue); err != nil {
			s.log.Error("save javbeacon settings", "error", err)
			writeJSON(w, 500, map[string]string{"error": "could not save javbeacon settings"})
			return
		}
		if s.jobs != nil {
			s.jobs.UpdateJAVBeacon(javBeaconValue)
		}
	}
	if request.Compute != nil {
		if err := s.settings.SaveCompute(*request.Compute); err != nil {
			s.log.Error("save compute settings", "error", err)
			writeJSON(w, 500, map[string]string{"error": "could not save compute settings"})
			return
		}
		s.runner.UpdateCompute(request.Compute.UseGPU, request.Compute.ASRBackend)
	}
	s.runner.UpdateTranslation(value)
	s.post.Update(postValue)
	writeJSON(w, 200, map[string]any{"translation": settingsResponse(value), "post_processing": postProcessingSettingsResponse{Mode: postValue.Mode, ShellScript: postValue.ShellScript, WebhookURL: postValue.WebhookURL, TimeoutSec: postValue.TimeoutSec, BearerTokenSet: postValue.WebhookBearerToken != ""}, "profiles": profilesValue, "javbeacon": javBeaconResponse(javBeaconValue), "compute": s.computeResponse()})
}

// javBeaconTestRequest is submitted from the JAVBeacon settings card to
// verify connectivity (and, optionally, look up one specific release)
// against the form's current, possibly-unsaved values - so an operator can
// test before saving. A blank BaseURL/APIKey/TimeoutSec falls back to the
// currently saved value, matching the "leave blank to keep saved key"
// convention used for the translation API key and webhook token above.
type javBeaconTestRequest struct {
	BaseURL    string `json:"base_url"`
	APIKey     string `json:"api_key"`
	TimeoutSec int    `json:"timeout_seconds"`
	ReleaseID  *int64 `json:"release_id,omitempty"`
	FilePath   string `json:"file_path,omitempty"`
	VideoID    string `json:"video_id,omitempty"`
	Filename   string `json:"filename,omitempty"`
}

type javBeaconTestResponse struct {
	Reachable    bool             `json:"reachable"`
	Error        string           `json:"error,omitempty"`
	Release      *release.Release `json:"release,omitempty"`
	LookupMethod string           `json:"lookup_method,omitempty"`
}

// testJAVBeacon builds a throwaway release.Client from the submitted (or
// saved-fallback) settings and either looks up one release by id or, when
// no release_id is given, performs a minimal connectivity check. It always
// answers 200 with a structured {reachable,error,release} body for any
// reachability outcome - a 400 is reserved for a genuinely malformed
// request (bad JSON, no base URL at all) - so the UI can render every
// result without a fetch()-level error branch.
func (s *Server) testJAVBeacon(w http.ResponseWriter, r *http.Request) {
	var request javBeaconTestRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request: " + err.Error()})
		return
	}
	current := s.javBeaconSettings()
	baseURL := strings.TrimSpace(request.BaseURL)
	if baseURL == "" {
		baseURL = current.BaseURL
	}
	apiKey := strings.TrimSpace(request.APIKey)
	if apiKey == "" {
		apiKey = current.APIKey
	}
	timeoutSec := request.TimeoutSec
	if timeoutSec < 1 {
		timeoutSec = current.TimeoutSec
	}
	if timeoutSec < 1 {
		timeoutSec = 10
	}
	if baseURL == "" {
		writeJSON(w, 400, map[string]string{"error": "base_url is required"})
		return
	}
	timeout := time.Duration(timeoutSec) * time.Second
	client := release.NewClient(baseURL, apiKey, timeout)
	if client == nil {
		// release.NewClient also treats a URL that trims down to nothing
		// (e.g. just "/") as unconfigured; guard against it explicitly so
		// a nil *Client is never dereferenced below.
		writeJSON(w, 400, map[string]string{"error": "base_url is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	selectors := 0
	if request.ReleaseID != nil {
		selectors++
	}
	if strings.TrimSpace(request.FilePath) != "" {
		selectors++
	}
	if strings.TrimSpace(request.VideoID) != "" {
		selectors++
	}
	if strings.TrimSpace(request.Filename) != "" {
		selectors++
	}
	if selectors > 1 {
		writeJSON(w, 400, map[string]string{"error": "enter only one of release_id, file_path, video_id, or filename"})
		return
	}

	if request.ReleaseID != nil {
		found, err := client.ByID(ctx, *request.ReleaseID)
		switch {
		case err == nil:
			writeJSON(w, 200, javBeaconTestResponse{Reachable: true, Release: &found, LookupMethod: "javbeacon_release_id"})
		case errors.Is(err, release.ErrNotFound):
			writeJSON(w, 200, javBeaconTestResponse{Reachable: true, Error: fmt.Sprintf("no release with id %d", *request.ReleaseID)})
		default:
			writeJSON(w, 200, javBeaconTestResponse{Reachable: false, Error: err.Error()})
		}
		return
	}
	var match *release.Match
	var lookupErr error
	switch {
	case strings.TrimSpace(request.FilePath) != "":
		match, lookupErr = release.DetectFile(ctx, client, request.FilePath)
	case strings.TrimSpace(request.VideoID) != "":
		match, lookupErr = release.MatchVideoID(ctx, client, request.VideoID, "video_id")
	case strings.TrimSpace(request.Filename) != "":
		match, lookupErr = release.DetectFilename(ctx, client, request.Filename)
	}
	if selectors == 1 {
		switch {
		case lookupErr != nil && errors.Is(lookupErr, release.ErrUnavailable):
			writeJSON(w, 200, javBeaconTestResponse{Reachable: false, Error: lookupErr.Error()})
		case lookupErr != nil:
			writeJSON(w, 200, javBeaconTestResponse{Reachable: true, Error: lookupErr.Error()})
		case match == nil:
			writeJSON(w, 200, javBeaconTestResponse{Reachable: true, Error: "no release matched the supplied value"})
		default:
			writeJSON(w, 200, javBeaconTestResponse{Reachable: true, Release: &match.Release, LookupMethod: match.Method})
		}
		return
	}
	// No specific release to look up: id 0 will not exist on a real
	// JAVBeacon instance, so a clean 404 (ErrNotFound) still proves the
	// base URL and API key round-trip successfully - any other failure
	// (network, timeout, auth, unexpected status) is reported as such.
	_, err := client.ByID(ctx, 0)
	switch {
	case err == nil || errors.Is(err, release.ErrNotFound):
		writeJSON(w, 200, javBeaconTestResponse{Reachable: true})
	default:
		writeJSON(w, 200, javBeaconTestResponse{Reachable: false, Error: err.Error()})
	}
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/api/v1/session") {
			if !s.validSession(r) && !s.validAPIToken(r) {
				writeJSON(w, 401, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

const sessionCookieName = "javbeaconsubs_session"

func (s *Server) validSession(r *http.Request) bool {
	if s.auth == nil {
		return false
	}
	cookie, err := r.Cookie(sessionCookieName)
	return err == nil && s.auth.Valid(cookie.Value)
}

func (s *Server) validAPIToken(r *http.Request) bool {
	if s.cfg.APIToken == "" {
		return false
	}
	provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if provided == "" {
		provided = r.Header.Get("X-API-Key")
	}
	if provided == "" {
		provided = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(s.cfg.APIToken)) == 1
}

func (s *Server) sessionStatus(w http.ResponseWriter, r *http.Request) {
	username, configured := s.auth.Status()
	writeJSON(w, 200, map[string]any{"authenticated": s.validSession(r), "configured": configured, "username": username})
}

type credentialsRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) setupAccount(w http.ResponseWriter, r *http.Request) {
	var input credentialsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&input); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid credentials"})
		return
	}
	if err := s.auth.Setup(input.Username, input.Password); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.issueSession(w, r, input)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var input credentialsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&input); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid credentials"})
		return
	}
	s.issueSession(w, r, input)
}

func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, input credentialsRequest) {
	token, err := s.auth.Authenticate(input.Username, input.Password)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": err.Error()})
		return
	}
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: token, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, MaxAge: 7 * 24 * 60 * 60})
	writeJSON(w, 200, map[string]any{"authenticated": true, "username": input.Username})
}

func (s *Server) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	writeJSON(w, 200, map[string]bool{"authenticated": false})
}
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := assets.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}
func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	status := s.runner.Check()
	status["storage"] = "sqlite"
	status["max_upload_gb"] = s.cfg.MaxUploadGB
	writeJSON(w, 200, status)
}

// backendsResponse is what a new job started right now would write into a
// completed subtitle's provenance sidecar
// (transcription_backend/translation_backend in <video>.en.srt.json).
// External tooling (the JAVBeacon Stash plugin) compares this, byte for
// byte, against what is already recorded in that sidecar to decide
// whether existing subtitles are stale relative to the currently
// configured backends.
type backendsResponse struct {
	TranscriptionBackend string `json:"transcription_backend"`
	TranslationBackend   string `json:"translation_backend"`
}

func (s *Server) backends(w http.ResponseWriter, _ *http.Request) {
	transcription, translation := s.runner.Backends()
	writeJSON(w, 200, backendsResponse{TranscriptionBackend: transcription, TranslationBackend: translation})
}
func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	list := s.jobs.ListPage
	if r.URL.Query().Get("view") == "summary" {
		list = s.jobs.ListSummaryPage
	}
	result, err := list(page, pageSize, r.URL.Query().Get("filter"), r.URL.Query().Get("status"))
	if err != nil {
		s.log.Error("list jobs", "error", err)
		writeJSON(w, 500, map[string]string{"error": "could not list jobs"})
		return
	}
	writeJSON(w, 200, result)
}
func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobs.Get(r.PathValue("id"))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "job not found"})
		return
	}
	writeJSON(w, 200, job)
}
func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var req jobs.Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	job, err := s.jobs.Queue(req)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Location", "/api/v1/jobs/"+job.ID)
	writeJSON(w, 202, job)
}

func (s *Server) listSchedules(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"schedules": s.jobs.ListSchedules()})
}

func (s *Server) createSchedule(w http.ResponseWriter, r *http.Request) {
	var input jobs.Schedule
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	created, err := s.jobs.CreateSchedule(input)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Location", "/api/v1/schedules/"+created.ID)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) updateSchedule(w http.ResponseWriter, r *http.Request) {
	var input jobs.Schedule
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	updated, err := s.jobs.UpdateSchedule(r.PathValue("id"), input)
	if err != nil {
		status := http.StatusBadRequest
		if err.Error() == "schedule not found" {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	if err := s.jobs.DeleteSchedule(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) runSchedule(w http.ResponseWriter, r *http.Request) {
	job, err := s.jobs.RunScheduleNow(r.PathValue("id"))
	if err != nil {
		status := http.StatusBadRequest
		if err.Error() == "schedule not found" {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Location", "/api/v1/jobs/"+job.ID)
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) uploadJob(w http.ResponseWriter, r *http.Request) {
	limit := s.cfg.MaxUploadGB << 30
	r.Body = http.MaxBytesReader(w, r.Body, limit+(1<<20))
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("upload exceeds the %d GB limit or is invalid: %v", s.cfg.MaxUploadGB, err)})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "a media file is required"})
		return
	}
	defer file.Close()
	extension := strings.ToLower(filepath.Ext(header.Filename))
	if !supportedUploadExtension(extension) {
		writeJSON(w, 400, map[string]string{"error": "unsupported media extension: " + extension})
		return
	}
	uploadDir := filepath.Join(s.cfg.UploadDir, "upload-"+randomSuffix())
	if err := os.MkdirAll(uploadDir, 0o750); err != nil {
		writeJSON(w, 500, map[string]string{"error": "create upload directory: " + err.Error()})
		return
	}
	removeOnError := true
	defer func() {
		if removeOnError {
			_ = os.RemoveAll(uploadDir)
		}
	}()
	name := safeFilename(header.Filename)
	destination := filepath.Join(uploadDir, name)
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "store upload: " + err.Error()})
		return
	}
	_, copyErr := io.Copy(out, file)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		if copyErr == nil {
			copyErr = closeErr
		}
		writeJSON(w, 500, map[string]string{"error": "store upload: " + copyErr.Error()})
		return
	}
	keepJapanese, err := optionalFormBool("keep_japanese", r.FormValue("keep_japanese"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeASS, err := optionalFormBool("write_ass", r.FormValue("write_ass"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	autoDetectRelease, err := optionalFormBool("auto_detect_release", r.FormValue("auto_detect_release"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	onlyNewReleases, err := optionalFormBool("only_new_releases", r.FormValue("only_new_releases"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	var javbeaconReleaseID *int64
	if raw := strings.TrimSpace(r.FormValue("javbeacon_release_id")); raw != "" {
		parsed, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil {
			writeJSON(w, 400, map[string]string{"error": "javbeacon_release_id must be an integer"})
			return
		}
		javbeaconReleaseID = &parsed
	}
	releaseWithinDays := 0
	if raw := strings.TrimSpace(r.FormValue("release_within_days")); raw != "" {
		releaseWithinDays, err = strconv.Atoi(raw)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "release_within_days must be an integer"})
			return
		}
	}
	job, err := s.jobs.Queue(jobs.Request{
		Inputs:                        []string{destination},
		Overwrite:                     r.FormValue("overwrite") == "true",
		OverwriteIfModelNewer:         r.FormValue("overwrite_if_model_newer") == "true",
		OverwriteUnverifiedProvenance: r.FormValue("overwrite_unverified_provenance") == "true",
		KeepJapanese:                  keepJapanese,
		WriteASS:                      writeASS,
		ASRMode:                       r.FormValue("asr_mode"),
		ASRProfile:                    firstNonEmpty(r.FormValue("profile"), r.FormValue("asr_profile")),
		DebugMode:                     r.FormValue("debug_mode") == "true",
		ExternalID:                    strings.TrimSpace(r.FormValue("external_id")),
		CallbackURL:                   strings.TrimSpace(r.FormValue("callback_url")),
		ReleaseExternalID:             strings.TrimSpace(r.FormValue("release_external_id")),
		JAVBeaconReleaseID:            javbeaconReleaseID,
		ReleaseTitle:                  strings.TrimSpace(r.FormValue("release_title")),
		ReleaseStory:                  r.FormValue("release_story"),
		AutoDetectRelease:             autoDetectRelease != nil && *autoDetectRelease,
		OnlyNewReleases:               onlyNewReleases != nil && *onlyNewReleases,
		OnlyWatchlist:                 r.FormValue("only_watchlist") == "true",
		ReleaseStartDate:              strings.TrimSpace(r.FormValue("release_start_date")),
		ReleaseWithinDays:             releaseWithinDays,
	})
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	removeOnError = false
	w.Header().Set("Location", "/api/v1/jobs/"+job.ID)
	writeJSON(w, 202, job)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func optionalFormBool(field, value string) (*bool, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return nil, fmt.Errorf("%s must be true or false", field)
	}
	return &parsed, nil
}

func (s *Server) downloadOutput(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobs.Get(r.PathValue("id"))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "job not found"})
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 || index >= len(job.Results) {
		writeJSON(w, 404, map[string]string{"error": "output not found"})
		return
	}
	var path string
	switch r.PathValue("language") {
	case "en":
		path = job.Results[index].EnglishSRT
	case "ja":
		path = job.Results[index].JapaneseSRT
	case "en-ass":
		path = job.Results[index].EnglishASS
	case "ja-ass":
		path = job.Results[index].JapaneseASS
	case "json":
		path = job.Results[index].ProjectJSON
	case "en-provenance":
		path = job.Results[index].EnglishSRTProvenance
	case "ja-provenance":
		path = job.Results[index].JapaneseSRTProvenance
	default:
		writeJSON(w, 404, map[string]string{"error": "language output not found"})
		return
	}
	if path == "" {
		writeJSON(w, 404, map[string]string{"error": "language output not found"})
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(path)}))
	http.ServeFile(w, r, path)
}

type bulkExportRequest struct {
	JobIDs  []string `json:"job_ids"`
	Content string   `json:"content"`
}

func (s *Server) exportJobs(w http.ResponseWriter, r *http.Request) {
	var request bulkExportRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid export request: " + err.Error()})
		return
	}
	if len(request.JobIDs) == 0 || len(request.JobIDs) > 500 {
		writeJSON(w, 400, map[string]string{"error": "select between 1 and 500 jobs"})
		return
	}
	if request.Content == "" {
		request.Content = "subtitles_diagnostics"
	}
	validContent := map[string]bool{"all": true, "japanese": true, "english": true, "diagnostics": true, "subtitles_diagnostics": true}
	if !validContent[request.Content] {
		writeJSON(w, 400, map[string]string{"error": "invalid export content selection"})
		return
	}
	selected := make([]*jobs.Job, 0, len(request.JobIDs))
	seen := map[string]bool{}
	for _, id := range request.JobIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		job, ok := s.jobs.Get(id)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "job not found: " + id})
			return
		}
		selected = append(selected, job)
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	root := "javbeaconsubs-export-" + stamp
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": root + ".zip"}))
	archive := zip.NewWriter(w)
	manifest := map[string]any{"format": "javbeaconsubs-diagnostic-export", "version": 1, "created_at": time.Now().UTC(), "content": request.Content, "jobs": []any{}, "warnings": []string{}}
	manifestJobs := make([]any, 0, len(selected))
	warnings := make([]string, 0)
	for _, job := range selected {
		name := exportName(job)
		artifacts := make([]string, 0)
		for _, result := range job.Results {
			paths := exportArtifactPaths(result, request.Content)
			for _, path := range paths {
				if path == "" {
					continue
				}
				info, err := os.Stat(path)
				if err != nil || !info.Mode().IsRegular() {
					warnings = append(warnings, fmt.Sprintf("job %s: missing artifact %s", job.ID, filepath.Base(path)))
					continue
				}
				entry := root + "/" + name + "/" + safeArchivePart(filepath.Base(path))
				writer, err := archive.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Deflate})
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("job %s: archive entry failed for %s", job.ID, filepath.Base(path)))
					continue
				}
				file, err := os.Open(path)
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("job %s: could not open %s", job.ID, filepath.Base(path)))
					continue
				}
				_, copyErr := io.Copy(writer, file)
				_ = file.Close()
				if copyErr != nil {
					warnings = append(warnings, fmt.Sprintf("job %s: incomplete artifact %s", job.ID, filepath.Base(path)))
					continue
				}
				artifacts = append(artifacts, filepath.Base(path))
			}
		}
		manifestJobs = append(manifestJobs, map[string]any{
			"job_id": job.ID, "job_name": job.ExternalID, "source_files": job.Files, "created_at": job.CreatedAt,
			"started_at": job.StartedAt, "completed_at": job.FinishedAt, "status": job.Status, "profile": job.ASRProfile,
			"profile_source": job.ProfileSource, "asr_mode": job.ASRMode, "asr_mode_source": job.ASRModeSource,
			"results": job.Results, "artifacts": artifacts,
		})
	}
	manifest["jobs"], manifest["warnings"] = manifestJobs, warnings
	if writer, err := archive.Create(root + "/manifest.json"); err == nil {
		encoder := json.NewEncoder(writer)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(manifest)
	}
	if err := archive.Close(); err != nil {
		s.log.Error("finish bulk export", "error", err)
	}
}

func exportArtifactPaths(result engine.Result, content string) []string {
	var paths []string
	if content == "all" || content == "japanese" || content == "subtitles_diagnostics" {
		paths = append(paths, result.JapaneseSRT, result.JapaneseSRTProvenance)
		if content == "all" {
			paths = append(paths, result.JapaneseASS)
		}
	}
	if content == "all" || content == "english" || content == "subtitles_diagnostics" {
		paths = append(paths, result.EnglishSRT, result.EnglishSRTProvenance)
		if content == "all" {
			paths = append(paths, result.EnglishASS)
		}
	}
	if content == "all" || content == "diagnostics" || content == "subtitles_diagnostics" {
		paths = append(paths, result.ProjectJSON)
	}
	return paths
}

func exportName(job *jobs.Job) string {
	name := strings.TrimSpace(job.ExternalID)
	if name == "" && len(job.Files) > 0 {
		name = strings.TrimSuffix(filepath.Base(job.Files[0]), filepath.Ext(job.Files[0]))
	}
	if name == "" {
		name = "job"
	}
	return safeArchivePart(name) + "__job-" + safeArchivePart(job.ID)
}

func safeArchivePart(value string) string {
	value = strings.TrimSpace(value)
	var output strings.Builder
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._-", r) {
			output.WriteRune(r)
		} else {
			output.WriteByte('_')
		}
	}
	clean := strings.Trim(output.String(), ".")
	if clean == "" {
		return "item"
	}
	return clean
}
func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	if !s.jobs.Cancel(r.PathValue("id")) {
		writeJSON(w, 404, map[string]string{"error": "job not found"})
		return
	}
	writeJSON(w, 202, map[string]string{"status": "cancelling"})
}
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch, unsubscribe := s.jobs.Subscribe()
	defer unsubscribe()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-ch:
			fmt.Fprintf(w, "event: job\ndata: %s\n\n", data)
			flusher.Flush()
		case <-heartbeat.C:
			fmt.Fprint(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func supportedUploadExtension(extension string) bool {
	switch extension {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".ts", ".m4v", ".mp3", ".wav", ".m4a", ".flac":
		return true
	default:
		return false
	}
}

func safeFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	base = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, base)
	if base == "" || base == "." {
		return "upload.bin"
	}
	return base
}

func randomSuffix() string {
	value := make([]byte, 8)
	_, _ = rand.Read(value)
	return hex.EncodeToString(value)
}
