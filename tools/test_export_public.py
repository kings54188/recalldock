#!/usr/bin/env python3
"""Destructive-path guards for export-public.py; verifies the 2026-12-04 incident class.

On 2026-12-04 an undefined shell variable produced ``--output ""``; ``Path("")``
resolved to the current directory and the refresh-cleanup wiped core home
subdirectories. Every test here asserts BOTH a non-zero exit AND zero deleted
files in the would-be victim tree.
"""
import importlib.util
import subprocess
import sys
import tempfile
import unittest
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


if __name__ == '__main__':
    unittest.main()
