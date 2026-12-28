package dashboard

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coma-toast/dragonfly/internal/contextnotes"
	"github.com/coma-toast/dragonfly/internal/db"
	"github.com/coma-toast/dragonfly/internal/engineclient"
	"github.com/coma-toast/dragonfly/internal/flags"
	"github.com/coma-toast/dragonfly/internal/handoff"
	"github.com/coma-toast/dragonfly/internal/ignorefiles"
	"github.com/coma-toast/dragonfly/internal/indexer"
	"github.com/coma-toast/dragonfly/internal/mcp"
	"github.com/coma-toast/dragonfly/internal/memory"
	"github.com/coma-toast/dragonfly/internal/ngramopt"
	"github.com/coma-toast/dragonfly/internal/realtime"
	"github.com/coma-toast/dragonfly/internal/trail"
)

type engineStatsAPIResponse struct {
	Enabled                bool              `json:"enabled"`
	Connected              bool              `json:"connected"`
	Mode                   string            `json:"mode,omitempty"`
	EngineURL              string            `json:"engine_url,omitempty"`
	HasAPIKey              bool              `json:"has_api_key,omitempty"`
	SelectedRepoID         string            `json:"selected_repo_id,omitempty"`
	ProjectRepoID          string            `json:"project_repo_id,omitempty"`
	CompactionDraftPrewarm bool              `json:"compaction_draft_prewarm"`
	CompactionDraftTier2   bool              `json:"compaction_draft_tier2"`
	Totals                 map[string]any    `json:"totals,omitempty"`
	Repos                  []map[string]any  `json:"repos,omitempty"`
	LoadedVocabs           map[string]string `json:"loaded_vocabs,omitempty"`
	Error                  string            `json:"error,omitempty"`
}

type engineResetRequest struct {
	RepoID       string `json:"repo_id"`
	ClearEntries bool   `json:"clear_entries"`
}

type engineResetResponse struct {
	Enabled     bool   `json:"enabled"`
	Connected   bool   `json:"connected"`
	Status      string `json:"status"`
	TablesReset int    `json:"tables_reset"`
	Error       string `json:"error,omitempty"`
}

type enginePrewarmRequest struct {
	ProjectPath string `json:"project_path"`
	RepoID      string `json:"repo_id"`
	Model       string `json:"model"`
}

type enginePrewarmAPIResponse struct {
	Enabled         bool   `json:"enabled"`
	Connected       bool   `json:"connected"`
	Status          string `json:"status"`
	RepoID          string `json:"repo_id,omitempty"`
	TextsSent       int    `json:"texts_sent"`
	EntriesAdded    int    `json:"entries_added"`
	IngestedEntries int    `json:"ingested_entries"`
	TotalEntries    int    `json:"total_entries"`
	DurationMs      int64  `json:"duration_ms"`
	Error           string `json:"error,omitempty"`
}

type engineDraftContextResponse struct {
	Enabled       bool     `json:"enabled"`
	ProjectPath   string   `json:"project_path,omitempty"`
	NgramRepoID   string   `json:"ngram_repo_id"`
	ASTDraftTexts []string `json:"ast_draft_texts"`
}

type engineAutofillRequest struct {
	Force bool `json:"force"`
}

type engineAutofillResponse struct {
	Detected     bool   `json:"detected"`
	Running      bool   `json:"running"`
	EngineURL    string `json:"engine_url,omitempty"`
	HasAPIKey    bool   `json:"has_api_key"`
	FilledURL    bool   `json:"filled_url"`
	FilledAPIKey bool   `json:"filled_api_key"`
	Source       string `json:"source,omitempty"`
	Error        string `json:"error,omitempty"`
}

type omlxSettingsFile struct {
	Server struct {
		Port int `json:"port"`
	} `json:"server"`
	TLS struct {
		Enabled bool `json:"enabled"`
		Port    int  `json:"port"`
	} `json:"tls"`
	Auth struct {
		APIKey string `json:"api_key"`
	} `json:"auth"`
}

type localEngineDetection struct {
	Detected  bool
	Running   bool
	EngineURL string
	APIKey    string
	Source    string
	Error     string
}

func safeRepoSlug(projectPath string) string {
	return ngramopt.RepoID(projectPath)
}

func fallbackCompactionRepoID(repoID, sessionID string) string {
	if trimmed := strings.TrimSpace(repoID); trimmed != "" {
		return trimmed
	}
	if strings.TrimSpace(sessionID) != "" {
		if slug := safeRepoSlug(sessionID); slug != "" {
			return "session-" + slug
		}
	}
	return "default"
}

func engineConfigFromSettings() engineclient.Config {
	enabled := flags.Enabled(flags.KeyDragonflyEngine)
	baseURL := strings.TrimSpace(db.GetSetting("dragonfly_engine_url", ""))
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("DRAGONFLY_ENGINE_URL"))
	}
	apiKey := strings.TrimSpace(db.GetSetting("dragonfly_engine_api_key", ""))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("DRAGONFLY_ENGINE_API_KEY"))
	}
	return engineclient.Config{
		Enabled: enabled,
		BaseURL: baseURL,
		APIKey:  apiKey,
	}
}

func engineClientFromSettings() *engineclient.Client {
	return engineclient.New(engineConfigFromSettings())
}

func handleEngineStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	cfg := engineConfigFromSettings()
	projectRepoID := safeRepoSlug(r.URL.Query().Get("project_path"))
	explicitRepoID := strings.TrimSpace(r.URL.Query().Get("repo_id"))
	prewarmFlag := flags.Enabled(flags.KeyCompactionDraftPrewarm)
	tier2Flag := flags.Enabled(flags.KeyCompactionDraftTier2)
	if !cfg.Enabled {
		_ = json.NewEncoder(w).Encode(engineStatsAPIResponse{
			Enabled:                false,
			Connected:              false,
			EngineURL:              cfg.BaseURL,
			HasAPIKey:              cfg.APIKey != "",
			ProjectRepoID:          projectRepoID,
			CompactionDraftPrewarm: prewarmFlag,
			CompactionDraftTier2:   tier2Flag,
		})
		return
	}
	client := engineclient.New(cfg)
	stats, err := client.GetStats(r.Context(), explicitRepoID)
	rememberEngineModel(explicitRepoID, engineclient.SoleLoadedModel(stats.LoadedVocabs))
	resp := engineStatsAPIResponse{
		Enabled:                true,
		Connected:              stats.Connected,
		Mode:                   stats.Mode,
		EngineURL:              cfg.BaseURL,
		HasAPIKey:              cfg.APIKey != "",
		SelectedRepoID:         explicitRepoID,
		ProjectRepoID:          projectRepoID,
		CompactionDraftPrewarm: prewarmFlag,
		CompactionDraftTier2:   tier2Flag,
		Totals:                 stats.Totals,
		Repos:                  stats.Repos,
		LoadedVocabs:           stats.LoadedVocabs,
		Error:                  stats.Error,
	}
	if err != nil && resp.Error == "" {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleEngineReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var reqBody engineResetRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
	}
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(engineResetResponse{
			Enabled:   cfg.Enabled,
			Connected: false,
			Status:    "standalone",
		})
		return
	}
	client := engineclient.New(cfg)
	out, err := client.ResetStats(r.Context(), strings.TrimSpace(reqBody.RepoID), reqBody.ClearEntries)
	resp := engineResetResponse{
		Enabled:     true,
		Connected:   out.Status == "ok",
		Status:      out.Status,
		TablesReset: out.TablesReset,
	}
	if resp.Status == "" {
		resp.Status = "unavailable"
	}
	if err != nil {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleEnginePrewarm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var reqBody enginePrewarmRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
	}
	projectPath := strings.TrimSpace(reqBody.ProjectPath)
	if projectPath == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(enginePrewarmAPIResponse{
			Status: "error",
			Error:  "project_path is required",
		})
		return
	}
	projectPath = filepath.Clean(projectPath)
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(enginePrewarmAPIResponse{
			Enabled:   cfg.Enabled,
			Connected: false,
			Status:    "standalone",
		})
		return
	}
	started := time.Now()
	texts := ngramopt.CollectSafeDraftTexts(projectPath, 60)
	repoID := strings.TrimSpace(reqBody.RepoID)
	if repoID == "" {
		repoID = safeRepoSlug(projectPath)
	}
	if len(texts) == 0 {
		_ = json.NewEncoder(w).Encode(enginePrewarmAPIResponse{
			Enabled:    true,
			Connected:  true,
			Status:     "empty",
			RepoID:     repoID,
			DurationMs: time.Since(started).Milliseconds(),
		})
		return
	}
	cfg.Timeout = 20 * time.Second
	client := engineclient.New(cfg)
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	prewarmModel := strings.TrimSpace(reqBody.Model)
	rememberEngineModel(repoID, prewarmModel)
	out, err := client.Prewarm(ctx, engineclient.PrewarmRequest{
		RepoID: repoID,
		Model:  prewarmModel,
		Texts:  texts,
		Weight: 1,
	})
	resp := enginePrewarmAPIResponse{
		Enabled:         true,
		Connected:       out.Status == "ok" || out.TotalEntries > 0,
		Status:          out.Status,
		RepoID:          repoID,
		TextsSent:       len(texts),
		EntriesAdded:    out.EntriesAdded,
		IngestedEntries: out.IngestedEntries,
		TotalEntries:    out.TotalEntries,
		DurationMs:      time.Since(started).Milliseconds(),
	}
	if resp.Status == "" {
		resp.Status = "unavailable"
	}
	if err != nil {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleEngineDraftContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !flags.Enabled(flags.KeyDragonflyEngine) {
		_ = json.NewEncoder(w).Encode(engineDraftContextResponse{
			Enabled:       false,
			ASTDraftTexts: []string{},
		})
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	projectPath := strings.TrimSpace(r.URL.Query().Get("project_path"))
	var texts []string
	seen := map[string]bool{}
	addText := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		texts = append(texts, s)
	}

	if sessionID != "" {
		for _, entry := range trail.ForSession(sessionID, 12) {
			if projectPath == "" && entry.ProjectPath != "" {
				projectPath = entry.ProjectPath
			}
			for _, hit := range entry.TopHits {
				addText(hit)
			}
		}
	}
	if projectPath != "" {
		if conn, err := db.IndexReader(); err == nil {
			rows, qerr := conn.QueryContext(r.Context(),
				`SELECT file, name, COALESCE(skeleton, '') FROM symbols WHERE project_path = ? LIMIT 16`, projectPath)
			if qerr == nil {
				defer rows.Close()
				for rows.Next() {
					var file, name, sig string
					if rows.Scan(&file, &name, &sig) == nil {
						if sig != "" {
							addText(file + ": " + sig)
						} else {
							addText(file + ": " + name)
						}
					}
				}
			}
		}
	}
	if texts == nil {
		texts = []string{}
	}
	_ = json.NewEncoder(w).Encode(engineDraftContextResponse{
		Enabled:       true,
		ProjectPath:   projectPath,
		NgramRepoID:   safeRepoSlug(projectPath),
		ASTDraftTexts: texts,
	})
}

const localEngineProbeTimeout = 1500 * time.Millisecond

var defaultLocalEngineFallbackURL = "http://127.0.0.1:8000"

func currentLocalEngineFallbackURL() string {
	prewarmMu.Lock()
	u := defaultLocalEngineFallbackURL
	prewarmMu.Unlock()
	return u
}

func setLocalEngineFallbackURLForTest(u string) func() {
	prewarmMu.Lock()
	old := defaultLocalEngineFallbackURL
	defaultLocalEngineFallbackURL = u
	prewarmMu.Unlock()
	return func() {
		prewarmMu.Lock()
		defaultLocalEngineFallbackURL = old
		prewarmMu.Unlock()
	}
}

func resolveOMLXSettingsPath(override string) string {
	if p := strings.TrimSpace(override); p != "" {
		return p
	}
	if env := strings.TrimSpace(os.Getenv("OMLX_SETTINGS_PATH")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".omlx", "settings.json")
}

func probeLocalEngineURL(ctx context.Context, baseURL, apiKey string) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, localEngineProbeTimeout)
	defer cancel()

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{Timeout: localEngineProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusUnauthorized, http.StatusForbidden:
		return true, nil
	default:
		return false, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
}

// detectLocalEngine checks for a local oMLX / Dragonfly Engine instance via OMLX_SETTINGS_PATH,
// ~/.omlx/settings.json, or the fallback localhost:8000 endpoint.
func detectLocalEngine(ctx context.Context) localEngineDetection {
	return detectLocalEngineWith(ctx, "", currentLocalEngineFallbackURL())
}

