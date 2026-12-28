#!/usr/bin/env python3
"""Compare paired Dragonfly and Dragonfly Engine experiments from a normalized JSONL ledger."""
from __future__ import annotations

import argparse
import html as html_lib
import json
import re
import sqlite3
import statistics
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_LEDGER_DIR = REPO_ROOT / "docs" / "benchmarks" / "experiments"

INVARIANT_KEYS = ("model", "hardware", "time_cap_s", "loaded_model_count")

REGIME_ORDER = (
    "net_win",
    "quality_win",
    "neutral",
    "latency_regression",
    "trajectory_regression",
    "net_loss",
    "unsolved_floor",
)

REGIME_LABELS = {
    "net_win": "Net Win",
    "quality_win": "Quality Win (Deeper Work)",
    "neutral": "Neutral / Tie",
    "latency_regression": "Latency Regression",
    "trajectory_regression": "Trajectory Regression",
    "net_loss": "Net Loss",
    "unsolved_floor": "Unsolved Floor (Telemetry)",
}

HELP_REGIMES = {"net_win", "quality_win"}
HURT_REGIMES = {"latency_regression", "trajectory_regression", "net_loss"}

DEEPSWE_LANGUAGES = {
    "abs-stepped-slices": "go",
    "expr-try-catch-errors": "go",
    "fastapi-deprecation-response-headers": "python",
    "bandit-incremental-cache-control": "python",
    "awilix-async-container-initialization": "typescript",
    "adaptix-name-mapping-aliases": "python",
    "aiomonitor-task-snapshots-diff": "python",
    "bandit-interprocedural-taint-checks": "python",
    "boa-hierarchical-evaluation-cancellation": "rust",
    "cattrs-partial-structuring-recovery": "python",
}

CREATIVE_LANGUAGES = {
    "busey": "svg",
    "megabonk-3d": "html-webgl",
    "megabonk-2d": "html-canvas",
    "horse": "html-webgl",
}

TERMINAL_BENCH_LANGUAGES = {
    "hello-world": "shell",
    "fix-git": "git",
    "fix-permissions": "shell",
    "csv-to-parquet": "python",
    "configure-git-webserver": "shell",
    "simple-web-scraper": "python",
    "sqlite-db-truncate": "sql",
    "swe-bench-fsspec": "python",
    "vim-terminal-task": "shell",
    "security-vulhub-minio": "security",
}

ARM_LOG_RE = re.compile(
    r"^\s*\[(?P<task>[^:\]]+):(?P<variant>stock|patched)\s*\]\s+"
    r"status=(?P<status>\S+)\s+score=(?P<score>[0-9.]+)\s+wall=(?P<wall>[0-9.]+)s\s+"
    r"loops=(?P<loops>\d+)\s+reqs=(?P<reqs>\d+)\s+err=(?P<err>\d+)\s+"
    r"(?:disc=(?P<disc>\d+)\s+)?"
    r"tps=(?P<tps>[0-9.]+)\s+ttft_med=(?P<ttft>[0-9.]+)s\s+"
    r"cached=(?P<cached>\d+)/(?P<prompt>\d+)\s+mtp=(?P<mtp>[0-9.]+)\s+"
    r"ast_inj/hit=(?P<ast_inj>\d+)/(?P<ast_hit>\d+)\s+"
    r"pins=(?P<pins>\d+)\s+patch=(?P<patch>\d+)B"
)


@dataclass
class PairResult:
    experiment_id: str
    experiment_title: str
    suite: str
    task_id: str
    language: str
    features: list[str]
    control: dict[str, Any]
    treatment: dict[str, Any]
    confounded: bool
    confound_reasons: list[str]
    regime: str
    quality_state: str
    speed_state: str
    delta_score: float | None
    wall_delta_pct: float | None
    ttft_delta_pct: float | None
    cache_ctrl_pct: float | None
    cache_treat_pct: float | None
    cache_delta_pp: float | None
    tps_delta_pct: float | None
    mtp_delta: float | None
    context_depth: str


def _num(val: Any) -> float | None:
    if val is None or isinstance(val, bool):
        return None
    try:
        return float(val)
    except (TypeError, ValueError):
        return None


def _pct_delta(ctrl: float | None, treat: float | None) -> float | None:
    if ctrl is None or treat is None or ctrl <= 0:
        return None
    return ((treat - ctrl) / ctrl) * 100.0


def _cache_pct(metrics: dict[str, Any]) -> float | None:
    prompt = _num(metrics.get("prompt_tokens"))
    cached = _num(metrics.get("cached_tokens"))
    if prompt is None or cached is None or prompt <= 0:
        return None
    return (cached / prompt) * 100.0


def _context_depth(ctrl_m: dict[str, Any], treat_m: dict[str, Any]) -> str:
    c_turns = _num(ctrl_m.get("turns"))
    t_turns = _num(treat_m.get("turns"))
    c_prompt = _num(ctrl_m.get("prompt_tokens"))
    t_prompt = _num(treat_m.get("prompt_tokens"))
    c_cached = _num(ctrl_m.get("cached_tokens"))
    t_cached = _num(treat_m.get("cached_tokens"))
    if c_turns is None and t_turns is None and c_prompt is None and t_prompt is None and c_cached is None and t_cached is None:
        return "unknown"
    max_turns = max(c_turns or 0.0, t_turns or 0.0)
    max_ctx = max(
        (c_prompt if c_prompt is not None else (c_cached or 0.0)),
        (t_prompt if t_prompt is not None else (t_cached or 0.0)),
    )
    if max_turns > 15 or max_ctx > 128_000:
        return "deep (>15t or >128k)"
    if (6 <= max_turns <= 15) or (24_000 <= max_ctx <= 128_000):
        return "medium (6-15t or 24-128k)"
    return "short (<=5t & <24k)"


def classify_regime(
    ctrl_m: dict[str, Any],
    treat_m: dict[str, Any],
    score_deadband: float = 2.0,
    latency_deadband_pct: float = 10.0,
) -> tuple[str, str, str]:
    c_score = _num(ctrl_m.get("score"))
    t_score = _num(treat_m.get("score"))
    if c_score is not None and t_score is not None and c_score == 0.0 and t_score == 0.0:
        return "unsolved_floor", "floor", _speed_state(ctrl_m, treat_m, latency_deadband_pct)

    if c_score is None or t_score is None:
        q_state = "flat"
    else:
        ds = t_score - c_score
        if ds > score_deadband:
            q_state = "up"
        elif ds < -score_deadband:
            q_state = "down"
        else:
            q_state = "flat"

    s_state = _speed_state(ctrl_m, treat_m, latency_deadband_pct)
    matrix = {
        ("up", "faster"): "net_win",
        ("up", "flat"): "net_win",
        ("up", "slower"): "quality_win",
        ("flat", "faster"): "net_win",
        ("flat", "flat"): "neutral",
        ("flat", "slower"): "latency_regression",
        ("down", "faster"): "trajectory_regression",
        ("down", "flat"): "net_loss",
        ("down", "slower"): "net_loss",
    }
    return matrix[(q_state, s_state)], q_state, s_state


def _speed_state(ctrl_m: dict[str, Any], treat_m: dict[str, Any], latency_deadband_pct: float) -> str:
    wall_pct = _pct_delta(_num(ctrl_m.get("wall_s")), _num(treat_m.get("wall_s")))
    primary_pct = wall_pct if wall_pct is not None else _pct_delta(
        _num(ctrl_m.get("median_ttft_s")),
        _num(treat_m.get("median_ttft_s")),
    )
    if primary_pct is None:
        return "flat"
    if primary_pct < -latency_deadband_pct:
        return "faster"
    if primary_pct > latency_deadband_pct:
        return "slower"
    return "flat"


def load_ledger(ledger_dir: Path) -> list[dict[str, Any]]:
    rows: list[dict[str, Any]] = []
    if not ledger_dir.is_dir():
        raise FileNotFoundError(f"Ledger directory not found: {ledger_dir}")
    for path in sorted(ledger_dir.glob("*.jsonl")):
        for lineno, raw in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
            line = raw.strip()
            if not line:
                continue
            try:
                row = json.loads(line)
            except json.JSONDecodeError as exc:
                raise ValueError(f"Invalid JSON in {path}:{lineno}: {exc}") from exc
            rows.append(row)
    return rows


def build_pairs(
    rows: list[dict[str, Any]],
    *,
    score_deadband: float = 2.0,
    latency_deadband_pct: float = 10.0,
    feature_filter: str | None = None,
    suite_filter: str | None = None,
    experiment_filter: set[str] | None = None,
) -> list[PairResult]:
    grouped: dict[tuple[str, str], dict[str, dict[str, Any]]] = {}
    for row in rows:
        exp_id = str(row["experiment_id"])
        task_id = str(row["task_id"])
        role = str(row["arm_role"])
        grouped.setdefault((exp_id, task_id), {})[role] = row

    pairs: list[PairResult] = []
    for (exp_id, task_id), sides in sorted(grouped.items()):
        if experiment_filter and exp_id not in experiment_filter:
            continue
        ctrl = sides.get("control")
        treat = sides.get("treatment")
        if ctrl is None or treat is None:
            continue
        suite = str(treat.get("suite") or ctrl.get("suite") or "")
        if suite_filter and suite != suite_filter:
            continue
        features = [str(f) for f in (treat.get("features") or ctrl.get("features") or [])]
        if feature_filter and feature_filter not in features:
            continue

        reasons: list[str] = []
        if str(ctrl.get("suite") or "") != str(treat.get("suite") or ""):
            reasons.append(f"suite: {ctrl.get('suite')} != {treat.get('suite')}")
        if str(ctrl.get("task_id") or "") != str(treat.get("task_id") or ""):
            reasons.append(f"task_id: {ctrl.get('task_id')} != {treat.get('task_id')}")
        ci = ctrl.get("invariants") or {}
        ti = treat.get("invariants") or {}
        for key in INVARIANT_KEYS:
            if ci.get(key) != ti.get(key):
                reasons.append(f"{key}: {ci.get(key)!r} != {ti.get(key)!r}")

        cm = ctrl.get("metrics") or {}
        tm = treat.get("metrics") or {}
        regime, q_state, s_state = classify_regime(cm, tm, score_deadband, latency_deadband_pct)
        c_score = _num(cm.get("score"))
        t_score = _num(tm.get("score"))
        c_cache = _cache_pct(cm)
        t_cache = _cache_pct(tm)
        c_mtp = _num(cm.get("mtp_tok_per_cycle"))
        t_mtp = _num(tm.get("mtp_tok_per_cycle"))

        pairs.append(
            PairResult(
                experiment_id=exp_id,
                experiment_title=str(treat.get("experiment_title") or ctrl.get("experiment_title") or exp_id),
                suite=suite,
                task_id=task_id,
                language=str(treat.get("language") or ctrl.get("language") or "unknown"),
                features=features,
                control=ctrl,
                treatment=treat,
                confounded=bool(reasons),
                confound_reasons=reasons,
                regime=regime,
                quality_state=q_state,
                speed_state=s_state,
                delta_score=(t_score - c_score) if (c_score is not None and t_score is not None) else None,
                wall_delta_pct=_pct_delta(_num(cm.get("wall_s")), _num(tm.get("wall_s"))),
                ttft_delta_pct=_pct_delta(_num(cm.get("median_ttft_s")), _num(tm.get("median_ttft_s"))),
                cache_ctrl_pct=c_cache,
                cache_treat_pct=t_cache,
                cache_delta_pp=(t_cache - c_cache) if (c_cache is not None and t_cache is not None) else None,
                tps_delta_pct=_pct_delta(_num(cm.get("mean_tps")), _num(tm.get("mean_tps"))),
                mtp_delta=(t_mtp - c_mtp) if (c_mtp is not None and t_mtp is not None) else None,
                context_depth=_context_depth(cm, tm),
            )
        )
    return pairs


