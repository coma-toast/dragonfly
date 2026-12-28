// Package engineclient provides an optional, standalone-safe HTTP client for
// communicating with Dragonfly Engine (patched oMLX). When disabled or
// unreachable, every method degrades to a clean no-op without blocking core
// Dragonfly functionality.
package engineclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultTimeout          = 5 * time.Second
	defaultFailureThreshold = 3
	defaultCooldown         = 30 * time.Second
)

// Config configures a Dragonfly Engine HTTP client.
type Config struct {
	Enabled          bool
	BaseURL          string
	APIKey           string
	Timeout          time.Duration
	FailureThreshold int
	Cooldown         time.Duration
}

// StatsResponse mirrors the subset of GET /admin/api/ngram/stats used by Dragonfly.
type StatsResponse struct {
	Connected    bool              `json:"connected"`
	Mode         string            `json:"mode"`
	Totals       map[string]any    `json:"totals,omitempty"`
	Repos        []map[string]any  `json:"repos,omitempty"`
	LoadedVocabs map[string]string `json:"loaded_vocabs,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// PrewarmRequest is sent to POST /admin/api/ngram/prewarm.
type PrewarmRequest struct {
	RepoID         string   `json:"repo_id"`
	SessionID      string   `json:"session_id,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	Model          string   `json:"model,omitempty"`
	VocabKey       string   `json:"vocab_key,omitempty"`
	Texts          []string `json:"texts,omitempty"`
	TokenSequences [][]int  `json:"token_sequences,omitempty"`
	Weight         int      `json:"weight,omitempty"`
}

// CompactionSpan is one sanitized text span included in a compaction bundle.
type CompactionSpan struct {
	Text         string `json:"text"`
	SourceKind   string `json:"source_kind,omitempty"`
	Weight       int    `json:"weight,omitempty"`
	FilePathHash string `json:"file_path_hash,omitempty"`
}

// CompactionBundleRequest is sent to POST /admin/api/draft/compaction.
type CompactionBundleRequest struct {
	RepoID    string           `json:"repo_id"`
	SessionID string           `json:"session_id,omitempty"`
	VocabKey  string           `json:"vocab_key,omitempty"`
	Model     string           `json:"model,omitempty"`
	Trigger   string           `json:"trigger,omitempty"`
	Spans     []CompactionSpan `json:"spans"`
}

// CompactionBundleResponse is returned by POST /admin/api/draft/compaction.
type CompactionBundleResponse struct {
	Status         string `json:"status"`
	RepoID         string `json:"repo_id"`
	SessionID      string `json:"session_id"`
	VocabKey       string `json:"vocab_key"`
	SpansIngested  int    `json:"spans_ingested"`
	TokensIngested int    `json:"tokens_ingested"`
	OverlayTokens  int    `json:"overlay_tokens"`
	ActiveOverlays int    `json:"active_overlays"`
}

// CompactionStatsResponse is returned by GET /admin/api/draft/compaction/stats.
type CompactionStatsResponse struct {
	Enabled        bool             `json:"enabled"`
	Tier2Enabled   bool             `json:"tier2_enabled"`
	Scope          string           `json:"scope,omitempty"`
	ActiveOverlays int              `json:"active_overlays"`
	Overlays       []map[string]any `json:"overlays,omitempty"`
	Totals         map[string]any   `json:"totals,omitempty"`
	Tier2          map[string]any   `json:"tier2,omitempty"`
	Error          string           `json:"error,omitempty"`
}

// CompactionRollbackResponse is returned by POST /admin/api/draft/compaction/rollback.
type CompactionRollbackResponse struct {
	Status       string `json:"status"`
	RepoID       string `json:"repo_id,omitempty"`
	Detached     bool   `json:"detached"`
	SpoolCleared bool   `json:"spool_cleared"`
}

