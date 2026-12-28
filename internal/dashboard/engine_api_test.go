package dashboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coma-toast/dragonfly/internal/contextnotes"
	"github.com/coma-toast/dragonfly/internal/db"
	"github.com/coma-toast/dragonfly/internal/engineclient"
	"github.com/coma-toast/dragonfly/internal/flags"
	"github.com/coma-toast/dragonfly/internal/handoff"
	"github.com/coma-toast/dragonfly/internal/indexer"
	"github.com/coma-toast/dragonfly/internal/mcp"
	"github.com/coma-toast/dragonfly/internal/trail"
	"github.com/coma-toast/dragonfly/internal/watcher"
)

// No t.Parallel: mutates db globals, flags snapshot, and engine prewarm hook state.

func TestEngineStatsAndDraftContextStandaloneAndConnected(t *testing.T) {
	h := setupFlagsAPI(t)

	// 1. Standalone (feature_dragonfly_engine=false): zero errors, enabled=false.
	req := httptest.NewRequest(http.MethodGet, "/api/engine/stats", nil)
	req.Host = "127.0.0.1:7830"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var disabledStats engineStatsAPIResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &disabledStats))
	assert.False(t, disabledStats.Enabled)
	assert.False(t, disabledStats.Connected)

	reqDraft := httptest.NewRequest(http.MethodGet, "/api/engine/draft-context?session_id=s1", nil)
	reqDraft.Host = "127.0.0.1:7830"
	recDraft := httptest.NewRecorder()
	h.ServeHTTP(recDraft, reqDraft)
	require.Equal(t, http.StatusOK, recDraft.Code)

	var disabledDraft engineDraftContextResponse
	require.NoError(t, json.Unmarshal(recDraft.Body.Bytes(), &disabledDraft))
	assert.False(t, disabledDraft.Enabled)
	assert.Empty(t, disabledDraft.ASTDraftTexts)

	// 2. Connected mock Dragonfly Engine + feature_dragonfly_engine=true.
	var mu sync.Mutex
	var prewarmPayloads []map[string]any
	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/ngram/stats":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled": true,
				"mode":    "dynamic",
				"totals": map[string]any{
					"entries":            42,
					"hits":               18,
					"accepted_tokens":    64,
					"proposed_tokens":    80,
					"saved_decode_steps": 22,
					"hit_rate":           0.8,
				},
				"loaded_vocabs": map[string]string{"qwen4": "vk_abc"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/ngram/prewarm":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			prewarmPayloads = append(prewarmPayloads, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":           "ok",
				"entries_added":    2,
				"ingested_entries": 2,
				"total_entries":    44,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/ngram/stats/reset":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":       "ok",
				"tables_reset": 1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockEngine.Close()

	require.NoError(t, db.SetSetting("dragonfly_engine_url", mockEngine.URL))
	require.NoError(t, db.SetSetting(flags.KeyDragonflyEngine, "true"))
	flags.Reload()

	// Seed indexed project + session trail.
	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".gitignore"), []byte("ignored.go\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".env"), []byte("SECRET_KEY=hunter2\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "ignored.go"), []byte("package main\nfunc ignoredSecretHelper() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "main.go"), []byte("package main\n\nfunc buildSessionContext() string {\n\treturn \"ok\"\n}\n"), 0o644))

	_, err := db.IndexDB.Exec(
		`INSERT INTO symbols (project_path, file, name, kind, skeleton, start_line, end_line) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		projDir, "main.go", "buildSessionContext", "function", "func buildSessionContext() string", 3, 5,
	)
	require.NoError(t, err)
	trail.Record(trail.Entry{
		SessionID:   "s1",
		Tool:        "capsule",
		Query:       "session context",
		ProjectPath: projDir,
		HitCount:    1,
		TopHits:     []string{trail.HitRef("main.go", "buildSessionContext", 3)},
		At:          time.Now(),
	})

	// Query /api/engine/stats.
	req2 := httptest.NewRequest(http.MethodGet, "/api/engine/stats", nil)
	req2.Host = "127.0.0.1:7830"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)

	var statsResp engineStatsAPIResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &statsResp))
	assert.True(t, statsResp.Enabled)
	assert.True(t, statsResp.Connected)
	assert.Equal(t, "connected", statsResp.Mode)
	assert.Equal(t, "vk_abc", statsResp.LoadedVocabs["qwen4"])

	// Query /api/engine/draft-context.
	reqDraft2 := httptest.NewRequest(http.MethodGet, "/api/engine/draft-context?session_id=s1&project_path="+projDir, nil)
	reqDraft2.Host = "127.0.0.1:7830"
	recDraft2 := httptest.NewRecorder()
	h.ServeHTTP(recDraft2, reqDraft2)
	require.Equal(t, http.StatusOK, recDraft2.Code)

	var draftResp engineDraftContextResponse
	require.NoError(t, json.Unmarshal(recDraft2.Body.Bytes(), &draftResp))
	assert.True(t, draftResp.Enabled)
	assert.NotEmpty(t, draftResp.NgramRepoID)
	require.NotEmpty(t, draftResp.ASTDraftTexts)
	assert.Contains(t, strings.Join(draftResp.ASTDraftTexts, "\n"), "buildSessionContext")

	// 3. Debounced watcher prewarm push excludes .env and .gitignore files.
	restoreDebounce := setEnginePrewarmDebounceForTest(20 * time.Millisecond)
	defer restoreDebounce()
	RegisterEnginePrewarmHook()

	indexer.NotifyIndexCommittedForTest(projDir)
	indexer.NotifyIndexCommittedForTest(projDir)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(prewarmPayloads) == 1
	}, 2*time.Second, 20*time.Millisecond)

	mu.Lock()
	pushed := prewarmPayloads[0]
	mu.Unlock()
	rawJSON, _ := json.Marshal(pushed)
	joined := string(rawJSON)
	assert.Contains(t, joined, "buildSessionContext")
	assert.NotContains(t, joined, "hunter2")
	assert.NotContains(t, joined, "ignoredSecretHelper")

	// 4. Stats with project_path populates project_repo_id + engine_url, prewarm + reset endpoints work.
	reqProjStats := httptest.NewRequest(http.MethodGet, "/api/engine/stats?project_path="+projDir, nil)
	reqProjStats.Host = "127.0.0.1:7830"
	recProjStats := httptest.NewRecorder()
	h.ServeHTTP(recProjStats, reqProjStats)
	require.Equal(t, http.StatusOK, recProjStats.Code)
	var projStatsResp engineStatsAPIResponse
	require.NoError(t, json.Unmarshal(recProjStats.Body.Bytes(), &projStatsResp))
	assert.Equal(t, mockEngine.URL, projStatsResp.EngineURL)
	assert.Equal(t, safeRepoSlug(projDir), projStatsResp.ProjectRepoID)

	reqPrewarm := httptest.NewRequest(http.MethodPost, "/api/engine/prewarm", strings.NewReader(`{"project_path":`+mustJSON(t, projDir)+`}`))
	reqPrewarm.Host = "127.0.0.1:7830"
	recPrewarm := httptest.NewRecorder()
	h.ServeHTTP(recPrewarm, reqPrewarm)
	require.Equal(t, http.StatusOK, recPrewarm.Code)
	var prewarmResp enginePrewarmAPIResponse
	require.NoError(t, json.Unmarshal(recPrewarm.Body.Bytes(), &prewarmResp))
	assert.Equal(t, "ok", prewarmResp.Status)
	assert.True(t, prewarmResp.Connected)
	assert.Equal(t, 44, prewarmResp.TotalEntries)
	assert.GreaterOrEqual(t, prewarmResp.TextsSent, 1)

	reqReset := httptest.NewRequest(http.MethodPost, "/api/engine/reset", strings.NewReader(`{"repo_id":"demo","clear_entries":true}`))
	reqReset.Host = "127.0.0.1:7830"
	recReset := httptest.NewRecorder()
	h.ServeHTTP(recReset, reqReset)
	require.Equal(t, http.StatusOK, recReset.Code)
	var resetResp engineResetResponse
	require.NoError(t, json.Unmarshal(recReset.Body.Bytes(), &resetResp))
	assert.Equal(t, "ok", resetResp.Status)
	assert.True(t, resetResp.Connected)
	assert.Equal(t, 1, resetResp.TablesReset)
}

func serverPortFromURL(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	return port
}

func writeTempOMLXSettings(t *testing.T, port int, apiKey string, tlsEnabled bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	payload := map[string]any{
		"server": map[string]any{"port": port},
		"tls":    map[string]any{"enabled": tlsEnabled, "port": 8443},
		"auth":   map[string]any{"api_key": apiKey},
	}
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func TestEngineAutofillEndpoint(t *testing.T) {
	h := setupFlagsAPI(t)

	const secretKey = "omlx-super-secret-token-xyz"
	var mu sync.Mutex
	statusCode := http.StatusOK
	var seenAuthHeader string

	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		code := statusCode
		seenAuthHeader = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(code)
	}))
	defer mockEngine.Close()

	port := serverPortFromURL(t, mockEngine.URL)
	settingsPath := writeTempOMLXSettings(t, port, secretKey, false)
	t.Setenv("OMLX_SETTINGS_PATH", settingsPath)
	expectedURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	// 1. Unsupported HTTP method returns 405.
	reqMethod := httptest.NewRequest(http.MethodDelete, "/api/engine/autofill", nil)
	reqMethod.Host = "127.0.0.1:7830"
	recMethod := httptest.NewRecorder()
	h.ServeHTTP(recMethod, reqMethod)
	assert.Equal(t, http.StatusMethodNotAllowed, recMethod.Code)

	// 2. GET is read-only: detects running engine and key without writing DB.
	reqGet := httptest.NewRequest(http.MethodGet, "/api/engine/autofill", nil)
	reqGet.Host = "127.0.0.1:7830"
	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, reqGet)
	require.Equal(t, http.StatusOK, recGet.Code)
	assert.NotContains(t, recGet.Body.String(), secretKey)

	var getResp engineAutofillResponse
	require.NoError(t, json.Unmarshal(recGet.Body.Bytes(), &getResp))
	assert.True(t, getResp.Detected)
	assert.True(t, getResp.Running)
	assert.Equal(t, expectedURL, getResp.EngineURL)
	assert.True(t, getResp.HasAPIKey)
	assert.False(t, getResp.FilledURL)
	assert.False(t, getResp.FilledAPIKey)
	assert.Equal(t, "omlx_settings", getResp.Source)
	assert.Empty(t, db.GetSetting("dragonfly_engine_url", ""))
	assert.Empty(t, db.GetSetting("dragonfly_engine_api_key", ""))

	mu.Lock()
	assert.Equal(t, "Bearer "+secretKey, seenAuthHeader)
	mu.Unlock()

	// 3. POST when running (200) fills empty url + api_key without leaking api_key.
	reqPost := httptest.NewRequest(http.MethodPost, "/api/engine/autofill", strings.NewReader(`{}`))
	reqPost.Host = "127.0.0.1:7830"
	recPost := httptest.NewRecorder()
	h.ServeHTTP(recPost, reqPost)
	require.Equal(t, http.StatusOK, recPost.Code)
	assert.NotContains(t, recPost.Body.String(), secretKey)

	var postResp engineAutofillResponse
	require.NoError(t, json.Unmarshal(recPost.Body.Bytes(), &postResp))
	assert.True(t, postResp.Detected)
	assert.True(t, postResp.Running)
	assert.Equal(t, expectedURL, postResp.EngineURL)
	assert.True(t, postResp.HasAPIKey)
	assert.True(t, postResp.FilledURL)
	assert.True(t, postResp.FilledAPIKey)
	assert.Equal(t, expectedURL, db.GetSetting("dragonfly_engine_url", ""))
	assert.Equal(t, secretKey, db.GetSetting("dragonfly_engine_api_key", ""))

	// 4. POST with force=false preserves existing settings; 401 still counts as running.
	require.NoError(t, db.SetSetting("dragonfly_engine_url", "http://127.0.0.1:9999"))
	require.NoError(t, db.SetSetting("dragonfly_engine_api_key", "existing-user-key"))
	mu.Lock()
	statusCode = http.StatusUnauthorized
	mu.Unlock()

	reqNoForce := httptest.NewRequest(http.MethodPost, "/api/engine/autofill", strings.NewReader(`{"force":false}`))
	reqNoForce.Host = "127.0.0.1:7830"
	recNoForce := httptest.NewRecorder()
	h.ServeHTTP(recNoForce, reqNoForce)
	require.Equal(t, http.StatusOK, recNoForce.Code)
	assert.NotContains(t, recNoForce.Body.String(), secretKey)

	var noForceResp engineAutofillResponse
	require.NoError(t, json.Unmarshal(recNoForce.Body.Bytes(), &noForceResp))
	assert.True(t, noForceResp.Detected)
	assert.True(t, noForceResp.Running)
	assert.False(t, noForceResp.FilledURL)
	assert.False(t, noForceResp.FilledAPIKey)
	assert.Equal(t, "http://127.0.0.1:9999", db.GetSetting("dragonfly_engine_url", ""))
	assert.Equal(t, "existing-user-key", db.GetSetting("dragonfly_engine_api_key", ""))

	// 5. POST with force=true overwrites existing settings (also test 403 treated as running).
	mu.Lock()
	statusCode = http.StatusForbidden
	mu.Unlock()

	reqForce := httptest.NewRequest(http.MethodPost, "/api/engine/autofill", strings.NewReader(`{"force":true}`))
	reqForce.Host = "127.0.0.1:7830"
	recForce := httptest.NewRecorder()
	h.ServeHTTP(recForce, reqForce)
	require.Equal(t, http.StatusOK, recForce.Code)
	assert.NotContains(t, recForce.Body.String(), secretKey)

	var forceResp engineAutofillResponse
	require.NoError(t, json.Unmarshal(recForce.Body.Bytes(), &forceResp))
	assert.True(t, forceResp.Detected)
	assert.True(t, forceResp.Running)
	assert.True(t, forceResp.FilledURL)
	assert.True(t, forceResp.FilledAPIKey)
	assert.Equal(t, expectedURL, db.GetSetting("dragonfly_engine_url", ""))
	assert.Equal(t, secretKey, db.GetSetting("dragonfly_engine_api_key", ""))

	// 6. POST when not running does not write settings (even with force=true).
	mockEngine.Close()
	require.NoError(t, db.SetSetting("dragonfly_engine_url", ""))
	require.NoError(t, db.SetSetting("dragonfly_engine_api_key", ""))

	reqDown := httptest.NewRequest(http.MethodPost, "/api/engine/autofill", strings.NewReader(`{"force":true}`))
	reqDown.Host = "127.0.0.1:7830"
	recDown := httptest.NewRecorder()
	h.ServeHTTP(recDown, reqDown)
	require.Equal(t, http.StatusOK, recDown.Code)
	assert.NotContains(t, recDown.Body.String(), secretKey)

	var downResp engineAutofillResponse
	require.NoError(t, json.Unmarshal(recDown.Body.Bytes(), &downResp))
	assert.True(t, downResp.Detected)
	assert.False(t, downResp.Running)
	assert.True(t, downResp.HasAPIKey)
	assert.False(t, downResp.FilledURL)
	assert.False(t, downResp.FilledAPIKey)
	assert.Empty(t, db.GetSetting("dragonfly_engine_url", ""))
	assert.Empty(t, db.GetSetting("dragonfly_engine_api_key", ""))
}

func TestEngineAutofillFallbackWhenSettingsAbsent(t *testing.T) {
	h := setupFlagsAPI(t)

	missingPath := filepath.Join(t.TempDir(), "does-not-exist.json")
	t.Setenv("OMLX_SETTINGS_PATH", missingPath)

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.NotFound(w, r)
	}))
	defer fallbackSrv.Close()

	restoreFallback := setLocalEngineFallbackURLForTest(fallbackSrv.URL)
	defer restoreFallback()

	// Fallback running (401) saves URL on POST.
	req := httptest.NewRequest(http.MethodPost, "/api/engine/autofill", nil)
	req.Host = "127.0.0.1:7830"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp engineAutofillResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Detected)
	assert.True(t, resp.Running)
	assert.Equal(t, fallbackSrv.URL, resp.EngineURL)
	assert.False(t, resp.HasAPIKey)
	assert.True(t, resp.FilledURL)
	assert.False(t, resp.FilledAPIKey)
	assert.Equal(t, "fallback", resp.Source)
	assert.Equal(t, fallbackSrv.URL, db.GetSetting("dragonfly_engine_url", ""))

	// Fallback stopped -> detected=false, running=false, nothing saved.
	fallbackSrv.Close()
	require.NoError(t, db.SetSetting("dragonfly_engine_url", ""))

	req2 := httptest.NewRequest(http.MethodPost, "/api/engine/autofill", nil)
	req2.Host = "127.0.0.1:7830"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)

	var resp2 engineAutofillResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
	assert.False(t, resp2.Detected)
	assert.False(t, resp2.Running)
	assert.Empty(t, resp2.EngineURL)
	assert.False(t, resp2.FilledURL)
	assert.Empty(t, db.GetSetting("dragonfly_engine_url", ""))

	// Default port 8000 when settings.json has port <= 0.
	zeroPortSettings := writeTempOMLXSettings(t, 0, "", false)
	det := detectLocalEngineWith(context.Background(), zeroPortSettings, fallbackSrv.URL)
	assert.True(t, det.Detected)
	assert.Equal(t, "http://127.0.0.1:8000", det.EngineURL)
}

func TestSanitizeCompactionSpans(t *testing.T) {
	resetCompactionDedupForTest()
	defer resetCompactionDedupForTest()

	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".gitignore"), []byte("ignored_dir/\n"), 0o644))

	const openAIKey = "sk-live-1234567890abcdefghijklmnop"
	const jwtTok = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature12345"
	oversized := strings.Repeat("a", 256*1024+1)

	rawSpans := []RawCompactionSpan{
		{RelPath: ".env", Text: "FOO=bar", SourceKind: "file", Weight: 1},
		{RelPath: "certs/server.pem", Text: "PEM DATA", SourceKind: "file", Weight: 1},
		{RelPath: "ignored_dir/data.go", Text: "package ignored", SourceKind: "file", Weight: 1},
		{RelPath: "bin/blob.dat", Text: "abc\x00def", SourceKind: "file", Weight: 1},
		{RelPath: "huge/file.txt", Text: oversized, SourceKind: "file", Weight: 1},
		{RelPath: "pkg/auth.go", Text: "key := \"" + openAIKey + "\"\ntok := \"" + jwtTok + "\"", SourceKind: "file", Weight: 2},
		// Duplicate of the redacted span above for same (session, repo): must be skipped.
		{RelPath: "pkg/auth.go", Text: "key := \"" + openAIKey + "\"\ntok := \"" + jwtTok + "\"", SourceKind: "file", Weight: 2},
	}

	got := SanitizeCompactionSpans(projDir, "sess-1", "repo-1", rawSpans)
	require.Len(t, got, 1)

	expectedSum := sha256.Sum256([]byte("pkg/auth.go"))
	expectedHash := hex.EncodeToString(expectedSum[:])[:8]

	assert.Equal(t, expectedHash, got[0].FilePathHash)
	assert.NotContains(t, got[0].FilePathHash, "pkg/auth.go")
	assert.NotContains(t, got[0].Text, openAIKey)
	assert.NotContains(t, got[0].Text, jwtTok)
	assert.Contains(t, got[0].Text, "[REDACTED:api_key]")
	assert.Contains(t, got[0].Text, "[REDACTED:jwt]")

	// Same text under a different session is not deduplicated.
	gotOtherSess := SanitizeCompactionSpans(projDir, "sess-2", "repo-1", []RawCompactionSpan{
		{RelPath: "pkg/auth.go", Text: "plain safe text", SourceKind: "file", Weight: 1},
	})
	require.Len(t, gotOtherSess, 1)

	// Resetting dedup allows the exact same span again.
	resetCompactionDedupForTest()
	gotAfterReset := SanitizeCompactionSpans(projDir, "sess-1", "repo-1", []RawCompactionSpan{
		{RelPath: "pkg/auth.go", Text: "key := \"" + openAIKey + "\"\ntok := \"" + jwtTok + "\"", SourceKind: "file", Weight: 2},
	})
	require.Len(t, gotAfterReset, 1)

	// Bounded 1024-entry LRU evicts the oldest entry after 1024 additional distinct spans.
	resetCompactionDedupForTest()
	require.Len(t, SanitizeCompactionSpans(projDir, "sess-lru", "repo-1", []RawCompactionSpan{
		{RelPath: "pkg/first.go", Text: "first-lru-entry", SourceKind: "file", Weight: 1},
	}), 1)
	batch := make([]RawCompactionSpan, 1024)
	for i := 0; i < 1024; i++ {
		batch[i] = RawCompactionSpan{RelPath: "pkg/fill.go", Text: fmt.Sprintf("fill-%d", i), SourceKind: "file", Weight: 1}
	}
	require.Len(t, SanitizeCompactionSpans(projDir, "sess-lru", "repo-1", batch), 1024)
	require.Len(t, SanitizeCompactionSpans(projDir, "sess-lru", "repo-1", []RawCompactionSpan{
		{RelPath: "pkg/first.go", Text: "first-lru-entry", SourceKind: "file", Weight: 1},
	}), 1)
}

func TestCompactionEmissionGatingDebounceAndProxyEndpoints(t *testing.T) {
	h := setupFlagsAPI(t)
	resetCompactionDedupForTest()
	defer resetCompactionDedupForTest()

	var engineCalls atomic.Int32
	var mu sync.Mutex
	var capturedBundles []engineclient.CompactionBundleRequest
	var engineOffline atomic.Bool

	var capturedStatsRepos []string
	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if engineOffline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/draft/compaction":
			engineCalls.Add(1)
			var req engineclient.CompactionBundleRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			capturedBundles = append(capturedBundles, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":          "ok",
				"repo_id":         req.RepoID,
				"session_id":      req.SessionID,
				"spans_ingested":  len(req.Spans),
				"tokens_ingested": 24,
				"overlay_tokens":  24,
				"active_overlays": 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/draft/compaction/stats":
			engineCalls.Add(1)
			mu.Lock()
			capturedStatsRepos = append(capturedStatsRepos, r.URL.Query().Get("repo_id"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled":         true,
				"tier2_enabled":   true,
				"scope":           "session",
				"active_overlays": 1,
				"totals":          map[string]any{"spans": 3},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/draft/compaction/rollback":
			engineCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "ok",
				"repo_id":       "demo",
				"detached":      true,
				"spool_cleared": true,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/ngram/stats":
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true, "mode": "dynamic"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockEngine.Close()

	require.NoError(t, db.SetSetting("dragonfly_engine_url", mockEngine.URL))
	projDir := t.TempDir()

	// 1. Invalid JSON returns 400; flags off -> zero HTTP calls from EmitCompactionBundle, ScheduleCompactionBundle, and POST /api/engine/compaction.
	reqBad := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", strings.NewReader(`{not-json`))
	reqBad.Host = "127.0.0.1:7830"
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	require.Equal(t, http.StatusBadRequest, recBad.Code)

	restoreDebounce := setCompactionDebounceForTest(20 * time.Millisecond)
	defer restoreDebounce()

	err := EmitCompactionBundle(context.Background(), projDir, "s-off", "handoff", []RawCompactionSpan{
		{RelPath: "main.go", Text: "package main", SourceKind: "file", Weight: 1},
	})
	require.NoError(t, err)
	ScheduleCompactionBundle(projDir, "s-off", "handoff", []RawCompactionSpan{
		{RelPath: "main.go", Text: "package main", SourceKind: "file", Weight: 1},
	})
	time.Sleep(50 * time.Millisecond)

	reqOff := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", strings.NewReader(`{"project_path":`+mustJSON(t, projDir)+`,"session_id":"s-off","spans":[{"rel_path":"main.go","text":"package main"}]}`))
	reqOff.Host = "127.0.0.1:7830"
	recOff := httptest.NewRecorder()
	h.ServeHTTP(recOff, reqOff)
	require.Equal(t, http.StatusOK, recOff.Code)
	assert.Contains(t, recOff.Body.String(), `"enabled":false`)
	assert.Contains(t, recOff.Body.String(), `"connected":false`)

	// Enable engine flag only, prewarm flag still off -> still zero HTTP calls.
	require.NoError(t, db.SetSetting(flags.KeyDragonflyEngine, "true"))
	flags.Reload()
	err = EmitCompactionBundle(context.Background(), projDir, "s-off2", "handoff", []RawCompactionSpan{
		{RelPath: "main.go", Text: "package main", SourceKind: "file", Weight: 1},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), engineCalls.Load())

	// 2. Enable both KeyDragonflyEngine and KeyCompactionDraftPrewarm -> burst coalesces to 1 call.
	require.NoError(t, db.SetSetting(flags.KeyCompactionDraftPrewarm, "true"))
	require.NoError(t, db.SetSetting(flags.KeyCompactionDraftTier2, "true"))
	flags.Reload()

	ScheduleCompactionBundle(projDir, "s-burst", "compaction", []RawCompactionSpan{
		{RelPath: "a.go", Text: "func first() {}", SourceKind: "file", Weight: 1},
	})
	ScheduleCompactionBundle(projDir, "s-burst", "compaction", []RawCompactionSpan{
		{RelPath: "b.go", Text: "func second() {}", SourceKind: "file", Weight: 1},
	})

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(capturedBundles) == 1
	}, 2*time.Second, 10*time.Millisecond)
	mu.Lock()
	assert.Len(t, capturedBundles[0].Spans, 2)
	mu.Unlock()

	// 3. Dashboard endpoints: /api/engine/stats includes new flags; /api/engine/compaction, /stats, /rollback proxy cleanly.
	reqStats := httptest.NewRequest(http.MethodGet, "/api/engine/stats", nil)
	reqStats.Host = "127.0.0.1:7830"
	recStats := httptest.NewRecorder()
	h.ServeHTTP(recStats, reqStats)
	require.Equal(t, http.StatusOK, recStats.Code)
	var engStats engineStatsAPIResponse
	require.NoError(t, json.Unmarshal(recStats.Body.Bytes(), &engStats))
	assert.True(t, engStats.CompactionDraftPrewarm)
	assert.True(t, engStats.CompactionDraftTier2)

	reqCStatsAll := httptest.NewRequest(http.MethodGet, "/api/engine/compaction/stats?project_path="+url.QueryEscape(projDir), nil)
	reqCStatsAll.Host = "127.0.0.1:7830"
	recCStatsAll := httptest.NewRecorder()
	h.ServeHTTP(recCStatsAll, reqCStatsAll)
	require.Equal(t, http.StatusOK, recCStatsAll.Code)

	reqCStats := httptest.NewRequest(http.MethodGet, "/api/engine/compaction/stats?repo_id=demo", nil)
	reqCStats.Host = "127.0.0.1:7830"
	recCStats := httptest.NewRecorder()
	h.ServeHTTP(recCStats, reqCStats)
	require.Equal(t, http.StatusOK, recCStats.Code)
	assert.Contains(t, recCStats.Body.String(), `"compaction_draft_prewarm":true`)
	assert.Contains(t, recCStats.Body.String(), `"compaction_draft_tier2":true`)
	mu.Lock()
	assert.Equal(t, []string{"", "demo"}, capturedStatsRepos)
	mu.Unlock()

	reqRollback := httptest.NewRequest(http.MethodPost, "/api/engine/compaction/rollback", strings.NewReader(`{"repo_id":"demo","clear_spool":true}`))
	reqRollback.Host = "127.0.0.1:7830"
	recRollback := httptest.NewRecorder()
	h.ServeHTTP(recRollback, reqRollback)
	require.Equal(t, http.StatusOK, recRollback.Code)
	assert.Contains(t, recRollback.Body.String(), `"detached":true`)

	// 4. Offline engine fails open cleanly.
	engineOffline.Store(true)
	err = EmitCompactionBundle(context.Background(), projDir, "s-offline", "compaction", []RawCompactionSpan{
		{RelPath: "c.go", Text: "func offlineSafe() {}", SourceKind: "file", Weight: 1},
	})
	require.NoError(t, err)

	reqOffline := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", strings.NewReader(`{"project_path":`+mustJSON(t, projDir)+`,"session_id":"s-offline2","spans":[{"rel_path":"d.go","text":"func d() {}"}]}`))
	reqOffline.Host = "127.0.0.1:7830"
	recOffline := httptest.NewRecorder()
	h.ServeHTTP(recOffline, reqOffline)
	require.Equal(t, http.StatusOK, recOffline.Code)
	assert.Contains(t, recOffline.Body.String(), `"connected":false`)

	// 5. Empty project_path and repo_id still emit a non-empty fallback repo_id.
	engineOffline.Store(false)
	mu.Lock()
	capturedBundles = nil
	mu.Unlock()
	err = EmitCompactionBundle(context.Background(), "", "sess-fallback", "compaction", []RawCompactionSpan{
		{Text: "fallback span one", SourceKind: "message", Weight: 1},
	})
	require.NoError(t, err)
	reqEmptyRepo := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", strings.NewReader(`{"session_id":"","spans":[{"text":"fallback span two"}]}`))
	reqEmptyRepo.Host = "127.0.0.1:7830"
	recEmptyRepo := httptest.NewRecorder()
	h.ServeHTTP(recEmptyRepo, reqEmptyRepo)
	require.Equal(t, http.StatusOK, recEmptyRepo.Code)
	mu.Lock()
	require.Len(t, capturedBundles, 2)
	assert.True(t, strings.HasPrefix(capturedBundles[0].RepoID, "session-"))
	assert.Equal(t, "default", capturedBundles[1].RepoID)
	mu.Unlock()
}

func TestCompactionBundleHooksEndToEnd(t *testing.T) {
	h := setupFlagsAPI(t)
	t.Cleanup(watcher.StopAll)
	resetCompactionDedupForTest()
	defer resetCompactionDedupForTest()
	restoreDebounce := setCompactionDebounceForTest(20 * time.Millisecond)
	defer restoreDebounce()

	origMCPCfg := mcp.GetConfig()
	mcp.SetConfig(mcp.ServerConfig{ActiveTier: mcp.TierComplete})
	t.Cleanup(func() { mcp.SetConfig(origMCPCfg) })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hs := handoff.New(ctx, nil)
	t.Cleanup(func() {
		contextnotes.SetCompactionHook(nil)
		handoff.SetCompactionHook(nil)
		mcp.SetCompactionHook(nil)
	})
	RegisterCompactionBundleHooks()

	var engineCalls atomic.Int32
	var engineOffline atomic.Bool
	var mu sync.Mutex
	var captured []engineclient.CompactionBundleRequest

	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if engineOffline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/admin/api/draft/compaction" {
			engineCalls.Add(1)
			var req engineclient.CompactionBundleRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":          "ok",
				"repo_id":         req.RepoID,
				"session_id":      req.SessionID,
				"spans_ingested":  len(req.Spans),
				"tokens_ingested": 32,
				"overlay_tokens":  32,
				"active_overlays": 1,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockEngine.Close()

	require.NoError(t, db.SetSetting("dragonfly_engine_url", mockEngine.URL))

	projDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".gitignore"), []byte("ignored_dir/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".env"), []byte("DB_PASS=supersecret\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(projDir, "svc"), 0o755))
	authPath := filepath.Join(projDir, "svc", "auth.go")
	require.NoError(t, os.WriteFile(authPath, []byte("package svc\n\nfunc VerifyToken(tok string) bool {\n\treturn len(tok) > 0\n}\n"), 0o644))
	_, _, _, err = indexer.IndexFile(authPath, projDir)
	require.NoError(t, err)

	const openAIKey = "sk-live-1234567890abcdefghijklmnop"
	const jwtTok = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature12345"

	mcpHandler := mcp.NewHandler()
	callStoreContext := func(sess, content, label, kind string, tags any) {
		t.Helper()
		args := map[string]any{
			"session_id":   sess,
			"content":      content,
			"label":        label,
			"project_path": projDir,
		}
		if kind != "" {
			args["kind"] = kind
		}
		if tags != nil {
			args["tags"] = tags
		}
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "store_context", "arguments": args},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mcpHandler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	}

	// 1. Flags off -> zero HTTP calls across all hook sources and mock pi-ade payload.
	callStoreContext("sess-off-mcp", "off mcp content", "off-mcp", "", nil)
	_, err = contextnotes.StoreOffload("sess-off-offload", projDir, "off offload content", "get_file_context", map[string]any{"file": "svc/auth.go"}, "svc/auth.go")
	require.NoError(t, err)
	offNote, err := contextnotes.Store("sess-off-edit", "line1\nline2 remove me for tokens\nline3", "off-edit", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	_, err = contextnotes.Edit(contextnotes.EditInput{Action: contextnotes.EditDelete, Ref: offNote.Ref, StartLine: 2, EndLine: 2}, nil)
	require.NoError(t, err)

	hOff, err := hs.Create(ctx, handoff.CreateRequest{
		SessionID:   "parent-off",
		ProjectPath: projDir,
		Brief:       "off brief",
		Pointers:    []handoff.PointerInput{{Key: "svc/auth.go|VerifyToken", Note: "auth check"}},
	})
	require.NoError(t, err)
	oOff, err := hs.Open(ctx, handoff.OpenRequest{Handoff: hOff.Ref, ProjectPath: projDir})
	require.NoError(t, err)
	_, err = hs.Complete(ctx, handoff.CompleteRequest{SessionID: oOff.SessionID, ProjectPath: projDir, Content: "off complete content"})
	require.NoError(t, err)

	piPayload := map[string]any{
		"project_path": projDir,
		"session_id":   "sess-pi-compact",
		"trigger":      "compact",
		"spans": []RawCompactionSpan{
			{RelPath: "", Text: "user: check " + openAIKey, SourceKind: "message", Weight: 1},
			{RelPath: ".env", Text: "DB_PASS=supersecret", SourceKind: "read_file", Weight: 1},
			{RelPath: "svc/auth.go", Text: "VerifyToken jwt=" + jwtTok, SourceKind: "modified_file", Weight: 2},
		},
	}
	piBytes, err := json.Marshal(piPayload)
	require.NoError(t, err)
	reqPiOff := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", bytes.NewReader(piBytes))
	reqPiOff.Host = "127.0.0.1:7830"
	recPiOff := httptest.NewRecorder()
	h.ServeHTTP(recPiOff, reqPiOff)
	require.Equal(t, http.StatusOK, recPiOff.Code)
	assert.Contains(t, recPiOff.Body.String(), `"enabled":false`)

	time.Sleep(60 * time.Millisecond)
	assert.Equal(t, int32(0), engineCalls.Load(), "zero engine calls expected while compaction_draft_prewarm is off")

	// 2. Enable feature_dragonfly_engine + compaction_draft_prewarm.
	require.NoError(t, db.SetSetting(flags.KeyDragonflyEngine, "true"))
	require.NoError(t, db.SetSetting(flags.KeyCompactionDraftPrewarm, "true"))
	flags.Reload()

	// 2a. MCP store_context: kv_repair skipped (by kind and by tag); normal store_context emitted & redacted.
	callStoreContext("sess-kv-skip-kind", "kv archive noise", "kv1", contextnotes.KindKvRepair, nil)
	callStoreContext("sess-kv-skip-tag", "kv archive tag noise", "kv2", "", []string{contextnotes.TagKvRepair})
	callStoreContext("sess-mcp-on", "design token="+openAIKey+" jwt="+jwtTok, "auth-design", "", []string{"design"})

	// 2b. StoreOffload: .env skipped, safe path emits with 8-char hash + redaction.
	_, err = contextnotes.StoreOffload("sess-offload-env", projDir, "DB_PASS=supersecret", "get_file_context", map[string]any{"file": ".env"}, ".env")
	require.NoError(t, err)
	_, err = contextnotes.StoreOffload("sess-offload-on", projDir, "offload key="+openAIKey, "get_file_context", map[string]any{"file": "svc/auth.go"}, "svc/auth.go")
	require.NoError(t, err)

	// 2c. contextnotes.Edit: TokensReclaimed > 0 emits pruned region + retained summary.
	editNote, err := contextnotes.Store("sess-edit-on",
		"retained header summary\npruned secret region "+openAIKey+" "+strings.Repeat("padding ", 12)+"\nretained footer",
		"edit-note", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	editRes, err := contextnotes.Edit(contextnotes.EditInput{
		Action:    contextnotes.EditDelete,
		Ref:       editNote.Ref,
		StartLine: 2,
		EndLine:   2,
	}, nil)
	require.NoError(t, err)
	require.Greater(t, editRes.TokensReclaimed, 0)

	// 2d. Handoff Open (child session_id, weight=2 pointer skeleton/file + weight=1 brief)
	// and Complete (parent session_id, result content + modified pointer snippets).
	hOn, err := hs.Create(ctx, handoff.CreateRequest{
		SessionID:   "parent-on",
		ProjectPath: projDir,
		Brief:       "Trace VerifyToken handling",
		Pointers:    []handoff.PointerInput{{Key: "svc/auth.go|VerifyToken", Note: "verify"}},
	})
	require.NoError(t, err)
	oOn, err := hs.Open(ctx, handoff.OpenRequest{Handoff: hOn.Ref, ProjectPath: projDir})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(authPath, []byte("package svc\n\nfunc VerifyToken(tok string) bool {\n\t// updated\n\treturn tok != \"\" && len(tok) > 3\n}\n"), 0o644))
	_, err = hs.Complete(ctx, handoff.CompleteRequest{
		SessionID:    oOn.SessionID,
		ProjectPath:  projDir,
		Content:      "Updated VerifyToken with jwt=" + jwtTok,
		Summary:      "Updated VerifyToken",
		ChangedFiles: []string{"svc/auth.go", ".env"},
	})
	require.NoError(t, err)

	// Wait for debounced hook bundles for all active sessions.
	wantSessions := []string{"sess-mcp-on", "sess-offload-on", "sess-edit-on", string(oOn.SessionID), "parent-on"}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		seen := map[string]bool{}
		for _, b := range captured {
			seen[b.SessionID] = true
		}
		for _, s := range wantSessions {
			if !seen[s] {
				return false
			}
		}
		return true
	}, 3*time.Second, 20*time.Millisecond)

	mu.Lock()
	bySess := map[string]engineclient.CompactionBundleRequest{}
	for _, b := range captured {
		bySess[b.SessionID] = b
		assert.NotContains(t, b.SessionID, "sess-kv-skip")
		assert.NotEqual(t, "sess-offload-env", b.SessionID)
	}
	mu.Unlock()

	expectedAuthSum := sha256.Sum256([]byte("svc/auth.go"))
	expectedAuthHash := hex.EncodeToString(expectedAuthSum[:])[:8]

	// Assert MCP store_context bundle.
	mcpBundle := bySess["sess-mcp-on"]
	require.NotEmpty(t, mcpBundle.Spans)
	assert.Contains(t, mcpBundle.Spans[0].Text, "[REDACTED:api_key]")
	assert.Contains(t, mcpBundle.Spans[0].Text, "[REDACTED:jwt]")
	assert.NotContains(t, mcpBundle.Spans[0].Text, openAIKey)
	assert.NotContains(t, mcpBundle.Spans[0].Text, jwtTok)

	// Assert StoreOffload bundle.
	offBundle := bySess["sess-offload-on"]
	require.Len(t, offBundle.Spans, 1)
	assert.Equal(t, expectedAuthHash, offBundle.Spans[0].FilePathHash)
	assert.Contains(t, offBundle.Spans[0].Text, "[REDACTED:api_key]")
	assert.NotContains(t, offBundle.Spans[0].Text, openAIKey)

	// Assert Edit bundle includes pruned region + retained summary.
	editBundle := bySess["sess-edit-on"]
	var editJoined []string
	for _, sp := range editBundle.Spans {
		editJoined = append(editJoined, sp.Text)
		assert.NotContains(t, sp.Text, openAIKey)
	}
	editAll := strings.Join(editJoined, "\n")
	assert.Contains(t, editAll, "pruned secret region")
	assert.Contains(t, editAll, "[REDACTED:api_key]")
	assert.Contains(t, editAll, "retained header summary")

	// Assert handoff.Open child bundle (weight=2 pointer + weight=1 brief).
	openBundle := bySess[string(oOn.SessionID)]
	var sawPtrW2, sawBriefW1 bool
	for _, sp := range openBundle.Spans {
		if sp.Weight == 2 && strings.Contains(sp.Text, "VerifyToken") {
			sawPtrW2 = true
			assert.Equal(t, expectedAuthHash, sp.FilePathHash)
		}
		if sp.Weight == 1 && strings.Contains(sp.Text, "Trace VerifyToken handling") {
			sawBriefW1 = true
		}
	}
	assert.True(t, sawPtrW2, "expected weight=2 pointer span for child session")
	assert.True(t, sawBriefW1, "expected weight=1 brief span for child session")

	// Assert handoff.Complete parent bundle (result content + modified pointer snippet, .env stripped).
	completeBundle := bySess["parent-on"]
	var sawResult, sawModifiedPtr bool
	for _, sp := range completeBundle.Spans {
		assert.NotContains(t, sp.Text, jwtTok)
		assert.NotContains(t, sp.Text, "supersecret")
		if strings.Contains(sp.Text, "Updated VerifyToken") && strings.Contains(sp.Text, "[REDACTED:jwt]") {
			sawResult = true
		}
		if sp.FilePathHash == expectedAuthHash && strings.Contains(sp.Text, "len(tok) > 3") {
			sawModifiedPtr = true
		}
	}
	assert.True(t, sawResult, "expected redacted result content for parent session")
	assert.True(t, sawModifiedPtr, "expected modified pointer snippet for parent session")

	// 2e. Mock handleSessionBeforeCompact payload -> .env stripped, sk-live & JWT redacted, SHA-256 deduped.
	reqPiOn := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", bytes.NewReader(piBytes))
	reqPiOn.Host = "127.0.0.1:7830"
	recPiOn := httptest.NewRecorder()
	h.ServeHTTP(recPiOn, reqPiOn)
	require.Equal(t, http.StatusOK, recPiOn.Code)
	var piResp engineCompactionAPIResponse
	require.NoError(t, json.Unmarshal(recPiOn.Body.Bytes(), &piResp))
	assert.Equal(t, "ok", piResp.Status)
	assert.Equal(t, 2, piResp.SpansIngested)

	mu.Lock()
	lastPi := captured[len(captured)-1]
	mu.Unlock()
	assert.Equal(t, "compact", lastPi.Trigger)
	require.Len(t, lastPi.Spans, 2)
	assert.Equal(t, 1, lastPi.Spans[0].Weight)
	assert.Contains(t, lastPi.Spans[0].Text, "[REDACTED:api_key]")
	assert.NotContains(t, lastPi.Spans[0].Text, openAIKey)
	assert.Equal(t, 2, lastPi.Spans[1].Weight)
	assert.Equal(t, expectedAuthHash, lastPi.Spans[1].FilePathHash)
	assert.Contains(t, lastPi.Spans[1].Text, "[REDACTED:jwt]")
	assert.NotContains(t, lastPi.Spans[1].Text, jwtTok)

	// Repeat exact same pi-ade payload -> SHA-256 dedup produces empty status and zero new engine calls.
	beforeDedup := engineCalls.Load()
	reqPiDup := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", bytes.NewReader(piBytes))
	reqPiDup.Host = "127.0.0.1:7830"
	recPiDup := httptest.NewRecorder()
	h.ServeHTTP(recPiDup, reqPiDup)
	require.Equal(t, http.StatusOK, recPiDup.Code)
	assert.Contains(t, recPiDup.Body.String(), `"status":"empty"`)
	assert.Equal(t, beforeDedup, engineCalls.Load())

	// 3. Offline engine fails open across hooks and endpoint.
	engineOffline.Store(true)
	_, err = contextnotes.StoreOffload("sess-offline-hook", projDir, "safe offline offload", "get_file_context", map[string]any{"file": "svc/auth.go"}, "svc/auth.go")
	require.NoError(t, err)
	time.Sleep(60 * time.Millisecond)

	reqPiOffline := httptest.NewRequest(http.MethodPost, "/api/engine/compaction", strings.NewReader(`{"project_path":`+mustJSON(t, projDir)+`,"session_id":"sess-pi-offline","trigger":"compact","spans":[{"rel_path":"svc/auth.go","text":"func offlinePi() {}","weight":1}]}`))
	reqPiOffline.Host = "127.0.0.1:7830"
	recPiOffline := httptest.NewRecorder()
	h.ServeHTTP(recPiOffline, reqPiOffline)
	require.Equal(t, http.StatusOK, recPiOffline.Code)
	assert.Contains(t, recPiOffline.Body.String(), `"connected":false`)
}

func TestKVIndexResolveAndProxyEndpoints(t *testing.T) {
	h := setupFlagsAPI(t)

	const openAIKey = "sk-live-1234567890abcdefghijklmnop"
	var engineCalls atomic.Int32
	var engineOffline atomic.Bool
	var mu sync.Mutex
	var capturedStatsRepos []string
	var capturedInvalidations []engineclient.KVIndexInvalidateRequest

	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if engineOffline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/cache/kv-index/stats":
			engineCalls.Add(1)
			mu.Lock()
			capturedStatsRepos = append(capturedStatsRepos, r.URL.Query().Get("repo_id"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(engineclient.KVIndexStatsResponse{
				Enabled:               true,
				Mode:                  "path_a_plus",
				ActiveTailTurns:       4,
				SpecPrefillPathAPlus:  true,
				ServerToolLoop:        true,
				InlineExpand:          false,
				DetachedSSDFraction:   0.2,
				EntriesCount:          12,
				MetaBytes:             2048,
				MaxEntries:            1000,
				MaxMetaBytes:          65536,
				DetachedSSDBytes:      4096,
				KVIndexHitsPathA:      5,
				KVIndexHitsPathAPlus:  3,
				KVIndexHitsPathB:      1,
				KVIndexMisses:         2,
				KVIndexFallbacksPathA: map[string]int{"expired": 1},
				KVIndexStaleInvals:    4,
				KVIndexCyclesBlocked:  1,
				KVIndexTokensSaved:    900,
				AvgHydrationLatencyMs: 1.75,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/cache/kv-index/invalidate":
			engineCalls.Add(1)
			var req engineclient.KVIndexInvalidateRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			capturedInvalidations = append(capturedInvalidations, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(engineclient.KVIndexInvalidateResponse{
				Status:           "ok",
				Invalidated:      2,
				EntriesRemaining: 10,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockEngine.Close()

	require.NoError(t, db.SetSetting("dragonfly_engine_url", mockEngine.URL))

	// 1. Standalone / flags off: proxies return disabled/standalone with zero HTTP calls.
	reqStatsOff := httptest.NewRequest(http.MethodGet, "/api/engine/kv-index/stats", nil)
	reqStatsOff.Host = "127.0.0.1:7830"
	recStatsOff := httptest.NewRecorder()
	h.ServeHTTP(recStatsOff, reqStatsOff)
	require.Equal(t, http.StatusOK, recStatsOff.Code)
	assert.Contains(t, recStatsOff.Body.String(), `"enabled":false`)
	assert.Contains(t, recStatsOff.Body.String(), `"connected":false`)

	reqInvOff := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/invalidate", strings.NewReader(`{"all":true}`))
	reqInvOff.Host = "127.0.0.1:7830"
	recInvOff := httptest.NewRecorder()
	h.ServeHTTP(recInvOff, reqInvOff)
	require.Equal(t, http.StatusOK, recInvOff.Code)
	assert.Contains(t, recInvOff.Body.String(), `"status":"standalone"`)
	assert.Equal(t, int32(0), engineCalls.Load())

	// 2. Enable Engine + KVHashMapIndex flag and verify stats + invalidate proxies.
	require.NoError(t, db.SetSetting(flags.KeyDragonflyEngine, "true"))
	require.NoError(t, db.SetSetting(flags.KeyKVHashMapIndex, "true"))
	flags.Reload()

	reqStats := httptest.NewRequest(http.MethodGet, "/api/engine/kv-index/stats?repo_id=demo", nil)
	reqStats.Host = "127.0.0.1:7830"
	recStats := httptest.NewRecorder()
	h.ServeHTTP(recStats, reqStats)
	require.Equal(t, http.StatusOK, recStats.Code)
	var statsBody map[string]any
	require.NoError(t, json.Unmarshal(recStats.Body.Bytes(), &statsBody))
	assert.Equal(t, true, statsBody["enabled"])
	assert.Equal(t, true, statsBody["connected"])
	assert.Equal(t, "path_a_plus", statsBody["mode"])
	assert.Equal(t, float64(5), statsBody["kv_index_hits_path_a"])
	assert.Equal(t, float64(3), statsBody["kv_index_hits_path_a_plus"])
	assert.Equal(t, float64(900), statsBody["kv_index_tokens_saved"])
	mu.Lock()
	assert.Equal(t, []string{"demo"}, capturedStatsRepos)
	mu.Unlock()

	reqInv := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/invalidate", strings.NewReader(`{"file_path":"svc/auth.go","repo_id":"demo"}`))
	reqInv.Host = "127.0.0.1:7830"
	recInv := httptest.NewRecorder()
	h.ServeHTTP(recInv, reqInv)
	require.Equal(t, http.StatusOK, recInv.Code)
	var invBody map[string]any
	require.NoError(t, json.Unmarshal(recInv.Body.Bytes(), &invBody))
	assert.Equal(t, "ok", invBody["status"])
	assert.Equal(t, true, invBody["connected"])
	assert.Equal(t, float64(2), invBody["invalidated"])
	mu.Lock()
	require.Len(t, capturedInvalidations, 1)
	assert.Equal(t, "svc/auth.go", capturedInvalidations[0].FilePath)
	assert.Equal(t, "demo", capturedInvalidations[0].RepoID)
	mu.Unlock()

	// 3. POST /api/engine/kv-index/resolve validation, ctx:* with redaction + SHA-256, and ExpiredRef tombstone + kv_repair event.
	reqInvalid := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/resolve", strings.NewReader(`{"key":"bad-key"}`))
	reqInvalid.Host = "127.0.0.1:7830"
	recInvalid := httptest.NewRecorder()
	h.ServeHTTP(recInvalid, reqInvalid)
	assert.Equal(t, http.StatusBadRequest, recInvalid.Code)

	projDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	storedNote, err := contextnotes.Store("sess-resolve", "secret="+openAIKey+"\nline two", "resolve-note", projDir, nil, "", nil, nil)
	require.NoError(t, err)

	reqCtx := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/resolve", strings.NewReader(fmt.Sprintf(
		`{"key":"ctx:%s","session_id":"sess-resolve","project_path":%s,"mode":"full","repair_reason":"cache_miss"}`,
		storedNote.Ref, mustJSON(t, projDir),
	)))
	reqCtx.Host = "127.0.0.1:7830"
	recCtx := httptest.NewRecorder()
	h.ServeHTTP(recCtx, reqCtx)
	require.Equal(t, http.StatusOK, recCtx.Code)

	var ctxBody map[string]any
	require.NoError(t, json.Unmarshal(recCtx.Body.Bytes(), &ctxBody))
	assert.Equal(t, "ok", ctxBody["status"])
	assert.Equal(t, true, ctxBody["found"])
	assert.Equal(t, false, ctxBody["expired"])
	assert.Equal(t, "resolve-note", ctxBody["label"])
	assert.Equal(t, true, ctxBody["redacted"])
	ctxContent, _ := ctxBody["content"].(string)
	assert.NotContains(t, ctxContent, openAIKey)
	assert.Contains(t, ctxContent, "[REDACTED:api_key]")
	ctxSum := sha256.Sum256([]byte(ctxContent))
	assert.Equal(t, hex.EncodeToString(ctxSum[:]), ctxBody["content_sha256"])

	kvStats := contextnotes.KvRepairDashboardStatsFor(projDir, 30)
	assert.GreaterOrEqual(t, kvStats.CacheMissSignals30d, 1)
	assert.GreaterOrEqual(t, kvStats.RepairsTotal30d, 1)

	// Expired offload note returns ExpiredRef tombstone and logs outcome='expired'.
	require.NoError(t, db.SetSetting("context_offload_max_tokens_global", "300"))
	expText := strings.Repeat("word ", 120)
	expNote, err := contextnotes.StoreOffload("sess-exp", projDir, expText, "get_file_context", map[string]any{"file": "svc/auth.go"}, "svc/auth.go")
	require.NoError(t, err)
	_, err = contextnotes.StoreOffload("sess-exp", projDir, expText, "get_file_context", nil, "svc/b.go")
	require.NoError(t, err)
	_, err = contextnotes.StoreOffload("sess-exp", projDir, expText, "get_file_context", nil, "svc/c.go")
	require.NoError(t, err)

	reqExp := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/resolve", strings.NewReader(fmt.Sprintf(
		`{"key":"ctx:%s","session_id":"sess-exp","project_path":%s,"repair_reason":"cache_miss"}`,
		expNote.Ref, mustJSON(t, projDir),
	)))
	reqExp.Host = "127.0.0.1:7830"
	recExp := httptest.NewRecorder()
	h.ServeHTTP(recExp, reqExp)
	require.Equal(t, http.StatusOK, recExp.Code)
	var expBody map[string]any
	require.NoError(t, json.Unmarshal(recExp.Body.Bytes(), &expBody))
	assert.Equal(t, "expired", expBody["status"])
	assert.Equal(t, false, expBody["found"])
	assert.Equal(t, true, expBody["expired"])
	assert.Equal(t, expNote.Ref, expBody["expired_ref"])

	var outcome string
	require.NoError(t, db.ContextDB.QueryRow(`SELECT outcome FROM kv_repair_events WHERE ref = ? ORDER BY id DESC LIMIT 1`, expNote.Ref).Scan(&outcome))
	assert.Equal(t, "expired", outcome)

	// 4. sym:<proj>:<fqn> resolves full and line-narrowed source with redaction + SHA-256, and rejects secret/ignored paths.
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".gitignore"), []byte("ignored.go\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, ".env"), []byte("API_SECRET=hunter2\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "ignored.go"), []byte("package main\nfunc IgnoredSecret() {}\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(projDir, "svc"), 0o755))
	authPath := filepath.Join(projDir, "svc", "auth.go")
	require.NoError(t, os.WriteFile(authPath, []byte("package svc\n\nfunc VerifyToken() string {\n\tkey := \""+openAIKey+"\"\n\treturn key\n}\n"), 0o644))
	_, _, _, err = indexer.IndexFile(authPath, projDir)
	require.NoError(t, err)

	// Seed secret and ignored rows into symbols directly to verify resolve rejects them.
	_, err = db.IndexDB.Exec(
		`INSERT INTO symbols (project_path, file, name, kind, fqn, start_line, end_line) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		projDir, ".env", "EnvSecret", "variable", ".env.EnvSecret", 1, 1,
	)
	require.NoError(t, err)
	_, err = db.IndexDB.Exec(
		`INSERT INTO symbols (project_path, file, name, kind, fqn, start_line, end_line) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		projDir, "ignored.go", "IgnoredSecret", "function", "ignored.go.IgnoredSecret", 2, 2,
	)
	require.NoError(t, err)

	repoSlug := safeRepoSlug(projDir)
	reqSymFull := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/resolve", strings.NewReader(fmt.Sprintf(
		`{"key":"sym:%s:auth.go.VerifyToken","mode":"full"}`, repoSlug,
	)))
	reqSymFull.Host = "127.0.0.1:7830"
	recSymFull := httptest.NewRecorder()
	h.ServeHTTP(recSymFull, reqSymFull)
	require.Equal(t, http.StatusOK, recSymFull.Code)
	var symFull map[string]any
	require.NoError(t, json.Unmarshal(recSymFull.Body.Bytes(), &symFull))
	assert.Equal(t, "ok", symFull["status"])
	assert.Equal(t, true, symFull["found"])
	assert.Equal(t, "svc/auth.go", symFull["file_path"])
	assert.Equal(t, "auth.go.VerifyToken", symFull["label"])
	assert.Equal(t, true, symFull["redacted"])
	symContent, _ := symFull["content"].(string)
	assert.Contains(t, symContent, "VerifyToken")
	assert.NotContains(t, symContent, openAIKey)
	assert.Contains(t, symContent, "[REDACTED:api_key]")
	symSum := sha256.Sum256([]byte(symContent))
	assert.Equal(t, hex.EncodeToString(symSum[:]), symFull["content_sha256"])

	reqSymLines := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/resolve", strings.NewReader(fmt.Sprintf(
		`{"key":"sym:%s:auth.go.VerifyToken","project_path":%s,"mode":"lines","start_line":5,"end_line":5}`,
		repoSlug, mustJSON(t, projDir),
	)))
	reqSymLines.Host = "127.0.0.1:7830"
	recSymLines := httptest.NewRecorder()
	h.ServeHTTP(recSymLines, reqSymLines)
	require.Equal(t, http.StatusOK, recSymLines.Code)
	var symLines map[string]any
	require.NoError(t, json.Unmarshal(recSymLines.Body.Bytes(), &symLines))
	assert.Equal(t, true, symLines["found"])
	assert.Equal(t, float64(5), symLines["start_line"])
	assert.Equal(t, float64(5), symLines["end_line"])
	assert.Equal(t, "\treturn key", symLines["content"])

	for _, blockedFQN := range []string{".env.EnvSecret", "ignored.go.IgnoredSecret"} {
		reqBlocked := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/resolve", strings.NewReader(fmt.Sprintf(
			`{"key":"sym:%s:%s","project_path":%s}`, repoSlug, blockedFQN, mustJSON(t, projDir),
		)))
		reqBlocked.Host = "127.0.0.1:7830"
		recBlocked := httptest.NewRecorder()
		h.ServeHTTP(recBlocked, reqBlocked)
		require.Equal(t, http.StatusOK, recBlocked.Code)
		assert.Contains(t, recBlocked.Body.String(), `"found":false`)
		assert.NotContains(t, recBlocked.Body.String(), "hunter2")
	}

	// 5. Offline Engine fails open on proxies.
	engineOffline.Store(true)
	reqStatsDown := httptest.NewRequest(http.MethodGet, "/api/engine/kv-index/stats", nil)
	reqStatsDown.Host = "127.0.0.1:7830"
	recStatsDown := httptest.NewRecorder()
	h.ServeHTTP(recStatsDown, reqStatsDown)
	require.Equal(t, http.StatusOK, recStatsDown.Code)
	assert.Contains(t, recStatsDown.Body.String(), `"connected":false`)

	reqInvDown := httptest.NewRequest(http.MethodPost, "/api/engine/kv-index/invalidate", strings.NewReader(`{"all":true}`))
	reqInvDown.Host = "127.0.0.1:7830"
	recInvDown := httptest.NewRecorder()
	h.ServeHTTP(recInvDown, reqInvDown)
	require.Equal(t, http.StatusOK, recInvDown.Code)
	assert.Contains(t, recInvDown.Body.String(), `"connected":false`)
}

func TestKVIndexInvalidationHooks(t *testing.T) {
	_ = setupFlagsAPI(t)
	t.Cleanup(watcher.StopAll)
	restoreDebounce := setKVIndexDebounceForTest(20 * time.Millisecond)
	defer restoreDebounce()
	RegisterKVIndexHooks()

	var engineCalls atomic.Int32
	var engineOffline atomic.Bool
	var mu sync.Mutex
	var captured []engineclient.KVIndexInvalidateRequest

	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if engineOffline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/admin/api/cache/kv-index/invalidate" {
			engineCalls.Add(1)
			var req engineclient.KVIndexInvalidateRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(engineclient.KVIndexInvalidateResponse{
				Status:           "ok",
				Invalidated:      1,
				EntriesRemaining: 5,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockEngine.Close()

	require.NoError(t, db.SetSetting("dragonfly_engine_url", mockEngine.URL))
	require.NoError(t, db.SetSetting(flags.KeyDragonflyEngine, "true"))
	flags.Reload()

	projDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(projDir, "svc"), 0o755))
	authPath := filepath.Join(projDir, "svc", "auth.go")
	require.NoError(t, os.WriteFile(authPath, []byte("package svc\nfunc A() {}\n"), 0o644))

	// 1. Flag off -> zero HTTP calls across file index/delete and ctx_* edit/flush/evict.
	_, _, _, err = indexer.IndexFile(authPath, projDir)
	require.NoError(t, err)
	nOff, err := contextnotes.Store("sess-off", "line1\nline2\nline3", "off", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	_, err = contextnotes.Edit(contextnotes.EditInput{Action: contextnotes.EditDelete, Ref: nOff.Ref, StartLine: 2, EndLine: 2}, nil)
	require.NoError(t, err)
	_, err = contextnotes.Flush("sess-off", []string{nOff.Ref}, projDir, false)
	require.NoError(t, err)

	time.Sleep(60 * time.Millisecond)
	assert.Equal(t, int32(0), engineCalls.Load(), "zero HTTP calls expected while kv_hashmap_index is off")

	// 2. Flag on -> file change/delete and ctx_* edit/flush/evict emit invalidate calls.
	require.NoError(t, db.SetSetting(flags.KeyKVHashMapIndex, "true"))
	flags.Reload()

	// 2a. File change via indexer.IndexFile (and deletion via indexer.PurgeFile).
	require.NoError(t, os.WriteFile(authPath, []byte("package svc\nfunc B() {}\n"), 0o644))
	_, _, _, err = indexer.IndexFile(authPath, projDir)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range captured {
			if c.FilePath == "svc/auth.go" {
				return true
			}
		}
		return false
	}, 2*time.Second, 15*time.Millisecond)

	mu.Lock()
	captured = nil
	mu.Unlock()

	require.NoError(t, os.Remove(authPath))
	require.NoError(t, indexer.PurgeFile(authPath, projDir))

	// 2b. ctx_* edit, flush, and LRU eviction.
	editNote, err := contextnotes.Store("sess-edit", "line1\nline2\nline3", "edit", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	_, err = contextnotes.Edit(contextnotes.EditInput{Action: contextnotes.EditDelete, Ref: editNote.Ref, StartLine: 2, EndLine: 2}, nil)
	require.NoError(t, err)

	flushNote, err := contextnotes.Store("sess-flush", "flush me", "flush", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	_, err = contextnotes.Flush("sess-flush", []string{flushNote.Ref}, projDir, false)
	require.NoError(t, err)

	require.NoError(t, db.SetSetting("context_max_notes_session", "1"))
	require.NoError(t, db.SetSetting("context_limit_policy", "lru_session"))
	evictFirst, err := contextnotes.Store("sess-evict", "first note", "evict-1", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	_, err = contextnotes.Store("sess-evict", "second note", "evict-2", projDir, nil, "", nil, nil)
	require.NoError(t, err)

	wantKeys := map[string]bool{
		"ctx:" + editNote.Ref:   true,
		"ctx:" + flushNote.Ref:  true,
		"ctx:" + evictFirst.Ref: true,
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		sawFile := false
		seenKeys := map[string]bool{}
		for _, c := range captured {
			if c.FilePath == "svc/auth.go" {
				sawFile = true
			}
			if c.Key != "" {
				seenKeys[c.Key] = true
			}
		}
		if !sawFile {
			return false
		}
		for k := range wantKeys {
			if !seenKeys[k] {
				return false
			}
		}
		return true
	}, 2*time.Second, 15*time.Millisecond)

	// 3. Offline Engine fails open without blocking or erroring mutations.
	engineOffline.Store(true)
	offEdit, err := contextnotes.Store("sess-offline", "a\nb\nc", "offline", projDir, nil, "", nil, nil)
	require.NoError(t, err)
	_, err = contextnotes.Edit(contextnotes.EditInput{Action: contextnotes.EditDelete, Ref: offEdit.Ref, StartLine: 2, EndLine: 2}, nil)
	require.NoError(t, err)
	time.Sleep(60 * time.Millisecond)
}

func TestCompactionForwardsRememberedPrewarmAndStatsModel(t *testing.T) {
	_ = setupFlagsAPI(t)
	t.Cleanup(func() {
		resetCompactionBundlesForTest()
		resetCompactionDedupForTest()
	})

	var mu sync.Mutex
	var gotModels []string
	var statsVocabs map[string]string

	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/api/ngram/prewarm":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "ok",
				"entries_added": 1,
				"total_entries": 1,
			})
		case "/admin/api/ngram/stats":
			mu.Lock()
			vocabs := statsVocabs
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mode":          "connected",
				"loaded_vocabs": vocabs,
			})
		case "/admin/api/draft/compaction":
			var req engineclient.CompactionBundleRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			gotModels = append(gotModels, req.Model)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":    "ok",
				"repo_id":   req.RepoID,
				"vocab_key": "vk_q4",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockEngine.Close()

	require.NoError(t, db.SetSetting("dragonfly_engine_url", mockEngine.URL))
	require.NoError(t, db.SetSetting(flags.KeyDragonflyEngine, "true"))
	require.NoError(t, db.SetSetting(flags.KeyCompactionDraftPrewarm, "true"))
	flags.Reload()

	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "main.go"), []byte("package main\nfunc runWork() int { return 1 }\n"), 0o644))

	// Case 1: Prewarm supplies the model; subsequent compaction API and EmitCompactionBundle reuse it.
	prewarmBody := `{"project_path":` + `"` + projDir + `"` + `,"repo_id":"repo-a","model":"Qwen4-35B-A3B-oQ4e-mtp"}`
	req := httptest.NewRequest(http.MethodPost, "/api/engine/prewarm", strings.NewReader(prewarmBody))
	rec := httptest.NewRecorder()
	handleEnginePrewarm(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	compBody := `{"repo_id":"repo-a","session_id":"sess-a","spans":[{"text":"func alpha() { return 1 }","source_kind":"summary"}]}`
	req = httptest.NewRequest(http.MethodPost, "/api/engine/compaction", strings.NewReader(compBody))
	rec = httptest.NewRecorder()
	handleEngineCompaction(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	err := EmitCompactionBundle(context.Background(), "", "sess-b", "turn", []RawCompactionSpan{
		{Text: "func beta() { return 2 }", SourceKind: "summary"},
	})
	require.NoError(t, err)

	// Case 2: Cold cache falls back to GetStats sole loaded_vocabs model.
	resetCompactionBundlesForTest()
	resetCompactionDedupForTest()
	mu.Lock()
	statsVocabs = map[string]string{"Qwen4-35B-A3B-oQ4e-mtp": "vk_q4"}
	mu.Unlock()

	err = EmitCompactionBundle(context.Background(), "", "sess-c", "turn", []RawCompactionSpan{
		{Text: "func gamma() { return 3 }", SourceKind: "summary"},
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{
		"Qwen4-35B-A3B-oQ4e-mtp",
		"Qwen4-35B-A3B-oQ4e-mtp",
		"Qwen4-35B-A3B-oQ4e-mtp",
	}, gotModels)
}
