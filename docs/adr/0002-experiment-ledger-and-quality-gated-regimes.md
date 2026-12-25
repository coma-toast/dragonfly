# Commit a normalized experiment ledger and classify pairs into quality-gated regimes

Benchmark runs across Dragonfly (AST MCP, symbol codec) and Dragonfly Engine (speculative N-gram, compaction draft, KV hash-map index, and two-tier SSD cache eviction) previously lived across a local SQLite database and `/tmp` artifacts. That layout lost runs on reboot, mixed incompatible setups (three resident models vs one, or `270s` timeouts vs unlimited runs), and hid trade-offs when faster execution came from early empty-patch bailouts or slower execution came from doing deeper work that improved score. We decided to commit normalized arm outcomes in `docs/benchmarks/experiments/*.jsonl` updated via an idempotent importer, require matching environment invariants (`suite`, `task_id`, `model`, `hardware`, `time_cap_s`, `loaded_model_count`) with mismatches quarantined as *Confounded Pairs*, and classify valid pairs into quality-gated *Regimes* (`±2.0` score deadband, `±10%` latency deadband) that carve `0.0 vs 0.0` task pairs into *Unsolved Floor*.

## Consequences

- Reproducible comparisons work from any clean checkout without depending on a local SQLite database or surviving `/tmp` files.
- Infrastructure wins on unsolved tasks (for example `aiomonitor` dropping from `3.03h` to `6.6m` at `0.0` vs `0.0`) remain visible as *Unsolved Floor* telemetry without inflating *Net Wins*.
- Historical runs with mismatched setups remain inspectable under `--include-confounded`, while default verdicts stay unpolluted.