// KVIndexStatsResponse mirrors GET /admin/api/cache/kv-index/stats from Dragonfly Engine.
type KVIndexStatsResponse struct {
	Enabled               bool           `json:"enabled"`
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

// KVIndexInvalidateRequest is sent to POST /admin/api/cache/kv-index/invalidate.
type KVIndexInvalidateRequest struct {
	Key       string `json:"key,omitempty"`
	FilePath  string `json:"file_path,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	All       bool   `json:"all,omitempty"`
}

// KVIndexInvalidateResponse is returned by POST /admin/api/cache/kv-index/invalidate.
type KVIndexInvalidateResponse struct {
	Status           string `json:"status"`
	Invalidated      int    `json:"invalidated"`
	EntriesRemaining int    `json:"entries_remaining"`
}

// PrewarmResponse is returned by POST /admin/api/ngram/prewarm.
type PrewarmResponse struct {
	Status          string `json:"status"`
	RepoID          string `json:"repo_id"`
	VocabKey        string `json:"vocab_key"`
	EntriesBefore   int    `json:"entries_before"`
	EntriesAfter    int    `json:"entries_after"`
	EntriesAdded    int    `json:"entries_added"`
	IngestedEntries int    `json:"ingested_entries"`
	TotalEntries    int    `json:"total_entries"`
}

// ResetResponse is returned by POST /admin/api/ngram/stats/reset.
type ResetResponse struct {
	Status      string `json:"status"`
	TablesReset int    `json:"tables_reset"`
}

// Client talks to Dragonfly Engine over HTTP with circuit-breaker protection.
type Client struct {
	cfg  Config
	http *http.Client

	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

// New creates a standalone-safe Dragonfly Engine client.
func New(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = defaultFailureThreshold
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = defaultCooldown
	}
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: cfg.Timeout},
	}
}

// Enabled reports whether Engine integration is enabled and configured.
func (c *Client) Enabled() bool {
	return c != nil && c.cfg.Enabled && c.cfg.BaseURL != ""
}

func (c *Client) circuitOpen(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.openUntil.IsZero() && now.Before(c.openUntil)
}

func (c *Client) recordSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures = 0
	c.openUntil = time.Time{}
}

func shouldTripCircuitBreaker(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError
}

func (c *Client) recordFailure(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures++
	if c.failures >= c.cfg.FailureThreshold {
		shift := min(c.failures-c.cfg.FailureThreshold, 4)
		c.openUntil = now.Add(c.cfg.Cooldown << shift)
	}
}

// GetStats fetches N-gram effectiveness analytics from Dragonfly Engine.
// When disabled, unconfigured, or unreachable, it returns Connected=false and nil error.
func (c *Client) GetStats(ctx context.Context, repoID string) (StatsResponse, error) {
	if !c.Enabled() || c.circuitOpen(time.Now()) {
		return StatsResponse{Connected: false, Mode: "standalone"}, nil
	}
	q := url.Values{}
	q.Set("top_k", "15")
	q.Set("include_recent", "true")
	q.Set("include_disk", "true")
	if repoID != "" {
		q.Set("repo_id", repoID)
	}
	endpoint := c.cfg.BaseURL + "/admin/api/ngram/stats?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return StatsResponse{Connected: false, Mode: "standalone"}, nil
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.recordFailure(time.Now())
		return StatsResponse{Connected: false, Mode: "standalone"}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if shouldTripCircuitBreaker(resp.StatusCode) {
			c.recordFailure(time.Now())
		}
		return StatsResponse{Connected: false, Mode: "standalone"}, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		c.recordFailure(time.Now())
		return StatsResponse{Connected: false, Mode: "standalone"}, nil
	}
	var parsed StatsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		c.recordFailure(time.Now())
		return StatsResponse{Connected: false, Mode: "standalone"}, nil
	}
	c.recordSuccess()
	parsed.Connected = true
	parsed.Mode = "connected"
	return parsed, nil
}

// ResetStats resets dynamic per-repo N-gram analytics counters (and optionally
// clears stored N-gram entries). When disabled or unreachable, it returns an
// empty ResetResponse and nil error.
func (c *Client) ResetStats(ctx context.Context, repoID string, clearEntries bool) (ResetResponse, error) {
	if !c.Enabled() || c.circuitOpen(time.Now()) {
		return ResetResponse{}, nil
	}
	q := url.Values{}
	if repoID != "" {
		q.Set("repo_id", repoID)
	}
	if clearEntries {
		q.Set("clear_entries", "true")
	} else {
		q.Set("clear_entries", "false")
	}
	endpoint := c.cfg.BaseURL + "/admin/api/ngram/stats/reset?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return ResetResponse{}, nil
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.recordFailure(time.Now())
		return ResetResponse{}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if shouldTripCircuitBreaker(resp.StatusCode) {
			c.recordFailure(time.Now())
		}
		return ResetResponse{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		c.recordFailure(time.Now())
		return ResetResponse{}, nil
	}
	var out ResetResponse
	if err := json.Unmarshal(body, &out); err != nil {
		c.recordFailure(time.Now())
		return ResetResponse{}, nil
	}
	c.recordSuccess()
	return out, nil
}

// Prewarm sends non-destructive N-gram seed texts/sequences to Dragonfly Engine.
// When disabled or unreachable, it returns an empty response and nil error.
func (c *Client) Prewarm(ctx context.Context, payload PrewarmRequest) (PrewarmResponse, error) {
	if !c.Enabled() || c.circuitOpen(time.Now()) {
		return PrewarmResponse{}, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return PrewarmResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/admin/api/ngram/prewarm", bytes.NewReader(raw))
	if err != nil {
		return PrewarmResponse{}, nil
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.recordFailure(time.Now())
		return PrewarmResponse{}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if shouldTripCircuitBreaker(resp.StatusCode) {
			c.recordFailure(time.Now())
		}
		return PrewarmResponse{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		c.recordFailure(time.Now())
		return PrewarmResponse{}, nil
	}
	var out PrewarmResponse
	if err := json.Unmarshal(body, &out); err != nil {
		c.recordFailure(time.Now())
		return PrewarmResponse{}, nil
	}
	c.recordSuccess()
	return out, nil
}

// Tokenize asks Dragonfly Engine's /tokenize endpoint to encode prompt text.
// Returns an error only when the caller explicitly requested live tokenization
// and the endpoint failed or was unavailable.
func (c *Client) Tokenize(ctx context.Context, model, prompt string) ([]int, error) {
	if !c.Enabled() || c.circuitOpen(time.Now()) {
		return nil, errors.New("dragonfly engine unavailable")
	}
	payload := map[string]any{
		"prompt":             prompt,
		"add_special_tokens": false,
		"return_token_strs":  false,
	}
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		payload["model"] = trimmed
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/tokenize", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.recordFailure(time.Now())
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if shouldTripCircuitBreaker(resp.StatusCode) {
			c.recordFailure(time.Now())
		}
		return nil, errors.New("tokenize request failed: " + resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		c.recordFailure(time.Now())
		return nil, err
	}
	var parsed struct {
		Tokens []int `json:"tokens"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		c.recordFailure(time.Now())
		return nil, err
	}
	c.recordSuccess()
	return parsed.Tokens, nil
}