func detectLocalEngineWith(ctx context.Context, settingsPath, fallbackURL string) localEngineDetection {
	resolvedPath := resolveOMLXSettingsPath(settingsPath)
	if resolvedPath != "" {
		raw, err := os.ReadFile(resolvedPath)
		if err == nil {
			var cfg omlxSettingsFile
			if jerr := json.Unmarshal(raw, &cfg); jerr != nil {
				return localEngineDetection{
					Detected: true,
					Source:   "omlx_settings",
					Error:    "invalid omlx settings json: " + jerr.Error(),
				}
			}
			port := cfg.Server.Port
			if port <= 0 {
				port = 8000
			}
			candidateURL := fmt.Sprintf("http://127.0.0.1:%d", port)
			apiKey := strings.TrimSpace(cfg.Auth.APIKey)
			running, perr := probeLocalEngineURL(ctx, candidateURL, apiKey)
			det := localEngineDetection{
				Detected:  true,
				Running:   running,
				EngineURL: candidateURL,
				APIKey:    apiKey,
				Source:    "omlx_settings",
			}
			if !running && perr != nil {
				msg := perr.Error()
				if apiKey != "" {
					msg = strings.ReplaceAll(msg, apiKey, "[redacted]")
				}
				det.Error = msg
			}
			return det
		}
		if !os.IsNotExist(err) {
			return localEngineDetection{
				Detected: true,
				Source:   "omlx_settings",
				Error:    err.Error(),
			}
		}
	}

	fallback := strings.TrimRight(strings.TrimSpace(fallbackURL), "/")
	if fallback == "" {
		fallback = currentLocalEngineFallbackURL()
	}
	if fallback == "" {
		return localEngineDetection{}
	}
	running, _ := probeLocalEngineURL(ctx, fallback, "")
	if !running {
		return localEngineDetection{}
	}
	return localEngineDetection{
		Detected:  true,
		Running:   true,
		EngineURL: fallback,
		Source:    "fallback",
	}
}

func handleEngineAutofill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var reqBody engineAutofillRequest
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
	}

	det := detectLocalEngine(r.Context())
	resp := engineAutofillResponse{
		Detected:  det.Detected,
		Running:   det.Running,
		EngineURL: det.EngineURL,
		HasAPIKey: det.APIKey != "",
		Source:    det.Source,
		Error:     det.Error,
	}

	if r.Method == http.MethodPost && det.Running {
		existingURL := strings.TrimSpace(db.GetSetting("dragonfly_engine_url", ""))
		if det.EngineURL != "" && (existingURL == "" || reqBody.Force) {
			if err := db.SetSetting("dragonfly_engine_url", det.EngineURL); err != nil {
				resp.Error = err.Error()
			} else {
				resp.FilledURL = true
			}
		}
		existingKey := strings.TrimSpace(db.GetSetting("dragonfly_engine_api_key", ""))
		if det.APIKey != "" && (existingKey == "" || reqBody.Force) {
			if err := db.SetSetting("dragonfly_engine_api_key", det.APIKey); err != nil {
				if resp.Error == "" {
					resp.Error = err.Error()
				}
			} else {
				resp.FilledAPIKey = true
			}
		}
		if resp.FilledURL || resp.FilledAPIKey {
			realtime.Notify(realtime.SettingsChanged)
		}
	}

	_ = json.NewEncoder(w).Encode(resp)
}

var (
	prewarmHookOnce       sync.Once
	prewarmMu             sync.Mutex
	prewarmWG             sync.WaitGroup
	prewarmTimers         = map[string]*time.Timer{}
	enginePrewarmDebounce = 2 * time.Second
)

func resetEnginePrewarmForTest() {
	prewarmMu.Lock()
	for projectPath, t := range prewarmTimers {
		t.Stop()
		delete(prewarmTimers, projectPath)
	}
	prewarmMu.Unlock()
	prewarmWG.Wait()
}

func setEnginePrewarmDebounceForTest(d time.Duration) func() {
	prewarmMu.Lock()
	old := enginePrewarmDebounce
	enginePrewarmDebounce = d
	prewarmMu.Unlock()
	return func() {
		prewarmMu.Lock()
		enginePrewarmDebounce = old
		prewarmMu.Unlock()
		resetEnginePrewarmForTest()
	}
}

// RegisterEnginePrewarmHook registers a debounced commit hook on the indexer to
// push non-secret, non-ignored project snippets to Dragonfly Engine when enabled.
func RegisterEnginePrewarmHook() {
	prewarmHookOnce.Do(func() {
		indexer.RegisterCommitHook(scheduleEnginePrewarm)
	})
}

func scheduleCompactionEvent(ev contextnotes.CompactionEvent) {
	if len(ev.Spans) == 0 {
		return
	}
	spans := make([]RawCompactionSpan, 0, len(ev.Spans))
	for _, sp := range ev.Spans {
		spans = append(spans, RawCompactionSpan{
			Text:       sp.Text,
			RelPath:    sp.RelPath,
			SourceKind: sp.SourceKind,
			Weight:     sp.Weight,
		})
	}
	ScheduleCompactionBundle(ev.ProjectPath, ev.SessionID, ev.Trigger, spans)
}

// RegisterCompactionBundleHooks wires context-note, handoff, and MCP hooks to
// emit debounced, sanitized compaction bundles when compaction draft prewarming is enabled.
func RegisterCompactionBundleHooks() {
	contextnotes.SetCompactionHook(scheduleCompactionEvent)
	handoff.SetCompactionHook(scheduleCompactionEvent)
	mcp.SetCompactionHook(scheduleCompactionEvent)
}

func scheduleEnginePrewarm(projectPath string) {
	if projectPath == "" || !flags.Enabled(flags.KeyDragonflyEngine) {
		return
	}
	prewarmMu.Lock()
	delay := enginePrewarmDebounce
	if t, ok := prewarmTimers[projectPath]; ok {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		prewarmMu.Lock()
		if prewarmTimers[projectPath] != timer {
			prewarmMu.Unlock()
			return
		}
		delete(prewarmTimers, projectPath)
		prewarmWG.Add(1)
		prewarmMu.Unlock()
		defer prewarmWG.Done()
		pushEnginePrewarm(projectPath)
	})
	prewarmTimers[projectPath] = timer
	prewarmMu.Unlock()
}

func pushEnginePrewarm(projectPath string) {
	client := engineClientFromSettings()
	if !client.Enabled() {
		return
	}
	texts := ngramopt.CollectSafeDraftTexts(projectPath, 20)
	if len(texts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = client.Prewarm(ctx, engineclient.PrewarmRequest{
		RepoID: safeRepoSlug(projectPath),
		Texts:  texts,
		Weight: 1,
	})
}

const (
	maxCompactionSpanBytes = 256 * 1024
	compactionDedupMax     = 1024
)

// RawCompactionSpan is an unsanitized context span before secret/path filtering and redaction.
type RawCompactionSpan struct {
	Text       string `json:"text"`
	RelPath    string `json:"rel_path"`
	SourceKind string `json:"source_kind"`
	Weight     int    `json:"weight"`
}

type compactionDedupKey struct {
	sessionID string
	repoID    string
	textHash  [32]byte
}

type pendingCompactionBatch struct {
	projectPath string
	sessionID   string
	trigger     string
	spans       []RawCompactionSpan
	timer       *time.Timer
}

var (
	compactionDedupMu    sync.Mutex
	compactionDedupOrder = list.New()
	compactionDedupMap   = map[compactionDedupKey]*list.Element{}

	compactionMu         sync.Mutex
	compactionWG         sync.WaitGroup
	compactionDebounce   = 1500 * time.Millisecond
	compactionPending    = map[string]*pendingCompactionBatch{}
	compactionRepoModels = map[string]string{}
	compactionLastModel  string
)

func rememberEngineModel(repoID, model string) {
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return
	}
	trimmedRepo := strings.TrimSpace(repoID)
	compactionMu.Lock()
	if trimmedRepo != "" {
		compactionRepoModels[trimmedRepo] = trimmedModel
	}
	compactionLastModel = trimmedModel
	compactionMu.Unlock()
}

