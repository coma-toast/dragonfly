#!/usr/bin/env python3
"""Unit and ledger validation tests for scripts/experiment_report.py."""
from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO_ROOT / "scripts"))

import experiment_report as er  # noqa: E402


class TestRegimeClassification(unittest.TestCase):
    def test_all_nine_matrix_cells(self) -> None:
        cases = [
            ((50.0, 100.0), (60.0, 80.0), ("net_win", "up", "faster")),
            ((50.0, 100.0), (60.0, 105.0), ("net_win", "up", "flat")),
            ((50.0, 100.0), (60.0, 130.0), ("quality_win", "up", "slower")),
            ((50.0, 100.0), (51.0, 80.0), ("net_win", "flat", "faster")),
            ((50.0, 100.0), (51.0, 105.0), ("neutral", "flat", "flat")),
            ((50.0, 100.0), (50.0, 130.0), ("latency_regression", "flat", "slower")),
            ((50.0, 100.0), (40.0, 80.0), ("trajectory_regression", "down", "faster")),
            ((50.0, 100.0), (40.0, 105.0), ("net_loss", "down", "flat")),
            ((50.0, 100.0), (40.0, 130.0), ("net_loss", "down", "slower")),
        ]
        for (cs, cw), (ts, tw), expected in cases:
            got = er.classify_regime(
                {"score": cs, "wall_s": cw},
                {"score": ts, "wall_s": tw},
                score_deadband=2.0,
                latency_deadband_pct=10.0,
            )
            self.assertEqual(got, expected)

    def test_unsolved_floor_and_none_score_probe(self) -> None:
        floor = er.classify_regime({"score": 0.0, "wall_s": 1000.0}, {"score": 0.0, "wall_s": 50.0})
        self.assertEqual(floor, ("unsolved_floor", "floor", "faster"))

        probe = er.classify_regime({"score": None, "wall_s": 20.0}, {"score": None, "wall_s": 5.0})
        self.assertEqual(probe, ("net_win", "flat", "faster"))

    def test_confound_quarantine_and_include_flag(self) -> None:
        ctrl = er._make_row(
            experiment_id="exp-c",
            experiment_title="Confound test",
            arm_role="control",
            arm_label="ctrl",
            features=["f1"],
            suite="creative",
            task_id="busey",
            language="svg",
            model="M1",
            hardware="M2 Max 64GB",
            time_cap_s=None,
            loaded_model_count=1,
            harness="h",
            metrics={"score": 100.0, "wall_s": 100.0},
            source="t",
        )
        treat = er._make_row(
            experiment_id="exp-c",
            experiment_title="Confound test",
            arm_role="treatment",
            arm_label="treat",
            features=["f1"],
            suite="creative",
            task_id="busey",
            language="svg",
            model="M1",
            hardware="M2 Max 64GB",
            time_cap_s=None,
            loaded_model_count=3,
            harness="h",
            metrics={"score": 100.0, "wall_s": 200.0},
            source="t",
        )
        pairs = er.build_pairs([ctrl, treat])
        self.assertEqual(len(pairs), 1)
        self.assertTrue(pairs[0].confounded)
        self.assertIn("loaded_model_count: 1 != 3", pairs[0].confound_reasons)

        excl = er.summarize_experiments(pairs, include_confounded=False)
        self.assertEqual(excl[0]["pairs"], 0)
        self.assertEqual(excl[0]["confounded"], 1)

        incl = er.summarize_experiments(pairs, include_confounded=True)
        self.assertEqual(incl[0]["pairs"], 1)
        self.assertEqual(incl[0]["counts"]["latency_regression"], 1)


class TestIngestIdempotence(unittest.TestCase):
    def test_upsert_jsonl_is_idempotent(self) -> None:
        row = er._make_row(
            experiment_id="exp-1",
            experiment_title="Test",
            arm_role="control",
            arm_label="ctrl",
            features=["ast_mcp"],
            suite="deepswe",
            task_id="t1",
            language="go",
            model="M1",
            hardware="H1",
            time_cap_s=None,
            loaded_model_count=1,
            harness="pi",
            metrics={"score": 50.0, "wall_s": 100.0},
            source="unit",
        )
        with tempfile.TemporaryDirectory() as td:
            out = Path(td) / "ledger.jsonl"
            added1, total1 = er._upsert_jsonl(out, [row])
            added2, total2 = er._upsert_jsonl(out, [row])
            self.assertEqual((added1, total1), (1, 1))
            self.assertEqual((added2, total2), (0, 1))


