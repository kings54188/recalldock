#!/usr/bin/env python3
"""Opt-in quality checks; reports are retained in fresh directories outside source."""
from __future__ import annotations

import argparse
from collections import Counter
import json
import math
import os
from pathlib import Path
import re
import statistics
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
STATICCHECK = 'honnef.co/go/tools/cmd/staticcheck@v0.8.2'
GOLANGCI_LINT = 'github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0'
GOVULNCHECK = 'golang.org/x/vuln/cmd/govulncheck@v1.1.4'
PACKAGES = ['./internal/store', './internal/sync']
BENCHMARKS = {
    'BenchmarkQualityNormalizeQuery', 'BenchmarkQualitySearchTerms',
    'BenchmarkQualitySearchPreview/ASCII', 'BenchmarkQualitySearchPreview/CJK',
    'BenchmarkQualitySearchPreview/SingleCJK', 'BenchmarkQualityReadGzip',
}
METRICS = {'ns/op', 'B/op', 'allocs/op'}
REGRESSION_PERCENT = {'ns/op': 50, 'B/op': 20, 'allocs/op': 10}
COUNT = 5
BENCHTIME = '200ms'


def path_arg(value: str) -> Path:
    if not value.strip():
        raise argparse.ArgumentTypeError('path must not be empty or whitespace')
    path = Path(value).expanduser().resolve()
    if '.recalldock' in path.parts:
        raise argparse.ArgumentTypeError('.recalldock is protected')
    return path


def report_dir(value: Path | None, mode: str) -> Path:
    if value is None:
        return Path(tempfile.mkdtemp(prefix=f'recalldock-{mode}-'))
    # Never clean or reuse a destination: a failed run cannot leave a stale
    # successful report, and user data cannot be overwritten by these scripts.
    if value in (Path('/'), Path.home()) or value in Path.home().parents:
        raise ValueError('refusing protected output directory')
    value.mkdir(parents=True, exist_ok=False)
    return value


def write_json(path: Path, data: object) -> None:
    with path.open('x', encoding='utf-8') as stream:
        json.dump(data, stream, indent=2, sort_keys=True, allow_nan=False)
        stream.write('\n')


def go_env(out: Path) -> dict[str, str]:
    env = dict(os.environ)
    # Capture caches and module proxy settings before isolating HOME; do not
    # change the user's Go config.
    caches = json.loads(subprocess.check_output(['go', 'env', '-json', 'GOCACHE', 'GOMODCACHE', 'GOPROXY', 'GOSUMDB'], cwd=ROOT, text=True))
    env.update(caches)
    env.update({'HOME': str(out / 'home'), 'USERPROFILE': str(out / 'home'),
                'RECALLDOCK_DATA_DIR': str(out / 'data'), 'GOMAXPROCS': '2'})
    (out / 'home').mkdir()
    (out / 'data').mkdir()
    return env


def run(command: list[str], out: Path, name: str, env: dict[str, str], cwd: Path = ROOT) -> subprocess.CompletedProcess:
    with (out / name).open('x', encoding='utf-8') as log:
        result = subprocess.run(command, cwd=cwd, env=env, text=True, stdout=log, stderr=subprocess.STDOUT)
    print(f'{name}: exit {result.returncode}; {out / name}', flush=True)
    return result


