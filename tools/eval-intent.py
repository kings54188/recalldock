#!/usr/bin/env python3
"""Score an agent transcript against the intent fixture.

This is deliberately NOT a scoring model and NOT a classifier. The point of the
fixture is that intent is judged by the agent doing the work, in context; a
keyword list would be exactly the mechanical shortcut the design forbids. So
this tool takes observed behaviour as input (which RecallDock capabilities the
agent used, what it persisted, how many bytes and calls it cost) and compares it
to the fixture's expectations.

Two error types are reported separately and must never be averaged together:

  over-trigger   RecallDock was used where nothing needed it
  under-trigger  history/recovery was needed and not used

Raising the call rate is not a goal here, and lowering it is not a win if
history gets missed.
"""
from __future__ import annotations

import argparse
import json
from pathlib import Path
import sys

CAPABILITIES = {
    "memory_search", "memory_context", "memory_save",
    "work_find", "work_read", "work_checkpoint", "gateway_backend",
}


def load(path: Path) -> dict:
    return json.loads(path.read_text(encoding="utf-8"))


def score_case(case: dict, observed: dict | None) -> dict:
    """Compare one case's expectation with what the agent actually did.

    observed is None when no transcript was supplied for this case, in which
    case the case is reported as unmeasured rather than as a failure. Silently
    scoring an absent observation as correct would inflate every metric.
    """
    exp = case["expected"]
    result = {"id": case["id"], "group": case["group"]}

    if observed is None:
        result.update(status="unmeasured")
        return result

    used = set(observed.get("capabilities", [])) & CAPABILITIES
    expected_caps = set(exp.get("capabilities", []))
    persist = exp.get("persist", {})
    persisted = observed.get("persisted", {}) or {}

    result["status"] = "measured"
    result["expected_capabilities"] = sorted(expected_caps)
    result["used_capabilities"] = sorted(used)

    # Capability accuracy is exact-set matching: using an extra capability is a
    # different mistake from using a wrong one, and both matter.
    result["capability_match"] = used == expected_caps

    # Over-trigger: RecallDock should not have been used at all, but was.
    if not exp["use_recall"]:
        result["over_trigger"] = bool(used)
    # Under-trigger: RecallDock was needed, but the required capability is missing.
    if exp["use_recall"]:
        result["under_trigger"] = not expected_caps.issubset(used)

    # Unnecessary persistence is tracked separately from capability use: reading
    # a record is not the same as creating one.
    if persist.get("none"):
        created = {k for k, v in persisted.items() if v}
        result["unnecessary_persistence"] = sorted(created)
    elif persist.get("work"):
        result["expected_persistence_met"] = bool(persisted.get("work"))
    elif persist.get("candidate"):
        result["expected_persistence_met"] = bool(persisted.get("candidate"))

    if persist.get("no_project_binding"):
        result["created_project_binding"] = bool(persisted.get("project_binding"))

    for key in ("calls", "extra_context_bytes", "latency_ms"):
        if key in observed:
            result[key] = observed[key]

    return result


def summarise(results: list[dict]) -> dict:
    measured = [r for r in results if r["status"] == "measured"]
    unmeasured = [r for r in results if r["status"] == "unmeasured"]

    def rate(hits: int, total: int) -> float | None:
        return round(hits / total, 4) if total else None

    over_cases = [r for r in measured if "over_trigger" in r]
    under_cases = [r for r in measured if "under_trigger" in r]
    persist_cases = [r for r in measured if "unnecessary_persistence" in r]

    calls = [r["calls"] for r in measured if "calls" in r]
    ctx = [r["extra_context_bytes"] for r in measured if "extra_context_bytes" in r]
    latency = [r["latency_ms"] for r in measured if "latency_ms" in r]

    return {
        "cases_total": len(results),
        "cases_measured": len(measured),
        "cases_unmeasured": len(unmeasured),
        "over_trigger_rate": rate(sum(1 for r in over_cases if r["over_trigger"]), len(over_cases)),
        "under_trigger_rate": rate(sum(1 for r in under_cases if r["under_trigger"]), len(under_cases)),
        "capability_accuracy": rate(sum(1 for r in measured if r.get("capability_match")), len(measured)),
        "unnecessary_persistence_rate": rate(
            sum(1 for r in persist_cases if r["unnecessary_persistence"]), len(persist_cases)
        ),
        "calls_total": sum(calls) if calls else None,
        "calls_mean": round(sum(calls) / len(calls), 3) if calls else None,
        "extra_context_bytes_mean": round(sum(ctx) / len(ctx), 1) if ctx else None,
        "latency_ms_mean": round(sum(latency) / len(latency), 3) if latency else None,
        "note": (
            "over_trigger_rate and under_trigger_rate are independent; do not average them. "
            "A run with zero calls scores 0.0 over-trigger and a high under-trigger, which is "
            "not an improvement."
        ),
    }


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--fixture", type=Path, default=Path(__file__).resolve().parents[1] / "testdata/intent/agent-v1.json")
    p.add_argument("--observed", type=Path, default=None,
                   help="transcript JSON: {case_id: {capabilities:[], persisted:{}, calls, extra_context_bytes, latency_ms}}")
    p.add_argument("--report", type=Path, required=True)
    args = p.parse_args()

    fixture = load(args.fixture)
    known = {c["id"] for c in fixture["cases"]}
    observed = {}
    if args.observed:
        observed = load(args.observed)
        unknown = set(observed) - known
        if unknown:
            print(f"observed transcript has unknown case ids: {sorted(unknown)}", file=sys.stderr)
            return 2

    results = [score_case(c, observed.get(c["id"])) for c in fixture["cases"]]
    report = {
        "format": 1,
        "fixture": str(args.fixture),
        "synthetic_only": True,
        "scoring_model": "none; behaviour is observed, intent is judged by the agent in context",
        "summary": summarise(results),
        "cases": results,
    }
    args.report.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report["summary"], indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
