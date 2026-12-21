import { ThemeProvider } from '@mui/material/styles'
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { api } from '../api/client'
import { dashboardTheme } from '../theme'
import { DragonflyEngineAnalytics } from './DragonflyEngineAnalytics'

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let container: HTMLDivElement
let root: Root

beforeEach(() => {
  container = document.createElement('div')
  document.body.appendChild(container)
  root = createRoot(container)
})

afterEach(() => {
  vi.restoreAllMocks()
  act(() => root.unmount())
  container.remove()
})

describe('DragonflyEngineAnalytics', () => {
  it('renders standalone status without config inputs and opens Engine Settings when requested', async () => {
    vi.spyOn(api, 'engineStats').mockResolvedValue({
      enabled: false,
      connected: false,
      engine_url: 'http://127.0.0.1:8000',
    })
    const onOpenSettings = vi.fn()

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" onOpenSettings={onOpenSettings} />
        </ThemeProvider>,
      )
    })

    expect(container.textContent).toContain('Dragonfly Engine Speculative Analytics')
    expect(container.textContent).toContain('Standalone')
    expect(container.textContent).toContain('http://127.0.0.1:8000')
    expect(container.querySelectorAll('input')).toHaveLength(0)
    const connectBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Enable & Connect'),
    )
    expect(connectBtn).toBeUndefined()

    const settingsBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Open Engine Settings'),
    )
    expect(settingsBtn).toBeTruthy()
    await act(async () => {
      settingsBtn?.click()
    })
    expect(onOpenSettings).toHaveBeenCalledTimes(1)
  })

  it('renders disconnected status with engine_url and error message', async () => {
    vi.spyOn(api, 'engineStats').mockResolvedValue({
      enabled: true,
      connected: false,
      engine_url: 'http://10.0.0.5:8000',
      error: 'dial tcp 10.0.0.5:8000: connection refused',
    })
    const onOpenSettings = vi.fn()

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" onOpenSettings={onOpenSettings} />
        </ThemeProvider>,
      )
    })

    expect(container.textContent).toContain('Disconnected')
    expect(container.textContent).toContain('http://10.0.0.5:8000')
    expect(container.textContent).toContain('connection refused')
    expect(container.querySelectorAll('input')).toHaveLength(0)
    const settingsBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Open Engine Settings'),
    )
    expect(settingsBtn).toBeTruthy()
  })

  it('renders verdict, TPS/TTFT, decoded patterns, recent requests, and handles prewarm + reset', async () => {
    const connectedPayload = {
      enabled: true,
      connected: true,
      mode: 'connected',
      engine_url: 'http://127.0.0.1:8000',
      project_repo_id: 'big-repo_1234abcd',
      totals: {
        repo_count: 1,
        requests_served: 3,
        total_completion_tokens: 420,
        total_entries: 18420,
        saved_decode_steps: 165,
        verify_hit_rate: 0.74,
        token_accept_rate: 0.46,
        avg_accepted_length: 3.6,
        repo_ngram_token_share: 0.39,
        performance: {
          avg_tps: 78.4,
          avg_ttft_s: 0.41,
          avg_ingest_ms: 3.2,
          total_prompt_chunks: 12,
          deduped_prompt_chunks: 9,
          prompt_chunk_dedup_rate: 0.75,
          total_ast_drafts: 8,
          deduped_ast_drafts: 6,
          ast_draft_dedup_rate: 0.75,
        },
        adaptive: {
          short_turn_skips: 4,
          cooldown_skips: 1,
          max_budget_reached: 11,
          max_streak_reached: 5,
        },
        comparison: {
          repo_ngram_cycles: 45,
          repo_ngram_accepted: 165,
          repo_ngram_accept_rate: 0.46,
          repo_ngram_avg_per_cycle: 3.67,
          context_copy_cycles: 5,
          context_copy_accepted: 15,
          context_copy_avg_per_cycle: 3.0,
          mtp_head_cycles: 40,
          mtp_head_accepted: 80,
          mtp_head_avg_per_cycle: 2.0,
          delta_tok_per_cycle_vs_mtp: 1.67,
          net_tokens_vs_mtp: 75.0,
          verdict: 'helping' as const,
        },
        ttl_health: {
          boosted_share: 0.35,
          ttl_extensions: 14,
          miss_pruned: 2,
          expired_pruned: 0,
          evictions: 0,
        },
        by_order: {
          '5': { entries: 400, proposals: 20, hits: 14, accept_rate: 0.42, avg_accepted_length: 2.8 },
          '8': { entries: 9000, proposals: 25, hits: 20, accept_rate: 0.51, avg_accepted_length: 4.3 },
        },
        top_entries: [
          {
            key_len: 8,
            cont_len: 11,
            key_tokens: [1, 2, 3],
            continuation_tokens: [4, 5],
            key_text: 'func handleEngineStats(',
            continuation_text: 'w http.ResponseWriter, r *http.Request)',
            occurrences: 4,
            hits: 9,
            accepted_tokens: 44,
            proposed_tokens: 60,
            accept_rate: 0.7333,
            consecutive_misses: 0,
            ttl_s: 3000,
            remaining_ttl_s: 2800,
            priority_score: 9.2,
          },
        ],
        recent_requests: [
          {
            timestamp: 1700000000,
            repo_id: 'big-repo_1234abcd',
            prompt_tokens: 1400,
            cached_tokens: 900,
            completion_tokens: 180,
            tps: 82.5,
            ttft_s: 0.38,
            ingest_ms: 2.4,
            repo_ngram_drafted: 90,
            repo_ngram_accepted: 60,
            repo_ngram_accept_rate: 0.6667,
            repo_ngram_token_share: 0.3333,
            delta_tok_per_cycle_vs_mtp: 1.8,
            net_tokens_vs_mtp: 24.0,
            peak_draft_budget: 11,
            adaptive_short_skips: 1,
            adaptive_cooldown_skips: 0,
          },
        ],
      },
      repos: [
        {
          repo_id: 'big-repo_1234abcd',
          requests_served: 3,
          saved_decode_steps: 165,
          total_completion_tokens: 420,
          total_entries: 18420,
          verify_hit_rate: 0.74,
          token_accept_rate: 0.46,
          avg_accepted_length: 3.6,
          repo_ngram_token_share: 0.39,
          performance: {
            avg_tps: 78.4,
            avg_ttft_s: 0.41,
            avg_ingest_ms: 3.2,
            total_prompt_chunks: 12,
            deduped_prompt_chunks: 9,
            prompt_chunk_dedup_rate: 0.75,
            total_ast_drafts: 8,
            deduped_ast_drafts: 6,
            ast_draft_dedup_rate: 0.75,
          },
          adaptive: {
            short_turn_skips: 4,
            cooldown_skips: 1,
            max_budget_reached: 11,
            max_streak_reached: 5,
          },
          comparison: {
            repo_ngram_cycles: 45,
            repo_ngram_accepted: 165,
            repo_ngram_avg_per_cycle: 3.67,
            mtp_head_cycles: 40,
            mtp_head_accepted: 80,
            mtp_head_avg_per_cycle: 2.0,
            delta_tok_per_cycle_vs_mtp: 1.67,
            net_tokens_vs_mtp: 75.0,
            verdict: 'helping' as const,
          },
          by_order: {
            '8': { entries: 9000, proposals: 25, hits: 20, accept_rate: 0.51, avg_accepted_length: 4.3 },
          },
          top_entries: [
            {
              key_len: 8,
              cont_len: 11,
              key_tokens: [1, 2, 3],
              continuation_tokens: [4, 5],
              key_text: 'func handleEngineStats(',
              continuation_text: 'w http.ResponseWriter, r *http.Request)',
              occurrences: 4,
              hits: 9,
              accepted_tokens: 44,
              proposed_tokens: 60,
              accept_rate: 0.7333,
              consecutive_misses: 0,
              ttl_s: 3000,
              remaining_ttl_s: 2800,
              priority_score: 9.2,
            },
          ],
          recent_requests: [
            {
              timestamp: 1700000000,
              prompt_tokens: 1400,
              cached_tokens: 900,
              completion_tokens: 180,
              tps: 82.5,
              ttft_s: 0.38,
              ingest_ms: 2.4,
              repo_ngram_drafted: 90,
              repo_ngram_accepted: 60,
              repo_ngram_accept_rate: 0.6667,
              repo_ngram_token_share: 0.3333,
              delta_tok_per_cycle_vs_mtp: 1.8,
              net_tokens_vs_mtp: 24.0,
              peak_draft_budget: 11,
              adaptive_short_skips: 1,
              adaptive_cooldown_skips: 0,
            },
          ],
        },
      ],
    }

    vi.spyOn(api, 'engineStats').mockResolvedValue(connectedPayload)
    const prewarmSpy = vi.spyOn(api, 'enginePrewarm').mockResolvedValue({
      enabled: true,
      connected: true,
      status: 'ok',
      repo_id: 'big-repo_1234abcd',
      texts_sent: 40,
      entries_added: 1200,
      ingested_entries: 1200,
      total_entries: 19620,
      duration_ms: 340,
    })

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" />
        </ThemeProvider>,
      )
    })

    const text = container.textContent ?? ''
    expect(text).toContain('Helping vs MTP/DFlash2')
    expect(text).toContain('78.4')
    expect(text).toContain('0.41s')
    expect(text).toContain('func handleEngineStats(')
    expect(text).toContain('82.5')
    expect(text).toContain('4 short-turn')

    const prewarmBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Prewarm project'),
    )
    expect(prewarmBtn).toBeTruthy()
    await act(async () => {
      prewarmBtn?.click()
    })

    expect(prewarmSpy).toHaveBeenCalledWith('/Users/jason/big-repo', 'big-repo_1234abcd')
    expect(container.textContent).toContain('Prewarmed big-repo_1234abcd with 40 files')
  })

  it('renders Compaction Draft toggles, session_suffix vs base drafter tok/cycle comparison, and Tier 2 status', async () => {
    vi.spyOn(api, 'engineStats').mockResolvedValue({
      enabled: true,
      connected: true,
      mode: 'dynamic',
      engine_url: 'http://127.0.0.1:8000',
      project_repo_id: 'big-repo_1234abcd',
      compaction_draft_prewarm: true,
      compaction_draft_tier2: false,
      totals: {
        repo_count: 1,
        requests_served: 14,
        total_completion_tokens: 2840,
        total_entries: 18420,
        saved_decode_steps: 940,
        verify_hit_rate: 0.74,
        token_accept_rate: 0.48,
        avg_accepted_length: 3.7,
        repo_ngram_token_share: 0.36,
        comparison: {
          repo_ngram_cycles: 254,
          repo_ngram_accepted: 940,
          repo_ngram_accept_rate: 0.48,
          repo_ngram_avg_per_cycle: 3.7,
          mtp_head_cycles: 240,
          mtp_head_accepted: 504,
          mtp_head_accept_rate: 0.42,
          mtp_head_avg_per_cycle: 2.1,
          session_suffix_cycles: 48,
          session_suffix_drafted: 260,
          session_suffix_accepted: 216,
          session_suffix_accept_rate: 0.8308,
          session_suffix_avg_per_cycle: 4.5,
          delta_tok_per_cycle_vs_mtp: 1.6,
          delta_session_tok_per_cycle_vs_mtp: 2.4,
          net_tokens_vs_mtp: 406.4,
          verdict: 'helping',
        },
        recent_requests: [
          {
            timestamp: 1700000000,
            repo_id: 'big-repo_1234abcd',
            prompt_tokens: 1400,
            completion_tokens: 180,
            tps: 84.2,
            ttft_s: 0.36,
            session_suffix_cycles: 12,
            session_suffix_drafted: 65,
            session_suffix_accepted: 54,
            delta_session_tok_per_cycle_vs_mtp: 2.4,
            delta_tok_per_cycle_vs_mtp: 1.6,
          },
        ],
      },
    })

    vi.spyOn(api, 'engineCompactionStats').mockResolvedValue({
      enabled: true,
      connected: true,
      compaction_draft_prewarm: true,
      compaction_draft_tier2: false,
      tier2_enabled: false,
      scope: 'session',
      active_overlays: 2,
      totals: {
        session_count: 2,
        total_tokens: 2180,
        cycles: 48,
        drafted_tokens: 260,
        accepted_tokens: 216,
        full_accepts: 29,
      },
      tier2: {
        jobs_queued: 0,
        jobs_completed: 1,
        jobs_preempted: 0,
        promotions: 1,
        rollbacks: 0,
        spool_bytes: 4096,
      },
    })

    vi.spyOn(api, 'flags').mockResolvedValue({
      flags: [
        {
          key: 'compaction_draft_prewarm',
          env: 'DRAGONFLY_COMPACTION_DRAFT_PREWARM',
          description: 'Tier 1b compaction prewarm',
          enabled: true,
          default: false,
          source: 'setting',
          locked: false,
        },
        {
          key: 'compaction_draft_tier2',
          env: 'DRAGONFLY_COMPACTION_DRAFT_TIER2',
          description: 'Tier 2 idle distillation',
          enabled: false,
          default: false,
          source: 'default',
          locked: false,
        },
      ],
    })

    const setFlagSpy = vi.spyOn(api, 'setFlag').mockImplementation(async (key, enabled) => ({
      status: 'ok',
      flags: [
        {
          key: 'compaction_draft_prewarm',
          env: 'DRAGONFLY_COMPACTION_DRAFT_PREWARM',
          description: 'Tier 1b compaction prewarm',
          enabled: key === 'compaction_draft_prewarm' ? enabled : true,
          default: false,
          source: 'setting',
          locked: false,
        },
        {
          key: 'compaction_draft_tier2',
          env: 'DRAGONFLY_COMPACTION_DRAFT_TIER2',
          description: 'Tier 2 idle distillation',
          enabled: key === 'compaction_draft_tier2' ? enabled : false,
          default: false,
          source: 'setting',
          locked: false,
        },
      ],
    }))

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" />
        </ThemeProvider>,
      )
    })

    const prewarmToggle = container.querySelector(
      'input[aria-label="Compaction Draft Prewarm"]',
    ) as HTMLInputElement | null
    const tier2Toggle = container.querySelector(
      'input[aria-label="Tier 2 Distillation"]',
    ) as HTMLInputElement | null
    expect(prewarmToggle).not.toBeNull()
    expect(tier2Toggle).not.toBeNull()
    expect(prewarmToggle?.checked).toBe(true)
    expect(tier2Toggle?.checked).toBe(false)

    const text = container.textContent ?? ''
    expect(text).toContain('Compaction Draft')
    expect(text).toContain('SSD wear:')
    expect(text).toContain('session_suffix')
    expect(text).toContain('4.50 tok/cycle')
    expect(text).toContain('2.10 tok/cycle')
    expect(text).toContain('active_overlays')
    expect(text).toContain('2')
    expect(text).toContain('session_suffix_accepted')
    expect(text).toContain('216')
    expect(text).toContain('delta_tok_per_cycle_vs_mtp')
    expect(text).toContain('+1.60')
    expect(text).toContain('Tier 2')

    await act(async () => {
      tier2Toggle?.click()
    })
    expect(setFlagSpy).toHaveBeenCalledWith('compaction_draft_tier2', true)
    expect(tier2Toggle?.checked).toBe(true)

    await act(async () => {
      prewarmToggle?.click()
    })
    expect(setFlagSpy).toHaveBeenCalledWith('compaction_draft_prewarm', false)
    expect(prewarmToggle?.checked).toBe(false)
  })

  it('shows active session overlays, engine-disabled warning, and per-request session_suffix hits', async () => {
    vi.spyOn(api, 'engineStats').mockResolvedValue({
      enabled: true,
      connected: true,
      mode: 'dynamic',
      engine_url: 'http://127.0.0.1:8000',
      project_repo_id: 'big-repo_1234abcd',
      compaction_draft_prewarm: true,
      compaction_draft_tier2: false,
      totals: {
        repo_count: 1,
        requests_served: 1,
        total_completion_tokens: 160,
        saved_decode_steps: 7,
        comparison: {
          repo_ngram_cycles: 0,
          repo_ngram_accepted: 0,
          mtp_head_cycles: 69,
          mtp_head_accepted: 69,
          mtp_head_avg_per_cycle: 1.0,
          session_suffix_cycles: 1,
          session_suffix_drafted: 15,
          session_suffix_accepted: 7,
          session_suffix_accept_rate: 0.4667,
          session_suffix_avg_per_cycle: 7.0,
          delta_session_tok_per_cycle_vs_mtp: 6.0,
          delta_tok_per_cycle_vs_mtp: 0.0,
        },
        recent_requests: [
          {
            timestamp: 1700000100,
            repo_id: 'dragonfly-live-e2e',
            prompt_tokens: 2059,
            completion_tokens: 160,
            tps: 57.9,
            ttft_s: 0.09,
            repo_ngram_drafted: 0,
            repo_ngram_accepted: 0,
            session_suffix_cycles: 1,
            session_suffix_drafted: 15,
            session_suffix_accepted: 7,
            session_suffix_accept_rate: 0.4667,
            delta_session_tok_per_cycle_vs_mtp: 6.0,
            delta_tok_per_cycle_vs_mtp: 0.0,
          },
        ],
      },
    })

    vi.spyOn(api, 'engineCompactionStats').mockResolvedValue({
      enabled: false,
      connected: true,
      compaction_draft_prewarm: true,
      compaction_draft_tier2: false,
      tier2_enabled: false,
      scope: 'session',
      active_overlays: 1,
      overlays: [
        {
          repo_id: 'dragonfly-live-e2e',
          session_id: 'jd548-real-10',
          token_count: 21604,
          span_count: 14,
          cycles: 1,
          drafted_tokens: 15,
          accepted_tokens: 7,
          full_accepts: 0,
          lookups: 77,
          lookup_matches: 1,
          memory_bytes: 524288,
          ttl_s: 900,
        },
      ],
      totals: {
        session_count: 1,
        total_tokens: 21604,
        total_memory_bytes: 524288,
        cycles: 1,
        drafted_tokens: 15,
        accepted_tokens: 7,
        full_accepts: 0,
        lookups: 77,
        lookup_matches: 1,
      },
    })

    vi.spyOn(api, 'flags').mockResolvedValue({
      flags: [
        {
          key: 'compaction_draft_prewarm',
          env: 'DRAGONFLY_COMPACTION_DRAFT_PREWARM',
          description: 'Tier 1b compaction prewarm',
          enabled: true,
          default: false,
          source: 'setting',
          locked: false,
        },
      ],
    })

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" />
        </ThemeProvider>,
      )
    })

    const text = container.textContent ?? ''
    expect(text).toContain('Engine Overlay Off')
    expect(text).toContain('disabled on Dragonfly Engine')
    expect(text).toContain('Active Session Overlays')
    expect(text).toContain('jd548-real-10')
    expect(text).toContain('21,604')
    expect(text).toContain('0.50 MiB / 64 MiB')
    expect(text).toContain('1/77 matches')
    expect(text).toContain('Session Acc%')
    expect(text).toContain('46.7% (7/15)')
    expect(text).toContain('sess +6.00')
  })

  it('renders KV Hash-Map Index toggle, SSD wear-life guidance, active entries, tokens saved, and Path A/A+/B hit+fallback counts', async () => {
    vi.spyOn(api, 'engineStats').mockResolvedValue({
      enabled: true,
      connected: true,
      mode: 'dynamic',
      engine_url: 'http://127.0.0.1:8000',
      project_repo_id: 'big-repo_1234abcd',
      totals: {
        repo_count: 1,
        requests_served: 6,
        total_completion_tokens: 920,
        saved_decode_steps: 210,
      },
    })

    vi.spyOn(api, 'engineCompactionStats').mockResolvedValue({
      enabled: false,
      connected: true,
      compaction_draft_prewarm: false,
      compaction_draft_tier2: false,
      tier2_enabled: false,
      active_overlays: 0,
    })

    vi.spyOn(api, 'engineKVIndexStats' as keyof typeof api).mockResolvedValue({
      enabled: true,
      connected: true,
      kv_hashmap_index: true,
      mode: 'path_a_plus',
      active_tail_turns: 4,
      specprefill_path_a_plus: true,
      server_tool_loop: true,
      inline_expand: false,
      detached_ssd_fraction: 0.25,
      entries_count: 342,
      meta_bytes: 196608,
      max_entries: 4096,
      max_meta_bytes: 67108864,
      detached_ssd_bytes: 2097152,
      kv_index_hits_path_a: 18,
      kv_index_hits_path_a_plus: 44,
      kv_index_hits_path_b: 9,
      kv_index_misses: 5,
      kv_index_fallbacks_to_path_a: {
        detached_chunk_miss: 2,
        stale_hash: 1,
      },
      kv_index_stale_invalidations: 7,
      kv_index_cycles_blocked: 2,
      kv_index_tokens_saved: 48200,
      avg_hydration_latency_ms: 1.84,
    })

    vi.spyOn(api, 'flags').mockResolvedValue({
      flags: [
        {
          key: 'kv_hashmap_index',
          env: 'DRAGONFLY_KV_HASHMAP_INDEX',
          description: 'KV HashMap index bridge',
          enabled: true,
          default: false,
          source: 'setting',
          locked: false,
          affects_tools: false,
        },
      ],
    })

    const setFlagSpy = vi.spyOn(api, 'setFlag').mockImplementation(async (key, enabled) => ({
      status: 'ok',
      flags: [
        {
          key: 'kv_hashmap_index',
          env: 'DRAGONFLY_KV_HASHMAP_INDEX',
          description: 'KV HashMap index bridge',
          enabled: key === 'kv_hashmap_index' ? enabled : true,
          default: false,
          source: 'setting',
          locked: false,
          affects_tools: false,
        },
      ],
    }))

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" />
        </ThemeProvider>,
      )
    })

    const kvToggle = container.querySelector(
      'input[aria-label="KV Hash-Map Index"]',
    ) as HTMLInputElement | null
    expect(kvToggle).not.toBeNull()
    expect(kvToggle?.checked).toBe(true)

    const text = container.textContent ?? ''
    expect(text).toContain('KV Hash-Map Index')
    expect(text).toContain('Path A/A+ adds zero extra KV SSD writes')
    expect(text).toContain('Path B detached_chunk_v1 <= 25% of oMLX SSD cache')
    expect(text).toContain('342')
    expect(text).toContain('48,200')
    expect(text).toContain('Path A: 18')
    expect(text).toContain('Path A+: 44')
    expect(text).toContain('Path B: 9')
    expect(text).toContain('5 misses')
    expect(text).toContain('detached_chunk_miss: 2')
    expect(text).toContain('stale_hash: 1')
    expect(text).toContain('7 stale invalidations')
    expect(text).toContain('2 cycles blocked')

    await act(async () => {
      kvToggle?.click()
    })
    expect(setFlagSpy).toHaveBeenCalledWith('kv_hashmap_index', false)
    expect(kvToggle?.checked).toBe(false)
  })

  it('shows engine-disabled warning and invalidates KV index entries on request', async () => {
    vi.spyOn(api, 'engineStats').mockResolvedValue({
      enabled: true,
      connected: true,
      mode: 'dynamic',
      engine_url: 'http://127.0.0.1:8000',
      project_repo_id: 'big-repo_1234abcd',
      totals: {
        repo_count: 1,
        requests_served: 1,
        total_completion_tokens: 120,
        saved_decode_steps: 10,
      },
    })

    vi.spyOn(api, 'engineCompactionStats').mockResolvedValue({
      enabled: false,
      connected: true,
      compaction_draft_prewarm: false,
      compaction_draft_tier2: false,
      tier2_enabled: false,
      active_overlays: 0,
    })

    vi.spyOn(api, 'engineKVIndexStats' as keyof typeof api).mockResolvedValue({
      enabled: false,
      connected: true,
      kv_hashmap_index: true,
      mode: 'off',
      active_tail_turns: 4,
      specprefill_path_a_plus: false,
      server_tool_loop: false,
      inline_expand: false,
      detached_ssd_fraction: 0.25,
      entries_count: 12,
      meta_bytes: 4096,
      max_entries: 4096,
      max_meta_bytes: 67108864,
      detached_ssd_bytes: 0,
      kv_index_hits_path_a: 0,
      kv_index_hits_path_a_plus: 0,
      kv_index_hits_path_b: 0,
      kv_index_misses: 0,
      kv_index_stale_invalidations: 0,
      kv_index_cycles_blocked: 0,
      kv_index_tokens_saved: 0,
      avg_hydration_latency_ms: 0,
    })

    vi.spyOn(api, 'flags').mockResolvedValue({
      flags: [
        {
          key: 'kv_hashmap_index',
          env: 'DRAGONFLY_KV_HASHMAP_INDEX',
          description: 'KV HashMap index bridge',
          enabled: true,
          default: false,
          source: 'setting',
          locked: false,
          affects_tools: false,
        },
      ],
    })

    const invalidateSpy = vi
      .spyOn(api, 'engineKVIndexInvalidate' as keyof typeof api)
      .mockResolvedValue({
        enabled: true,
        connected: true,
        status: 'ok',
        invalidated: 12,
        entries_remaining: 0,
      })

    await act(async () => {
      root.render(
        <ThemeProvider theme={dashboardTheme}>
          <DragonflyEngineAnalytics projectPath="/Users/jason/big-repo" />
        </ThemeProvider>,
      )
    })

    const text = container.textContent ?? ''
    expect(text).toContain('Engine KV Index Off')
    expect(text).toContain('KV index hydration is currently disabled on Dragonfly Engine')

    const invBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Invalidate Index'),
    )
    expect(invBtn).toBeTruthy()
    await act(async () => {
      invBtn?.click()
    })

    expect(invalidateSpy).toHaveBeenCalledWith({ project_path: '/Users/jason/big-repo', all: true })
    expect(container.textContent).toContain('Invalidated 12 KV index entries (0 remaining)')
  })
})