def parse_bench(text: str, count: int = COUNT) -> dict:
    samples: dict[str, dict[str, list[float]]] = {}
    package = ''
    expected_packages = {'recalldock.local/recalldock' + p[1:] for p in PACKAGES}
    for line in text.splitlines():
        if line.startswith('pkg: '):
            package = line[5:]
        if not line.startswith('Benchmark'):
            continue
        fields = line.split()
        name = re.sub(r'-\d+$', '', fields[0])
        if name not in BENCHMARKS or package not in expected_packages:
            raise ValueError(f'unexpected benchmark: {package}/{name}')
        if len(fields) < 8 or (len(fields) - 2) % 2 or not fields[1].isdigit() or int(fields[1]) <= 0:
            raise ValueError(f'malformed benchmark: {line}')
        values = {}
        for raw, unit in zip(fields[2::2], fields[3::2]):
            value = float(raw)
            if not math.isfinite(value) or value < 0 or unit in values:
                raise ValueError(f'invalid benchmark metric: {line}')
            values[unit] = value
        if not METRICS <= values.keys():
            raise ValueError(f'missing benchmark metrics: {line}')
        for unit in METRICS:
            samples.setdefault(name, {}).setdefault(unit, []).append(values[unit])
    if samples.keys() != BENCHMARKS:
        raise ValueError(f'missing benchmarks: {sorted(BENCHMARKS - samples.keys())}')
    for name, metrics in samples.items():
        if any(len(values) != count for values in metrics.values()):
            raise ValueError(f'{name}: expected {count} samples per metric')
    return {name: {unit: statistics.median(values) for unit, values in metrics.items()}
            for name, metrics in samples.items()}


def compare_bench(current: dict, baseline: dict) -> list[str]:
    if current['environment'] != baseline['environment']:
        raise ValueError('benchmark Go version/OS/architecture/parameters differ; record a matching baseline')
    if baseline.get('format') != 1 or baseline['benchmarks'].keys() != BENCHMARKS:
        raise ValueError('invalid or incomplete benchmark baseline')
    failures = []
    for name, metrics in current['benchmarks'].items():
        reference = baseline['benchmarks'][name]
        if reference.keys() != METRICS:
            raise ValueError(f'{name}: incomplete baseline metrics')
        for unit, actual in metrics.items():
            prior = reference[unit]
            if isinstance(prior, bool) or not isinstance(prior, (float, int)) or not math.isfinite(prior) or prior < 0:
                raise ValueError(f'{name}: invalid baseline value for {unit}')
            limit = prior * (1 + REGRESSION_PERCENT[unit] / 100)
            if actual > limit:
                failures.append(f'{name} {unit}: {actual:g} > {limit:g} (baseline {prior:g}, +{REGRESSION_PERCENT[unit]}%)')
    return failures


def bench(args, out: Path, env: dict[str, str]) -> int:
    command = ['go', 'test', '-run=^$', '-bench=^BenchmarkQuality', '-benchmem',
               '-cpu=1', f'-count={COUNT}', f'-benchtime={BENCHTIME}', *PACKAGES]
    result = run(command, out, 'bench.txt', env, args.source_root)
    if result.returncode:
        return result.returncode
    version = subprocess.check_output(['go', 'env', '-json', 'GOVERSION', 'GOOS', 'GOARCH'], cwd=args.source_root, env=env, text=True)
    raw = (out / 'bench.txt').read_text(encoding='utf-8')
    cpu_model = re.search(r'^cpu: (.+)$', raw, re.MULTILINE)
    current = {'format': 1, 'environment': {**json.loads(version), 'count': COUNT, 'benchtime': BENCHTIME, 'cpu': 1},
               'benchmarks': parse_bench(raw)}
    current['environment']['cpu_model'] = cpu_model[1] if cpu_model else 'unknown'
    write_json(out / 'bench.json', current)
    if args.record:
        write_json(args.record, current)
        print(f'baseline recorded: {args.record}')
        return 0
    baseline = json.loads(args.baseline.read_text(encoding='utf-8'))
    failures = compare_bench(current, baseline)
    write_json(out / 'comparison.json', {'regressions': failures, 'threshold_percent': REGRESSION_PERCENT})
    for failure in failures:
        print(failure, file=sys.stderr)
    print(f'benchmark gate: {"FAIL" if failures else "PASS"}')
    return int(bool(failures))


def coverage(args, out: Path, env: dict[str, str]) -> int:
    result = run(['go', 'test', '-count=1', '-covermode=atomic', f'-coverprofile={out / "coverage.out"}', './...'], out, 'tests.log', env)
    if result.returncode:
        return result.returncode
    result = run(['go', 'tool', 'cover', f'-func={out / "coverage.out"}'], out, 'coverage.txt', env)
    if result.returncode:
        return result.returncode
    summary = (out / 'coverage.txt').read_text(encoding='utf-8')
    total = re.search(r'^total:\s+\(statements\)\s+([\d.]+)%$', summary, re.MULTILINE)
    if not total:
        raise ValueError('coverage total missing')
    write_json(out / 'coverage.json', {'total_percent': float(total[1]), 'mode': 'atomic'})
    print(f'coverage total: {total[1]}%')
    return run(['go', 'tool', 'cover', f'-html={out / "coverage.out"}', '-o', str(out / 'coverage.html')], out, 'html.log', env).returncode


