#!/usr/bin/env python3
"""Fail-closed public export and audit tool driven by public-export-manifest.json."""
from __future__ import annotations

import argparse
from fnmatch import fnmatchcase
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tempfile

# Disallowed files if present in exported target regardless of manifest patterns.
DENYLIST_NAMES = {
    'AGENTS.md',
    'CLAUDE.md',
    'DOCS.md',
    'MAINTENANCE' + '.md',
    'PLAN-CHECKLIST' + '.md',
}

DENYLIST_REL_PATHS = {
    'AGENTS.md',
    'CLAUDE.md',
    'tools/ai-flow.py',
    'tools/ai_flow_runners.json',
    'tools/test_ai_flow.py',
    'docs/AGENT-SETUP.md',
    'docs/ARCHITECTURE.md',
    'docs/DOCTOR.md',
    'docs/PLUGINS.md',
    'docs/TEAM-USAGE.md',
    'docs/intended-usage.md',
}

PRIVATE_FLOW_PATHS = {
    'AGENTS.md',
    'CLAUDE.md',
    'tools/ai-flow.py',
    'tools/ai_flow_runners.json',
    'tools/test_ai_flow.py',
}

DENYLIST_PREFIXES = (
    'docs/codebase/',
    'docs/diagrams/',
    'docs/engram-cloud/',
    'docs/beta/',
    'skills/',
    'openspec/',
    '.windsurf/',
    '.devcontainer/',
)

PEM_BEGIN = '-----BEGIN ' + 'PRIVATE KEY-----'
FORBIDDEN_CONTENT_PATTERNS = [
    ('developer_home_path', re.compile('/home/' + r'k(?:/|\b)')),
    ('private_work_tag', re.compile('<local-' + 'work>|private-' + 'work')),
    ('excluded_maintenance_doc', re.compile(r'\b' + 'MAINTENANCE' + r'\.md\b')),
    ('excluded_plan_checklist', re.compile(r'\b' + 'PLAN-CHECKLIST' + r'\.md\b')),
    ('excluded_core_completion', re.compile(r'\b' + 'CORE-COMPLETION' + r'\.md\b')),
    ('excluded_codebase_guide', re.compile(r'\b' + 'CODEBASE-GUIDE' + r'\.md\b')),
    ('excluded_acceptance_doc', re.compile(r'\b' + 'ACCEPTANCE-0323' + r'\.md\b')),
    ('private_model_id', re.compile(r'\bgpt-6-' + 'luna\b')),
    ('github_pat', re.compile(r'(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}')),
    ('gitlab_pat', re.compile(r'glpat-[A-Za-z0-9\-_]{20,}')),
    ('anthropic_key', re.compile(r'sk-ant-[A-Za-z0-9\-_]{20,}')),
    ('aws_key', re.compile(r'\bAKIA[0-9A-Z]{16}\b')),
    ('private_key_pem', re.compile('-----BEGIN ' + r'[A-Z0-9 ]*PRIVATE' + ' KEY-----')),
]

# Content exemptions are exact (file, rule, stripped line) matches. A synthetic
# fixture or a scanner's own rule definitions must never exempt unrelated
# additions elsewhere in the same file.
EXACT_CONTENT_EXEMPTIONS: dict[str, dict[str, set[str]]] = {
    'public-export-manifest.json': {
        'excluded_maintenance_doc': {'"MAINTENANCE' + '.md",'},
        'excluded_plan_checklist': {'"PLAN-CHECKLIST' + '.md",'},
        'excluded_core_completion': {'"docs/CORE-COMPLETION' + '.md",'},
        'excluded_codebase_guide': {'"docs/CODEBASE-GUIDE' + '.md",'},
        'excluded_acceptance_doc': {'"docs/ACCEPTANCE-0323' + '.md",'},
    },
    'internal/opsstore/store_test.go': {
        'private_key_pem': {
            'for _, text := range []string{"' + PEM_BEGIN + '", "user: full conversation\\nassistant: raw answer", strings.Repeat("x", DetailLimit+1)} {',
        },
    },
}