def _counts(pairs: list[PairResult]) -> dict[str, int]:
    out = {r: 0 for r in REGIME_ORDER}
    for p in pairs:
        out[p.regime] += 1
    return out


def _mean(vals: list[float]) -> float | None:
    return statistics.fmean(vals) if vals else None


def _median(vals: list[float]) -> float | None:
    return statistics.median(vals) if vals else None


def _agg_metrics(pairs: list[PairResult]) -> dict[str, Any]:
    ds = [p.delta_score for p in pairs if p.delta_score is not None]
    wp = [p.wall_delta_pct for p in pairs if p.wall_delta_pct is not None]
    tp = [p.ttft_delta_pct for p in pairs if p.ttft_delta_pct is not None]
    cp_c_prompt = sum(_num(p.control["metrics"].get("prompt_tokens")) or 0.0 for p in pairs)
    cp_c_cached = sum(_num(p.control["metrics"].get("cached_tokens")) or 0.0 for p in pairs)
    cp_t_prompt = sum(_num(p.treatment["metrics"].get("prompt_tokens")) or 0.0 for p in pairs)
    cp_t_cached = sum(_num(p.treatment["metrics"].get("cached_tokens")) or 0.0 for p in pairs)
    cache_pp: float | None = None
    if cp_c_prompt > 0 and cp_t_prompt > 0:
        cache_pp = (cp_t_cached / cp_t_prompt - cp_c_cached / cp_c_prompt) * 100.0
    tot_c_wall = sum(_num(p.control["metrics"].get("wall_s")) or 0.0 for p in pairs)
    tot_t_wall = sum(_num(p.treatment["metrics"].get("wall_s")) or 0.0 for p in pairs)
    agg_wall_pct = _pct_delta(tot_c_wall, tot_t_wall) if (tot_c_wall > 0 and tot_t_wall > 0) else _median(wp)
    counts = _counts(pairs)
    help_n = sum(counts[r] for r in HELP_REGIMES)
    hurt_n = sum(counts[r] for r in HURT_REGIMES)
    decided_n = len(pairs) - counts["unsolved_floor"]
    return {
        "pairs": len(pairs),
        "decided": decided_n,
        "counts": counts,
        "help": help_n,
        "hurt": hurt_n,
        "mean_delta_score": _mean(ds),
        "agg_wall_delta_pct": agg_wall_pct,
        "median_wall_delta_pct": _median(wp),
        "median_ttft_delta_pct": _median(tp),
        "cache_delta_pp": cache_pp,
    }


def _fmt_num(val: float | None, spec: str = "+.1f", suffix: str = "") -> str:
    if val is None:
        return "n/a"
    return f"{val:{spec}}{suffix}"


def _experiment_verdict(agg: dict[str, Any], confounded_n: int, include_confounded: bool) -> str:
    if agg["pairs"] == 0:
        return f"Quarantined ({confounded_n} confounded)" if (confounded_n and not include_confounded) else "No pairs"
    parts = []
    if agg["help"] > 0 and agg["hurt"] == 0:
        parts.append("Helps")
    elif agg["hurt"] > 0 and agg["help"] == 0:
        parts.append("Hurts")
    elif agg["help"] > 0 and agg["hurt"] > 0:
        parts.append("Mixed")
    else:
        parts.append("Neutral/Floor")
    if agg["counts"]["unsolved_floor"]:
        parts.append(f"{agg['counts']['unsolved_floor']} floor")
    if confounded_n and not include_confounded:
        parts.append(f"{confounded_n} confounded")
    return " · ".join(parts)


def summarize_experiments(pairs: list[PairResult], include_confounded: bool) -> list[dict[str, Any]]:
    by_exp: dict[str, list[PairResult]] = {}
    for p in pairs:
        by_exp.setdefault(p.experiment_id, []).append(p)
    summaries: list[dict[str, Any]] = []
    for exp_id in sorted(by_exp):
        all_p = by_exp[exp_id]
        conf_p = [p for p in all_p if p.confounded]
        active_p = all_p if include_confounded else [p for p in all_p if not p.confounded]
        agg = _agg_metrics(active_p)
        sample = all_p[0]
        summaries.append(
            {
                "experiment_id": exp_id,
                "experiment_title": sample.experiment_title,
                "suite": sample.suite,
                "features": sample.features,
                "confounded": len(conf_p),
                "include_confounded": include_confounded,
                "verdict": _experiment_verdict(agg, len(conf_p), include_confounded),
                **agg,
            }
        )
    return summaries


def compute_slices(pairs: list[PairResult], by: str, include_confounded: bool) -> list[dict[str, Any]]:
    buckets: dict[str, list[PairResult]] = {}
    conf_counts: dict[str, int] = {}
    for p in pairs:
        if by == "feature":
            keys = p.features or ["untagged"]
        elif by == "suite":
            keys = [p.suite]
        elif by == "language":
            keys = [p.language]
        elif by == "context-depth":
            keys = [p.context_depth]
        else:
            raise ValueError(f"Unsupported slice dimension: {by}")
        for k in keys:
            if p.confounded and not include_confounded:
                conf_counts[k] = conf_counts.get(k, 0) + 1
                continue
            buckets.setdefault(k, []).append(p)
            conf_counts.setdefault(k, 0)

    depth_order = {
        "short (<=5t & <24k)": 0,
        "medium (6-15t or 24-128k)": 1,
        "deep (>15t or >128k)": 2,
        "unknown": 3,
    }
    keys_sorted = sorted(buckets.keys(), key=lambda k: (depth_order.get(k, 99), k))
    rows: list[dict[str, Any]] = []
    for k in keys_sorted:
        bp = buckets[k]
        agg = _agg_metrics(bp)
        wins = sorted(
            [p for p in bp if p.regime in HELP_REGIMES],
            key=lambda p: (p.delta_score or 0.0, -(p.wall_delta_pct or 0.0)),
            reverse=True,
        )
        losses = sorted(
            [p for p in bp if p.regime in HURT_REGIMES],
            key=lambda p: (p.delta_score or 0.0, -(p.wall_delta_pct or 0.0)),
        )
        rows.append(
            {
                "slice": k,
                "confounded_excluded": conf_counts.get(k, 0),
                **agg,
                "help_pct": (agg["help"] / agg["decided"] * 100.0) if agg["decided"] > 0 else None,
                "hurt_pct": (agg["hurt"] / agg["decided"] * 100.0) if agg["decided"] > 0 else None,
                "top_wins": [
                    f"{p.experiment_id}:{p.task_id} ({REGIME_LABELS[p.regime]}, ΔS={_fmt_num(p.delta_score)}, ΔW={_fmt_num(p.wall_delta_pct, '+.1f', '%')})"
                    for p in wins[:2]
                ],
                "top_losses": [
                    f"{p.experiment_id}:{p.task_id} ({REGIME_LABELS[p.regime]}, ΔS={_fmt_num(p.delta_score)}, ΔW={_fmt_num(p.wall_delta_pct, '+.1f', '%')})"
                    for p in losses[:2]
                ],
            }
        )
    return rows


def _render_table(headers: list[str], rows: list[list[str]], md: bool = False) -> str:
    if not rows:
        return "(no rows)"
    if md:
        sep = ["---" for _ in headers]
        lines = ["| " + " | ".join(headers) + " |", "| " + " | ".join(sep) + " |"]
        lines.extend("| " + " | ".join(r) + " |" for r in rows)
        return "\n".join(lines)
    widths = [max(len(h), *(len(r[i]) for r in rows)) for i, h in enumerate(headers)]
    fmt = "  ".join(f"{{:<{w}}}" for w in widths)
    lines = [fmt.format(*headers), fmt.format(*("-" * w for w in widths))]
    lines.extend(fmt.format(*r) for r in rows)
    return "\n".join(lines)


def _format_summary(summaries: list[dict[str, Any]], fmt: str) -> str:
    if fmt == "json":
        return json.dumps(summaries, indent=2)
    headers = [
        "Experiment",
        "Suite",
        "Pairs",
        "NetW",
        "QualW",
        "Neut",
        "LatR",
        "TrajR",
        "NetL",
        "Floor",
        "Conf",
        "ΔScore",
        "ΔWall%",
        "ΔTTFT%",
        "ΔCache",
        "Verdict",
    ]
    rows = []
    for s in summaries:
        c = s["counts"]
        rows.append(
            [
                s["experiment_id"],
                s["suite"],
                str(s["pairs"]),
                str(c["net_win"]),
                str(c["quality_win"]),
                str(c["neutral"]),
                str(c["latency_regression"]),
                str(c["trajectory_regression"]),
                str(c["net_loss"]),
                str(c["unsolved_floor"]),
                str(s["confounded"]),
                _fmt_num(s["mean_delta_score"], "+.1f"),
                _fmt_num(s["agg_wall_delta_pct"], "+.1f", "%"),
                _fmt_num(s["median_ttft_delta_pct"], "+.1f", "%"),
                _fmt_num(s["cache_delta_pp"], "+.1f", "pp"),
                s["verdict"],
            ]
        )
    return _render_table(headers, rows, md=(fmt == "md"))