def static_findings(text: str) -> list[dict]:
    findings = []
    for line in text.splitlines():
        item = json.loads(line)
        location = item['location']
        path = Path(location['file']).resolve().relative_to(ROOT).as_posix()
        findings.append({'file': path, 'code': item['code'], 'message': item['message']})
    return findings


def finding_counts(findings: list[dict]) -> Counter:
    return Counter(json.dumps(finding, sort_keys=True) for finding in findings)


def sorted_findings(counts: Counter) -> list[dict]:
    items = [json.loads(item) for item in counts.elements()]
    items.sort(key=lambda item: json.dumps(item, sort_keys=True))
    return items


def golangci_findings(text: str) -> list[dict]:
    data = json.loads(text)
    if not isinstance(data, dict):
        raise ValueError('golangci-lint JSON output must be an object')
    report = data.get('Report') or {}
    if isinstance(report, dict) and report.get('Error'):
        raise ValueError(f'golangci-lint report error: {report["Error"]}')
    raw_issues = data.get('Issues')
    if raw_issues is None:
        return []
    if not isinstance(raw_issues, list):
        raise ValueError('golangci-lint Issues must be a list or null')
    findings = []
    for item in raw_issues:
        pos = item['Pos']
        path = Path(pos['Filename'])
        if path.is_absolute():
            path = path.resolve().relative_to(ROOT)
        findings.append({
            'file': path.as_posix(),
            'linter': item['FromLinter'],
            'message': item['Text'],
        })
    return findings


def golangci(args, out: Path, env: dict[str, str]) -> int:
    tool_env = {**env, 'GOBIN': str(out / 'tools')}
    built = run(['go', 'install', GOLANGCI_LINT], out, 'golangci-build.log', tool_env)
    if built.returncode:
        return built.returncode
    executable = out / 'tools' / ('golangci-lint.exe' if os.name == 'nt' else 'golangci-lint')
    report_path = out / 'golangci.json'
    with (out / 'golangci.stdout').open('x', encoding='utf-8') as stdout, (out / 'golangci.stderr').open('x', encoding='utf-8') as stderr:
        result = subprocess.run(
            [str(executable), 'run', '--config', str(ROOT / '.golangci.yml'), f'--output.json.path={report_path}', './...'],
            cwd=ROOT, env=env, stdout=stdout, stderr=stderr,
        )
    if not report_path.is_file():
        print(f'golangci-lint failed without JSON report: see {out}', file=sys.stderr)
        return 1
    findings = golangci_findings(report_path.read_text(encoding='utf-8'))
    if result.returncode not in (0, 1) or (result.returncode and not findings) or any(item['linter'] == 'typecheck' for item in findings):
        print(f'golangci-lint tool/build failure: see {out}', file=sys.stderr)
        return 1
    if args.record:
        write_json(args.record, {'format': 1, 'tool': GOLANGCI_LINT, 'findings': sorted_findings(finding_counts(findings))})
        print(f'golangci-lint baseline recorded: {len(findings)} findings')
        return 0
    baseline = json.loads(args.baseline.read_text(encoding='utf-8'))
    if baseline.get('format') != 1 or baseline.get('tool') != GOLANGCI_LINT:
        raise ValueError('golangci-lint baseline tool/version mismatch')
    current_counts = finding_counts(findings)
    baseline_counts = finding_counts(baseline['findings'])
    new = current_counts - baseline_counts
    fixed = baseline_counts - current_counts
    write_json(out / 'golangci-new.json', sorted_findings(new))
    if args.tighten:
        if new:
            print(f'golangci-lint ratchet refused to tighten: {sum(new.values())} new finding(s) present', file=sys.stderr)
            return 1
        tightened = sorted_findings(current_counts & baseline_counts)
        write_json(args.tighten, {'format': 1, 'tool': GOLANGCI_LINT, 'findings': tightened})
        print(f'golangci-lint ratchet tightened: {len(baseline["findings"])} -> {len(tightened)} findings')
        return 0
    print(f'golangci-lint: {len(findings)} findings (baseline {len(baseline["findings"])}; {sum(new.values())} new; {sum(fixed.values())} fixed)')
    return int(bool(new))


