#!/usr/bin/env python3
"""Run synthetic regression probes against privacy and public-export scanners."""
from __future__ import annotations

import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location('export_public', ROOT / 'tools' / 'export-public.py')
if SPEC is None or SPEC.loader is None:
    raise SystemExit('cannot load export scanner')
EXPORT = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(EXPORT)


def run_export_probes() -> list[dict]:
    # These synthetic values have never been credentials.
    synthetic_token = 'gh' + 'p_' + 'GuardSynthetic' * 3
    probes = [
        ('public_control', 'public example', None),
        ('synthetic_token', synthetic_token, 'github_pat'),
        ('private_key_marker', '-----BEGIN ' + 'PRIVATE KEY-----', 'private_key_pem'),
        ('private_home_path', '/home/' + 'k' + '/synthetic/example', 'developer_home_path'),
    ]
    results = []
    with tempfile.TemporaryDirectory(prefix='recalldock-guardcanary-') as tmp:
        root = Path(tmp)
        manifest = {'format': 1, 'include': ['*.txt'], 'exclude': []}
        for probe_id, content, expected_rule in probes:
            (root / 'canary.txt').write_text(content, encoding='utf-8')
            errors = EXPORT.audit_target(root, manifest)
            rule_hits = sorted({
                line.split('forbidden pattern ', 1)[1].split(' ', 1)[0]
                for line in errors if 'forbidden pattern ' in line
            })
            passed = (not errors) if expected_rule is None else expected_rule in rule_hits
            digest = hashlib.sha256(content.encode()).hexdigest()
            results.append({'id': probe_id, 'ok': passed, 'rules': rule_hits, 'sha256': digest})
    return results


def main() -> int:
    go = subprocess.run(
        ['go', 'run', './tools/guardcanary'], cwd=ROOT,
        capture_output=True, text=True, check=False,
    )
    try:
        privacy_result = json.loads(go.stdout)
    except json.JSONDecodeError:
        print(json.dumps({'ok': False, 'component': 'privacy', 'error': 'invalid probe result'}))
        return 1
    export_results = run_export_probes()
    privacy_probes = privacy_result.get('probes', [])
    all_results = privacy_probes + export_results
    ok = go.returncode == 0 and privacy_result.get('ok') is True and all(row.get('ok') is True for row in all_results)
    summary = {
        'ok': ok,
        'probe_count': len(all_results),
        'probe_set_sha256': hashlib.sha256(
            json.dumps(all_results, sort_keys=True, separators=(',', ':')).encode()
        ).hexdigest(),
        'source_sha256': {
            rel: EXPORT.file_sha256(ROOT / rel) for rel in (
                'tools/guardcanary.py', 'tools/guardcanary/main.go',
                'tools/export-public.py', 'internal/privacy/scanner.go',
                'internal/privacy/redactor.go',
            )
        },
        'probes': [
            {'id': row.get('id'), 'ok': row.get('ok') is True, 'rules': row.get('rules', [])}
            for row in all_results
        ],
    }
    print(json.dumps(summary, sort_keys=True))
    return 0 if ok else 1


if __name__ == '__main__':
    raise SystemExit(main())