def _format_compare(exp_pairs: list[PairResult], include_confounded: bool, fmt: str) -> str:
    if not exp_pairs:
        return "No paired comparisons found for that experiment."
    conf_pairs = [p for p in exp_pairs if p.confounded]
    active = exp_pairs if include_confounded else [p for p in exp_pairs if not p.confounded]
    agg = _agg_metrics(active)
    sample = exp_pairs[0]
    if fmt == "json":
        return json.dumps(
            {
                "experiment_id": sample.experiment_id,
                "experiment_title": sample.experiment_title,
                "suite": sample.suite,
                "features": sample.features,
                "aggregate": agg,
                "confounded_count": len(conf_pairs),
                "pairs": [
                    {
                        "task_id": p.task_id,
                        "language": p.language,
                        "regime": p.regime,
                        "confounded": p.confounded,
                        "confound_reasons": p.confound_reasons,
                        "control_score": p.control["metrics"].get("score"),
                        "treatment_score": p.treatment["metrics"].get("score"),
                        "delta_score": p.delta_score,
                        "wall_delta_pct": p.wall_delta_pct,
                        "ttft_delta_pct": p.ttft_delta_pct,
                        "cache_delta_pp": p.cache_delta_pp,
                        "tps_delta_pct": p.tps_delta_pct,
                        "mtp_delta": p.mtp_delta,
                        "context_depth": p.context_depth,
                    }
                    for p in exp_pairs
                ],
            },
            indent=2,
        )

    ordered = sorted(active, key=lambda p: (REGIME_ORDER.index(p.regime), p.task_id))
    headers = ["Regime", "Task", "Lang", "Depth", "Score", "ΔScore", "ΔWall%", "ΔTTFT%", "ΔCache", "ΔTPS%", "ΔMTP"]
    rows = []
    for p in ordered:
        cs = _num(p.control["metrics"].get("score"))
        ts = _num(p.treatment["metrics"].get("score"))
        score_str = f"{cs:.1f}->{ts:.1f}" if (cs is not None and ts is not None) else "n/a"
        label = REGIME_LABELS[p.regime] + (" [CONF]" if p.confounded else "")
        rows.append(
            [
                label,
                p.task_id,
                p.language,
                p.context_depth.split(" ")[0],
                score_str,
                _fmt_num(p.delta_score, "+.1f"),
                _fmt_num(p.wall_delta_pct, "+.1f", "%"),
                _fmt_num(p.ttft_delta_pct, "+.1f", "%"),
                _fmt_num(p.cache_delta_pp, "+.1f", "pp"),
                _fmt_num(p.tps_delta_pct, "+.1f", "%"),
                _fmt_num(p.mtp_delta, "+.2f"),
            ]
        )
    parts = [
        f"# {sample.experiment_title} (`{sample.experiment_id}`)",
        f"Features: {', '.join(sample.features) or 'none'} | Suite: {sample.suite} | "
        f"Active pairs: {len(active)} | Confounded: {len(conf_pairs)}",
        f"Aggregate: Help={agg['help']} Hurt={agg['hurt']} Neutral={agg['counts']['neutral']} "
        f"Floor={agg['counts']['unsolved_floor']} | ΔScore={_fmt_num(agg['mean_delta_score'])} "
        f"ΔWall={_fmt_num(agg['agg_wall_delta_pct'], '+.1f', '%')} "
        f"ΔTTFT(med)={_fmt_num(agg['median_ttft_delta_pct'], '+.1f', '%')} "
        f"ΔCache={_fmt_num(agg['cache_delta_pp'], '+.1f', 'pp')}",
        "",
        _render_table(headers, rows, md=(fmt == "md")),
    ]
    if conf_pairs and not include_confounded:
        parts.append("")
        parts.append(f"Quarantined Confounded Pairs ({len(conf_pairs)} — pass --include-confounded to include):")
        for cp in conf_pairs:
            parts.append(f"- {cp.task_id}: {'; '.join(cp.confound_reasons)}")
    return "\n".join(parts)


def _format_slices(slices: list[dict[str, Any]], by: str, fmt: str) -> str:
    if fmt == "json":
        return json.dumps(slices, indent=2)
    headers = ["Slice (" + by + ")", "Pairs", "Decided", "Help", "Hurt", "Floor", "Conf", "Help%", "Hurt%", "ΔScore", "ΔWall%", "ΔTTFT%", "ΔCache"]
    rows = []
    for s in slices:
        rows.append(
            [
                s["slice"],
                str(s["pairs"]),
                str(s["decided"]),
                str(s["help"]),
                str(s["hurt"]),
                str(s["counts"]["unsolved_floor"]),
                str(s["confounded_excluded"]),
                _fmt_num(s["help_pct"], ".0f", "%"),
                _fmt_num(s["hurt_pct"], ".0f", "%"),
                _fmt_num(s["mean_delta_score"], "+.1f"),
                _fmt_num(s["median_wall_delta_pct"], "+.1f", "%"),
                _fmt_num(s["median_ttft_delta_pct"], "+.1f", "%"),
                _fmt_num(s["cache_delta_pp"], "+.1f", "pp"),
            ]
        )
    parts = [_render_table(headers, rows, md=(fmt == "md")), ""]
    for s in slices:
        if s["top_wins"] or s["top_losses"]:
            parts.append(f"[{s['slice']}]")
            if s["top_wins"]:
                parts.append("  Wins:   " + " | ".join(s["top_wins"]))
            if s["top_losses"]:
                parts.append("  Losses: " + " | ".join(s["top_losses"]))
    return "\n".join(parts).rstrip()


def _upsert_jsonl(out_path: Path, new_rows: list[dict[str, Any]]) -> tuple[int, int]:
    out_path.parent.mkdir(parents=True, exist_ok=True)
    by_key: dict[tuple[str, str, str], dict[str, Any]] = {}
    if out_path.is_file():
        for raw in out_path.read_text(encoding="utf-8").splitlines():
            line = raw.strip()
            if not line:
                continue
            r = json.loads(line)
            by_key[(str(r["experiment_id"]), str(r["arm_role"]), str(r["task_id"]))] = r
    before = len(by_key)
    for r in new_rows:
        key = (str(r["experiment_id"]), str(r["arm_role"]), str(r["task_id"]))
        by_key[key] = r
    ordered = [by_key[k] for k in sorted(by_key)]
    out_path.write_text("\n".join(json.dumps(r, sort_keys=True) for r in ordered) + "\n", encoding="utf-8")
    return len(ordered) - before, len(ordered)


def _make_row(
    *,
    experiment_id: str,
    experiment_title: str,
    arm_role: str,
    arm_label: str,
    features: list[str],
    suite: str,
    task_id: str,
    language: str,
    model: str,
    hardware: str,
    time_cap_s: int | None,
    loaded_model_count: int,
    harness: str,
    metrics: dict[str, Any],
    source: str,
) -> dict[str, Any]:
    return {
        "experiment_id": experiment_id,
        "experiment_title": experiment_title,
        "arm_role": arm_role,
        "arm_label": arm_label,
        "features": features if arm_role == "treatment" else [],
        "suite": suite,
        "task_id": task_id,
        "language": language,
        "invariants": {
            "model": model,
            "hardware": hardware,
            "time_cap_s": time_cap_s,
            "loaded_model_count": loaded_model_count,
            "harness": harness,
        },
        "metrics": metrics,
        "source": source,
    }


def parse_deepswe_jsonl(
    path: Path,
    *,
    experiment_id: str,
    title: str,
    hardware: str,
    time_cap_s: int | None,
    features: list[str],
    model: str = "gemma-4-12B-it-oQ4e-mtp",
    control_label: str = "stock-omlx",
    treatment_label: str = "dragonfly-engine",
    harness: str = "pi-no-mcp",
) -> list[dict[str, Any]]:
    rows: list[dict[str, Any]] = []
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line:
            continue
        rec = json.loads(line)
        variant = str(rec.get("variant") or "")
        role = "control" if variant == "stock" else "treatment"
        tid = str(rec["task_id"])
        px = rec.get("proxy") or {}
        sv = rec.get("server") or {}
        rows.append(
            _make_row(
                experiment_id=experiment_id,
                experiment_title=title,
                arm_role=role,
                arm_label=control_label if role == "control" else treatment_label,
                features=features,
                suite="deepswe",
                task_id=tid,
                language=DEEPSWE_LANGUAGES.get(tid, "unknown"),
                model=model,
                hardware=hardware,
                time_cap_s=time_cap_s,
                loaded_model_count=1,
                harness=harness,
                metrics={
                    "score": _num(rec.get("score")),
                    "passed": bool(rec.get("passed")),
                    "wall_s": _num(rec.get("wall_s")),
                    "turns": int(rec.get("loops") or 0),
                    "median_ttft_s": _num(px.get("median_ttft_s")),
                    "mean_tps": _num(px.get("mean_tps")),
                    "prompt_tokens": int(px.get("prompt_tokens") or 0),
                    "cached_tokens": int(px.get("cached_tokens") or 0),
                    "completion_tokens": int(px.get("completion_tokens") or 0),
                    "mtp_tok_per_cycle": _num(sv.get("weighted_tok_per_cycle")),
                    "ast_tool_calls": 0,
                    "kv_tokens_saved": 0,
                    "patch_bytes": int(rec.get("patch_bytes") or 0),
                },
                source=path.name,
            )
        )
    return rows


def parse_paired_arm_jsonls(
    ctrl_path: Path,
    treat_path: Path,
    *,
    suite: str,
    experiment_id: str,
    title: str,
    model: str,
    hardware: str,
    time_cap_s: int | None,
    features: list[str],
    control_label: str = "factory-omlx",
    treatment_label: str = "dragonfly-engine",
    control_harness: str | None = None,
    treatment_harness: str | None = None,
    exclude_tasks: set[str] | None = None,
) -> list[dict[str, Any]]:
    def _load(path: Path) -> dict[str, dict[str, Any]]:
        by_task: dict[str, dict[str, Any]] = {}
        for raw in path.read_text(encoding="utf-8").splitlines():
            line = raw.strip()
            if not line:
                continue
            rec = json.loads(line)
            by_task[str(rec["task_id"])] = rec
        return by_task

    ctrl_by_task = _load(ctrl_path)
    treat_by_task = _load(treat_path)
    excl = exclude_tasks or set()
    c_harness = control_harness or ("terminus-2" if suite == "terminal-bench" else "pi-no-mcp")
    t_harness = treatment_harness or ("terminus-2" if suite == "terminal-bench" else "pi-ade+dragonfly-mcp")
    source = f"{ctrl_path.name}+{treat_path.name}"
    out: list[dict[str, Any]] = []

    for tid in sorted(set(ctrl_by_task) & set(treat_by_task)):
        if tid in excl:
            continue
        c_rec = ctrl_by_task[tid]
        t_rec = treat_by_task[tid]
        if suite == "terminal-bench":
            if (
                c_rec.get("failure_mode") == "skipped_rosetta_amd64_crash"
                or t_rec.get("failure_mode") == "skipped_rosetta_amd64_crash"
            ):
                continue
            c_reqs = int((c_rec.get("proxy") or {}).get("requests") or 0)
            t_reqs = int((t_rec.get("proxy") or {}).get("requests") or 0)
            if c_reqs == 0 and t_reqs == 0:
                continue

        for role, label, harness, rec in (
            ("control", control_label, c_harness, c_rec),
            ("treatment", treatment_label, t_harness, t_rec),
        ):
            px = rec.get("proxy") or {}
            deltas = rec.get("deltas") or {}
            sv = rec.get("server_log") or deltas.get("server_log") or rec.get("server") or {}
            kv_idx = deltas.get("kv_index") or {}
            mtp_reqs = int(sv.get("mtp_requests") or 0)
            mtp_val = _num(sv.get("weighted_tok_per_cycle")) if mtp_reqs > 0 else None
            passed_raw = rec.get("passed")
            if passed_raw is None:
                passed_raw = rec.get("is_resolved")
            passed = (
                bool(passed_raw)
                if passed_raw is not None
                else (str(rec.get("status") or "").upper() == "PASS")
            )
            turns = int(rec.get("loops") or 0) if suite != "terminal-bench" else int(px.get("requests") or 0)
            lang = str(
                rec.get("language")
                or (
                    TERMINAL_BENCH_LANGUAGES.get(tid, "unknown")
                    if suite == "terminal-bench"
                    else DEEPSWE_LANGUAGES.get(tid, "unknown")
                )
            )
            out.append(
                _make_row(
                    experiment_id=experiment_id,
                    experiment_title=title,
                    arm_role=role,
                    arm_label=label,
                    features=features,
                    suite=suite,
                    task_id=tid,
                    language=lang,
                    model=model,
                    hardware=hardware,
                    time_cap_s=time_cap_s,
                    loaded_model_count=1,
                    harness=harness,
                    metrics={
                        "score": _num(rec.get("score")),
                        "passed": passed,
                        "wall_s": _num(rec.get("wall_s")),
                        "turns": turns,
                        "median_ttft_s": _num(px.get("median_ttft_s")),
                        "mean_tps": _num(px.get("mean_tps")),
                        "prompt_tokens": int(px.get("prompt_tokens") or 0),
                        "cached_tokens": int(px.get("cached_tokens") or 0),
                        "completion_tokens": int(px.get("completion_tokens") or 0),
                        "mtp_tok_per_cycle": mtp_val,
                        "ast_tool_calls": int(rec.get("ast_tool_calls") or 0),
                        "kv_tokens_saved": int(kv_idx.get("tokens_saved_delta") or 0),
                        "patch_bytes": int(rec.get("patch_bytes") or 0),
                    },
                    source=source,
                )
            )
    return out