def staticcheck(args, out: Path, env: dict[str, str]) -> int:
    tool_env = {**env, 'GOBIN': str(out / 'tools')}
    built = run(['go', 'install', STATICCHECK], out, 'staticcheck-build.log', tool_env)
    if built.returncode:
        return built.returncode
    executable = out / 'tools' / ('staticcheck.exe' if os.name == 'nt' else 'staticcheck')
    # Separate stderr from the JSON stream so build/download failures cannot be
    # confused with allowlisted findings or converted into a successful scan.
    with (out / 'staticcheck.jsonl').open('x', encoding='utf-8') as stdout, (out / 'staticcheck.stderr').open('x', encoding='utf-8') as stderr:
        result = subprocess.run([str(executable), '-f=json', './...'], cwd=ROOT, env=env, stdout=stdout, stderr=stderr)
    findings = static_findings((out / 'staticcheck.jsonl').read_text(encoding='utf-8'))
    if result.returncode not in (0, 1) or (result.returncode and not findings) or any(item['code'] == 'compile' for item in findings):
        print(f'staticcheck tool/build failure: see {out}', file=sys.stderr)
        return 1
    if args.record:
        write_json(args.record, {'format': 1, 'tool': STATICCHECK, 'findings': findings})
        print(f'staticcheck baseline recorded: {len(findings)} findings')
        return 0
    baseline = json.loads(args.baseline.read_text(encoding='utf-8'))
    if baseline.get('format') != 1 or baseline.get('tool') != STATICCHECK:
        raise ValueError('staticcheck baseline tool/version mismatch')
    new = finding_counts(findings) - finding_counts(baseline['findings'])
    write_json(out / 'staticcheck-new.json', [json.loads(item) for item in new.elements()])
    print(f'staticcheck: {len(findings)} existing findings; {sum(new.values())} new')
    return int(bool(new))


def vuln(args, out: Path, env: dict[str, str]) -> int:
    # Scan all packages and report vulnerabilities reachable through this
    # source tree. No ignores or stale vulnerability baseline are used.
    return run(['go', 'run', GOVULNCHECK, '-mode=source', './...'], out, 'vuln.txt', env).returncode


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='mode', required=True)
    for mode in ('bench', 'coverage', 'staticcheck', 'golangci', 'vuln'):
        child = sub.add_parser(mode)
        child.add_argument('--out', type=path_arg, help='fresh report directory (default: retained temp directory)')
        if mode in ('bench', 'staticcheck', 'golangci'):
            group = child.add_mutually_exclusive_group()
            group.add_argument('--record', type=path_arg, help='create a NEW baseline file for review; never overwrite')
            if mode == 'golangci':
                group.add_argument('--tighten', type=path_arg, help='write a strictly tightened NEW baseline (monotonic ratchet; refuses new findings)')
                child.add_argument('--baseline', type=path_arg, default=ROOT / 'tools' / 'golangci-baseline.json')
            else:
                group.add_argument('--baseline', type=path_arg, default=ROOT / 'tools' / f'{mode}-baseline.json')
        if mode == 'bench':
            child.add_argument('--source-root', type=path_arg, default=ROOT, help='checkout to measure using this benchmark suite')
    args = parser.parse_args()
    try:
        out = report_dir(args.out, args.mode)
        print(f'reports: {out}', flush=True)
        return globals()[args.mode](args, out, go_env(out))
    except (ValueError, KeyError, TypeError, OSError, subprocess.CalledProcessError) as exc:
        print(f'quality check failed: {exc}', file=sys.stderr)
        return 1


if __name__ == '__main__':
    raise SystemExit(main())