func resolveCompactionModel(ctx context.Context, client *engineclient.Client, repoID, explicitModel string) string {
	if trimmed := strings.TrimSpace(explicitModel); trimmed != "" {
		rememberEngineModel(repoID, trimmed)
		return trimmed
	}
	trimmedRepo := strings.TrimSpace(repoID)
	compactionMu.Lock()
	cached := compactionRepoModels[trimmedRepo]
	if cached == "" {
		cached = compactionLastModel
	}
	compactionMu.Unlock()
	if cached != "" {
		return cached
	}
	if client == nil || !client.Enabled() {
		return ""
	}
	sctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	st, err := client.GetStats(sctx, trimmedRepo)
	if err != nil || !st.Connected {
		return ""
	}
	model := engineclient.SoleLoadedModel(st.LoadedVocabs)
	rememberEngineModel(trimmedRepo, model)
	return model
}

func resetCompactionBundlesForTest() {
	compactionMu.Lock()
	for k, batch := range compactionPending {
		batch.timer.Stop()
		delete(compactionPending, k)
	}
	compactionRepoModels = map[string]string{}
	compactionLastModel = ""
	compactionMu.Unlock()
	compactionWG.Wait()
}

func resetCompactionDedupForTest() {
	compactionDedupMu.Lock()
	compactionDedupOrder.Init()
	compactionDedupMap = map[compactionDedupKey]*list.Element{}
	compactionDedupMu.Unlock()
}

func setCompactionDebounceForTest(d time.Duration) func() {
	compactionMu.Lock()
	old := compactionDebounce
	compactionDebounce = d
	compactionMu.Unlock()
	return func() {
		compactionMu.Lock()
		compactionDebounce = old
		compactionMu.Unlock()
		resetCompactionBundlesForTest()
	}
}

func markCompactionSpanSeen(key compactionDedupKey) bool {
	compactionDedupMu.Lock()
	defer compactionDedupMu.Unlock()
	if el, ok := compactionDedupMap[key]; ok {
		compactionDedupOrder.MoveToFront(el)
		return true
	}
	if compactionDedupOrder.Len() >= compactionDedupMax {
		oldest := compactionDedupOrder.Back()
		if oldest != nil {
			compactionDedupOrder.Remove(oldest)
			delete(compactionDedupMap, oldest.Value.(compactionDedupKey))
		}
	}
	el := compactionDedupOrder.PushFront(key)
	compactionDedupMap[key] = el
	return false
}

func isSecretOrIgnoredPath(cleanRoot, relPath string, ign *ignorefiles.Matcher) (string, bool) {
	rel := strings.TrimSpace(relPath)
	if rel == "" {
		return "", false
	}
	if filepath.IsAbs(rel) {
		if cleanRoot == "" || cleanRoot == "." {
			return "", true
		}
		r, err := filepath.Rel(cleanRoot, filepath.Clean(rel))
		if err != nil {
			return "", true
		}
		rel = r
	}
	relSlash := filepath.ToSlash(filepath.Clean(rel))
	if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		return "", true
	}
	if ngramopt.IsSecretOrIgnoredPath(relSlash) {
		return "", true
	}
	if ign != nil && cleanRoot != "" && cleanRoot != "." {
		if ign.Excluded(filepath.Join(cleanRoot, filepath.FromSlash(relSlash)), false) {
			return "", true
		}
	}
	return relSlash, false
}

// SanitizeCompactionSpans filters secret/ignored/binary/oversized spans, redacts secrets,
// hashes file paths to 8 hex chars, and deduplicates via a bounded 1024-entry LRU.
func SanitizeCompactionSpans(projectPath, sessionID, repoID string, spans []RawCompactionSpan) []engineclient.CompactionSpan {
	if len(spans) == 0 {
		return nil
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(projectPath))
	var ign *ignorefiles.Matcher
	if cleanRoot != "" && cleanRoot != "." {
		ign = ignorefiles.New(cleanRoot, []string{"node_modules", ".git", "vendor"})
	}
	out := make([]engineclient.CompactionSpan, 0, len(spans))
	for _, sp := range spans {
		if len(sp.Text) == 0 || len(sp.Text) > maxCompactionSpanBytes || strings.IndexByte(sp.Text, 0) >= 0 {
			continue
		}
		var filePathHash string
		if strings.TrimSpace(sp.RelPath) != "" {
			relSlash, skip := isSecretOrIgnoredPath(cleanRoot, sp.RelPath, ign)
			if skip {
				continue
			}
			sum := sha256.Sum256([]byte(relSlash))
			filePathHash = hex.EncodeToString(sum[:])[:8]
		}
		redacted, _ := memory.RedactText(sp.Text)
		if strings.TrimSpace(redacted) == "" {
			continue
		}
		key := compactionDedupKey{
			sessionID: sessionID,
			repoID:    repoID,
			textHash:  sha256.Sum256([]byte(redacted)),
		}
		if markCompactionSpanSeen(key) {
			continue
		}
		out = append(out, engineclient.CompactionSpan{
			Text:         redacted,
			SourceKind:   sp.SourceKind,
			Weight:       sp.Weight,
			FilePathHash: filePathHash,
		})
	}
	return out
}

// EmitCompactionBundle sanitizes and sends a compaction span bundle to Dragonfly Engine
// when both feature_dragonfly_engine and compaction_draft_prewarm are enabled. Fails open.
func EmitCompactionBundle(ctx context.Context, projectPath, sessionID, trigger string, spans []RawCompactionSpan) error {
	if !flags.Enabled(flags.KeyDragonflyEngine) || !flags.Enabled(flags.KeyCompactionDraftPrewarm) {
		return nil
	}
	client := engineClientFromSettings()
	if !client.Enabled() {
		return nil
	}
	repoID := ""
	if strings.TrimSpace(projectPath) != "" {
		repoID = safeRepoSlug(projectPath)
	}
	repoID = fallbackCompactionRepoID(repoID, sessionID)
	sanitized := SanitizeCompactionSpans(projectPath, sessionID, repoID, spans)
	if len(sanitized) == 0 {
		return nil
	}
	out, err := client.PostCompactionBundle(ctx, engineclient.CompactionBundleRequest{
		RepoID:    repoID,
		SessionID: sessionID,
		Model:     resolveCompactionModel(ctx, client, repoID, ""),
		Trigger:   trigger,
		Spans:     sanitized,
	})
	if err != nil || out.Status == "" {
		logger.Debug("Compaction bundle emission failed open", "repo_id", repoID, "session_id", sessionID, "error", err)
	}
	return nil
}

