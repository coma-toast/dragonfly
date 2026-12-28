package engineclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coma-toast/dragonfly/internal/db/dbtest"
	"github.com/coma-toast/dragonfly/internal/flags"
)

func TestFeatureDragonflyEngineFlagAndStandaloneSafety(t *testing.T) {
	t.Run("flag defaults off and gates get_draft_context", func(t *testing.T) {
		t.Setenv("DRAGONFLY_FEATURE_ENGINE", "")
		t.Setenv("AST_FEATURE_DRAGONFLY_ENGINE", "")
		dbtest.Init(t)
		flags.Reload()

		assert.False(t, flags.Enabled(flags.KeyDragonflyEngine))
		assert.False(t, flags.ToolEnabled("get_draft_context"))

		t.Setenv("DRAGONFLY_FEATURE_ENGINE", "true")
		flags.Reload()
		assert.True(t, flags.Enabled(flags.KeyDragonflyEngine))
		assert.True(t, flags.ToolEnabled("get_draft_context"))
	})

	t.Run("disabled or unset URL returns standalone without dialing", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cDisabled := New(Config{Enabled: false, BaseURL: srv.URL, Timeout: 200 * time.Millisecond})
		stats, err := cDisabled.GetStats(context.Background(), "")
		require.NoError(t, err)
		assert.False(t, stats.Connected)
		assert.Equal(t, "standalone", stats.Mode)
		assert.Equal(t, int32(0), calls.Load())

		cUnset := New(Config{Enabled: true, BaseURL: "", Timeout: 200 * time.Millisecond})
		stats2, err := cUnset.GetStats(context.Background(), "")
		require.NoError(t, err)
		assert.False(t, stats2.Connected)
		assert.Equal(t, int32(0), calls.Load())
	})

	t.Run("unreachable endpoint trips circuit breaker without blocking", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		c := New(Config{
			Enabled:          true,
			BaseURL:          srv.URL,
			Timeout:          200 * time.Millisecond,
			FailureThreshold: 1,
			Cooldown:         5 * time.Second,
		})

		start := time.Now()
		st1, err := c.GetStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.False(t, st1.Connected)
		assert.Less(t, time.Since(start), time.Second)
		assert.Equal(t, int32(1), calls.Load())

		// Second call during cooldown must short-circuit without dialing.
		st2, err := c.GetStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.False(t, st2.Connected)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("GetStats sends rich analytics query params and ResetStats posts safely", func(t *testing.T) {
		var gotStatsQuery string
		var gotResetPath string
		var gotResetQuery string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/admin/api/ngram/stats":
				gotStatsQuery = r.URL.RawQuery
				_, _ = w.Write([]byte(`{"totals":{"requests_served":3},"repos":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/admin/api/ngram/stats/reset":
				gotResetPath = r.URL.Path
				gotResetQuery = r.URL.RawQuery
				_, _ = w.Write([]byte(`{"status":"ok","tables_reset":2}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := New(Config{Enabled: true, BaseURL: srv.URL, Timeout: time.Second})
		st, err := c.GetStats(context.Background(), "demo-repo")
		require.NoError(t, err)
		assert.True(t, st.Connected)
		assert.Contains(t, gotStatsQuery, "top_k=15")
		assert.Contains(t, gotStatsQuery, "include_recent=true")
		assert.Contains(t, gotStatsQuery, "include_disk=true")
		assert.Contains(t, gotStatsQuery, "repo_id=demo-repo")

		rr, err := c.ResetStats(context.Background(), "demo-repo", true)
		require.NoError(t, err)
		assert.Equal(t, "ok", rr.Status)
		assert.Equal(t, 2, rr.TablesReset)
		assert.Equal(t, "/admin/api/ngram/stats/reset", gotResetPath)
		assert.Contains(t, gotResetQuery, "repo_id=demo-repo")
		assert.Contains(t, gotResetQuery, "clear_entries=true")

		cOff := New(Config{Enabled: false, BaseURL: srv.URL})
		rrOff, err := cOff.ResetStats(context.Background(), "demo-repo", false)
		require.NoError(t, err)
		assert.Empty(t, rrOff.Status)
	})
}

func TestCompactionClientAndCircuitBreaker(t *testing.T) {
	t.Run("compaction flags default off", func(t *testing.T) {
		t.Setenv("DRAGONFLY_COMPACTION_DRAFT_PREWARM", "")
		t.Setenv("DRAGONFLY_COMPACTION_DRAFT_TIER2", "")
		dbtest.Init(t)
		flags.Reload()

		assert.False(t, flags.Enabled(flags.KeyCompactionDraftPrewarm))
		assert.False(t, flags.Enabled(flags.KeyCompactionDraftTier2))
	})

	t.Run("disabled client makes zero HTTP calls for compaction methods", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := New(Config{Enabled: false, BaseURL: srv.URL, Timeout: 200 * time.Millisecond})
		postResp, err := c.PostCompactionBundle(context.Background(), CompactionBundleRequest{
			RepoID:    "repo-1",
			SessionID: "s1",
			Spans:     []CompactionSpan{{Text: "hello"}},
		})
		require.NoError(t, err)
		assert.Empty(t, postResp.Status)

		statsResp, err := c.GetCompactionStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.False(t, statsResp.Enabled)

		rbResp, err := c.RollbackCompaction(context.Background(), "repo-1", true)
		require.NoError(t, err)
		assert.Empty(t, rbResp.Status)

		assert.Equal(t, int32(0), calls.Load())
	})

	t.Run("403 and 404 on compaction endpoints do not trip shared circuit breaker", func(t *testing.T) {
		var statsCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/admin/api/draft/compaction":
				w.WriteHeader(http.StatusForbidden)
			case "/admin/api/draft/compaction/stats":
				w.WriteHeader(http.StatusNotFound)
			case "/admin/api/draft/compaction/rollback":
				w.WriteHeader(http.StatusForbidden)
			case "/admin/api/ngram/stats":
				statsCalls.Add(1)
				_, _ = w.Write([]byte(`{"totals":{"requests_served":1},"repos":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := New(Config{
			Enabled:          true,
			BaseURL:          srv.URL,
			Timeout:          time.Second,
			FailureThreshold: 1,
			Cooldown:         10 * time.Second,
		})

		postResp, err := c.PostCompactionBundle(context.Background(), CompactionBundleRequest{
			RepoID:    "repo-1",
			SessionID: "s1",
			Spans:     []CompactionSpan{{Text: "ctx"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "disabled", postResp.Status)

		stResp, err := c.GetCompactionStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.False(t, stResp.Enabled)

		rbResp, err := c.RollbackCompaction(context.Background(), "repo-1", false)
		require.NoError(t, err)
		assert.Equal(t, "disabled", rbResp.Status)

		// Shared circuit breaker must still be closed so GetStats dials the engine.
		ngramStats, err := c.GetStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.True(t, ngramStats.Connected)
		assert.Equal(t, int32(1), statsCalls.Load())
	})

	t.Run("compaction endpoints and PrewarmRequest session/scope serialize cleanly", func(t *testing.T) {
		var gotPrewarm map[string]any
		var gotBundle CompactionBundleRequest
		var gotStatsRepo string
		var gotRollback map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/admin/api/ngram/prewarm":
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPrewarm))
				_, _ = w.Write([]byte(`{"status":"ok","entries_added":1}`))
			case r.Method == http.MethodPost && r.URL.Path == "/admin/api/draft/compaction":
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBundle))
				_, _ = w.Write([]byte(`{"status":"ok","repo_id":"repo-1","session_id":"sess-9","vocab_key":"vk1","spans_ingested":1,"tokens_ingested":12,"overlay_tokens":12,"active_overlays":1}`))
			case r.Method == http.MethodGet && r.URL.Path == "/admin/api/draft/compaction/stats":
				gotStatsRepo = r.URL.Query().Get("repo_id")
				_, _ = w.Write([]byte(`{"enabled":true,"tier2_enabled":true,"scope":"session","active_overlays":1,"totals":{"spans":4}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/admin/api/draft/compaction/rollback":
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotRollback))
				_, _ = w.Write([]byte(`{"status":"ok","repo_id":"repo-1","detached":true,"spool_cleared":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := New(Config{Enabled: true, BaseURL: srv.URL, Timeout: time.Second})
		_, err := c.Prewarm(context.Background(), PrewarmRequest{
			RepoID:    "repo-1",
			SessionID: "sess-9",
			Scope:     "session",
			Texts:     []string{"func demo() {}"},
		})
		require.NoError(t, err)
		assert.Equal(t, "sess-9", gotPrewarm["session_id"])
		assert.Equal(t, "session", gotPrewarm["scope"])

		bResp, err := c.PostCompactionBundle(context.Background(), CompactionBundleRequest{
			RepoID:    "repo-1",
			SessionID: "sess-9",
			VocabKey:  "vk1",
			Model:     "qwen",
			Trigger:   "handoff",
			Spans:     []CompactionSpan{{Text: "func demo() {}", SourceKind: "file", Weight: 2, FilePathHash: "deadbeef"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "ok", bResp.Status)
		assert.Equal(t, 12, bResp.TokensIngested)
		assert.Equal(t, "handoff", gotBundle.Trigger)
		require.Len(t, gotBundle.Spans, 1)
		assert.Equal(t, "deadbeef", gotBundle.Spans[0].FilePathHash)

		sResp, err := c.GetCompactionStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.True(t, sResp.Enabled)
		assert.True(t, sResp.Tier2Enabled)
		assert.Equal(t, "session", sResp.Scope)
		assert.Equal(t, "repo-1", gotStatsRepo)

		rResp, err := c.RollbackCompaction(context.Background(), "repo-1", true)
		require.NoError(t, err)
		assert.Equal(t, "ok", rResp.Status)
		assert.True(t, rResp.Detached)
		assert.True(t, rResp.SpoolCleared)
		assert.Equal(t, "repo-1", gotRollback["repo_id"])
		assert.Equal(t, true, gotRollback["clear_spool"])
	})

	t.Run("Tokenize omits empty model and 400/404 do not trip circuit breaker", func(t *testing.T) {
		var payloads []map[string]any
		var statsCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/tokenize":
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				payloads = append(payloads, body)
				w.WriteHeader(http.StatusNotFound)
			case "/admin/api/draft/compaction":
				w.WriteHeader(http.StatusBadRequest)
			case "/admin/api/ngram/stats":
				statsCalls.Add(1)
				_, _ = w.Write([]byte(`{"totals":{"requests_served":1},"repos":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := New(Config{
			Enabled:          true,
			BaseURL:          srv.URL,
			Timeout:          time.Second,
			FailureThreshold: 1,
			Cooldown:         10 * time.Second,
		})

		_, err := c.Tokenize(context.Background(), "", "ok")
		require.Error(t, err)
		_, err = c.Tokenize(context.Background(), "Qwen4", "ok")
		require.Error(t, err)
		require.Len(t, payloads, 2)
		_, hasModelEmpty := payloads[0]["model"]
		assert.False(t, hasModelEmpty)
		assert.Equal(t, "Qwen4", payloads[1]["model"])

		postResp, err := c.PostCompactionBundle(context.Background(), CompactionBundleRequest{
			RepoID:    "repo-1",
			SessionID: "s1",
			Spans:     []CompactionSpan{{Text: "ctx"}},
		})
		require.NoError(t, err)
		assert.Empty(t, postResp.Status)

		ngramStats, err := c.GetStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.True(t, ngramStats.Connected)
		assert.Equal(t, int32(1), statsCalls.Load())
	})
}

func TestKVIndexClientAndCircuitBreaker(t *testing.T) {
	t.Run("disabled client makes zero HTTP calls for kv-index methods", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := New(Config{Enabled: false, BaseURL: srv.URL, Timeout: 200 * time.Millisecond})
		st, err := c.GetKVIndexStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.False(t, st.Enabled)

		inv, err := c.InvalidateKVIndex(context.Background(), KVIndexInvalidateRequest{FilePath: "a.go", RepoID: "repo-1"})
		require.NoError(t, err)
		assert.Empty(t, inv.Status)
		assert.Equal(t, int32(0), calls.Load())
	})

	t.Run("403 and 404 do not trip shared circuit breaker and live calls serialize", func(t *testing.T) {
		var allowLive atomic.Bool
		var statsCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/admin/api/cache/kv-index/stats":
				if !allowLive.Load() {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(KVIndexStatsResponse{
					Enabled:            true,
					Mode:               "path_a_plus",
					KVIndexHitsPathA:   7,
					KVIndexTokensSaved: 420,
				})
			case "/admin/api/cache/kv-index/invalidate":
				if !allowLive.Load() {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				_ = json.NewEncoder(w).Encode(KVIndexInvalidateResponse{
					Status:           "ok",
					Invalidated:      1,
					EntriesRemaining: 9,
				})
			case "/admin/api/ngram/stats":
				statsCalls.Add(1)
				_, _ = w.Write([]byte(`{"totals":{"requests_served":1},"repos":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := New(Config{Enabled: true, BaseURL: srv.URL, Timeout: time.Second, FailureThreshold: 1, Cooldown: 10 * time.Second})
		stOff, err := c.GetKVIndexStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.False(t, stOff.Enabled)

		invOff, err := c.InvalidateKVIndex(context.Background(), KVIndexInvalidateRequest{Key: "ctx:ctx_123"})
		require.NoError(t, err)
		assert.Equal(t, "disabled", invOff.Status)

		ngramStats, err := c.GetStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.True(t, ngramStats.Connected)
		assert.Equal(t, int32(1), statsCalls.Load())

		allowLive.Store(true)
		stOn, err := c.GetKVIndexStats(context.Background(), "repo-1")
		require.NoError(t, err)
		assert.True(t, stOn.Enabled)
		assert.Equal(t, "path_a_plus", stOn.Mode)
		assert.Equal(t, 7, stOn.KVIndexHitsPathA)
		assert.Equal(t, 420, stOn.KVIndexTokensSaved)

		invOn, err := c.InvalidateKVIndex(context.Background(), KVIndexInvalidateRequest{Key: "ctx:ctx_123"})
		require.NoError(t, err)
		assert.Equal(t, "ok", invOn.Status)
		assert.Equal(t, 1, invOn.Invalidated)
		assert.Equal(t, 9, invOn.EntriesRemaining)
	})
}

func TestSoleLoadedModel(t *testing.T) {
	assert.Equal(t, "", SoleLoadedModel(nil))
	assert.Equal(t, "", SoleLoadedModel(map[string]string{}))
	assert.Equal(t, "Qwen4-35B-A3B-oQ4e-mtp", SoleLoadedModel(map[string]string{
		" Qwen4-35B-A3B-oQ4e-mtp ": "vk_1",
	}))
	assert.Equal(t, "", SoleLoadedModel(map[string]string{
		"model-a": "vk_1",
		"model-b": "vk_2",
	}))
}