class TestCommittedLedgerAndSkill(unittest.TestCase):
    def test_committed_ledger_loads_and_renders(self) -> None:
        rows = er.load_ledger(er.DEFAULT_LEDGER_DIR)
        pairs = er.build_pairs(rows)
        summaries = er.summarize_experiments(pairs, include_confounded=False)
        self.assertEqual(len(summaries), 19)
        exp_ids = {s["experiment_id"] for s in summaries}
        for required in (
            "deepswe-unlimited-m2max-pr5-pr7",
            "deepswe-270s-m2max-pr5",
            "deepswe-270s-slidepro-jd282",
            "creative-multiturn-pr5-vs-stock",
            "creative-multiturn-confounded-3models",
            "deepswe-4way-ast-mcp",
            "deepswe-pi-ade-adaptive-stack",
            "deepswe-codec-2026-12-09",
            "micro-compaction-draft-jd548",
            "micro-kv-prefix-stability-pr5",
            "terminal-bench-curated10-qwen4-allexp-vs-factory",
            "deepswe-curated10-qwen4-allexp-v1-vs-factory",
            "deepswe-curated10-qwen4-allexp-v2-vs-factory",
        ):
            self.assertIn(required, exp_ids)

        by_id = {s["experiment_id"]: s for s in summaries}
        self.assertEqual(by_id["creative-multiturn-confounded-3models"]["confounded"], 3)
        self.assertEqual(by_id["creative-multiturn-confounded-3models"]["pairs"], 0)
        self.assertEqual(by_id["deepswe-unlimited-m2max-pr5-pr7"]["pairs"], 10)
        self.assertEqual(by_id["deepswe-unlimited-m2max-pr5-pr7"]["counts"]["unsolved_floor"], 5)
        self.assertEqual(by_id["terminal-bench-curated10-qwen4-allexp-vs-factory"]["pairs"], 8)
        self.assertEqual(by_id["terminal-bench-curated10-qwen4-allexp-vs-factory"]["confounded"], 0)
        self.assertEqual(by_id["deepswe-curated10-qwen4-allexp-v1-vs-factory"]["pairs"], 10)
        self.assertEqual(by_id["deepswe-curated10-qwen4-allexp-v1-vs-factory"]["confounded"], 0)
        self.assertEqual(by_id["deepswe-curated10-qwen4-allexp-v2-vs-factory"]["pairs"], 10)
        self.assertEqual(by_id["deepswe-curated10-qwen4-allexp-v2-vs-factory"]["confounded"], 0)

        for dim in ("feature", "context-depth", "suite", "language"):
            sliced = er.compute_slices(pairs, dim, include_confounded=False)
            self.assertTrue(sliced)

        html_out = er.render_html(
            pairs,
            include_confounded=False,
            score_deadband=2.0,
            latency_deadband_pct=10.0,
        )
        self.assertLess(len(html_out.encode("utf-8")), 512_000)
        self.assertNotIn("100vh", html_out)
        self.assertNotIn("--background:", html_out)
        self.assertNotIn("--foreground:", html_out)
        self.assertIn("DATA = {", html_out)
        self.assertEqual(json.loads(er._format_summary(summaries, "json"))[0]["include_confounded"], False)

    def test_repo_dev_skill_parity_and_not_embedded(self) -> None:
        cursor_skill = REPO_ROOT / ".cursor" / "skills" / "experiment-report" / "SKILL.md"
        agents_skill = REPO_ROOT / ".agents" / "skills" / "experiment-report" / "SKILL.md"
        self.assertEqual(cursor_skill.read_text(encoding="utf-8"), agents_skill.read_text(encoding="utf-8"))
        text = cursor_skill.read_text(encoding="utf-8")
        desc_line = next(ln for ln in text.splitlines() if ln.startswith("description:"))
        self.assertNotIn(": ", desc_line.removeprefix("description:").strip())
        embed_go = (REPO_ROOT / "skills" / "embed.go").read_text(encoding="utf-8")
        self.assertNotIn("experiment-report", embed_go)