// ScheduleCompactionBundle coalesces bursts of compaction bundle emissions using a 1500ms debounce.
func ScheduleCompactionBundle(projectPath, sessionID, trigger string, spans []RawCompactionSpan) {
	if !flags.Enabled(flags.KeyDragonflyEngine) || !flags.Enabled(flags.KeyCompactionDraftPrewarm) {
		return
	}
	if len(spans) == 0 {
		return
	}
	key := projectPath + "\x00" + sessionID
	compactionMu.Lock()
	delay := compactionDebounce
	batch, ok := compactionPending[key]
	if ok {
		batch.timer.Stop()
		if trigger != "" {
			batch.trigger = trigger
		}
		batch.spans = append(batch.spans, spans...)
	} else {
		copied := append([]RawCompactionSpan(nil), spans...)
		batch = &pendingCompactionBatch{
			projectPath: projectPath,
			sessionID:   sessionID,
			trigger:     trigger,
			spans:       copied,
		}
		compactionPending[key] = batch
	}
	batch.timer = time.AfterFunc(delay, func() {
		compactionMu.Lock()
		current, exists := compactionPending[key]
		if !exists || current != batch {
			compactionMu.Unlock()
			return
		}
		delete(compactionPending, key)
		compactionWG.Add(1)
		compactionMu.Unlock()
		defer compactionWG.Done()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = EmitCompactionBundle(ctx, current.projectPath, current.sessionID, current.trigger, current.spans)
	})
	compactionMu.Unlock()
}

type engineCompactionRequest struct {
	ProjectPath string              `json:"project_path"`
	RepoID      string              `json:"repo_id"`
	SessionID   string              `json:"session_id"`
	VocabKey    string              `json:"vocab_key"`
	Model       string              `json:"model"`
	Trigger     string              `json:"trigger"`
	Spans       []RawCompactionSpan `json:"spans"`
}

type engineCompactionAPIResponse struct {
	Enabled                bool   `json:"enabled"`
	Connected              bool   `json:"connected"`
	CompactionDraftPrewarm bool   `json:"compaction_draft_prewarm"`
	CompactionDraftTier2   bool   `json:"compaction_draft_tier2"`
	Status                 string `json:"status"`
	RepoID                 string `json:"repo_id,omitempty"`
	SessionID              string `json:"session_id,omitempty"`
	VocabKey               string `json:"vocab_key,omitempty"`
	SpansIngested          int    `json:"spans_ingested"`
	TokensIngested         int    `json:"tokens_ingested"`
	OverlayTokens          int    `json:"overlay_tokens"`
	ActiveOverlays         int    `json:"active_overlays"`
	Error                  string `json:"error,omitempty"`
}

type engineCompactionStatsAPIResponse struct {
	Enabled                bool             `json:"enabled"`
	Connected              bool             `json:"connected"`
	CompactionDraftPrewarm bool             `json:"compaction_draft_prewarm"`
	CompactionDraftTier2   bool             `json:"compaction_draft_tier2"`
	Tier2Enabled           bool             `json:"tier2_enabled"`
	Scope                  string           `json:"scope,omitempty"`
	ActiveOverlays         int              `json:"active_overlays"`
	Overlays               []map[string]any `json:"overlays,omitempty"`
	Totals                 map[string]any   `json:"totals,omitempty"`
	Tier2                  map[string]any   `json:"tier2,omitempty"`
	Error                  string           `json:"error,omitempty"`
}

type engineCompactionRollbackRequest struct {
	ProjectPath string `json:"project_path"`
	RepoID      string `json:"repo_id"`
	ClearSpool  bool   `json:"clear_spool"`
}

type engineCompactionRollbackAPIResponse struct {
	Enabled      bool   `json:"enabled"`
	Connected    bool   `json:"connected"`
	Status       string `json:"status"`
	RepoID       string `json:"repo_id,omitempty"`
	Detached     bool   `json:"detached"`
	SpoolCleared bool   `json:"spool_cleared"`
	Error        string `json:"error,omitempty"`
}