// doCompactionRequest sends an HTTP request to a compaction admin endpoint and
// decodes JSON into out. HTTP 403 and 404 do not trip the shared circuit breaker.
func (c *Client) doCompactionRequest(ctx context.Context, method, path string, payload any, out any) (disabled bool, errMsg string) {
	if !c.Enabled() || c.circuitOpen(time.Now()) {
		return false, ""
	}
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return false, err.Error()
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, bodyReader)
	if err != nil {
		return false, ""
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.recordFailure(time.Now())
		return false, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return true, ""
	}
	if resp.StatusCode >= 400 {
		if shouldTripCircuitBreaker(resp.StatusCode) {
			c.recordFailure(time.Now())
		}
		return false, resp.Status
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		c.recordFailure(time.Now())
		return false, err.Error()
	}
	if err := json.Unmarshal(body, out); err != nil {
		c.recordFailure(time.Now())
		return false, err.Error()
	}
	c.recordSuccess()
	return false, ""
}

// PostCompactionBundle sends sanitized context spans to POST /admin/api/draft/compaction.
// HTTP 403/404 returns Status="disabled" without tripping the shared circuit breaker.
func (c *Client) PostCompactionBundle(ctx context.Context, payload CompactionBundleRequest) (CompactionBundleResponse, error) {
	var out CompactionBundleResponse
	disabled, _ := c.doCompactionRequest(ctx, http.MethodPost, "/admin/api/draft/compaction", payload, &out)
	if disabled {
		return CompactionBundleResponse{Status: "disabled"}, nil
	}
	return out, nil
}

