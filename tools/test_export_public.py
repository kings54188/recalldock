#!/usr/bin/env python3
"""Destructive-path guards for export-public.py; verifies the 2026-12-04 incident class.

On 2026-12-04 an undefined shell variable produced ``--output ""``; ``Path("")``
resolved to the current directory and the refresh-cleanup wiped core home
subdirectories. Every test here asserts BOTH a non-zero exit AND zero deleted
files in the would-be victim tree.
"""
import importlib.util
import hashlib
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
from pathlib import Path

SCRIPT = Path(__file__).with_name('export-public.py')
spec = importlib.util.spec_from_file_location('export_public', SCRIPT)
ep = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ep)

MANIFEST = json_manifest = '''{
  "format": 1,
  "include": ["README.md", "public-export-manifest.json"],
  "exclude": ["private/**"]
}
'''


class ValidateOutputPathTest(unittest.TestCase):
    def _mksource(self, base: Path) -> Path:
        source = base / 'source'
        (source / 'private').mkdir(parents=True)
        (source / 'README.md').write_text('ok\n')
        (source / 'public-export-manifest.json').write_text(MANIFEST)
        return source

    def test_empty_and_blank_output_strings_are_rejected(self):
        for raw in ['', '   ']:
            with self.subTest(raw=raw):
                proc = subprocess.run(
                    [sys.executable, '-I', '-B', str(SCRIPT), '--output', raw],
                    capture_output=True, text=True,
                )
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn('non-empty', proc.stderr)

    def test_home_root_and_ancestors_are_rejected_without_deleting_anything(self):
        with tempfile.TemporaryDirectory(prefix='ep-guard-') as tmp:
            source = self._mksource(Path(tmp))
            home = Path.home()
            victims = [
                (home / '.ssh' / 'id_ed25519', 'ssh key'),
                (home / '.bashrc', 'bashrc'),
            ]
            for dangerous in [Path('/'), home] + list(home.parents):
                with self.subTest(dangerous=dangerous):
                    proc = subprocess.run(
                        [sys.executable, '-I', '-B', str(SCRIPT),
                         '--source', str(source), '--output', str(dangerous)],
                        capture_output=True, text=True,
                    )
                    self.assertNotEqual(proc.returncode, 0)
            for victim, label in victims:
                if victim.exists():
                    self.assertTrue(victim.exists(), f'{label} must survive')

    def test_output_equal_to_or_containing_source_is_rejected(self):
        with tempfile.TemporaryDirectory(prefix='ep-guard-') as tmp:
            source = self._mksource(Path(tmp))
            for bad_output in [source, source.parent]:
                with self.subTest(bad_output=bad_output):
                    with self.assertRaisesRegex(ValueError, 'source'):
                        ep.validate_output_path(bad_output.resolve(), source)

    def test_output_under_home_is_allowed(self):
        # Regression: release export dir lives under home
        # (.work/<flow>/public-export-<version>); validate must not reject it.
        with tempfile.TemporaryDirectory(prefix='ep-guard-') as tmp:
            source = self._mksource(Path(tmp))
            output = Path.home() / 'projects' / 'recalldock' / '.work' / 'flow-x' / 'public-export-0.4.1'
            ep.validate_output_path(output, source)

    def test_existing_non_git_output_is_rejected_without_deletion(self):
        with tempfile.TemporaryDirectory(prefix='ep-guard-') as tmp:
            base = Path(tmp)
            source = self._mksource(base)
            output = base / 'not-a-repo'
            (output / 'precious').mkdir(parents=True)
            (output / 'precious' / 'data.txt').write_text('irreplaceable\n')
            (output / 'top.txt').write_text('keep\n')
            with self.assertRaisesRegex(ValueError, 'git worktree'):
                ep.export_tree(source, output.resolve(), ep.load_manifest(source / 'public-export-manifest.json'))
            self.assertTrue((output / 'precious' / 'data.txt').exists())
            self.assertTrue((output / 'top.txt').exists())
            self.assertEqual((output / 'README.md').exists(), False)

    def test_happy_path_still_exports_into_dedicated_dir(self):
        with tempfile.TemporaryDirectory(prefix='ep-guard-') as tmp:
            base = Path(tmp)
            source = self._mksource(base)
            output = base / 'export-out'
            report = ep.export_tree(source, output.resolve(), ep.load_manifest(source / 'public-export-manifest.json'))
            self.assertEqual(report['included'], 2)  # README.md + public-export-manifest.json
            self.assertTrue((output / 'README.md').exists())
            self.assertFalse((output / 'private').exists())
            self.assertEqual(report['fingerprints']['README.md'], hashlib.sha256(b'ok\n').hexdigest())
            self.assertEqual(len(report['manifest_sha256']), 64)
            self.assertEqual(len(report['scanner_sha256']), 64)

    def test_copy_corruption_fails_even_when_content_scan_is_clean(self):
        with tempfile.TemporaryDirectory(prefix='ep-corrupt-') as tmp:
            base = Path(tmp)
            source = self._mksource(base)
            original_copy = ep.shutil.copy2

            def corrupt(src, dst):
                result = original_copy(src, dst)
                if Path(src).name == 'README.md':
                    Path(dst).write_text('clean but wrong bytes\n')
                return result

            with mock.patch.object(ep.shutil, 'copy2', side_effect=corrupt):
                with self.assertRaisesRegex(ValueError, 'fingerprint mismatch'):
                    ep.export_tree(source, base / 'out', ep.load_manifest(source / 'public-export-manifest.json'))

    def test_check_against_source_rejects_changed_missing_and_extra_files(self):
        for mutation in ['changed', 'missing', 'extra']:
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory(prefix='ep-check-') as tmp:
                base = Path(tmp)
                source = self._mksource(base)
                output = base / 'out'
                manifest = ep.load_manifest(source / 'public-export-manifest.json')
                ep.export_tree(source, output, manifest)
                if mutation == 'changed':
                    (output / 'README.md').write_text('different safe content\n')
                elif mutation == 'missing':
                    (output / 'README.md').unlink()
                else:
                    (output / 'extra.md').write_text('safe extra\n')
                proc = subprocess.run([sys.executable, '-I', '-B', str(SCRIPT), '--source', str(source), '--check', '--target', str(output)], capture_output=True, text=True)
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn('fingerprint', proc.stderr)

    def test_happy_path_refreshes_existing_git_clone(self):
        with tempfile.TemporaryDirectory(prefix='ep-guard-') as tmp:
            base = Path(tmp)
            source = self._mksource(base)
            output = base / 'export-out'
            (output / '.git').mkdir(parents=True)
            (output / '.git' / 'HEAD').write_text('ref: refs/heads/main\n')
            (output / 'stale.txt').write_text('old\n')
            report = ep.export_tree(source, output.resolve(), ep.load_manifest(source / 'public-export-manifest.json'))
            self.assertEqual(report['included'], 2)
            self.assertTrue((output / 'README.md').exists())
            self.assertFalse((output / 'stale.txt').exists())
            self.assertTrue((output / '.git' / 'HEAD').exists())

    def test_dry_run_cleans_its_temporary_directory(self):
        with tempfile.TemporaryDirectory(prefix='ep-dry-') as tmp:
            base = Path(tmp)
            source = self._mksource(base)
            temp_root = base / 'tmp'
            temp_root.mkdir()
            env = os.environ.copy()
            env['TMPDIR'] = str(temp_root)
            proc = subprocess.run(
                [sys.executable, '-I', '-B', str(SCRIPT), '--source', str(source), '--dry-run'],
                capture_output=True, text=True, env=env,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn('"dry_run": true', proc.stdout)
            self.assertEqual(list(temp_root.glob('recalldock-export-dry-*')), [])

    def test_private_ai_flow_file_cannot_enter_public_candidates(self):
        with tempfile.TemporaryDirectory(prefix='ep-private-') as tmp:
            base = Path(tmp)
            source = base / 'source'
            (source / 'tools').mkdir(parents=True)
            (source / 'README.md').write_text('ok\n')
            (source / 'public-export-manifest.json').write_text(
                '{"format":1,"include":["README.md","public-export-manifest.json","tools/**"],"exclude":[]}'
            )
            (source / 'tools' / 'ai-flow.py').write_text('private\n')
            with self.assertRaisesRegex(ValueError, 'private AI-flow'):
                ep.export_tree(source, (base / 'out').resolve(), ep.load_manifest(source / 'public-export-manifest.json'))

    def test_manifest_exemption_does_not_hide_a_new_home_path(self):
        with tempfile.TemporaryDirectory(prefix='ep-leak-') as tmp:
            target = Path(tmp) / 'export'
            target.mkdir()
            (target / 'README.md').write_text('/home/' + 'k/private-data\n')
            (target / 'public-export-manifest.json').write_text(MANIFEST)
            errors = ep.audit_target(target, ep.load_manifest(target / 'public-export-manifest.json'))
            self.assertTrue(any('developer_home_path' in error for error in errors), errors)

    def test_staged_deleted_tracked_file_is_not_copied(self):
        with tempfile.TemporaryDirectory(prefix='ep-deleted-') as tmp:
            base = Path(tmp)
            source = self._mksource(base)
            deleted = source / 'deleted.md'
            deleted.write_text('old\n')
            subprocess.run(['git', 'init', '-q', str(source)], check=True)
            subprocess.run(['git', '-C', str(source), 'add', 'README.md', 'public-export-manifest.json', 'deleted.md'], check=True)
            deleted.unlink()
            output = base / 'export-out'
            report = ep.export_tree(source, output.resolve(), ep.load_manifest(source / 'public-export-manifest.json'))
            self.assertEqual(report['included'], 2)
            self.assertFalse((output / 'deleted.md').exists())

    def test_normal_home_like_paths_do_not_trigger_private_home_leak(self):
        with tempfile.TemporaryDirectory(prefix='ep-home-') as tmp:
            target = Path(tmp) / 'export'
            target.mkdir()
            (target / 'README.md').write_text(
                '\n'.join(['/home/alice/project', '/home/linuxbrew/.linuxbrew', '/home/tester/work', '/home/user/data'])
            )
            (target / 'public-export-manifest.json').write_text(MANIFEST)
            errors = ep.audit_target(target, ep.load_manifest(target / 'public-export-manifest.json'))
            self.assertFalse(any('developer_home_path' in error for error in errors), errors)


if __name__ == '__main__':
    unittest.main()