def parse_deepswe_log(
    path: Path,
    *,
    experiment_id: str,
    title: str,
    hardware: str,
    time_cap_s: int | None,
    features: list[str],
    model: str = "gemma-4-12B-it-oQ4e-mtp",
    control_label: str = "stock-omlx",
    treatment_label: str = "dragonfly-engine",
    harness: str = "pi-no-mcp",
) -> list[dict[str, Any]]:
    rows: list[dict[str, Any]] = []
    for raw in path.read_text(encoding="utf-8", errors="replace").splitlines():
        m = ARM_LOG_RE.match(raw)
        if not m:
            continue
        role = "control" if m.group("variant") == "stock" else "treatment"
        tid = m.group("task").strip()
        rows.append(
            _make_row(
                experiment_id=experiment_id,
                experiment_title=title,
                arm_role=role,
                arm_label=control_label if role == "control" else treatment_label,
                features=features,
                suite="deepswe",
                task_id=tid,
                language=DEEPSWE_LANGUAGES.get(tid, "unknown"),
                model=model,
                hardware=hardware,
                time_cap_s=time_cap_s,
                loaded_model_count=1,
                harness=harness,
                metrics={
                    "score": float(m.group("score")),
                    "passed": m.group("status") == "PASS",
                    "wall_s": float(m.group("wall")),
                    "turns": int(m.group("loops")),
                    "median_ttft_s": float(m.group("ttft")),
                    "mean_tps": float(m.group("tps")),
                    "prompt_tokens": int(m.group("prompt")),
                    "cached_tokens": int(m.group("cached")),
                    "completion_tokens": None,
                    "mtp_tok_per_cycle": float(m.group("mtp")),
                    "ast_tool_calls": 0,
                    "kv_tokens_saved": 0,
                    "patch_bytes": int(m.group("patch")),
                },
                source=path.name,
            )
        )
    return rows


def _creative_rows_to_ledger(
    *,
    experiment_id: str,
    title: str,
    ctrl_rows: list[dict[str, Any]],
    treat_rows: list[dict[str, Any]],
    ctrl_label: str,
    treat_label: str,
    features: list[str],
    model: str,
    hardware: str,
    ctrl_loaded_models: int,
    treat_loaded_models: int,
    treat_kv_saved: int,
    source: str,
) -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []
    for role, label, items, loaded, kv_saved in (
        ("control", ctrl_label, ctrl_rows, ctrl_loaded_models, 0),
        ("treatment", treat_label, treat_rows, treat_loaded_models, treat_kv_saved),
    ):
        for r in items:
            bench = str(r["bench"])
            score = _num(r.get("auto_score"))
            out.append(
                _make_row(
                    experiment_id=experiment_id,
                    experiment_title=title,
                    arm_role=role,
                    arm_label=label,
                    features=features,
                    suite="creative",
                    task_id=bench,
                    language=CREATIVE_LANGUAGES.get(bench, "unknown"),
                    model=model,
                    hardware=hardware,
                    time_cap_s=None,
                    loaded_model_count=loaded,
                    harness="creative-multiturn",
                    metrics={
                        "score": score,
                        "passed": bool(r.get("status") == "OK" and (score or 0.0) >= 80.0),
                        "wall_s": _num(r.get("total_s")),
                        "turns": None,
                        "median_ttft_s": _num(r.get("ttft_s")),
                        "mean_tps": _num(r.get("tps")),
                        "prompt_tokens": None,
                        "cached_tokens": None,
                        "completion_tokens": int(r.get("completion_tokens") or 0),
                        "mtp_tok_per_cycle": None,
                        "ast_tool_calls": 0,
                        "kv_tokens_saved": kv_saved if bench == "busey" else 0,
                        "patch_bytes": 0,
                    },
                    source=source,
                )
            )
    return out


def parse_sqlite_creative_pair(
    db_path: Path,
    *,
    ctrl_run_id: str,
    treat_run_id: str,
    experiment_id: str,
    title: str,
    features: list[str],
    hardware: str = "M2 Max 64GB",
    ctrl_loaded_models: int = 1,
    treat_loaded_models: int = 1,
    ctrl_label: str | None = None,
    treat_label: str | None = None,
    task_filter: set[str] | None = None,
) -> list[dict[str, Any]]:
    con = sqlite3.connect(str(db_path))
    con.row_factory = sqlite3.Row
    try:
        ctrl = [dict(r) for r in con.execute("SELECT * FROM creative_results WHERE run_id=? ORDER BY id", (ctrl_run_id,))]
        treat = [dict(r) for r in con.execute("SELECT * FROM creative_results WHERE run_id=? ORDER BY id", (treat_run_id,))]
    finally:
        con.close()
    if task_filter:
        ctrl = [r for r in ctrl if r["bench"] in task_filter]
        treat = [r for r in treat if r["bench"] in task_filter]
    model = str((treat[0] if treat else ctrl[0])["model"])
    return _creative_rows_to_ledger(
        experiment_id=experiment_id,
        title=title,
        ctrl_rows=ctrl,
        treat_rows=treat,
        ctrl_label=ctrl_label or ctrl_run_id,
        treat_label=treat_label or treat_run_id,
        features=features,
        model=model,
        hardware=hardware,
        ctrl_loaded_models=ctrl_loaded_models,
        treat_loaded_models=treat_loaded_models,
        treat_kv_saved=0,
        source=f"benchmark_results.db:{ctrl_run_id}:{treat_run_id}",
    )


def parse_sqlite_ast_ab_batch(
    db_path: Path,
    *,
    batch_date: str,
    experiment_id: str,
    title: str,
    ctrl_mode: str,
    treat_mode: str,
    features: list[str],
    hardware: str = "M2 Max 64GB",
    time_cap_s: int | None = 1260,
) -> list[dict[str, Any]]:
    con = sqlite3.connect(str(db_path))
    con.row_factory = sqlite3.Row
    try:
        raw_rows = [
            dict(r)
            for r in con.execute(
                "SELECT * FROM ast_ab_runs WHERE substr(created_at,1,10)=? AND mode IN (?,?) ORDER BY id",
                (batch_date, ctrl_mode, treat_mode),
            )
        ]
    finally:
        con.close()
    # Keep newest row per (task_id, mode) so repeated retries on the same day pair 1:1.
    dedup: dict[tuple[str, str], dict[str, Any]] = {}
    for r in raw_rows:
        dedup[(str(r["task_id"]), str(r["mode"]))] = r
    out: list[dict[str, Any]] = []
    for (tid, mode), r in sorted(dedup.items()):
        role = "control" if mode == ctrl_mode else "treatment"
        in_tok = int(r.get("input_tokens") or 0)
        cached_tok = int(r.get("cache_read_tokens") or 0)
        out.append(
            _make_row(
                experiment_id=experiment_id,
                experiment_title=title,
                arm_role=role,
                arm_label=mode,
                features=features,
                suite=str(r["suite"]),
                task_id=tid,
                language=str(r.get("language") or DEEPSWE_LANGUAGES.get(tid, "unknown")),
                model=str(r.get("served_model") or r["model"]),
                hardware=hardware,
                time_cap_s=time_cap_s,
                loaded_model_count=1,
                harness=str(r.get("harness") or "pi"),
                metrics={
                    "score": _num(r.get("score")),
                    "passed": bool(r.get("passed")),
                    "wall_s": _num(r.get("wall_s")),
                    "turns": int(r.get("loops") or 0),
                    "median_ttft_s": None,
                    "mean_tps": None,
                    "prompt_tokens": in_tok + cached_tok,
                    "cached_tokens": cached_tok,
                    "completion_tokens": int(r.get("output_tokens") or 0),
                    "mtp_tok_per_cycle": None,
                    "ast_tool_calls": int(r.get("ast_tool_calls") or 0),
                    "kv_tokens_saved": 0,
                    "patch_bytes": 0,
                },
                source=f"benchmark_results.db:ast_ab_runs:{batch_date}",
            )
        )
    return out


def _parse_4way_or_pi_ade(
    path: Path,
    *,
    experiment_id: str,
    title: str,
    ctrl_key: str,
    treat_key: str,
    features: list[str],
    hardware: str,
    time_cap_s: int | None,
    harness: str,
) -> list[dict[str, Any]]:
    data = json.loads(path.read_text(encoding="utf-8"))
    model = str(data["meta"]["model"])
    by_key = {a["key"]: a for a in data["arms"]}
    out: list[dict[str, Any]] = []
    for role, key in (("control", ctrl_key), ("treatment", treat_key)):
        arm = by_key[key]
        for t in arm["tasks"]:
            tid = str(t["task"])
            grade = t.get("grade") or {}
            in_tok = int(t.get("input_tokens") or 0)
            cached_tok = int(t.get("cache_read_tokens") or 0)
            out.append(
                _make_row(
                    experiment_id=experiment_id,
                    experiment_title=title,
                    arm_role=role,
                    arm_label=key,
                    features=features,
                    suite="deepswe",
                    task_id=tid,
                    language=str(t.get("language") or DEEPSWE_LANGUAGES.get(tid, "unknown")),
                    model=model,
                    hardware=hardware,
                    time_cap_s=time_cap_s,
                    loaded_model_count=1,
                    harness=harness,
                    metrics={
                        "score": _num(grade.get("score")),
                        "passed": bool(grade.get("passed")),
                        "wall_s": _num(t.get("wall_s")),
                        "turns": int(t.get("turns") or 0),
                        "median_ttft_s": _num(t.get("mean_ttft_s")),
                        "mean_tps": _num(t.get("mean_tps")),
                        "prompt_tokens": in_tok + cached_tok,
                        "cached_tokens": cached_tok,
                        "completion_tokens": int(t.get("output_tokens") or 0),
                        "mtp_tok_per_cycle": None,
                        "ast_tool_calls": int(t.get("ast_tool_calls") or 0),
                        "kv_tokens_saved": 0,
                        "patch_bytes": int(grade.get("patch_bytes") or 0),
                    },
                    source=path.name,
                )
            )
    return out


