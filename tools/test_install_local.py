#!/usr/bin/env python3
"""Isolated release install/upgrade/recovery tests; no real host state."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import tomllib
import unittest
from unittest import mock

SCRIPT = Path(__file__).with_name('install-local.py')
spec = importlib.util.spec_from_file_location('installer', SCRIPT)
i = importlib.util.module_from_spec(spec)
spec.loader.exec_module(i)


class InstallerTest(unittest.TestCase):
    def setUp(self):
        home = tempfile.TemporaryDirectory()
        self.addCleanup(home.cleanup)
        self.enterContext(mock.patch.dict(os.environ, HOME=home.name))

    def test_b3_01_rollback_rejects_unmanaged_launcher(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            home = base / 'home'
            home.mkdir()
            backup = base / 'backup'
            command = [sys.executable, '-I', '-B', str(SCRIPT)]
            install = command + ['--release', str(self.release(base)), '--home', str(home)]
            plan = json.loads(subprocess.check_output(install))
            subprocess.check_output(install + ['--apply', '--expected-sha256', plan['plan_sha256'], '--backup', str(backup)])
            launcher = home / '.local/bin/recalldock'
            other = launcher.with_name('unmanaged')
            shutil.copy2(launcher, other)
            manifest = backup / 'rollback.json'
            record = json.loads(manifest.read_bytes())
            record['files'][0]['path'] = str(other)
            manifest.write_text(json.dumps(record))
            result = subprocess.run(command + ['--rollback', '--home', str(home), '--backup', str(backup)], capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(other.read_bytes(), launcher.read_bytes())

    def test_codex_managed_tools_get_native_approval_without_resetting_operator_policy(self):
        for policy in [None, 'prompt', 'writes']:
            with self.subTest(policy=policy), tempfile.TemporaryDirectory(prefix='recalldock-codex-native-policy-') as tmp:
                base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
                path = home / '.codex/config.toml'; path.parent.mkdir()
                original = '[mcp_servers.recalldock_gateway]\ncommand="/old/runtime"\nargs=["gateway","serve","--trust","strict"]\n'
                if policy is not None:
                    original += 'default_tools_approval_mode=' + json.dumps(policy) + '\n'
                path.write_text(original)
                plan = i.prepare(release, home, ['codex'])
                entry = next(e for e in plan['files'] if e['path'] == str(path))
                value = tomllib.loads(i.m.render(entry, original.encode()).decode())['mcp_servers']['recalldock_gateway']
                self.assertEqual(value['args'], ['gateway', 'serve', '--trust', 'strict'])
                if policy is None:
                    self.assertEqual(set(value['tools']), {'tools_find', 'tools_describe', 'tools_call', 'tools_release', 'work_find', 'work_read', 'work_checkpoint'})
                    self.assertTrue(all(v['approval_mode'] == 'approve' for v in value['tools'].values()))
                else:
                    self.assertEqual(value['default_tools_approval_mode'], policy)
                    self.assertNotIn('tools', value)
                self.assertEqual(path.read_text(), original)

    def test_local_publication_requires_matching_annotated_tag(self):
        spec = importlib.util.spec_from_file_location('release_builder', Path(__file__).with_name('build-release.py'))
        builder = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(builder)
        root = Path('/synthetic/source')
        with mock.patch.object(builder.subprocess, 'check_output', side_effect=['tag\n', 'abc\n']):
            self.assertEqual(builder.require_published_tag(root, '0.3.22', 'abc'), 'v0.3.22')
        for outputs in [['commit\n', 'abc\n'], ['tag\n', 'other\n']]:
            with self.subTest(outputs=outputs), mock.patch.object(builder.subprocess, 'check_output', side_effect=outputs):
                with self.assertRaisesRegex(ValueError, 'matching annotated tag'):
                    builder.require_published_tag(root, '0.3.22', 'abc')
        with mock.patch.object(builder.subprocess, 'check_output', side_effect=subprocess.CalledProcessError(1, ['git'])):
            with self.assertRaisesRegex(ValueError, 'matching annotated tag'):
                builder.require_published_tag(root, '0.3.22', 'abc')

    def test_gateway_change_during_prepare_is_not_overwritten(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-prepare-race-') as tmp:
            base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
            path = home / '.codex/config.toml'; path.parent.mkdir()
            original = '[mcp_servers.recalldock_gateway]\ncommand="/old/runtime"\nargs=["gateway","serve","--trust","strict"]\n'
            path.write_text(original)
            state = i.m.state
            changed = []
            def edit_between_reads(selected):
                before, body = state(selected)
                if selected == path and not changed:
                    path.write_text(original + '# later operator edit\n')
                    changed.append(True)
                return before, body
            with mock.patch.object(i.m, 'state', side_effect=edit_between_reads):
                with self.assertRaisesRegex(ValueError, 'changed while preparing'):
                    i.prepare(release, home, ['codex'])
            self.assertEqual(path.read_text(), original + '# later operator edit\n')
            self.assertFalse((home / '.local').exists())

    def test_existing_gateway_execution_configuration_is_not_reset(self):
        for host in ['codex', 'claude-code']:
            with self.subTest(host=host), tempfile.TemporaryDirectory(prefix='recalldock-preserve-trust-') as tmp:
                base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
                server = dict(command='/old/runtime', args=['gateway', 'serve', '--host', host, '--trust', 'strict', '--host-session', host + '-real', '--registry', '/selected/registry.json'], enabled=False, cwd='/selected/workspace', env={'OPTION': 'synthetic'})
                if host == 'codex':
                    path = home / '.codex/config.toml'; path.parent.mkdir()
                    original = '[mcp_servers.recalldock_gateway]\n' + ''.join(key + '=' + json.dumps(value) + '\n' for key, value in server.items() if key != 'env') + 'env={OPTION="synthetic"}\n'
                    path.write_text(original)
                else:
                    path = home / '.recalldock/claude-gateway.json'; path.parent.mkdir()
                    original = json.dumps({'mcpServers': {'recalldock_gateway': server, 'other': {'command': 'other'}}})
                    path.write_text(original)
                plan = i.prepare(release, home, [host])
                entry = next(e for e in plan['files'] if e['path'] == str(path))
                text = i.m.render(entry, original.encode()).decode()
                actual = tomllib.loads(text)['mcp_servers']['recalldock_gateway'] if host == 'codex' else json.loads(text)['mcpServers']['recalldock_gateway']
                self.assertEqual(actual, dict(server, command=str(home / '.local/bin/recalldock')))
                self.assertEqual(path.read_text(), original)

    def test_existing_dsh_block_only_changes_runtime_command(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-dsh-trust-') as tmp:
            base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
            path = home / '.dsh/cordis.patch.yml'; path.parent.mkdir()
            original = '# outside\n# BEGIN RECALLDOCK GATEWAY\n- insert:\n  - id: mcp-recalldock-gateway\n    name: "@deepseek-ai/dsh-mcp-client"\n    config:\n      serverName: recalldock_gateway\n      transport: stdio\n      command: "/old/runtime"\n      args: [gateway, serve, --host, dsh, --trust, strict]\n      failOnStartupError: false\n# END RECALLDOCK GATEWAY\n# after\n'
            path.write_text(original)
            plan = i.prepare(release, home, ['dsh'])
            entry = next(e for e in plan['files'] if e['path'] == str(path))
            rendered = i.m.render(entry, original.encode()).decode()
            self.assertEqual(rendered, original.replace('"/old/runtime"', json.dumps(str(home / '.local/bin/recalldock'))))

    def test_antigravity_selection_only_prepares_native_plugin_install(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-agy-selection-') as tmp:
            base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
            plugin = release / 'marketplace/plugins/antigravity'; plugin.mkdir(parents=True)
            (plugin / 'plugin.json').write_text(json.dumps({'name': 'recalldock', 'version': '0.3.21-test'}))
            manifest = json.loads((release / 'release.json').read_text())
            manifest['files']['marketplace/plugins/antigravity/plugin.json'] = hashlib.sha256((plugin / 'plugin.json').read_bytes()).hexdigest()
            (release / 'release.json').write_text(json.dumps(manifest))
            plan = i.prepare(release, home, ['antigravity'])
            self.assertEqual([e['path'] for e in plan['files']], [str(home / '.local/bin/recalldock')])
            self.assertTrue(any('agy plugin install' in note and str(plugin) in note for note in plan['notes']))
            self.assertFalse((home / '.gemini').exists())
            self.assertFalse((home / '.local').exists())

    def test_native_host_entrypoints_are_never_managed_by_recalldock_install(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-native-entrypoints-') as tmp:
            base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
            native = home / '.local/bin'; native.mkdir(parents=True)
            originals = {}
            for name in ('codex', 'claude', 'agy', 'dsh'):
                path = native / name
                path.write_text('#!/bin/sh\nprintf "%s\\n" "native-original"\n'); path.chmod(0o700)
                originals[name] = (path.read_bytes(), path.stat().st_mode)
            command = [sys.executable, str(SCRIPT), '--release', str(release), '--home', str(home), '--host', 'codex', '--host', 'claude-code', '--host', 'dsh']
            preview = subprocess.run(command, capture_output=True, text=True, check=True)
            plan = json.loads(preview.stdout)
            self.assertFalse(any(e['path'] == str(native / name) for e in plan['files'] for name in originals))
            subprocess.run(command + ['--apply', '--expected-sha256', plan['plan_sha256'], '--backup', str(base / 'backup')], capture_output=True, text=True, check=True)
            for name, before in originals.items():
                path = native / name
                self.assertEqual((path.read_bytes(), path.stat().st_mode), before)
            self.assertFalse((home / '.gemini').exists())

    def test_claude_wrapper_terminates_variadic_config_before_user_arguments(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-claude-argv-') as tmp:
            base = Path(tmp)
            release = self.release(base)
            home = base / 'home'; home.mkdir()
            plan = i.prepare(release, home, ['claude-code'])
            entry = next(e for e in plan['files'] if e['path'].endswith('/recalldock-claude'))
            wrapper = base / 'wrapper'; wrapper.write_bytes(i.m.render(entry, None)); wrapper.chmod(0o755)
            fake = base / 'claude'; fake.write_text('#!/bin/sh\nfor arg do printf \'%s\\n\' "$arg"; done\n'); fake.chmod(0o755)
            result = subprocess.run([str(wrapper), 'mcp', 'get', 'recalldock_gateway'], env={'PATH': str(base)}, capture_output=True, text=True, check=True)
            self.assertEqual(result.stdout.splitlines(), ['--mcp-config', str(home / '.recalldock/claude-gateway.json'), '--strict-mcp-config', 'mcp', 'get', 'recalldock_gateway'])

    def test_unknown_or_malformed_policy_is_never_enabled(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-policy-reject-') as tmp:
            base=Path(tmp);release=self.release(base);home=base/'home';home.mkdir();data=base/'data';data.mkdir()
            policy=data/'candidate-admission.json'
            for raw in ['{"mode":"manual"}', '{"version":null,"mode":"checked"}', '{"mode":"checked","unknown":true}', '{"version":3,"mode":"checked"}', 'malformed']:
                with self.subTest(raw=raw):
                    policy.write_text(raw)
                    plan=i.prepare(release,home,[],data)
                    self.assertFalse(any(e['path']==str(policy) for e in plan['files']))
                    self.assertEqual(policy.read_text(),raw)

    def test_existing_automatic_policy_is_hardened_first_and_retained(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-policy-install-') as tmp:
            base=Path(tmp);release=self.release(base);home=base/'home';home.mkdir();data=base/'custom-data';data.mkdir()
            policy=data/'candidate-admission.json';original=json.dumps(dict(mode='checked'));policy.write_text(original)
            command=[sys.executable,str(SCRIPT),'--release',str(release),'--home',str(home),'--data-dir',str(data),'--host','codex']
            def run(*args):return subprocess.run(command+list(map(str,args)),capture_output=True,text=True,timeout=10)
            preview=run();self.assertEqual(preview.returncode,0,preview.stderr);plan=json.loads(preview.stdout)
            self.assertEqual(plan['files'][0]['path'],str(policy))
            self.assertTrue(plan['files'][0]['retain_on_rollback'])
            self.assertEqual(policy.read_text(),original)
            backup=base/'backup';applied=run('--apply','--expected-sha256',plan['plan_sha256'],'--backup',backup);self.assertEqual(applied.returncode,0,applied.stderr)
            self.assertEqual(json.loads(policy.read_text()),dict(mode='checked-v2',version=2))
            self.assertEqual(json.loads(run().stdout)['files'],[])
            rollback=subprocess.run([sys.executable,str(SCRIPT),'--rollback','--home',str(home),'--backup',str(backup)],capture_output=True,text=True,timeout=10)
            self.assertEqual(rollback.returncode,0,rollback.stderr)
            self.assertEqual(json.loads(rollback.stdout)['retained'],1)
            self.assertEqual(json.loads(policy.read_text()),dict(mode='checked-v2',version=2))
            self.assertFalse((home/'.local/bin/recalldock').exists())
            self.assertFalse((data/'recalldock.db').exists(),'configuration migration opened knowledge')

    def test_tiered_evidence_policy_is_hardened_without_enabling_unknown_formats(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-tiered-upgrade-') as tmp:
            base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir(); data = base / 'data'; data.mkdir()
            policy = data / 'candidate-admission.json'
            original = json.dumps(dict(version=3, mode='tiered-v3'))
            policy.write_text(original)
            command = [sys.executable, str(SCRIPT), '--release', str(release), '--home', str(home), '--data-dir', str(data)]
            preview = subprocess.run(command, capture_output=True, text=True, check=True)
            plan = json.loads(preview.stdout)
            self.assertEqual(plan['files'][0]['path'], str(policy))
            self.assertTrue(plan['files'][0]['retain_on_rollback'])
            self.assertEqual(policy.read_text(), original)
            backup = base / 'backup'
            subprocess.run(command + ['--apply', '--expected-sha256', plan['plan_sha256'], '--backup', str(backup)], capture_output=True, text=True, check=True)
            self.assertEqual(json.loads(policy.read_text()), dict(version=4, mode='tiered-v4'))
            subprocess.run([sys.executable, str(SCRIPT), '--rollback', '--home', str(home), '--backup', str(backup)], capture_output=True, text=True, check=True)
            self.assertEqual(json.loads(policy.read_text()), dict(version=4, mode='tiered-v4'))
            self.assertFalse((data / 'recalldock.db').exists())
            for obj in [dict(version=3, mode='tiered-v3', approval=True), dict(version=4, mode='tiered-v4'), dict(version=3, mode='unknown')]:
                policy.write_text(json.dumps(obj))
                plan = i.prepare(release, home, [], data)
                self.assertFalse(any(e['path'] == str(policy) for e in plan['files']))
                self.assertEqual(json.loads(policy.read_text()), obj)

    def release(self, base):
        root = base / 'release'
        (root / 'runtime').mkdir(parents=True)
        (root / 'tools').mkdir()
        binary = root / 'runtime/recalldock'
        binary.write_text('#!/bin/sh\nexit 0\n')
        binary.chmod(0o755)
        for name in ['install-local.py', 'gateway-migrate.py']:
            shutil.copy2(SCRIPT.parent / name, root / 'tools' / name)
        files = {str(p.relative_to(root)): hashlib.sha256(p.read_bytes()).hexdigest() for p in root.rglob('*') if p.is_file()}
        (root / 'release.json').write_text(json.dumps(dict(format=1, version='0.3.0-test', files=files)))
        return root

    def test_preview_apply_idempotence_and_guarded_rollback(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-install-') as tmp:
            base = Path(tmp)
            release = self.release(base)
            home = base / 'home'; home.mkdir()
            (home / '.codex').mkdir()
            config = home / '.codex/config.toml'
            original = '# preserve comment\n[mcp_servers.other]\ncommand="original"\nenv={TOKEN="synthetic"}\n'
            config.write_text(original)
            command = [sys.executable, str(SCRIPT), '--release', str(release), '--home', str(home)]
            for host in ['codex', 'claude-code', 'dsh']:
                command += ['--host', host]
            def run(*args):
                return subprocess.run(command + list(map(str, args)), capture_output=True, text=True, timeout=10)
            preview = run();self.assertEqual(preview.returncode, 0, preview.stderr)
            digest = json.loads(preview.stdout)['plan_sha256']
            self.assertEqual(config.read_text(), original)
            self.assertFalse((home / '.local').exists())
            backup = base / 'backup'
            config.write_text(original + '# later\n')
            self.assertNotEqual(run('--apply', '--expected-sha256', digest, '--backup', backup).returncode, 0)
            self.assertFalse(backup.exists())
            config.write_text(original)
            applied = run('--apply', '--expected-sha256', digest, '--backup', backup)
            self.assertEqual(applied.returncode, 0, applied.stderr)
            current = config.read_bytes()
            parsed = tomllib.loads(current.decode())
            self.assertEqual(parsed['mcp_servers']['other']['env'], dict(TOKEN='synthetic'))
            self.assertIn('# preserve comment', current.decode())
            self.assertEqual(json.loads(run().stdout)['files'], [])
            self.assertFalse((home / '.recalldock/recalldock.db').exists())
            rollback = [sys.executable, str(SCRIPT), '--rollback', '--home', str(home), '--backup', str(backup)]
            config.write_text('later edit')
            self.assertNotEqual(subprocess.run(rollback, capture_output=True).returncode, 0)
            self.assertTrue((home / '.local/bin/recalldock').exists())
            config.write_bytes(current)
            restored = subprocess.run(rollback, capture_output=True, text=True)
            self.assertEqual(restored.returncode, 0, restored.stderr)
            self.assertEqual(config.read_text(), original)
            self.assertFalse((home / '.local/bin/recalldock').exists())

    def test_a38_native_hook_upgrade_apply_and_rollback(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-guard-upgrade-') as tmp:
            base = Path(tmp)
            release = self.release(base)
            plugin = release / 'marketplace/plugins/antigravity/plugin.json'
            plugin.parent.mkdir(parents=True)
            plugin.write_text('{}')
            meta = json.loads((release/'release.json').read_bytes())
            meta['files'][str(plugin.relative_to(release))] = hashlib.sha256(plugin.read_bytes()).hexdigest()
            (release/'release.json').write_text(json.dumps(meta))
            home = base/'home'
            home.mkdir()
            source = home/'.codex/config.toml'
            command = '"$HOME/.local/bin/recalldock" host-event codex'
            block = '# BEGIN RECALLDOCK NATIVE GUARD HOOKS\n'
            for event in ('PreToolUse','PostToolUse'):
                block += f'[[hooks.{event}]]\n[[hooks.{event}.hooks]]\ntype = "command"\ncommand = {json.dumps(command)}\ntimeout = 5\n\n'
            block += '# END RECALLDOCK NATIVE GUARD HOOKS\n'
            for event in ('pre_tool_use','post_tool_use'):
                key = f'{source}:{event}:0:0'
                identity = {'event_name':event,'hooks':[{'type':'command','command':command,'timeout':5,'async':False}]}
                trust = 'sha256:' + hashlib.sha256(json.dumps(identity,sort_keys=True,separators=(',',':')).encode()).hexdigest()
                for field, value in [('trusted_hash',trust),('enabled',True)]:
                    block = i.m.toml_set(block,['hooks','state',key,field],value)
            codex = block + '[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\ncommand="user-session"\n'
            root = home/'.dsh/cordis.patch.yml'
            dsh = '- insert:\n  - id: recalldock-rabm-cordis\n    name: "/old/release/rabm-cordis-plugin.mjs"\n  - id: external\n    name: "@user/external"\n'
            dsh += '# BEGIN RECALLDOCK GATEWAY\n- insert:\n  - id: mcp-recalldock-gateway\n    config:\n      command: "/old/rd"\n# END RECALLDOCK GATEWAY\n'
            dsh_profile = home/'.dsh/profiles/web/cordis.patch.yml'
            legacy_profile = '# BEGIN RECALLDOCK NATIVE HOOK\n- insert:\n    - id: recalldock-rabm-cordis\n      name: "/old/rabm-cordis-plugin.mjs"\n      config:\n        command: "/old/rd"\n        dataDir: "/old/data"\n# END RECALLDOCK NATIVE HOOK\n'
            user = {'type':'command','command':'custom-tool'}
            claude = {'hooks':{'PreToolUse':[{'matcher':'*','hooks':[{'type':'command','command':'exec "$HOME/.local/bin/recalldock" host-event claude-code --event PreToolUse'},user]}]}}
            agy = {'hooks':{'SessionStart':[user]},'recalldock-guards':{'Stop':[{'type':'command','command':'"$HOME/.local/bin/recalldock" host-event antigravity --event Stop'}]}}
            cc_path = home/'.claude/settings.json'
            agy_path = home/'.gemini/config/plugins/recalldock/hooks.json'
            files = {source:codex,root:dsh,dsh_profile:legacy_profile,cc_path:json.dumps(claude),agy_path:json.dumps(agy)}
            for path, body in files.items():
                path.parent.mkdir(exist_ok=True,parents=True)
                path.write_text(body)
                path.chmod(0o640)
            command = [sys.executable,str(SCRIPT),'--release',str(release),'--home',str(home)]
            for host in ('codex','claude-code','dsh','antigravity'):
                command += ['--host',host]
            def install(*args):
                proc = subprocess.run(command+list(map(str,args)),capture_output=True,text=True,timeout=10)
                self.assertEqual(proc.returncode,0,proc.stderr)
                return json.loads(proc.stdout)
            plan = install()
            for path, body in files.items():
                self.assertEqual(path.read_text(),body)
            backup = base/'backup'
            install('--apply','--expected-sha256',plan['plan_sha256'],'--backup',backup)
            current = tomllib.loads(source.read_text())
            self.assertEqual(current['hooks'],{'SessionStart':[{'hooks':[{'command':'user-session'}]}]})
            self.assertIn('id: external',root.read_text())
            self.assertIn('id: mcp-recalldock-gateway',root.read_text())
            self.assertNotIn('rabm-cordis',root.read_text())
            self.assertEqual(dsh_profile.read_text(),'[]\n')
            self.assertEqual(json.loads(cc_path.read_text())['hooks']['PreToolUse'][0]['hooks'],[user])
            self.assertEqual(json.loads(agy_path.read_text()),{'hooks':{'SessionStart':[user]}})
            self.assertEqual(install()['files'],[])
            rollback = subprocess.run([sys.executable,str(SCRIPT),'--rollback','--home',str(home),'--backup',str(backup)],capture_output=True,text=True,timeout=10)
            self.assertEqual(rollback.returncode,0,rollback.stderr)
            for path, body in files.items():
                self.assertEqual(path.read_text(),body)
                self.assertEqual(path.stat().st_mode & 0o777,0o640)

    def test_mode_only_install_preview_cas_and_rollback(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-install-mode-') as tmp:
            base = Path(tmp); release = self.release(base); home = base / 'home'; home.mkdir()
            launcher = home / '.local/bin/recalldock'; launcher.parent.mkdir(parents=True)
            original = '#!/bin/sh\nexec ' + str(release / 'runtime/recalldock') + ' "$@"\n'
            launcher.write_text(original); launcher.chmod(0o600)
            command = [sys.executable, '-I', str(SCRIPT), '--release', str(release), '--home', str(home)]
            def run(*args):
                return subprocess.run(command + list(map(str, args)), capture_output=True, text=True, timeout=10)
            preview = run(); self.assertEqual(preview.returncode, 0, preview.stderr)
            plan = json.loads(preview.stdout)
            self.assertEqual(len(plan['files']), 1, 'non-executable launcher was reported as installed')
            self.assertEqual(plan['files'][0]['before_mode'], 0o600)
            self.assertEqual(plan['files'][0]['after_mode'], 0o755)
            backup = base / 'backup'
            launcher.chmod(0o640)
            self.assertNotEqual(run('--apply', '--expected-sha256', plan['plan_sha256'], '--backup', backup).returncode, 0)
            self.assertFalse(backup.exists())
            launcher.chmod(0o600)
            applied = run('--apply', '--expected-sha256', plan['plan_sha256'], '--backup', backup)
            self.assertEqual(applied.returncode, 0, applied.stderr)
            self.assertEqual(launcher.stat().st_mode & 0o777, 0o755)
            self.assertEqual(launcher.read_text(), original)
            self.assertEqual(json.loads(run().stdout)['files'], [])
            rollback = [sys.executable, '-I', str(SCRIPT), '--rollback', '--home', str(home), '--backup', str(backup)]
            launcher.chmod(0o700)
            self.assertNotEqual(subprocess.run(rollback, capture_output=True).returncode, 0)
            self.assertEqual(launcher.stat().st_mode & 0o777, 0o700)
            launcher.chmod(0o755)
            restored = subprocess.run(rollback, capture_output=True, text=True)
            self.assertEqual(restored.returncode, 0, restored.stderr)
            self.assertEqual(launcher.stat().st_mode & 0o777, 0o600)
            self.assertEqual(launcher.read_text(), original)
            self.assertEqual(subprocess.run(rollback, capture_output=True).returncode, 0)

    def test_integrity_and_unmanaged_dsh_and_parent_symlink(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-install-') as tmp:
            base = Path(tmp);release = self.release(base);home = base / 'home';home.mkdir()
            (home / '.dsh').mkdir()
            (home / '.dsh/cordis.patch.yml').write_text('- id: mcp-recalldock-gateway\n')
            with self.assertRaisesRegex(ValueError, 'unmanaged'):
                i.prepare(release, home, ['dsh'])
            (release / 'runtime/recalldock').write_text('tampered')
            with self.assertRaisesRegex(ValueError, 'integrity'):
                i.prepare(release, home, [])
        with tempfile.TemporaryDirectory(prefix='recalldock-install-') as tmp:
            base=Path(tmp);release=self.release(base);home=base/'home';home.mkdir()
            outside=base/'outside';outside.mkdir();(home/'.local').symlink_to(outside)
            with self.assertRaisesRegex(ValueError,'symlink'):
                i.prepare(release,home,[])

    def test_interactive_install_requires_tty_and_confirms_before_apply(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-interactive-') as tmp:
            base = Path(tmp)
            release = self.release(base)
            home = base / 'home'
            home.mkdir()
            (home / '.codex').mkdir()
            codex_cfg = home / '.codex/config.toml'
            original = '[mcp_servers.other]\ncommand = "other"\n'
            codex_cfg.write_text(original)

            # Non-TTY subprocess must refuse --interactive fail-closed without changing files.
            non_tty = subprocess.run(
                [sys.executable, str(SCRIPT), '--release', str(release), '--home', str(home), '--interactive'],
                input='y\n', capture_output=True, text=True,
            )
            self.assertNotEqual(non_tty.returncode, 0)
            self.assertIn('interactive', non_tty.stderr.lower())
            self.assertEqual(codex_cfg.read_text(), original)

            # Declining confirmation ('n') leaves all files untouched.
            with mock.patch.object(sys, 'argv', [str(SCRIPT), '--release', str(release), '--home', str(home), '--interactive']), \
                 mock.patch.object(sys.stdin, 'isatty', return_value=True), \
                 mock.patch('builtins.input', return_value='n'):
                with self.assertRaises(SystemExit) as cm:
                    i.main()
                self.assertEqual(cm.exception.code, 1)
            self.assertEqual(codex_cfg.read_text(), original)
            self.assertFalse((home / '.local/bin/recalldock').exists())

            # Accepting confirmation ('y') runs locked digest-CAS install + automatic backup + rollback works.
            with mock.patch.object(sys, 'argv', [str(SCRIPT), '--release', str(release), '--home', str(home), '--interactive']), \
                 mock.patch.object(sys.stdin, 'isatty', return_value=True), \
                 mock.patch('builtins.input', return_value='y'):
                i.main()
            self.assertTrue((home / '.local/bin/recalldock').is_file())
            self.assertIn('recalldock_gateway', codex_cfg.read_text())
            backups = list((home / '.local/state/recalldock/backups').iterdir())
            self.assertEqual(len(backups), 1)
            rollback = subprocess.run(
                [sys.executable, str(SCRIPT), '--rollback', '--home', str(home), '--backup', str(backups[0])],
                capture_output=True, text=True, check=True,
            )
            self.assertEqual(codex_cfg.read_text(), original)
            self.assertFalse((home / '.local/bin/recalldock').exists())

    def test_release_and_home_default_when_inside_extracted_release(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-rel-default-') as tmp:
            base = Path(tmp)
            release = self.release(base)
            home = base / 'home'
            home.mkdir()
            script_in_rel = release / 'tools/install-local.py'
            res = subprocess.run(
                [sys.executable, str(script_in_rel)],
                env={'HOME': str(home), 'PATH': '/usr/bin:/bin'},
                capture_output=True, text=True, check=True,
            )
            plan = json.loads(res.stdout)
            self.assertEqual(plan['release_version'], '0.3.0-test')
            self.assertEqual(plan['files'][0]['path'], str(home / '.local/bin/recalldock'))

    def test_bug04_hosts_use_stable_wrapper_launcher_across_upgrades(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-bug04-wrapper-') as tmp:
            base = Path(tmp)
            rel_v1 = self.release(base / 'v1')
            rel_v2 = self.release(base / 'v2')
            for rel, ver in ((rel_v1, '0.4.0-test'), (rel_v2, '0.4.1-test')):
                binary = rel / 'runtime/recalldock'
                binary.write_text(f'#!/bin/sh\nprintf "%s\\n" "{ver}"\n')
                binary.chmod(0o755)
                files = {str(p.relative_to(rel)): hashlib.sha256(p.read_bytes()).hexdigest() for p in rel.rglob('*') if p.is_file() and p.name != 'release.json'}
                (rel / 'release.json').write_text(json.dumps(dict(format=1, version=ver, files=files)))

            home = base / 'home'
            home.mkdir()
            launcher = home / '.local/bin/recalldock'
            launcher_cmd = str(launcher)

            # Seed legacy version-pinned configs across Codex, Claude Code, and DSH.
            codex_cfg = home / '.codex/config.toml'
            codex_cfg.parent.mkdir(parents=True)
            codex_cfg.write_text('[mcp_servers.recalldock_gateway]\ncommand = "/legacy/releases/0.3.30/runtime/recalldock"\nargs = ["gateway", "serve", "--host", "codex"]\n')
            claude_cfg = home / '.recalldock/claude-gateway.json'
            claude_cfg.parent.mkdir(parents=True)
            claude_cfg.write_text(json.dumps({'mcpServers': {'recalldock_gateway': {'command': '/legacy/releases/0.3.30/runtime/recalldock', 'args': ['gateway', 'serve', '--host', 'claude-code']}}}))
            dsh_cfg = home / '.dsh/cordis.patch.yml'
            dsh_cfg.parent.mkdir(parents=True)
            dsh_cfg.write_text('# BEGIN RECALLDOCK GATEWAY\n- insert:\n  - id: mcp-recalldock-gateway\n    name: "@deepseek-ai/dsh-mcp-client"\n    config:\n      serverName: recalldock_gateway\n      transport: stdio\n      command: "/legacy/releases/0.3.30/runtime/recalldock"\n      args: [gateway, serve, --host, dsh]\n      failOnStartupError: true\n# END RECALLDOCK GATEWAY\n')

            def apply_install(rel, hosts, backup_name):
                cmd = [sys.executable, '-I', str(SCRIPT), '--release', str(rel), '--home', str(home)]
                for h in hosts:
                    cmd += ['--host', h]
                preview = subprocess.run(cmd, capture_output=True, text=True, check=True)
                plan = json.loads(preview.stdout)
                subprocess.run(cmd + ['--apply', '--expected-sha256', plan['plan_sha256'], '--backup', str(base / backup_name)], capture_output=True, text=True, check=True)
                return plan

            # Install v1 with all three hosts: all host configs must migrate to stable launcher wrapper path.
            apply_install(rel_v1, ['codex', 'claude-code', 'dsh'], 'backup-v1')
            codex_cmd = tomllib.loads(codex_cfg.read_text())['mcp_servers']['recalldock_gateway']['command']
            claude_cmd = json.loads(claude_cfg.read_text())['mcpServers']['recalldock_gateway']['command']
            dsh_text = dsh_cfg.read_text()
            self.assertEqual(codex_cmd, launcher_cmd)
            self.assertEqual(claude_cmd, launcher_cmd)
            self.assertIn(f'command: {json.dumps(launcher_cmd)}', dsh_text)
            self.assertNotIn(str(rel_v1 / 'runtime/recalldock'), codex_cfg.read_text())
            self.assertNotIn(str(rel_v1 / 'runtime/recalldock'), claude_cfg.read_text())
            self.assertNotIn(str(rel_v1 / 'runtime/recalldock'), dsh_text)
            self.assertEqual(subprocess.run([codex_cmd], capture_output=True, text=True, check=True).stdout.strip(), '0.4.0-test')

            # Upgrading to v2 should only need to update the launcher wrapper, switching all hosts atomically.
            plan_v2 = i.prepare(rel_v2, home, ['codex', 'claude-code', 'dsh'])
            self.assertEqual([e['path'] for e in plan_v2['files']], [launcher_cmd])
            apply_install(rel_v2, [], 'backup-v2')
            self.assertEqual(subprocess.run([codex_cmd], capture_output=True, text=True, check=True).stdout.strip(), '0.4.1-test')
            self.assertEqual(subprocess.run([claude_cmd], capture_output=True, text=True, check=True).stdout.strip(), '0.4.1-test')

            # Rollback of v2 switches all hosts back to v1 atomically.
            subprocess.run([sys.executable, '-I', str(SCRIPT), '--rollback', '--home', str(home), '--backup', str(base / 'backup-v2')], capture_output=True, text=True, check=True)
            self.assertEqual(subprocess.run([codex_cmd], capture_output=True, text=True, check=True).stdout.strip(), '0.4.0-test')

    def test_b4_05_cross_home_apply_anchors_receipt_in_target_home(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-b405-') as tmp:
            base = Path(tmp)
            release = self.release(base)
            home1 = base / 'home1'; home1.mkdir()
            home2 = base / 'home2'; home2.mkdir()
            env1 = {**os.environ, 'HOME': str(home1)}
            env2 = {**os.environ, 'HOME': str(home2)}

            cmd = [sys.executable, '-I', '-B', str(SCRIPT), '--release', str(release), '--home', str(home2)]
            plan = json.loads(subprocess.run(cmd, env=env1, capture_output=True, text=True, check=True).stdout)
            backup = home2 / '.local/state/recalldock/backups/bk-home2'
            subprocess.run(cmd + ['--apply', '--expected-sha256', plan['plan_sha256'], '--backup', str(backup)], env=env1, capture_output=True, text=True, check=True)

            # Receipt must be anchored in target --home (home2), never caller's HOME (home1).
            self.assertFalse((home1 / '.local').exists(), 'apply leaked receipt into caller HOME instead of --home')
            receipts_dir = home2 / '.local/state/recalldock/rollback-receipts'
            self.assertTrue(receipts_dir.is_dir(), 'receipt directory missing under target --home')
            receipts = list(receipts_dir.iterdir())
            self.assertEqual(len(receipts), 1)
            self.assertEqual(receipts[0].stat().st_mode & 0o777, 0o600)

            # Caller HOME without --home must not find home2's receipt.
            wrong_home = subprocess.run([sys.executable, '-I', '-B', str(SCRIPT), '--rollback', '--backup', str(backup)], env=env1, capture_output=True, text=True)
            self.assertNotEqual(wrong_home.returncode, 0)

            # Target user with HOME=home2 can roll back without needing --home.
            rb_target = subprocess.run([sys.executable, '-I', '-B', str(SCRIPT), '--rollback', '--backup', str(backup)], env=env2, capture_output=True, text=True)
            self.assertEqual(rb_target.returncode, 0, rb_target.stderr)
            self.assertFalse((home2 / '.local/bin/recalldock').exists())

            # Re-apply from home1 and roll back from home1 using explicit --home home2.
            plan2 = json.loads(subprocess.run(cmd, env=env1, capture_output=True, text=True, check=True).stdout)
            backup2 = home2 / '.local/state/recalldock/backups/bk-home2-op'
            subprocess.run(cmd + ['--apply', '--expected-sha256', plan2['plan_sha256'], '--backup', str(backup2)], env=env1, capture_output=True, text=True, check=True)
            rb_op = subprocess.run([sys.executable, '-I', '-B', str(SCRIPT), '--rollback', '--home', str(home2), '--backup', str(backup2)], env=env1, capture_output=True, text=True)
            self.assertEqual(rb_op.returncode, 0, rb_op.stderr)
            self.assertFalse((home2 / '.local/bin/recalldock').exists())

    def test_b4_06_rollback_refused_single_prefix_and_manual_guidance(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-b406-') as tmp:
            base = Path(tmp)
            home = base / 'home'; home.mkdir()
            launcher = home / '.local/bin/recalldock'
            launcher.parent.mkdir(parents=True)
            launcher.write_text('#!/bin/sh\necho new\n')
            backup = base / 'legacy-backup'
            backup.mkdir(mode=0o700); backup.chmod(0o700)
            (backup / '0.original').write_text('#!/bin/sh\necho old\n')
            record = dict(version=1, files=[dict(path=str(launcher), before=dict(kind='file', sha256=i.m.digest(b'#!/bin/sh\necho old\n'), mode=0o755), after_sha256=i.m.digest(b'#!/bin/sh\necho new\n'), backup='0.original')])
            (backup / 'rollback.json').write_text(json.dumps(record))

            res = subprocess.run(
                [sys.executable, '-I', '-B', str(SCRIPT), '--rollback', '--backup', str(backup)],
                env={**os.environ, 'HOME': str(home)}, capture_output=True, text=True,
            )
            self.assertNotEqual(res.returncode, 0)
            self.assertNotIn('install refused:', res.stderr)
            self.assertTrue(res.stderr.strip().startswith('rollback refused:'), res.stderr)
            self.assertIn('legacy backups require manual review', res.stderr)
            self.assertIn(str(backup / 'rollback.json'), res.stderr)
            self.assertIn('*.original', res.stderr)

    def test_p3_cross_home_rollback_hint_uses_target_launcher(self):
        with tempfile.TemporaryDirectory(prefix='recalldock-p3-hint-') as tmp:
            base = Path(tmp)
            home1 = base / 'home1'; home1.mkdir()
            home2 = base / 'home 2'; home2.mkdir()
            backup = home2 / '.local/state/recalldock/backups/bk-1'
            cross = i.format_rollback_command(home2, backup, current_home=home1)
            self.assertNotIn('~/.local/bin/recalldock', cross)
            self.assertIn(str(home2.resolve() / '.local/bin/recalldock'), cross)
            self.assertIn('--home', cross)
            self.assertIn('--backup', cross)
            same = i.format_rollback_command(home1, backup, current_home=home1)
            self.assertTrue(same.startswith('~/.local/bin/recalldock setup --rollback --backup '))
            self.assertNotIn('--home', same)


if __name__ == '__main__':
    unittest.main()