func handleEngineCompaction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Body == nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(engineCompactionAPIResponse{Status: "error", Error: "request body is required"})
		return
	}
	var reqBody engineCompactionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&reqBody); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(engineCompactionAPIResponse{Status: "error", Error: "invalid json: " + err.Error()})
		return
	}
	projectPath := strings.TrimSpace(reqBody.ProjectPath)
	if projectPath != "" {
		projectPath = filepath.Clean(projectPath)
	}
	repoID := strings.TrimSpace(reqBody.RepoID)
	if repoID == "" && projectPath != "" {
		repoID = safeRepoSlug(projectPath)
	}
	repoID = fallbackCompactionRepoID(repoID, reqBody.SessionID)
	prewarmOn := flags.Enabled(flags.KeyCompactionDraftPrewarm)
	tier2On := flags.Enabled(flags.KeyCompactionDraftTier2)
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || !prewarmOn {
		_ = json.NewEncoder(w).Encode(engineCompactionAPIResponse{
			Enabled:                false,
			Connected:              false,
			CompactionDraftPrewarm: prewarmOn,
			CompactionDraftTier2:   tier2On,
			Status:                 "disabled",
			RepoID:                 repoID,
			SessionID:              reqBody.SessionID,
		})
		return
	}
	if cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(engineCompactionAPIResponse{
			Enabled:                true,
			Connected:              false,
			CompactionDraftPrewarm: prewarmOn,
			CompactionDraftTier2:   tier2On,
			Status:                 "standalone",
			RepoID:                 repoID,
			SessionID:              reqBody.SessionID,
		})
		return
	}
	sanitized := SanitizeCompactionSpans(projectPath, reqBody.SessionID, repoID, reqBody.Spans)
	if len(sanitized) == 0 {
		_ = json.NewEncoder(w).Encode(engineCompactionAPIResponse{
			Enabled:                true,
			Connected:              true,
			CompactionDraftPrewarm: prewarmOn,
			CompactionDraftTier2:   tier2On,
			Status:                 "empty",
			RepoID:                 repoID,
			SessionID:              reqBody.SessionID,
		})
		return
	}
	client := engineclient.New(cfg)
	out, err := client.PostCompactionBundle(r.Context(), engineclient.CompactionBundleRequest{
		RepoID:    repoID,
		SessionID: reqBody.SessionID,
		VocabKey:  strings.TrimSpace(reqBody.VocabKey),
		Model:     resolveCompactionModel(r.Context(), client, repoID, reqBody.Model),
		Trigger:   strings.TrimSpace(reqBody.Trigger),
		Spans:     sanitized,
	})
	resp := engineCompactionAPIResponse{
		Enabled:                true,
		Connected:              out.Status != "",
		CompactionDraftPrewarm: prewarmOn,
		CompactionDraftTier2:   tier2On,
		Status:                 out.Status,
		RepoID:                 repoID,
		SessionID:              reqBody.SessionID,
		VocabKey:               out.VocabKey,
		SpansIngested:          out.SpansIngested,
		TokensIngested:         out.TokensIngested,
		OverlayTokens:          out.OverlayTokens,
		ActiveOverlays:         out.ActiveOverlays,
	}
	if out.RepoID != "" {
		resp.RepoID = out.RepoID
	}
	if out.SessionID != "" {
		resp.SessionID = out.SessionID
	}
	if resp.Status == "" {
		resp.Status = "unavailable"
	}
	if err != nil {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleEngineCompactionStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	prewarmOn := flags.Enabled(flags.KeyCompactionDraftPrewarm)
	tier2On := flags.Enabled(flags.KeyCompactionDraftTier2)
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(engineCompactionStatsAPIResponse{
			Enabled:                false,
			Connected:              false,
			CompactionDraftPrewarm: prewarmOn,
			CompactionDraftTier2:   tier2On,
		})
		return
	}
	explicitRepoID := strings.TrimSpace(r.URL.Query().Get("repo_id"))
	client := engineclient.New(cfg)
	stats, err := client.GetCompactionStats(r.Context(), explicitRepoID)
	resp := engineCompactionStatsAPIResponse{
		Enabled:                stats.Enabled,
		Connected:              stats.Error == "",
		CompactionDraftPrewarm: prewarmOn,
		CompactionDraftTier2:   tier2On,
		Tier2Enabled:           stats.Tier2Enabled,
		Scope:                  stats.Scope,
		ActiveOverlays:         stats.ActiveOverlays,
		Overlays:               stats.Overlays,
		Totals:                 stats.Totals,
		Tier2:                  stats.Tier2,
		Error:                  stats.Error,
	}
	if err != nil && resp.Error == "" {
		resp.Error = err.Error()
		resp.Connected = false
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleEngineCompactionRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var reqBody engineCompactionRollbackRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&reqBody)
	}
	repoID := strings.TrimSpace(reqBody.RepoID)
	if repoID == "" && strings.TrimSpace(reqBody.ProjectPath) != "" {
		repoID = safeRepoSlug(reqBody.ProjectPath)
	}
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(engineCompactionRollbackAPIResponse{
			Enabled:   cfg.Enabled,
			Connected: false,
			Status:    "standalone",
			RepoID:    repoID,
		})
		return
	}
	client := engineclient.New(cfg)
	out, err := client.RollbackCompaction(r.Context(), repoID, reqBody.ClearSpool)
	resp := engineCompactionRollbackAPIResponse{
		Enabled:      true,
		Connected:    out.Status != "",
		Status:       out.Status,
		RepoID:       repoID,
		Detached:     out.Detached,
		SpoolCleared: out.SpoolCleared,
	}
	if out.RepoID != "" {
		resp.RepoID = out.RepoID
	}
	if resp.Status == "" {
		resp.Status = "unavailable"
	}
	if err != nil {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

var (
	kvIndexHookOnce sync.Once
	kvIndexMu       sync.Mutex
	kvIndexWG       sync.WaitGroup
	kvIndexDebounce = 500 * time.Millisecond
	kvIndexTimers   = map[string]*time.Timer{}
)

func resetKVIndexForTest() {
	kvIndexMu.Lock()
	for k, t := range kvIndexTimers {
		t.Stop()
		delete(kvIndexTimers, k)
	}
	kvIndexMu.Unlock()
	kvIndexWG.Wait()
}

func setKVIndexDebounceForTest(d time.Duration) func() {
	kvIndexMu.Lock()
	old := kvIndexDebounce
	kvIndexDebounce = d
	kvIndexMu.Unlock()
	return func() {
		kvIndexMu.Lock()
		kvIndexDebounce = old
		kvIndexMu.Unlock()
		resetKVIndexForTest()
	}
}

// RegisterKVIndexHooks wires indexer file change/removal and context-note edit/flush/evict
// callbacks to emit debounced, fail-open KV index invalidations when kv_hashmap_index is enabled.
func RegisterKVIndexHooks() {
	kvIndexHookOnce.Do(func() {
		indexer.RegisterFileHook(scheduleKVIndexFileInvalidation)
		contextnotes.RegisterMutationHook(scheduleKVIndexContextInvalidation)
	})
}

func scheduleKVIndexInvalidation(dedupKey string, req engineclient.KVIndexInvalidateRequest) {
	if !flags.Enabled(flags.KeyKVHashMapIndex) || !flags.Enabled(flags.KeyDragonflyEngine) {
		return
	}
	kvIndexMu.Lock()
	delay := kvIndexDebounce
	if t, ok := kvIndexTimers[dedupKey]; ok {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		kvIndexMu.Lock()
		if kvIndexTimers[dedupKey] != timer {
			kvIndexMu.Unlock()
			return
		}
		delete(kvIndexTimers, dedupKey)
		kvIndexWG.Add(1)
		kvIndexMu.Unlock()
		defer kvIndexWG.Done()

		if !flags.Enabled(flags.KeyKVHashMapIndex) {
			return
		}
		client := engineClientFromSettings()
		if !client.Enabled() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := client.InvalidateKVIndex(ctx, req); err != nil {
			logger.Debug("KV index invalidation failed open", "key", req.Key, "file_path", req.FilePath, "error", err)
		}
	})
	kvIndexTimers[dedupKey] = timer
	kvIndexMu.Unlock()
}

func scheduleKVIndexFileInvalidation(filePath, projectPath string, _ bool) {
	if !flags.Enabled(flags.KeyKVHashMapIndex) || !flags.Enabled(flags.KeyDragonflyEngine) {
		return
	}
	cleanRoot := strings.TrimSpace(projectPath)
	if cleanRoot != "" {
		cleanRoot = filepath.Clean(cleanRoot)
	}
	var ign *ignorefiles.Matcher
	if cleanRoot != "" && cleanRoot != "." {
		ign = ignorefiles.New(cleanRoot, []string{"node_modules", ".git", "vendor"})
	}
	relSlash, skip := isSecretOrIgnoredPath(cleanRoot, filePath, ign)
	if skip || relSlash == "" {
		return
	}
	repoID := safeRepoSlug(cleanRoot)
	scheduleKVIndexInvalidation("file:"+repoID+":"+relSlash, engineclient.KVIndexInvalidateRequest{
		FilePath: relSlash,
		RepoID:   repoID,
	})
}

func scheduleKVIndexContextInvalidation(ref, sessionID, projectPath, _ string) {
	if !flags.Enabled(flags.KeyKVHashMapIndex) || !flags.Enabled(flags.KeyDragonflyEngine) || strings.TrimSpace(ref) == "" {
		return
	}
	scheduleKVIndexInvalidation("ctx:"+ref, engineclient.KVIndexInvalidateRequest{
		Key:       "ctx:" + ref,
		SessionID: sessionID,
		RepoID:    safeRepoSlug(projectPath),
	})
}

