#!/usr/bin/env python3
"""Regressions for quality gates: missing data and failed tools must fail closed."""
from __future__ import annotations

import argparse
import copy
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

SPEC = importlib.util.spec_from_file_location('quality', Path(__file__).with_name('quality.py'))
q = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(q)


def bench_text() -> str:
    rows = []
    for name in sorted(q.BENCHMARKS):
        package = 'sync' if name.endswith('ReadGzip') else 'store'
        rows.append(f'pkg: recalldock.local/recalldock/internal/{package}')
        rows.extend(f'{name}-1 100 100.5 ns/op 12.2 MB/s 32 B/op 2 allocs/op' for _ in range(q.COUNT))
    return '\n'.join(rows)


class BenchmarkGateTests(unittest.TestCase):
    def sample(self):
        return {'format': 1, 'environment': {'GOVERSION': 'go1.25.10'}, 'benchmarks': q.parse_bench(bench_text())}

    def test_real_go_units_and_repeated_samples(self):
        result = q.parse_bench(bench_text())
        self.assertEqual(result['BenchmarkQualityReadGzip'], {'ns/op': 100.5, 'B/op': 32, 'allocs/op': 2})

    def test_missing_truncated_or_duplicate_samples_fail(self):
        for text in ('', bench_text().rsplit('\n', 1)[0], bench_text() + '\nBenchmarkQualityReadGzip-1 100 10 ns/op 32 B/op 2 allocs/op'):
            with self.subTest(text=text[-80:]), self.assertRaises(ValueError):
                q.parse_bench(text)

    def test_malformed_nonfinite_or_missing_metric_fails(self):
        for needle, replacement in [('100.5', 'nan'), ('100.5', '-1'), (' 2 allocs/op', ''), ('-1 100 ', '-1 0 ')]:
            with self.subTest(replacement=replacement), self.assertRaises(ValueError):
                q.parse_bench(bench_text().replace(needle, replacement, 1))

    def test_threshold_boundary_zero_and_each_metric(self):
        baseline = self.sample()
        current = copy.deepcopy(baseline)
        self.assertEqual(q.compare_bench(current, baseline), [])
        for unit, percentage in q.REGRESSION_PERCENT.items():
            current = copy.deepcopy(baseline)
            metrics = current['benchmarks']['BenchmarkQualityReadGzip']
            metrics[unit] *= 1 + percentage / 100
            self.assertEqual(q.compare_bench(current, baseline), [])
            metrics[unit] += .001
            self.assertEqual(len(q.compare_bench(current, baseline)), 1)
        baseline['benchmarks']['BenchmarkQualityReadGzip']['allocs/op'] = 0
        self.assertEqual(len(q.compare_bench(self.sample(), baseline)), 1)

    def test_mismatched_environment_and_incomplete_baseline_fail(self):
        for edit in ('environment', 'benchmarks'):
            baseline = self.sample()
            baseline[edit] = {}
            with self.subTest(edit=edit), self.assertRaises(ValueError):
                q.compare_bench(self.sample(), baseline)

    def test_failed_benchmark_does_not_record_baseline(self):
        with tempfile.TemporaryDirectory(prefix='quality-test-') as temp:
            out = Path(temp)
            args = argparse.Namespace(source_root=q.ROOT, record=out / 'baseline.json')
            with mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 1)):
                self.assertEqual(q.bench(args, out, {}), 1)
            self.assertFalse(args.record.exists())