class TestPairedArmIngestAndExperimentFilter(unittest.TestCase):
    def test_tb_exclusions_nested_server_log_and_zero_mtp_requests(self) -> None:
        ctrl_tb = [
            {
                "task_id": "hello-world",
                "status": "PASS",
                "is_resolved": True,
                "score": 100.0,
                "wall_s": 40.0,
                "proxy": {"requests": 2, "median_ttft_s": 1.2, "mean_tps": 76.0, "prompt_tokens": 1000, "cached_tokens": 400, "completion_tokens": 200},
                "server_log": {"mtp_requests": 2, "weighted_tok_per_cycle": 2.69},
            },
            {
                "task_id": "fix-git",
                "status": "FAIL",
                "is_resolved": False,
                "score": 0.0,
                "failure_mode": "unknown_agent_error",
                "wall_s": 18.0,
                "proxy": {"requests": 0},
            },
            {
                "task_id": "security-vulhub-minio",
                "status": "FAIL",
                "is_resolved": False,
                "score": 0.0,
                "failure_mode": "skipped_rosetta_amd64_crash",
                "wall_s": 0.0,
                "proxy": {"requests": 0},
            },
        ]
        treat_tb = [
            {
                "task_id": "hello-world",
                "status": "PASS",
                "is_resolved": True,
                "score": 100.0,
                "wall_s": 45.0,
                "proxy": {"requests": 2, "median_ttft_s": 1.0, "mean_tps": 70.0, "prompt_tokens": 1000, "cached_tokens": 400, "completion_tokens": 200},
                "deltas": {
                    "server_log": {"mtp_requests": 0, "weighted_tok_per_cycle": 0.0},
                    "kv_index": {"tokens_saved_delta": 1234},
                },
            },
            {
                "task_id": "fix-git",
                "status": "FAIL",
                "is_resolved": False,
                "score": 0.0,
                "failure_mode": "unknown_agent_error",
                "wall_s": 18.0,
                "proxy": {"requests": 0},
            },
            {
                "task_id": "security-vulhub-minio",
                "status": "FAIL",
                "is_resolved": False,
                "score": 0.0,
                "failure_mode": "no_results_json",
                "wall_s": 3000.0,
                "proxy": {"requests": 71},
            },
        ]
        with tempfile.TemporaryDirectory() as td:
            c_path = Path(td) / "ctrl.jsonl"
            t_path = Path(td) / "treat.jsonl"
            c_path.write_text("\n".join(json.dumps(r) for r in ctrl_tb) + "\n", encoding="utf-8")
            t_path.write_text("\n".join(json.dumps(r) for r in treat_tb) + "\n", encoding="utf-8")
            rows = er.parse_paired_arm_jsonls(
                c_path,
                t_path,
                suite="terminal-bench",
                experiment_id="tb-test",
                title="TB Test",
                model="M1",
                hardware="M2 Max 64GB",
                time_cap_s=7200,
                features=["kv_hashmap_index"],
            )
            self.assertEqual(len(rows), 2)
            by_role = {r["arm_role"]: r for r in rows}
            self.assertEqual(by_role["control"]["task_id"], "hello-world")
            self.assertEqual(by_role["control"]["metrics"]["mtp_tok_per_cycle"], 2.69)
            self.assertIsNone(by_role["treatment"]["metrics"]["mtp_tok_per_cycle"])
            self.assertEqual(by_role["treatment"]["metrics"]["kv_tokens_saved"], 1234)
            self.assertEqual(by_role["treatment"]["language"], "shell")
            self.assertEqual(by_role["treatment"]["invariants"]["harness"], "terminus-2")

            other = dict(by_role["control"], experiment_id="other-exp")
            other_t = dict(by_role["treatment"], experiment_id="other-exp")
            filtered = er.build_pairs(
                [*rows, other, other_t],
                experiment_filter={"tb-test"},
            )
            self.assertEqual([p.experiment_id for p in filtered], ["tb-test"])


if __name__ == "__main__":
    unittest.main()