def _parse_jd548_replay(path: Path) -> list[dict[str, Any]]:
    data = json.loads(path.read_text(encoding="utf-8"))
    model = str(data["model"])
    out: list[dict[str, Any]] = []
    for tr in data["traces"]:
        tid = str(tr["session_id"])
        for role, prefix, label in (("control", "off", "overlay-off"), ("treatment", "on", "overlay-on")):
            cycles = int(tr[f"{prefix}_cycles"])
            ms_per_cyc = float(tr[f"{prefix}_ms_per_cycle"])
            out.append(
                _make_row(
                    experiment_id="micro-compaction-draft-jd548",
                    experiment_title="JD-548 Compaction Draft Replay (20 Real Traces)",
                    arm_role=role,
                    arm_label=label,
                    features=["compaction_draft"],
                    suite="micro-replay",
                    task_id=tid,
                    language="trace",
                    model=model,
                    hardware="M2 Max 64GB",
                    time_cap_s=None,
                    loaded_model_count=1,
                    harness="replay-jd548",
                    metrics={
                        "score": 100.0 if bool(tr.get("greedy_exact_match")) else 0.0,
                        "passed": bool(tr.get("greedy_exact_match")),
                        "wall_s": round(ms_per_cyc * cycles / 1000.0, 4),
                        "turns": 1,
                        "median_ttft_s": _num(tr.get(f"{prefix}_ttft_s")),
                        "mean_tps": _num(tr.get(f"{prefix}_tps")),
                        "prompt_tokens": int(tr.get("ingest_tokens") or 0),
                        "cached_tokens": int(tr.get(f"{prefix}_cached_tokens") or 0),
                        "completion_tokens": int(tr.get(f"{prefix}_completion_tokens") or 0),
                        "mtp_tok_per_cycle": _num(tr.get(f"{prefix}_tok_per_cycle")),
                        "ast_tool_calls": 0,
                        "kv_tokens_saved": 0,
                        "patch_bytes": 0,
                    },
                    source=path.name,
                )
            )
    return out


def _parse_pr5_kv_probe(before_path: Path, after_path: Path) -> list[dict[str, Any]]:
    before = json.loads(before_path.read_text(encoding="utf-8"))
    after = json.loads(after_path.read_text(encoding="utf-8"))
    out: list[dict[str, Any]] = []
    for role, payload, label in (("control", before, "pre-pr5"), ("treatment", after, "pr5-bc00b752")):
        for bucket in ("oversized", "moderate"):
            for item in payload[bucket]:
                turn = int(item["turn"])
                out.append(
                    _make_row(
                        experiment_id="micro-kv-prefix-stability-pr5",
                        experiment_title="PR #5 KV Index Prefix Stability Probe (Oversized vs Moderate)",
                        arm_role=role,
                        arm_label=label,
                        features=["kv_hashmap_index"],
                        suite="micro-probe",
                        task_id=f"{bucket}-turn-{turn}",
                        language="probe",
                        model="Qwen4-35B-A3B-oQ4e-mtp",
                        hardware="M2 Max 64GB",
                        time_cap_s=None,
                        loaded_model_count=1,
                        harness="kv-probe",
                        metrics={
                            "score": None,
                            "passed": None,
                            "wall_s": _num(item.get("total_s")),
                            "turns": turn,
                            "median_ttft_s": _num(item.get("ttft_s")),
                            "mean_tps": None,
                            "prompt_tokens": None,
                            "cached_tokens": None,
                            "completion_tokens": None,
                            "mtp_tok_per_cycle": None,
                            "ast_tool_calls": 0,
                            "kv_tokens_saved": int(item.get("kv_saved_delta") or 0),
                            "patch_bytes": 0,
                        },
                        source=f"{before_path.name}+{after_path.name}",
                    )
                )
    return out


def seed_workspace(ledger_dir: Path, scratch_dir: Path, bench_dir: Path, step3242_log: Path) -> dict[str, int]:
    results: dict[str, int] = {}

    deepswe_rows: list[dict[str, Any]] = []
    deepswe_rows.extend(
        parse_deepswe_jsonl(
            scratch_dir / "deepswe-unlimited" / "local-m2max-deepswe-unlimited-results.jsonl",
            experiment_id="deepswe-unlimited-m2max-pr5-pr7",
            title="DeepSWE Curated-10 Unlimited: Stock oMLX vs Engine PR #5 + PR #7",
            hardware="M2 Max 64GB",
            time_cap_s=None,
            features=["kv_hashmap_index", "ssd_tail_eviction", "repo_ngram"],
            control_label="stock-omlx-158bfe29",
            treatment_label="engine-pr5-pr7-bc00b752+3e7877ed",
        )
    )
    deepswe_rows.extend(
        parse_deepswe_log(
            step3242_log,
            experiment_id="deepswe-270s-m2max-pr5",
            title="DeepSWE Curated-10 (270s Cap): Stock oMLX vs Engine PR #5",
            hardware="M2 Max 64GB",
            time_cap_s=270,
            features=["kv_hashmap_index", "repo_ngram"],
            control_label="stock-omlx-158bfe29",
            treatment_label="engine-pr5-bc00b752",
        )
    )
    deepswe_rows.extend(
        parse_deepswe_jsonl(
            bench_dir / "creative" / "ast-ab" / "omlx-engine-ab" / "omlx-deepswe-ab-results.jsonl",
            experiment_id="deepswe-270s-slidepro-jd282",
            title="DeepSWE Curated-10 (270s Cap, slide-pro): Stock oMLX vs JD-282 Patched",
            hardware="slide-pro",
            time_cap_s=270,
            features=["repo_ngram"],
            control_label="stock-omlx-158bfe29",
            treatment_label="engine-jd282-ai-omlx-ast",
        )
    )
    _, results["deepswe_engine.jsonl"] = _upsert_jsonl(ledger_dir / "deepswe_engine.jsonl", deepswe_rows)

    orig_c = json.loads((scratch_dir / "original_omlx_creative_summary.json").read_text(encoding="utf-8"))
    pr5_c = json.loads((scratch_dir / "pr5_creative_summary.json").read_text(encoding="utf-8"))
    ab_c = json.loads((scratch_dir / "ab_single_model_summary.json").read_text(encoding="utf-8"))
    db_path = bench_dir / "benchmark_results.db"

    creative_rows: list[dict[str, Any]] = []
    creative_rows.extend(
        _creative_rows_to_ledger(
            experiment_id="creative-multiturn-pr5-vs-stock",
            title="Creative Multi-Turn: Original oMLX vs Engine PR #5 (1 Model)",
            ctrl_rows=orig_c["rows"],
            treat_rows=pr5_c["rows"],
            ctrl_label="original-omlx-0.8.6rc1",
            treat_label="engine-pr5-fb04b45c",
            features=["kv_hashmap_index", "compaction_draft", "repo_ngram"],
            model=str(pr5_c["model"]),
            hardware="M2 Max 64GB",
            ctrl_loaded_models=1,
            treat_loaded_models=1,
            treat_kv_saved=int(pr5_c.get("kv_saved_delta") or 0),
            source="original_omlx_creative_summary.json+pr5_creative_summary.json",
        )
    )
    creative_rows.extend(
        _creative_rows_to_ledger(
            experiment_id="creative-multiturn-pr5-vs-expoff",
            title="Creative Multi-Turn: Engine Exp OFF vs Engine PR #5 (1 Model)",
            ctrl_rows=ab_c["off"]["rows"],
            treat_rows=pr5_c["rows"],
            ctrl_label="engine-exp-off-528d",
            treat_label="engine-pr5-fb04b45c",
            features=["kv_hashmap_index", "compaction_draft"],
            model=str(pr5_c["model"]),
            hardware="M2 Max 64GB",
            ctrl_loaded_models=1,
            treat_loaded_models=1,
            treat_kv_saved=int(pr5_c.get("kv_saved_delta") or 0),
            source="ab_single_model_summary.json+pr5_creative_summary.json",
        )
    )
    creative_rows.extend(
        _creative_rows_to_ledger(
            experiment_id="creative-multiturn-prepr5-vs-expoff",
            title="Creative Multi-Turn: Engine Exp OFF vs Pre-PR #5 Exp ON (1 Model)",
            ctrl_rows=ab_c["off"]["rows"],
            treat_rows=ab_c["on"]["rows"],
            ctrl_label="engine-exp-off-528d",
            treat_label="engine-pre-pr5-e9da",
            features=["kv_hashmap_index_pre_pr5", "compaction_draft"],
            model=str(ab_c["model"]),
            hardware="M2 Max 64GB",
            ctrl_loaded_models=1,
            treat_loaded_models=1,
            treat_kv_saved=int(ab_c["on"].get("kv_index_tokens_saved_delta") or 0),
            source="ab_single_model_summary.json",
        )
    )
    creative_rows.extend(
        parse_sqlite_creative_pair(
            db_path,
            ctrl_run_id="20261223T185611Z-9ccf",
            treat_run_id="20261223T102548Z-6bbd",
            experiment_id="creative-multiturn-confounded-3models",
            title="Creative Multi-Turn: Original oMLX (1 Model) vs Confounded 3-Model Run",
            features=["kv_hashmap_index", "compaction_draft", "repo_ngram"],
            hardware="M2 Max 64GB",
            ctrl_loaded_models=1,
            treat_loaded_models=3,
            ctrl_label="original-omlx-1model",
            treat_label="engine-exp-3models-6bbd",
            task_filter={"megabonk-3d", "megabonk-2d", "horse"},
        )
    )
    _, results["creative_multiturn.jsonl"] = _upsert_jsonl(ledger_dir / "creative_multiturn.jsonl", creative_rows)

    four_way_path = REPO_ROOT / "docs" / "benchmarks" / "dragonfly-4way-summary.json"
    pi_ade_path = REPO_ROOT / "docs" / "benchmarks" / "dragonfly-pi-ade-summary.json"
    mcp_rows: list[dict[str, Any]] = []
    mcp_rows.extend(
        _parse_4way_or_pi_ade(
            four_way_path,
            experiment_id="deepswe-4way-ast-mcp",
            title="DeepSWE 4-Way: Stock oMLX vs Stock + Dragonfly MCP",
            ctrl_key="stock_omlx",
            treat_key="dragonfly_exp_off",
            features=["ast_mcp"],
            hardware="M2 Max 64GB",
            time_cap_s=None,
            harness="pi-mcp",
        )
    )
    mcp_rows.extend(
        _parse_4way_or_pi_ade(
            four_way_path,
            experiment_id="deepswe-4way-engine-ngram",
            title="DeepSWE 4-Way: Stock + Dragonfly MCP vs Dragonfly Engine Indexed",
            ctrl_key="dragonfly_exp_off",
            treat_key="dragonfly_indexed",
            features=["repo_ngram"],
            hardware="M2 Max 64GB",
            time_cap_s=None,
            harness="pi-mcp",
        )
    )
    mcp_rows.extend(
        _parse_4way_or_pi_ade(
            pi_ade_path,
            experiment_id="deepswe-pi-ade-mcp",
            title="DeepSWE 3-Stage pi-ade: Stock vs Adaptive Fresh",
            ctrl_key="stock_omlx_3stage",
            treat_key="dragonfly_adaptive_fresh",
            features=["ast_mcp", "symbol_codec"],
            hardware="M2 Max 64GB",
            time_cap_s=3000,
            harness="pi-ade-3stage",
        )
    )
    mcp_rows.extend(
        _parse_4way_or_pi_ade(
            pi_ade_path,
            experiment_id="deepswe-pi-ade-adaptive-stack",
            title="DeepSWE 3-Stage pi-ade: Stock vs Adaptive Indexed Full Stack",
            ctrl_key="stock_omlx_3stage",
            treat_key="dragonfly_adaptive_indexed",
            features=["ast_mcp", "symbol_codec", "repo_ngram"],
            hardware="M2 Max 64GB",
            time_cap_s=3000,
            harness="pi-ade-3stage",
        )
    )
    mcp_rows.extend(
        parse_sqlite_ast_ab_batch(
            db_path,
            batch_date="2026-12-07",
            experiment_id="pilot-ast-mcp-vs-plain-2026-12-07",
            title="Pilot 2026-12-07: Plain Tools vs Dragonfly AST MCP",
            ctrl_mode="baseline",
            treat_mode="ast_cache",
            features=["ast_mcp"],
            hardware="M2 Max 64GB",
            time_cap_s=None,
        )
    )
    mcp_rows.extend(
        parse_sqlite_ast_ab_batch(
            db_path,
            batch_date="2026-12-08",
            experiment_id="deepswe-codec-2026-12-08",
            title="DeepSWE Codec Batch 2026-12-08: Codec OFF vs ON",
            ctrl_mode="ast_codec_off",
            treat_mode="ast_codec_on",
            features=["symbol_codec"],
            hardware="M2 Max 64GB",
            time_cap_s=1260,
        )
    )
    mcp_rows.extend(
        parse_sqlite_ast_ab_batch(
            db_path,
            batch_date="2026-12-09",
            experiment_id="deepswe-codec-2026-12-09",
            title="DeepSWE Codec Batch 2026-12-09: Codec OFF vs ON",
            ctrl_mode="ast_codec_off",
            treat_mode="ast_codec_on",
            features=["symbol_codec"],
            hardware="M2 Max 64GB",
            time_cap_s=1260,
        )
    )
    _, results["dragonfly_mcp_codec.jsonl"] = _upsert_jsonl(ledger_dir / "dragonfly_mcp_codec.jsonl", mcp_rows)

    micro_rows: list[dict[str, Any]] = []
    micro_rows.extend(_parse_jd548_replay(scratch_dir / "jd548-report.json"))
    micro_rows.extend(_parse_pr5_kv_probe(scratch_dir / "pr5_before.json", scratch_dir / "pr5_after.json"))
    _, results["micro_subsystems.jsonl"] = _upsert_jsonl(ledger_dir / "micro_subsystems.jsonl", micro_rows)

    return results