BINARY_DB_EXTENSIONS = {'.db', '.sqlite', '.sqlite3', '.db-wal', '.db-shm', '.wal', '.shm'}
MARKDOWN_LINK_RE = re.compile(r'\[[^\]]*\]\(([^)]+)\)')


def match_pattern(rel: str, pattern: str) -> bool:
    if pattern.endswith('/**'):
        prefix = pattern[:-3]
        return rel == prefix or rel.startswith(prefix + '/')
    return fnmatchcase(rel, pattern)


def matches_any(rel: str, patterns: list[str]) -> bool:
    return any(match_pattern(rel, pat) for pat in patterns)


def load_manifest(path: Path) -> dict:
    data = json.loads(path.read_text(encoding='utf-8'))
    if data.get('format') != 1:
        raise ValueError(f'unsupported manifest format in {path}')
    if not isinstance(data.get('include'), list) or not isinstance(data.get('exclude'), list):
        raise ValueError('manifest must contain include and exclude lists')
    return data


def list_source_files(source: Path) -> list[str]:
    if (source / '.git').exists():
        cached_raw = subprocess.check_output(
            ['git', '-C', str(source), 'ls-files', '--cached', '-z'],
        )
        other_raw = subprocess.check_output(
            ['git', '-C', str(source), 'ls-files', '--others', '--exclude-standard', '-z'],
        )
        cached = [p.decode('utf-8') for p in cached_raw.split(b'\x00') if p]
        others = [p.decode('utf-8') for p in other_raw.split(b'\x00') if p]
        # A staged deletion remains in the index until committed. It is not a
        # source file and must not be passed to shutil.copy2().
        existing = [rel for rel in cached if (source / rel).exists() or (source / rel).is_symlink()]
        return sorted(set(existing + others))
    result = []
    for p in source.rglob('*'):
        if p.is_file() or p.is_symlink():
            rel = p.relative_to(source).as_posix()
            if rel.startswith('.git/') or '__pycache__' in Path(rel).parts or rel.endswith('.pyc'):
                continue
            result.append(rel)
    return sorted(result)


def classify_files(files: list[str], manifest: dict) -> tuple[list[str], list[str]]:
    included = []
    excluded = []
    unclassified = []
    ambiguous = []
    inc = manifest['include']
    exc = manifest['exclude']
    for rel in files:
        if '__pycache__' in PurePosixPath(rel).parts or rel.endswith('.pyc'):
            continue
        in_inc = matches_any(rel, inc)
        in_exc = matches_any(rel, exc)
        if in_inc and in_exc:
            ambiguous.append(rel)
        elif in_inc:
            included.append(rel)
        elif in_exc:
            excluded.append(rel)
        else:
            unclassified.append(rel)
    if ambiguous:
        raise ValueError(f'files match both include and exclude: {ambiguous[:10]}')
    if unclassified:
        raise ValueError(f'unclassified source files (fail-closed): {unclassified[:20]}')
    private_candidates = sorted(PRIVATE_FLOW_PATHS.intersection(included))
    if private_candidates:
        raise ValueError(f'private AI-flow files must not be public export candidates: {private_candidates}')
    return included, excluded