type engineKVIndexResolveRequest struct {
	Key          string `json:"key"`
	SessionID    string `json:"session_id"`
	ProjectPath  string `json:"project_path"`
	Mode         string `json:"mode"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
	RepairReason string `json:"repair_reason"`
}

type engineKVIndexResolveResponse struct {
	Status        string `json:"status"`
	Key           string `json:"key,omitempty"`
	Found         bool   `json:"found"`
	Expired       bool   `json:"expired"`
	ExpiredRef    string `json:"expired_ref,omitempty"`
	Label         string `json:"label,omitempty"`
	FilePath      string `json:"file_path,omitempty"`
	StartLine     int    `json:"start_line,omitempty"`
	EndLine       int    `json:"end_line,omitempty"`
	Content       string `json:"content,omitempty"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
	TokenEst      int    `json:"token_est,omitempty"`
	Redacted      bool   `json:"redacted,omitempty"`
	Error         string `json:"error,omitempty"`
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func handleEngineKVIndexResolve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Body == nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "error", Error: "request body is required"})
		return
	}
	var reqBody engineKVIndexResolveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&reqBody); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "error", Error: "invalid json: " + err.Error()})
		return
	}
	key := strings.TrimSpace(reqBody.Key)
	sessionID := strings.TrimSpace(reqBody.SessionID)
	projectPath := strings.TrimSpace(reqBody.ProjectPath)
	if projectPath != "" {
		projectPath = filepath.Clean(projectPath)
	}
	repairReason := strings.TrimSpace(reqBody.RepairReason)

	switch {
	case strings.HasPrefix(key, "ctx:"):
		ref := strings.TrimSpace(strings.TrimPrefix(key, "ctx:"))
		if ref == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "error", Key: key, Error: "ctx ref is required"})
			return
		}
		res, err := contextnotes.Fetch([]string{ref}, sessionID, repairReason)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "error", Key: key, Error: err.Error()})
			return
		}
		if len(res.Expired) > 0 {
			_ = contextnotes.ReportKvRepairEvent(contextnotes.ReportEventInput{
				Reason:      repairReason,
				Outcome:     "expired",
				SessionID:   sessionID,
				ProjectPath: projectPath,
				Ref:         ref,
				Detail:      res.Expired[0].Tool,
			})
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{
				Status:     "expired",
				Key:        key,
				Found:      false,
				Expired:    true,
				ExpiredRef: ref,
			})
			return
		}
		if len(res.Notes) == 0 {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{
				Status: "not_found",
				Key:    key,
				Found:  false,
			})
			return
		}
		note := res.Notes[0]
		redacted, types := memory.RedactText(note.Content)
		changed := len(types) > 0 || redacted != note.Content
		sum := sha256.Sum256([]byte(redacted))
		shaHex := hex.EncodeToString(sum[:])
		if repairReason != "" {
			_ = contextnotes.ReportKvRepairEvent(contextnotes.ReportEventInput{
				Reason:      repairReason,
				Outcome:     "success",
				SessionID:   firstNonEmptyStr(sessionID, note.SessionID),
				ProjectPath: firstNonEmptyStr(projectPath, note.ProjectPath),
				Ref:         note.Ref,
				TokenEst:    note.TokenEst,
			})
		}
		_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{
			Status:        "ok",
			Key:           key,
			Found:         true,
			Expired:       false,
			Label:         note.Label,
			Content:       redacted,
			ContentSHA256: shaHex,
			TokenEst:      note.TokenEst,
			Redacted:      changed,
		})

	case strings.HasPrefix(key, "sym:"):
		proj, fqn, ok := strings.Cut(strings.TrimPrefix(key, "sym:"), ":")
		proj = strings.TrimSpace(proj)
		fqn = strings.TrimSpace(fqn)
		if !ok || fqn == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "error", Key: key, Error: "invalid sym key"})
			return
		}
		conn, err := db.IndexReader()
		if err != nil {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "not_found", Key: key, Found: false, Error: err.Error()})
			return
		}
		var query string
		var args []any
		if projectPath != "" {
			query = `SELECT file, COALESCE(project_path,''), COALESCE(fqn,''), name, COALESCE(start_line,0), COALESCE(end_line,0)
				FROM symbols WHERE project_path = ? AND (fqn = ? OR name = ?) ORDER BY fqn = ? DESC, id ASC LIMIT 20`
			args = []any{projectPath, fqn, fqn, fqn}
		} else {
			query = `SELECT file, COALESCE(project_path,''), COALESCE(fqn,''), name, COALESCE(start_line,0), COALESCE(end_line,0)
				FROM symbols WHERE (fqn = ? OR name = ?) ORDER BY fqn = ? DESC, id ASC LIMIT 50`
			args = []any{fqn, fqn, fqn}
		}
		rows, err := conn.QueryContext(r.Context(), query, args...)
		if err != nil {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "not_found", Key: key, Found: false, Error: err.Error()})
			return
		}
		var symFile, symProj, symFQN, symName string
		var sLine, eLine int
		var matched bool
		for rows.Next() {
			var f, p, qn, nm string
			var sl, el int
			if rows.Scan(&f, &p, &qn, &nm, &sl, &el) != nil {
				continue
			}
			if projectPath == "" && proj != "" && safeRepoSlug(p) != proj && p != proj {
				continue
			}
			symFile, symProj, symFQN, symName, sLine, eLine = f, p, qn, nm, sl, el
			matched = true
			break
		}
		rows.Close()
		if !matched {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "not_found", Key: key, Found: false})
			return
		}
		cleanRoot := firstNonEmptyStr(symProj, projectPath)
		if cleanRoot != "" {
			cleanRoot = filepath.Clean(cleanRoot)
		}
		absFile := symFile
		if !filepath.IsAbs(absFile) && cleanRoot != "" {
			absFile = filepath.Join(cleanRoot, absFile)
		}
		absFile = filepath.Clean(absFile)
		var ign *ignorefiles.Matcher
		if cleanRoot != "" && cleanRoot != "." {
			ign = ignorefiles.New(cleanRoot, []string{"node_modules", ".git", "vendor"})
		}
		relPath, skip := isSecretOrIgnoredPath(cleanRoot, absFile, ign)
		if skip {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "not_found", Key: key, Found: false})
			return
		}
		rawBytes, err := os.ReadFile(absFile)
		if err != nil {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "not_found", Key: key, Found: false})
			return
		}
		lines := strings.Split(string(rawBytes), "\n")
		if sLine <= 0 {
			sLine = 1
		}
		if eLine <= 0 || eLine > len(lines) {
			eLine = len(lines)
		}
		if strings.EqualFold(strings.TrimSpace(reqBody.Mode), "lines") {
			if reqBody.StartLine > 0 && reqBody.StartLine > sLine {
				sLine = reqBody.StartLine
			}
			if reqBody.EndLine > 0 && reqBody.EndLine < eLine {
				eLine = reqBody.EndLine
			}
		}
		if sLine < 1 || sLine > len(lines) || eLine < sLine {
			_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{Status: "not_found", Key: key, Found: false})
			return
		}
		rawContent := strings.Join(lines[sLine-1:eLine], "\n")
		redacted, types := memory.RedactText(rawContent)
		changed := len(types) > 0 || redacted != rawContent
		sum := sha256.Sum256([]byte(redacted))
		shaHex := hex.EncodeToString(sum[:])
		_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{
			Status:        "ok",
			Key:           key,
			Found:         true,
			Expired:       false,
			Label:         firstNonEmptyStr(symFQN, fqn, symName),
			FilePath:      relPath,
			StartLine:     sLine,
			EndLine:       eLine,
			Content:       redacted,
			ContentSHA256: shaHex,
			Redacted:      changed,
		})

	default:
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(engineKVIndexResolveResponse{
			Status: "error",
			Key:    key,
			Found:  false,
			Error:  "key must start with ctx: or sym:",
		})
	}
}