def render_html(
    pairs: list[PairResult],
    *,
    include_confounded: bool,
    score_deadband: float,
    latency_deadband_pct: float,
) -> str:
    summaries = summarize_experiments(pairs, include_confounded)
    slice_data = {
        dim: compute_slices(pairs, dim, include_confounded)
        for dim in ("feature", "context-depth", "suite", "language")
    }
    pair_rows = [
        {
            "experiment_id": p.experiment_id,
            "experiment_title": p.experiment_title,
            "suite": p.suite,
            "task_id": p.task_id,
            "language": p.language,
            "features": p.features,
            "context_depth": p.context_depth,
            "regime": p.regime,
            "regime_label": REGIME_LABELS[p.regime],
            "confounded": p.confounded,
            "confound_reasons": p.confound_reasons,
            "ctrl_score": p.control["metrics"].get("score"),
            "treat_score": p.treatment["metrics"].get("score"),
            "delta_score": None if p.delta_score is None else round(p.delta_score, 2),
            "wall_delta_pct": None if p.wall_delta_pct is None else round(p.wall_delta_pct, 1),
            "ttft_delta_pct": None if p.ttft_delta_pct is None else round(p.ttft_delta_pct, 1),
            "cache_ctrl_pct": None if p.cache_ctrl_pct is None else round(p.cache_ctrl_pct, 1),
            "cache_treat_pct": None if p.cache_treat_pct is None else round(p.cache_treat_pct, 1),
            "cache_delta_pp": None if p.cache_delta_pp is None else round(p.cache_delta_pp, 1),
            "tps_delta_pct": None if p.tps_delta_pct is None else round(p.tps_delta_pct, 1),
            "mtp_delta": None if p.mtp_delta is None else round(p.mtp_delta, 2),
            "ctrl_wall_s": p.control["metrics"].get("wall_s"),
            "treat_wall_s": p.treatment["metrics"].get("wall_s"),
        }
        for p in pairs
    ]
    payload_json = json.dumps(
        {
            "summaries": summaries,
            "slices": slice_data,
            "pairs": pair_rows,
            "regime_order": list(REGIME_ORDER),
            "regime_labels": REGIME_LABELS,
            "include_confounded": include_confounded,
            "score_deadband": score_deadband,
            "latency_deadband_pct": latency_deadband_pct,
        },
        separators=(",", ":"),
    ).replace("</", "<\\/")

    total_active = sum(s["pairs"] for s in summaries)
    total_conf = sum(s["confounded"] for s in summaries)
    total_help = sum(s["help"] for s in summaries)
    total_hurt = sum(s["hurt"] for s in summaries)
    total_floor = sum(s["counts"]["unsolved_floor"] for s in summaries)

    return f"""<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Dragonfly &amp; Engine Experiment Report</title>
<style>
  :root {{
    --exp-green: #22c55e;
    --exp-teal: #14b8a6;
    --exp-slate: #94a3b8;
    --exp-amber: #f59e0b;
    --exp-orange: #f97316;
    --exp-red: #ef4444;
    --exp-purple: #a78bfa;
  }}
  * {{ box-sizing: border-box; }}
  html, body {{
    margin: 0;
    padding: 0;
    background: var(--background, #0f1115);
    color: var(--foreground, #ececef);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif);
    font-size: 13px;
    line-height: 1.45;
  }}
  .shell {{ padding: 12px 0; }}
  .head {{ display: flex; flex-wrap: wrap; justify-content: space-between; align-items: baseline; gap: 8px; margin-bottom: 12px; }}
  h1 {{ margin: 0; font-size: 17px; font-weight: 700; }}
  .meta {{ color: var(--muted-foreground, #9a9aa2); font-size: 12px; }}
  .kpis {{ display: grid; grid-template-columns: repeat(auto-fit, minmax(120px, 1fr)); gap: 8px; margin-bottom: 12px; }}
  .kpi {{
    background: var(--card, #181a20);
    color: var(--card-foreground, #ececef);
    border: 1px solid var(--border, #2c303a);
    border-radius: var(--radius, 8px);
    padding: 10px 12px;
  }}
  .kpi .lbl {{ font-size: 11px; color: var(--muted-foreground, #9a9aa2); text-transform: uppercase; letter-spacing: .04em; }}
  .kpi .val {{ font-size: 20px; font-weight: 700; font-family: var(--font-mono, ui-monospace, monospace); margin-top: 2px; }}
  .tabs {{ display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 12px; border-bottom: 1px solid var(--border, #2c303a); padding-bottom: 8px; }}
  button.tab, button.pill {{
    border: 1px solid var(--border, #2c303a);
    background: var(--card, #181a20);
    color: var(--card-foreground, #ececef);
    border-radius: 999px;
    padding: 5px 12px;
    font-size: 12px;
    cursor: pointer;
    font-family: inherit;
  }}
  button.tab:hover, button.pill:hover {{
    background: var(--accent, #252934);
    color: var(--accent-foreground, #ececef);
  }}
  button.tab.active, button.pill.active {{
    background: var(--primary, #3b82f6);
    color: var(--primary-foreground, #fff);
    border-color: var(--primary, #3b82f6);
  }}
  .panel {{
    background: var(--card, #181a20);
    color: var(--card-foreground, #ececef);
    border: 1px solid var(--border, #2c303a);
    border-radius: var(--radius, 8px);
    padding: 16px;
    margin-bottom: 12px;
  }}
  .controls {{ display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 10px; }}
  select {{
    background: var(--muted, #22252e);
    color: var(--foreground, #ececef);
    border: 1px solid var(--input, #353945);
    border-radius: 6px;
    padding: 4px 8px;
    font-size: 12px;
    font-family: inherit;
  }}
  .table-wrap {{ overflow-x: auto; }}
  table {{ width: 100%; border-collapse: collapse; font-size: 12px; }}
  th, td {{ padding: 6px 8px; text-align: left; border-bottom: 1px solid var(--border, #2c303a); vertical-align: top; }}
  th {{ color: var(--muted-foreground, #9a9aa2); font-weight: 600; white-space: nowrap; }}
  td.num, th.num {{ text-align: right; font-family: var(--font-mono, ui-monospace, monospace); white-space: nowrap; }}
  .bar {{ display: flex; height: 10px; min-width: 120px; border-radius: 5px; overflow: hidden; background: var(--muted, #22252e); }}
  .seg-help {{ background: var(--exp-green); }}
  .seg-qual {{ background: var(--exp-teal); }}
  .seg-neut {{ background: var(--exp-slate); }}
  .seg-lat {{ background: var(--exp-amber); }}
  .seg-traj {{ background: var(--exp-orange); }}
  .seg-loss {{ background: var(--exp-red); }}
  .seg-floor {{ background: var(--exp-purple); }}
  .badge {{
    display: inline-block;
    padding: 1px 7px;
    border-radius: 999px;
    font-size: 11px;
    font-weight: 600;
    white-space: nowrap;
    border: 1px solid transparent;
  }}
  .b-net_win {{ color: var(--exp-green); border-color: color-mix(in srgb, var(--exp-green) 45%, transparent); }}
  .b-quality_win {{ color: var(--exp-teal); border-color: color-mix(in srgb, var(--exp-teal) 45%, transparent); }}
  .b-neutral {{ color: var(--exp-slate); border-color: color-mix(in srgb, var(--exp-slate) 45%, transparent); }}
  .b-latency_regression {{ color: var(--exp-amber); border-color: color-mix(in srgb, var(--exp-amber) 45%, transparent); }}
  .b-trajectory_regression {{ color: var(--exp-orange); border-color: color-mix(in srgb, var(--exp-orange) 45%, transparent); }}
  .b-net_loss {{ color: var(--exp-red); border-color: color-mix(in srgb, var(--exp-red) 45%, transparent); }}
  .b-unsolved_floor {{ color: var(--exp-purple); border-color: color-mix(in srgb, var(--exp-purple) 45%, transparent); }}
  .b-conf {{ color: var(--exp-red); border-color: color-mix(in srgb, var(--exp-red) 45%, transparent); margin-left: 4px; }}
  .pos {{ color: var(--exp-green); }}
  .neg {{ color: var(--exp-red); }}
  .muted {{ color: var(--muted-foreground, #9a9aa2); }}
  .mono {{ font-family: var(--font-mono, ui-monospace, monospace); }}
  .legend {{ display: flex; flex-wrap: wrap; gap: 10px; font-size: 11px; color: var(--muted-foreground, #9a9aa2); margin-top: 8px; }}
  .dot {{ display: inline-block; width: 8px; height: 8px; border-radius: 2px; margin-right: 4px; vertical-align: middle; }}
  .hidden {{ display: none; }}
</style>
</head>
<body>
<div class="shell">
  <div class="head">
    <h1>Dragonfly &amp; Engine Experiments — Help vs Hurt</h1>
    <div class="meta">{len(summaries)} experiments · deadbands: &plusmn;{html_lib.escape(str(score_deadband))} score pts, &plusmn;{html_lib.escape(str(latency_deadband_pct))}% latency · confounded quarantined: {total_conf}</div>
  </div>
  <div class="kpis">
    <div class="kpi"><div class="lbl">Valid Pairs</div><div class="val">{total_active}</div></div>
    <div class="kpi"><div class="lbl">Help (Net+Qual)</div><div class="val" style="color:var(--exp-green)">{total_help}</div></div>
    <div class="kpi"><div class="lbl">Hurt (Lat+Traj+Loss)</div><div class="val" style="color:var(--exp-red)">{total_hurt}</div></div>
    <div class="kpi"><div class="lbl">Unsolved Floor</div><div class="val" style="color:var(--exp-purple)">{total_floor}</div></div>
    <div class="kpi"><div class="lbl">Confounded</div><div class="val" style="color:var(--exp-amber)">{total_conf}</div></div>
  </div>
  <div class="tabs">
    <button class="tab active" data-tab="slices">Where Features Help vs Hurt (Slices)</button>
    <button class="tab" data-tab="matrix">Experiment Matrix</button>
    <button class="tab" data-tab="pairs">Per-Task Paired Explorer</button>
  </div>

  <div id="tab-slices" class="panel">
    <div class="controls">
      <span class="muted">Slice by:</span>
      <button class="pill active" data-dim="feature">Feature</button>
      <button class="pill" data-dim="context-depth">Context Depth</button>
      <button class="pill" data-dim="suite">Suite</button>
      <button class="pill" data-dim="language">Language</button>
    </div>
    <div class="table-wrap"><table id="slices-table"></table></div>
    <div class="legend">
      <span><span class="dot seg-help"></span>Net Win</span>
      <span><span class="dot seg-qual"></span>Quality Win</span>
      <span><span class="dot seg-neut"></span>Neutral</span>
      <span><span class="dot seg-lat"></span>Latency Reg</span>
      <span><span class="dot seg-traj"></span>Trajectory Reg</span>
      <span><span class="dot seg-loss"></span>Net Loss</span>
      <span><span class="dot seg-floor"></span>Unsolved Floor (0 vs 0)</span>
    </div>
  </div>

  <div id="tab-matrix" class="panel hidden">
    <div class="table-wrap"><table id="matrix-table"></table></div>
  </div>

  <div id="tab-pairs" class="panel hidden">
    <div class="controls">
      <label class="muted">Experiment <select id="filter-exp"></select></label>
      <label class="muted">Regime <select id="filter-regime"></select></label>
    </div>
    <div class="table-wrap"><table id="pairs-table"></table></div>
  </div>
</div>
<script>
const DATA = {payload_json};
function esc(s) {{
  return String(s ?? '').replace(/[&<>"']/g, c => ({{'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}})[c]);
}}
function fmt(v, spec, suffix) {{
  if (v === null || v === undefined || Number.isNaN(v)) return 'n/a';
  const sign = (spec === '+' && v > 0) ? '+' : '';
  return sign + Number(v).toFixed(suffix === 'MTP' ? 2 : 1) + (suffix === 'MTP' ? '' : suffix);
}}
function clsDelta(v, lowerBetter) {{
  if (v === null || v === undefined || v === 0) return 'muted';
  const good = lowerBetter ? v < 0 : v > 0;
  return good ? 'pos' : 'neg';
}}
function barHtml(counts, total) {{
  if (!total) return '<span class="muted">n/a</span>';
  const segs = [
    ['net_win','seg-help'],['quality_win','seg-qual'],['neutral','seg-neut'],
    ['latency_regression','seg-lat'],['trajectory_regression','seg-traj'],
    ['net_loss','seg-loss'],['unsolved_floor','seg-floor']
  ];
  return '<div class="bar">' + segs.map(([k,c]) => {{
    const n = counts[k] || 0;
    return n ? `<div class="${{c}}" style="width:${{(n/total*100).toFixed(1)}}%" title="${{esc(DATA.regime_labels[k])}}: ${{n}}"></div>` : '';
  }}).join('') + '</div>';
}}
function renderSlices(dim) {{
  const rows = DATA.slices[dim] || [];
  let h = '<thead><tr><th>Slice</th><th>Distribution</th><th class="num">Pairs</th><th class="num">Help</th><th class="num">Hurt</th><th class="num">Floor</th><th class="num">Conf</th><th class="num">&Delta;Score</th><th class="num">&Delta;Wall%</th><th class="num">&Delta;TTFT%</th><th class="num">&Delta;Cache</th></tr></thead><tbody>';
  for (const r of rows) {{
    h += `<tr><td class="mono">${{esc(r.slice)}}</td><td>${{barHtml(r.counts, r.pairs)}}</td>` +
      `<td class="num">${{r.pairs}}</td>` +
      `<td class="num pos">${{r.help}}${{r.help_pct!=null?' ('+Math.round(r.help_pct)+'%)':''}}</td>` +
      `<td class="num neg">${{r.hurt}}${{r.hurt_pct!=null?' ('+Math.round(r.hurt_pct)+'%)':''}}</td>` +
      `<td class="num" style="color:var(--exp-purple)">${{r.counts.unsolved_floor}}</td>` +
      `<td class="num muted">${{r.confounded_excluded}}</td>` +
      `<td class="num ${{clsDelta(r.mean_delta_score,false)}}">${{fmt(r.mean_delta_score,'+','')}}</td>` +
      `<td class="num ${{clsDelta(r.median_wall_delta_pct,true)}}">${{fmt(r.median_wall_delta_pct,'+','%')}}</td>` +
      `<td class="num ${{clsDelta(r.median_ttft_delta_pct,true)}}">${{fmt(r.median_ttft_delta_pct,'+','%')}}</td>` +
      `<td class="num ${{clsDelta(r.cache_delta_pp,false)}}">${{fmt(r.cache_delta_pp,'+','pp')}}</td></tr>`;
  }}
  h += '</tbody>';
  document.getElementById('slices-table').innerHTML = h;
}}
function renderMatrix() {{
  let h = '<thead><tr><th>Experiment</th><th>Suite</th><th>Distribution</th><th class="num">Pairs</th><th class="num">Help/Hurt</th><th class="num">Floor</th><th class="num">Conf</th><th class="num">&Delta;Score</th><th class="num">&Delta;Wall%</th><th class="num">&Delta;TTFT%</th><th class="num">&Delta;Cache</th><th>Verdict</th></tr></thead><tbody>';
  for (const s of DATA.summaries) {{
    h += `<tr><td><div class="mono">${{esc(s.experiment_id)}}</div><div class="muted">${{esc(s.experiment_title)}}</div></td>` +
      `<td>${{esc(s.suite)}}</td><td>${{barHtml(s.counts, s.pairs)}}</td>` +
      `<td class="num">${{s.pairs}}</td><td class="num"><span class="pos">${{s.help}}</span>/<span class="neg">${{s.hurt}}</span></td>` +
      `<td class="num" style="color:var(--exp-purple)">${{s.counts.unsolved_floor}}</td>` +
      `<td class="num muted">${{s.confounded}}</td>` +
      `<td class="num ${{clsDelta(s.mean_delta_score,false)}}">${{fmt(s.mean_delta_score,'+','')}}</td>` +
      `<td class="num ${{clsDelta(s.agg_wall_delta_pct,true)}}">${{fmt(s.agg_wall_delta_pct,'+','%')}}</td>` +
      `<td class="num ${{clsDelta(s.median_ttft_delta_pct,true)}}">${{fmt(s.median_ttft_delta_pct,'+','%')}}</td>` +
      `<td class="num ${{clsDelta(s.cache_delta_pp,false)}}">${{fmt(s.cache_delta_pp,'+','pp')}}</td>` +
      `<td>${{esc(s.verdict)}}</td></tr>`;
  }}
  h += '</tbody>';
  document.getElementById('matrix-table').innerHTML = h;
}}
function renderPairs() {{
  const fe = document.getElementById('filter-exp').value;
  const fr = document.getElementById('filter-regime').value;
  const rows = DATA.pairs.filter(p => (fe === 'ALL' || p.experiment_id === fe) && (fr === 'ALL' || (fr === 'CONFOUNDED' ? p.confounded : p.regime === fr)));
  let h = '<thead><tr><th>Experiment</th><th>Task</th><th>Regime</th><th>Depth</th><th class="num">Score</th><th class="num">&Delta;Wall%</th><th class="num">&Delta;TTFT%</th><th class="num">&Delta;Cache</th><th class="num">&Delta;MTP</th></tr></thead><tbody>';
  for (const p of rows) {{
    const sc = (p.ctrl_score != null && p.treat_score != null) ? `${{p.ctrl_score.toFixed(1)}}&rarr;${{p.treat_score.toFixed(1)}}` : 'n/a';
    const conf = p.confounded ? `<span class="badge b-conf" title="${{esc(p.confound_reasons.join('; '))}}">Confounded</span>` : '';
    h += `<tr><td class="mono muted">${{esc(p.experiment_id)}}</td><td class="mono">${{esc(p.task_id)}}</td>` +
      `<td><span class="badge b-${{esc(p.regime)}}">${{esc(p.regime_label)}}</span>${{conf}}</td>` +
      `<td class="muted">${{esc(p.context_depth.split(' ')[0])}}</td>` +
      `<td class="num">${{sc}}</td>` +
      `<td class="num ${{clsDelta(p.wall_delta_pct,true)}}">${{fmt(p.wall_delta_pct,'+','%')}}</td>` +
      `<td class="num ${{clsDelta(p.ttft_delta_pct,true)}}">${{fmt(p.ttft_delta_pct,'+','%')}}</td>` +
      `<td class="num ${{clsDelta(p.cache_delta_pp,false)}}">${{fmt(p.cache_delta_pp,'+','pp')}}</td>` +
      `<td class="num ${{clsDelta(p.mtp_delta,false)}}">${{fmt(p.mtp_delta,'+','MTP')}}</td></tr>`;
  }}
  h += '</tbody>';
  document.getElementById('pairs-table').innerHTML = h;
}}
document.querySelectorAll('button.tab').forEach(btn => btn.addEventListener('click', () => {{
  document.querySelectorAll('button.tab').forEach(b => b.classList.remove('active'));
  btn.classList.add('active');
  ['slices','matrix','pairs'].forEach(t => document.getElementById('tab-' + t).classList.toggle('hidden', t !== btn.dataset.tab));
}}));
document.querySelectorAll('button.pill').forEach(btn => btn.addEventListener('click', () => {{
  document.querySelectorAll('button.pill').forEach(b => b.classList.remove('active'));
  btn.classList.add('active');
  renderSlices(btn.dataset.dim);
}}));
const expSel = document.getElementById('filter-exp');
expSel.innerHTML = '<option value="ALL">All experiments</option>' + DATA.summaries.map(s => `<option value="${{esc(s.experiment_id)}}">${{esc(s.experiment_id)}}</option>`).join('');
const regSel = document.getElementById('filter-regime');
regSel.innerHTML = '<option value="ALL">All regimes</option>' + DATA.regime_order.map(r => `<option value="${{esc(r)}}">${{esc(DATA.regime_labels[r])}}</option>`).join('') + '<option value="CONFOUNDED">Confounded only</option>';
expSel.addEventListener('change', renderPairs);
regSel.addEventListener('change', renderPairs);
renderSlices('feature');
renderMatrix();
renderPairs();
</script>
</body>
</html>
"""