def audit_target(target: Path, manifest: dict) -> list[str]:
    errors: list[str] = []
    if not target.is_dir():
        return [f'target directory does not exist: {target}']

    target_root = target.resolve()
    present_files: set[str] = set()
    for p in target.rglob('*'):
        rel = p.relative_to(target).as_posix()
        parts = PurePosixPath(rel).parts
        if parts[0] == '.git' or '__pycache__' in parts or rel.endswith('.pyc'):
            continue
        if p.is_symlink():
            errors.append(f'symlink forbidden in public export: {rel}')
            continue
        if not p.is_file():
            continue
        present_files.add(rel)

        if Path(rel).name in DENYLIST_NAMES and rel not in ('tools/export-public.py',):
            errors.append(f'denylisted filename present: {rel}')
        if rel in DENYLIST_REL_PATHS:
            errors.append(f'obsolete doc present: {rel}')
        if any(rel.startswith(px) for px in DENYLIST_PREFIXES):
            errors.append(f'denylisted directory present: {rel}')
        if matches_any(rel, manifest['exclude']) or not matches_any(rel, manifest['include']):
            errors.append(f'file outside public manifest allowlist: {rel}')
        if any(rel.endswith(ext) for ext in BINARY_DB_EXTENSIONS):
            errors.append(f'database artifact forbidden in public export: {rel}')

        try:
            raw = p.read_bytes()
        except OSError as exc:
            errors.append(f'cannot read {rel}: {exc}')
            continue
        if b'\x00' in raw:
            continue
        text = raw.decode('utf-8', errors='replace')
        exemptions = EXACT_CONTENT_EXEMPTIONS.get(rel, {})
        for line_no, line in enumerate(text.splitlines(), 1):
            stripped = line.strip()
            for label, pat in FORBIDDEN_CONTENT_PATTERNS:
                if not pat.search(line):
                    continue
                if stripped in exemptions.get(label, set()):
                    continue
                errors.append(f'forbidden pattern {label} at {rel}:{line_no}')

        if rel.endswith('.md'):
            for line_no, line in enumerate(text.splitlines(), 1):
                for m in MARKDOWN_LINK_RE.finditer(line):
                    link = m.group(1).strip()
                    if not link or link.startswith(('http://', 'https://', 'mailto:', '#')):
                        continue
                    path_part = link.split('#', 1)[0].split('?', 1)[0]
                    if not path_part:
                        continue
                    resolved = (p.parent / path_part).resolve()
                    try:
                        rel_target = resolved.relative_to(target_root).as_posix()
                    except ValueError:
                        errors.append(f'broken outside-repo link at {rel}:{line_no} -> {link}')
                        continue
                    if not resolved.exists() and rel_target not in present_files:
                        errors.append(f'broken markdown link at {rel}:{line_no} -> {link}')
    return errors


def validate_output_path(output: Path, source: Path) -> None:
    """Reject destinations whose cleanup would destroy non-rebuildable state.

    2026-12-04: an undefined shell variable produced ``--output ""``; ``Path("")``
    resolves to the current directory, and the refresh-cleanup below wiped core
    home subdirectories (``.ssh``, ``.local/share``, ``.claude``, ``.cache``).
    Fail closed on anything that is not an explicit export destination.
    """
    source_resolved = source.resolve()
    if output == Path(output.anchor):
        raise ValueError(f'refusing to operate on filesystem root: {output}')
    home = Path.home()
    if output == home or output in home.parents:
        raise ValueError(f'refusing to operate on home directory or its ancestor: {output}')
    if output == source_resolved or output in source_resolved.parents:
        raise ValueError(f'--output must not contain or equal --source: {output} vs {source_resolved}')


def file_sha256(path: Path) -> str:
    with path.open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def source_fingerprints(source: Path, included: list[str]) -> dict[str, str]:
    fingerprints = {}
    for rel in included:
        src = source / rel
        if src.is_symlink():
            raise ValueError(f'refusing to export symlink: {rel}')
        fingerprints[rel] = file_sha256(src)
    return fingerprints


def verify_fingerprints(target: Path, fingerprints: dict[str, str]) -> list[str]:
    errors = []
    present = set()
    for path in target.rglob('*'):
        rel = path.relative_to(target).as_posix()
        parts = PurePosixPath(rel).parts
        if parts[0] == '.git' or '__pycache__' in parts or rel.endswith('.pyc'):
            continue
        if path.is_symlink() or path.is_file():
            present.add(rel)
    for rel in sorted(present - fingerprints.keys()):
        errors.append(f'fingerprint unexpected file: {rel}')
    for rel, expected in fingerprints.items():
        path = target / rel
        if rel not in present:
            errors.append(f'fingerprint missing file: {rel}')
        elif path.is_symlink() or any(parent.is_symlink() for parent in path.parents if parent != target and target in parent.parents):
            errors.append(f'fingerprint symlink forbidden: {rel}')
        elif file_sha256(path) != expected:
            errors.append(f'fingerprint mismatch: {rel}')
    return errors