type engineKVIndexStatsAPIResponse struct {
	Enabled               bool           `json:"enabled"`
	Connected             bool           `json:"connected"`
	KVHashMapIndex        bool           `json:"kv_hashmap_index"`
	Mode                  string         `json:"mode,omitempty"`
	ActiveTailTurns       int            `json:"active_tail_turns"`
	SpecPrefillPathAPlus  bool           `json:"specprefill_path_a_plus"`
	ServerToolLoop        bool           `json:"server_tool_loop"`
	InlineExpand          bool           `json:"inline_expand"`
	DetachedSSDFraction   float64        `json:"detached_ssd_fraction"`
	EntriesCount          int            `json:"entries_count"`
	MetaBytes             int64          `json:"meta_bytes"`
	MaxEntries            int            `json:"max_entries"`
	MaxMetaBytes          int64          `json:"max_meta_bytes"`
	DetachedSSDBytes      int64          `json:"detached_ssd_bytes"`
	KVIndexHitsPathA      int            `json:"kv_index_hits_path_a"`
	KVIndexHitsPathAPlus  int            `json:"kv_index_hits_path_a_plus"`
	KVIndexHitsPathB      int            `json:"kv_index_hits_path_b"`
	KVIndexMisses         int            `json:"kv_index_misses"`
	KVIndexFallbacksPathA map[string]int `json:"kv_index_fallbacks_to_path_a,omitempty"`
	KVIndexStaleInvals    int            `json:"kv_index_stale_invalidations"`
	KVIndexCyclesBlocked  int            `json:"kv_index_cycles_blocked"`
	KVIndexTokensSaved    int            `json:"kv_index_tokens_saved"`
	AvgHydrationLatencyMs float64        `json:"avg_hydration_latency_ms"`
	Error                 string         `json:"error,omitempty"`
}

type engineKVIndexInvalidateAPIRequest struct {
	engineclient.KVIndexInvalidateRequest
	ProjectPath string `json:"project_path"`
}

type engineKVIndexInvalidateAPIResponse struct {
	Enabled          bool   `json:"enabled"`
	Connected        bool   `json:"connected"`
	Status           string `json:"status"`
	Invalidated      int    `json:"invalidated"`
	EntriesRemaining int    `json:"entries_remaining"`
	Error            string `json:"error,omitempty"`
}

func handleEngineKVIndexStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	kvFlag := flags.Enabled(flags.KeyKVHashMapIndex)
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(engineKVIndexStatsAPIResponse{
			Enabled:        false,
			Connected:      false,
			KVHashMapIndex: kvFlag,
		})
		return
	}
	explicitRepoID := strings.TrimSpace(r.URL.Query().Get("repo_id"))
	client := engineclient.New(cfg)
	stats, err := client.GetKVIndexStats(r.Context(), explicitRepoID)
	resp := engineKVIndexStatsAPIResponse{
		Enabled:               stats.Enabled,
		Connected:             stats.Error == "" && err == nil,
		KVHashMapIndex:        kvFlag,
		Mode:                  stats.Mode,
		ActiveTailTurns:       stats.ActiveTailTurns,
		SpecPrefillPathAPlus:  stats.SpecPrefillPathAPlus,
		ServerToolLoop:        stats.ServerToolLoop,
		InlineExpand:          stats.InlineExpand,
		DetachedSSDFraction:   stats.DetachedSSDFraction,
		EntriesCount:          stats.EntriesCount,
		MetaBytes:             stats.MetaBytes,
		MaxEntries:            stats.MaxEntries,
		MaxMetaBytes:          stats.MaxMetaBytes,
		DetachedSSDBytes:      stats.DetachedSSDBytes,
		KVIndexHitsPathA:      stats.KVIndexHitsPathA,
		KVIndexHitsPathAPlus:  stats.KVIndexHitsPathAPlus,
		KVIndexHitsPathB:      stats.KVIndexHitsPathB,
		KVIndexMisses:         stats.KVIndexMisses,
		KVIndexFallbacksPathA: stats.KVIndexFallbacksPathA,
		KVIndexStaleInvals:    stats.KVIndexStaleInvals,
		KVIndexCyclesBlocked:  stats.KVIndexCyclesBlocked,
		KVIndexTokensSaved:    stats.KVIndexTokensSaved,
		AvgHydrationLatencyMs: stats.AvgHydrationLatencyMs,
		Error:                 stats.Error,
	}
	if err != nil && resp.Error == "" {
		resp.Error = err.Error()
		resp.Connected = false
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleEngineKVIndexInvalidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var reqBody engineKVIndexInvalidateAPIRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&reqBody)
	}
	if strings.TrimSpace(reqBody.RepoID) == "" && strings.TrimSpace(reqBody.ProjectPath) != "" {
		reqBody.RepoID = safeRepoSlug(reqBody.ProjectPath)
	}
	cfg := engineConfigFromSettings()
	if !cfg.Enabled || cfg.BaseURL == "" {
		_ = json.NewEncoder(w).Encode(engineKVIndexInvalidateAPIResponse{
			Enabled:   cfg.Enabled,
			Connected: false,
			Status:    "standalone",
		})
		return
	}
	client := engineclient.New(cfg)
	out, err := client.InvalidateKVIndex(r.Context(), reqBody.KVIndexInvalidateRequest)
	resp := engineKVIndexInvalidateAPIResponse{
		Enabled:          true,
		Connected:        out.Status != "" && err == nil,
		Status:           out.Status,
		Invalidated:      out.Invalidated,
		EntriesRemaining: out.EntriesRemaining,
	}
	if resp.Status == "" {
		resp.Status = "unavailable"
	}
	if err != nil {
		resp.Error = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}