def _add_common_args(p: argparse.ArgumentParser) -> None:
    p.add_argument("--ledger-dir", type=Path, default=DEFAULT_LEDGER_DIR)
    p.add_argument("--feature", default=None)
    p.add_argument("--suite", default=None)
    p.add_argument("--experiment", dest="experiment_filter", default=None, help="Comma-separated experiment_id filter")
    p.add_argument("--include-confounded", action="store_true")
    p.add_argument("--score-deadband", type=float, default=2.0)
    p.add_argument("--latency-deadband", type=float, default=10.0)
    p.add_argument("--format", choices=("table", "md", "json"), default="table")


def main(argv: list[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    if not raw_argv or raw_argv[0].startswith("-"):
        raw_argv = ["summary", *raw_argv]

    ap = argparse.ArgumentParser(description="Paired Dragonfly and Dragonfly Engine experiment reporter")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_sum = sub.add_parser("summary", help="Show cross-experiment regime matrix")
    _add_common_args(p_sum)

    p_cmp = sub.add_parser("compare", help="Show paired task breakdown for one experiment")
    p_cmp.add_argument("experiment_id")
    _add_common_args(p_cmp)

    p_slc = sub.add_parser("slice", help="Aggregate Help vs Hurt by dimension")
    p_slc.add_argument("--by", choices=("feature", "suite", "language", "context-depth"), required=True)
    _add_common_args(p_slc)

    p_html = sub.add_parser("html", help="Render standalone/Orca-ready interactive HTML report")
    p_html.add_argument("--out", type=Path, required=True)
    _add_common_args(p_html)

    p_ing = sub.add_parser("ingest", help="Ingest benchmark runs idempotently into the JSONL ledger")
    p_ing.add_argument("--ledger-dir", type=Path, default=DEFAULT_LEDGER_DIR)
    p_ing.add_argument("--out", type=Path, default=None)
    p_ing.add_argument("--deepswe-jsonl", type=Path, default=None)
    p_ing.add_argument("--deepswe-log", type=Path, default=None)
    p_ing.add_argument("--paired-tb-jsonls", nargs=2, type=Path, metavar=("CTRL", "TREAT"), default=None)
    p_ing.add_argument("--paired-deepswe-jsonls", nargs=2, type=Path, metavar=("CTRL", "TREAT"), default=None)
    p_ing.add_argument("--control-label", default="factory-omlx")
    p_ing.add_argument("--treatment-label", default="dragonfly-engine")
    p_ing.add_argument("--exclude-tasks", default="")
    p_ing.add_argument("--sqlite-db", type=Path, default=None)
    p_ing.add_argument("--ast-ab-batch", default=None)
    p_ing.add_argument("--ctrl-mode", default="ast_codec_off")
    p_ing.add_argument("--treat-mode", default="ast_codec_on")
    p_ing.add_argument("--creative-pair", default=None, help="control_run_id:treatment_run_id")
    p_ing.add_argument("--ctrl-loaded-models", type=int, default=1)
    p_ing.add_argument("--treat-loaded-models", type=int, default=1)
    p_ing.add_argument("--experiment-id", default=None)
    p_ing.add_argument("--title", default=None)
    p_ing.add_argument("--model", default="gemma-4-12B-it-oQ4e-mtp")
    p_ing.add_argument("--hardware", default="M2 Max 64GB")
    p_ing.add_argument("--time-cap", default="unlimited")
    p_ing.add_argument("--features", default="")
    p_ing.add_argument("--seed-workspace", action="store_true")
    p_ing.add_argument("--scratch-dir", type=Path, default=None)
    p_ing.add_argument("--bench-dir", type=Path, default=Path.home() / "configSync" / "agent" / "assets" / "llm-benchmark")
    p_ing.add_argument("--step3242-log", type=Path, default=None)

    args = ap.parse_args(raw_argv)

    if args.cmd == "ingest":
        if args.seed_workspace:
            if args.scratch_dir is None or args.step3242_log is None:
                ap.error("--seed-workspace requires --scratch-dir and --step3242-log")
            counts = seed_workspace(args.ledger_dir, args.scratch_dir, args.bench_dir, args.step3242_log)
            print(json.dumps(counts, indent=2))
            return 0
        if not args.out or not args.experiment_id:
            ap.error("ingest requires --out and --experiment-id (or --seed-workspace)")
        features = [f.strip() for f in args.features.split(",") if f.strip()]
        time_cap_s = None if str(args.time_cap).lower() in ("unlimited", "none", "") else int(args.time_cap)
        title = args.title or args.experiment_id
        exclude_tasks = {t.strip() for t in args.exclude_tasks.split(",") if t.strip()}
        if args.paired_tb_jsonls:
            ctrl_p, treat_p = args.paired_tb_jsonls
            rows = parse_paired_arm_jsonls(
                ctrl_p,
                treat_p,
                suite="terminal-bench",
                experiment_id=args.experiment_id,
                title=title,
                model=args.model,
                hardware=args.hardware,
                time_cap_s=time_cap_s,
                features=features,
                control_label=args.control_label,
                treatment_label=args.treatment_label,
                exclude_tasks=exclude_tasks,
            )
        elif args.paired_deepswe_jsonls:
            ctrl_p, treat_p = args.paired_deepswe_jsonls
            rows = parse_paired_arm_jsonls(
                ctrl_p,
                treat_p,
                suite="deepswe",
                experiment_id=args.experiment_id,
                title=title,
                model=args.model,
                hardware=args.hardware,
                time_cap_s=time_cap_s,
                features=features,
                control_label=args.control_label,
                treatment_label=args.treatment_label,
                exclude_tasks=exclude_tasks,
            )
        elif args.deepswe_jsonl:
            rows = parse_deepswe_jsonl(
                args.deepswe_jsonl,
                experiment_id=args.experiment_id,
                title=title,
                hardware=args.hardware,
                time_cap_s=time_cap_s,
                features=features,
                model=args.model,
            )
        elif args.deepswe_log:
            rows = parse_deepswe_log(
                args.deepswe_log,
                experiment_id=args.experiment_id,
                title=title,
                hardware=args.hardware,
                time_cap_s=time_cap_s,
                features=features,
                model=args.model,
            )
        elif args.sqlite_db and args.ast_ab_batch:
            rows = parse_sqlite_ast_ab_batch(
                args.sqlite_db,
                batch_date=args.ast_ab_batch,
                experiment_id=args.experiment_id,
                title=title,
                ctrl_mode=args.ctrl_mode,
                treat_mode=args.treat_mode,
                features=features,
                hardware=args.hardware,
                time_cap_s=time_cap_s,
            )
        elif args.sqlite_db and args.creative_pair:
            ctrl_id, treat_id = args.creative_pair.split(":", 1)
            rows = parse_sqlite_creative_pair(
                args.sqlite_db,
                ctrl_run_id=ctrl_id,
                treat_run_id=treat_id,
                experiment_id=args.experiment_id,
                title=title,
                features=features,
                hardware=args.hardware,
                ctrl_loaded_models=args.ctrl_loaded_models,
                treat_loaded_models=args.treat_loaded_models,
            )
        else:
            ap.error("specify one ingest source: --paired-tb-jsonls, --paired-deepswe-jsonls, --deepswe-jsonl, --deepswe-log, --sqlite-db + --ast-ab-batch/--creative-pair, or --seed-workspace")
            return 2
        added, total = _upsert_jsonl(args.out, rows)
        print(f"Upserted {len(rows)} rows into {args.out} (added={added}, total={total})")
        return 0

    all_rows = load_ledger(args.ledger_dir)
    exp_filter = (
        {e.strip() for e in args.experiment_filter.split(",") if e.strip()}
        if args.experiment_filter
        else None
    )
    pairs = build_pairs(
        all_rows,
        score_deadband=args.score_deadband,
        latency_deadband_pct=args.latency_deadband,
        feature_filter=args.feature,
        suite_filter=args.suite,
        experiment_filter=exp_filter,
    )

    if args.cmd == "summary":
        print(_format_summary(summarize_experiments(pairs, args.include_confounded), args.format))
        return 0
    if args.cmd == "compare":
        exp_pairs = [p for p in pairs if p.experiment_id == args.experiment_id]
        print(_format_compare(exp_pairs, args.include_confounded, args.format))
        return 0
    if args.cmd == "slice":
        print(_format_slices(compute_slices(pairs, args.by, args.include_confounded), args.by, args.format))
        return 0
    if args.cmd == "html":
        html_text = render_html(
            pairs,
            include_confounded=args.include_confounded,
            score_deadband=args.score_deadband,
            latency_deadband_pct=args.latency_deadband,
        )
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(html_text, encoding="utf-8")
        print(f"Wrote {args.out} ({len(html_text.encode('utf-8'))} bytes)")
        return 0
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