// GetCompactionStats fetches compaction draft overlay stats from GET /admin/api/draft/compaction/stats.
// HTTP 403/404 returns Enabled=false without tripping the shared circuit breaker.
func (c *Client) GetCompactionStats(ctx context.Context, repoID string) (CompactionStatsResponse, error) {
	path := "/admin/api/draft/compaction/stats"
	if repoID != "" {
		q := url.Values{}
		q.Set("repo_id", repoID)
		path += "?" + q.Encode()
	}
	var out CompactionStatsResponse
	disabled, errMsg := c.doCompactionRequest(ctx, http.MethodGet, path, nil, &out)
	if disabled {
		return CompactionStatsResponse{Enabled: false}, nil
	}
	if errMsg != "" && out.Error == "" {
		out.Error = errMsg
	}
	return out, nil
}

// RollbackCompaction detaches a compaction overlay and optionally clears its spool via POST /admin/api/draft/compaction/rollback.
// HTTP 403/404 returns Status="disabled" without tripping the shared circuit breaker.
func (c *Client) RollbackCompaction(ctx context.Context, repoID string, clearSpool bool) (CompactionRollbackResponse, error) {
	payload := map[string]any{"clear_spool": clearSpool}
	if repoID != "" {
		payload["repo_id"] = repoID
	}
	var out CompactionRollbackResponse
	disabled, _ := c.doCompactionRequest(ctx, http.MethodPost, "/admin/api/draft/compaction/rollback", payload, &out)
	if disabled {
		return CompactionRollbackResponse{Status: "disabled"}, nil
	}
	return out, nil
}

// GetKVIndexStats fetches KV HashMap index telemetry from GET /admin/api/cache/kv-index/stats.
// HTTP 403/404 returns Enabled=false without tripping the shared circuit breaker.
func (c *Client) GetKVIndexStats(ctx context.Context, repoID string) (KVIndexStatsResponse, error) {
	if !c.Enabled() {
		return KVIndexStatsResponse{Enabled: false}, nil
	}
	if c.circuitOpen(time.Now()) {
		return KVIndexStatsResponse{Enabled: false, Error: "dragonfly engine circuit open"}, nil
	}
	path := "/admin/api/cache/kv-index/stats"
	if repoID != "" {
		q := url.Values{}
		q.Set("repo_id", repoID)
		path += "?" + q.Encode()
	}
	var out KVIndexStatsResponse
	disabled, errMsg := c.doCompactionRequest(ctx, http.MethodGet, path, nil, &out)
	if disabled {
		return KVIndexStatsResponse{Enabled: false}, nil
	}
	if errMsg != "" && out.Error == "" {
		out.Error = errMsg
	}
	return out, nil
}

// InvalidateKVIndex invalidates cached KV HashMap index entries via POST /admin/api/cache/kv-index/invalidate.
// HTTP 403/404 returns Status="disabled" without tripping the shared circuit breaker.
func (c *Client) InvalidateKVIndex(ctx context.Context, req KVIndexInvalidateRequest) (KVIndexInvalidateResponse, error) {
	if !c.Enabled() || c.circuitOpen(time.Now()) {
		return KVIndexInvalidateResponse{}, nil
	}
	var out KVIndexInvalidateResponse
	disabled, errMsg := c.doCompactionRequest(ctx, http.MethodPost, "/admin/api/cache/kv-index/invalidate", req, &out)
	if disabled {
		return KVIndexInvalidateResponse{Status: "disabled"}, nil
	}
	if errMsg != "" {
		return KVIndexInvalidateResponse{}, errors.New(errMsg)
	}
	return out, nil
}

// SoleLoadedModel returns the single loaded model ID from a loaded_vocabs map,
// or an empty string when zero or multiple models are loaded.
func SoleLoadedModel(loadedVocabs map[string]string) string {
	if len(loadedVocabs) != 1 {
		return ""
	}
	for modelID := range loadedVocabs {
		return strings.TrimSpace(modelID)
	}
	return ""
}