def export_tree(source: Path, output: Path, manifest: dict) -> dict:
    validate_output_path(output, source)
    files = list_source_files(source)
    included, excluded = classify_files(files, manifest)
    fingerprints = source_fingerprints(source, included)
    if output.exists():
        if not (output / '.git').exists():
            raise ValueError(
                f'existing --output is not a git worktree; refusing to clean it: {output} '
                '(export targets must be dedicated clones; missing .git looks like a mistaken path)'
            )
        # Preserve output/.git if refreshing an existing clean preview clone, remove everything else.
        for child in list(output.iterdir()):
            if child.name == '.git':
                continue
            if child.is_dir() and not child.is_symlink():
                shutil.rmtree(child)
            else:
                child.unlink()
    else:
        output.mkdir(parents=True, exist_ok=True)

    for rel in included:
        src = source / rel
        if src.is_symlink():
            raise ValueError(f'refusing to export symlink: {rel}')
        dst = output / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, dst)

    errors = audit_target(output, manifest)
    errors.extend(verify_fingerprints(output, fingerprints))
    # Detect source changes during copying, rather than certifying mixed snapshots.
    if source_fingerprints(source, included) != fingerprints:
        errors.append('source fingerprint changed during export')
    if errors:
        raise ValueError('post-export audit failed:\n  ' + '\n  '.join(errors))
    return {
        'included': len(included), 'excluded': len(excluded), 'output': str(output),
        'fingerprints': fingerprints,
        'manifest_sha256': hashlib.sha256(json.dumps(manifest, sort_keys=True, separators=(',', ':')).encode()).hexdigest(),
        'scanner_sha256': file_sha256(Path(__file__)),
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source', type=Path, default=Path(__file__).resolve().parents[1])
    parser.add_argument('--manifest', type=Path)
    parser.add_argument('--output')
    parser.add_argument('--check', action='store_true', help='audit leak rules; with --target also compare source file SHA-256 and file set')
    parser.add_argument('--dry-run', action='store_true', help='export and audit in an auto-cleaned temporary directory')
    parser.add_argument('--target', type=Path)
    args = parser.parse_args()

    source = args.source.resolve()
    manifest_path = (args.manifest or (source / 'public-export-manifest.json')).resolve()
    manifest = load_manifest(manifest_path)

    if args.dry_run:
        with tempfile.TemporaryDirectory(prefix='recalldock-export-dry-') as tmp:
            report = export_tree(source, (Path(tmp) / 'export').resolve(), manifest)
        print(json.dumps({'ok': True, 'dry_run': True, **report, 'output': '<temporary>'}, ensure_ascii=False))
        return 0

    if args.check:
        target = (args.target or source).resolve()
        errors = audit_target(target, manifest)
        if args.target is not None:
            included, _ = classify_files(list_source_files(source), manifest)
            errors.extend(verify_fingerprints(target, source_fingerprints(source, included)))
        if errors:
            print(json.dumps({'ok': False, 'errors': errors}, indent=2, ensure_ascii=False), file=sys.stderr)
            return 1
        print(json.dumps({'ok': True, 'target': str(target)}, ensure_ascii=False))
        return 0

    if args.output is None:
        parser.error('--output is required unless --check is set')
    if not args.output.strip():
        parser.error('--output must be a non-empty path (empty or blank resolves to the current directory)')
    output_path = Path(args.output).resolve()
    validate_output_path(output_path, source)
    report = export_tree(source, output_path, manifest)
    print(json.dumps({'ok': True, **report}, ensure_ascii=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