class ReportAndToolTests(unittest.TestCase):
    def test_empty_protected_paths_and_existing_output_rejected(self):
        for value in ('', ' ', str(q.ROOT / '.recalldock' / 'report')):
            with self.subTest(value=value), self.assertRaises(argparse.ArgumentTypeError):
                q.path_arg(value)
        for path in (Path('/'), Path.home()):
            with self.subTest(path=path), self.assertRaises(ValueError):
                q.report_dir(path, 'coverage')
        with tempfile.TemporaryDirectory(prefix='quality-test-') as temp:
            with self.assertRaises(FileExistsError):
                q.report_dir(Path(temp), 'coverage')
            output = Path(temp) / 'baseline.json'
            q.write_json(output, {'format': 1})
            with self.assertRaises(FileExistsError):
                q.write_json(output, {})
            self.assertEqual(json.loads(output.read_text()), {'format': 1})

    def test_failed_coverage_test_propagates_and_emits_no_success_report(self):
        with tempfile.TemporaryDirectory(prefix='quality-test-') as temp, mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 7)):
            out = Path(temp)
            self.assertEqual(q.coverage(None, out, {}), 7)
            self.assertFalse((out / 'coverage.json').exists())

    def test_staticcheck_new_duplicates_are_not_hidden_by_baseline(self):
        old = {'file': 'internal/store/a.go', 'code': 'SA1000', 'message': 'bad input'}
        new = {**old, 'code': 'SA1001'}
        self.assertEqual(sum((q.finding_counts([old, old, new]) - q.finding_counts([old])).values()), 2)
        text = json.dumps({'location': {'file': str(q.ROOT / old['file']), 'line': 9}, 'code': old['code'], 'message': old['message']})
        self.assertEqual(q.static_findings(text), [old])
        with self.assertRaises((ValueError, json.JSONDecodeError)):
            q.static_findings('tool failed')

    def test_vulnerability_failure_propagates(self):
        with tempfile.TemporaryDirectory(prefix='quality-test-') as temp:
            for code in (0, 3):
                with self.subTest(code=code), mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], code)) as run:
                    self.assertEqual(q.vuln(None, Path(temp), {}), code)
                    self.assertEqual(run.call_count, 1)
                    self.assertEqual(run.call_args.args[2], 'vuln.txt')

    def test_staticcheck_crash_after_known_finding_fails(self):
        with tempfile.TemporaryDirectory(prefix='quality-test-') as temp:
            out = Path(temp)
            args = argparse.Namespace(record=None, baseline=out / 'baseline.json')
            finding = {'file': 'internal/store/a.go', 'code': 'ST1005', 'message': 'known'}
            q.write_json(args.baseline, {'format': 1, 'tool': q.STATICCHECK, 'findings': [finding]})
            diagnostic = json.dumps({'location': {'file': str(q.ROOT / finding['file'])}, 'code': finding['code'], 'message': finding['message']})
            def crash(command, **kwargs):
                kwargs['stdout'].write(diagnostic + '\n')
                kwargs['stderr'].write('panic: analyzer failed\n')
                self.assertEqual(Path(command[0]).name, 'staticcheck.exe' if q.os.name == 'nt' else 'staticcheck')
                return subprocess.CompletedProcess(command, 2)
            with mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 0)), mock.patch.object(q.subprocess, 'run', side_effect=crash):
                self.assertEqual(q.staticcheck(args, out, {}), 1)

    def test_golangci_ratchet_rejects_new_and_tightens_monotonically(self):
        with tempfile.TemporaryDirectory(prefix='quality-test-') as temp:
            out = Path(temp)
            f1 = {'file': 'internal/store/a.go', 'linter': 'errcheck', 'message': 'Error return value is not checked'}
            f2 = {'file': 'internal/store/b.go', 'linter': 'errcheck', 'message': 'Error return value is not checked'}
            f_new = {'file': 'internal/store/c.go', 'linter': 'errorlint', 'message': 'use %w'}
            baseline = out / 'baseline.json'
            q.write_json(baseline, {'format': 1, 'tool': q.GOLANGCI_LINT, 'findings': [f1, f2]})

            def fake_run_with(issues, rc=1):
                def _run(command, **kwargs):
                    report = Path([a for a in command if a.startswith('--output.json.path=')][0].split('=', 1)[1])
                    payload = {'Issues': [
                        {'FromLinter': it['linter'], 'Text': it['message'], 'Pos': {'Filename': it['file'], 'Line': 10}}
                        for it in issues
                    ]}
                    report.write_text(json.dumps(payload), encoding='utf-8')
                    return subprocess.CompletedProcess(command, rc)
                return _run

            # 1. Fixed one finding -> passes check
            run1 = out / 'run1'
            run1.mkdir()
            args = argparse.Namespace(record=None, tighten=None, baseline=baseline)
            with mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 0)), \
                 mock.patch.object(q.subprocess, 'run', side_effect=fake_run_with([f1], 1)):
                self.assertEqual(q.golangci(args, run1, {}), 0)

            # 2. Tighten produces strictly smaller baseline
            run2 = out / 'run2'
            run2.mkdir()
            tightened = out / 'tightened.json'
            args_tighten = argparse.Namespace(record=None, tighten=tightened, baseline=baseline)
            with mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 0)), \
                 mock.patch.object(q.subprocess, 'run', side_effect=fake_run_with([f1], 1)):
                self.assertEqual(q.golangci(args_tighten, run2, {}), 0)
            self.assertEqual(json.loads(tightened.read_text())['findings'], [f1])

            # 3. Any new finding fails both normal check and --tighten (never loosens)
            run3 = out / 'run3'
            run3.mkdir()
            refused = out / 'refused.json'
            args_refuse = argparse.Namespace(record=None, tighten=refused, baseline=baseline)
            with mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 0)), \
                 mock.patch.object(q.subprocess, 'run', side_effect=fake_run_with([f1, f_new], 1)):
                self.assertEqual(q.golangci(args_refuse, run3, {}), 1)
            self.assertFalse(refused.exists())

            # 4. Typecheck / compile failure fails closed
            run4 = out / 'run4'
            run4.mkdir()
            tc = {'file': 'internal/store/a.go', 'linter': 'typecheck', 'message': 'syntax error'}
            with mock.patch.object(q, 'run', return_value=subprocess.CompletedProcess([], 0)), \
                 mock.patch.object(q.subprocess, 'run', side_effect=fake_run_with([tc], 1)):
                self.assertEqual(q.golangci(args, run4, {}), 1)


if __name__ == '__main__':
    unittest.main()
