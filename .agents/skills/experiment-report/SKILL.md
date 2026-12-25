---
name: experiment-report
description: Compare paired Dragonfly and Dragonfly Engine benchmark experiments to tell where features help or hurt across quality, latency, and KV cache reuse. Use when summarizing benchmark results, slicing wins or regressions by feature or context depth, ingesting new DeepSWE or Creative runs into docs/benchmarks/experiments, or rendering an HTML experiment report.
---

# Experiment Report

Evaluate paired Dragonfly and Dragonfly Engine experiments from the committed ledger (`docs/benchmarks/experiments/*.jsonl`) with `scripts/experiment_report.py`.

Definitions for **Experiment**, **Arm**, **Paired Comparison**, **Confounded Pair**, **Regime**, and **Experiment Ledger** live in [`GLOSSARY.md`](../../../GLOSSARY.md) (`## Experiment Evaluation`). The invariant quarantine and *Unsolved Floor* rationale lives in [`docs/adr/0002-experiment-ledger-and-quality-gated-regimes.md`](../../../docs/adr/0002-experiment-ledger-and-quality-gated-regimes.md).

## Workflow

1. **Survey regimes across all experiments:**
   ```bash
   python3 scripts/experiment_report.py summary
   ```
   Completion: every active experiment row is inspected with its *Net Win*, *Quality Win*, *Neutral*, *Latency Regression*, *Trajectory Regression*, *Net Loss*, *Unsolved Floor*, and *Confounded* counts.

2. **Isolate where features help vs hurt:**
   ```bash
   python3 scripts/experiment_report.py slice --by feature
   python3 scripts/experiment_report.py slice --by context-depth
   ```
   Use `--by suite` or `--by language` when narrowing to a workload or language. Completion: both the feature-level and depth-level trade-offs (plus top winning and losing task pairs) are checked before drawing a conclusion.

3. **Drill into one experiment's pairs:**
   ```bash
   python3 scripts/experiment_report.py compare <experiment_id>
   ```
   Pass `--include-confounded` only when explicitly auditing mismatched runs, and call out the confound reason alongside any delta.

4. **Ingest new runs idempotently into the ledger:**
   - DeepSWE JSONL:
     ```bash
     python3 scripts/experiment_report.py ingest \
       --deepswe-jsonl /path/to/results.jsonl \
       --experiment-id <id> --title "<title>" \
       --hardware "<hw>" --time-cap <seconds|unlimited> \
       --features <csv> --out docs/benchmarks/experiments/deepswe_engine.jsonl
     ```
   - DeepSWE stdout log (`_record_and_print_arm` lines): swap `--deepswe-jsonl` for `--deepswe-log`.
   - Local `benchmark_results.db`: use `--sqlite-db <path>` with `--ast-ab-batch <YYYY-MM-DD>` or `--creative-pair <control_run_id>:<treatment_run_id>`.
   Always record accurate `model`, `hardware`, `time_cap_s`, and `loaded_model_count` so mismatches quarantine cleanly instead of skewing verdicts.

5. **Render a visual report when presenting results:**
   ```bash
   python3 scripts/experiment_report.py html --out "$ORCA_CHAT_SCRATCH_DIR/<unique-name>.html"
   ```
   In Orca chats, emit `::orca-visual{file="<unique-name>.html" title="..."}` on its own line outside any code block. Outside Orca, pass any local `.html` path.

## Notes

- All CLI subcommands accept `--format table|md|json`, `--feature <tag>`, `--suite <suite>`, `--score-deadband <float>` (default `2.0`), and `--latency-deadband <float>` (default `10.0`).
- Verify changes to the script or ledger with `python3 -m unittest scripts/test_experiment_report.py`.
