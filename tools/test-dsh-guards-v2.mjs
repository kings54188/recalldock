#!/usr/bin/env node
// Exercise the installed DSH V4 codec, Session, and AgentInbox against a
// minimized, sanitized reproduction of the damaged archive's message shape.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createRequire, stripTypeScriptTypes } from 'node:module';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { spawnSync } from 'node:child_process';
import * as plugin from '../integrations/host-plugins/plugins/dsh/rabm-cordis-plugin.mjs';

const [packages, recalldock] = process.argv.slice(2);
assert.ok(packages && recalldock, 'pass installed @deepseek-ai directory and isolated RecallDock binary');
const load = (name) => import(pathToFileURL(join(packages, name, 'lib/index.js')).href);
const { Context } = await load('cordis');
const { Session } = await load('dsh-session');
const { sessionFormatCatalog: catalog } = await load('dsh-session-format-catalog');
const { createUserMessage } = await load('dsh-llm');
const { version } = JSON.parse(await readFile(join(packages, 'dsh', 'package.json'), 'utf8'));
const inboxPath = join(packages, 'dsh-agent-loop', 'src/inbox.ts');
// The installed AgentInbox is internal. Load its shipped source without
// writing into the package or substituting a local implementation.
const resolve = createRequire(inboxPath);
const zod = pathToFileURL(resolve.resolve('zod')).href;
const inboxSource = (await readFile(inboxPath, 'utf8')).replace("from 'zod'", `from '${zod}'`);
const compiled = stripTypeScriptTypes(inboxSource, { mode: 'transform' });
const { ReactLoopInbox, inboxProjectionDefinition } =
  await import(`data:text/javascript;base64,${Buffer.from(compiled).toString('base64')}`);

assert.equal(catalog.currentVersion, 4);
const fixture = await readFile(new URL('../internal/gateway/testdata/guards_publication.json', import.meta.url), 'utf8');
const message = (text) => createUserMessage({ source: { kind: 'user' }, content: [{ type: 'text', text }] });
const seed = Session.create('recalldock-v4-fixture', undefined, {
  id: 'recalldock-v4-fixture', version: 4, createdAt: 1, isSeeded: false, delegationDepth: 0,
});
const nativeUser = message(fixture);
const stored = seed.append('user/message', nativeUser, { surfaceOp: 'append' });
const prefix = JSON.stringify(seed.deriveMessages());

const physicalHeader = catalog.encodeCurrentHeader(seed.header, 0);
const restore = (rows) => {
  const reader = catalog.createRestore(physicalHeader, { recovery: 'strict', validation: 'current' });
  for (const row of rows) reader.decodeRow(row);
  const artifact = reader.finish();
  return Session.fromRestore(artifact.header.id, artifact.events, artifact.header, artifact.inheritedEventCount, 'owned');
};
const encoded = catalog.encodeCurrentEvent(stored);
assert.equal(JSON.stringify(restore([encoded]).deriveMessages()), prefix);

const old = { role: 'user', source: 'system', content: [{ type: 'text', text: '[RecallDock Privacy Notice] minimized fixture' }] };
assert.throws(() => restore([{ ...encoded, data: old }]), /identified message|producer-owned source|invalid source/);
assert.throws(() => restore([{ ...encoded, data: { ...old, id: nativeUser.id } }]), /producer-owned source|invalid source/);

const inboxEvents = [];
let state = inboxProjectionDefinition.init();
const inbox = new ReactLoopInbox(() => state, { append(type, data) {
  const event = { type, data, seq: inboxEvents.length };
  state = inboxProjectionDefinition.apply(state, event);
  inboxEvents.push(event);
  return event;
} }, { emit() {} });
inbox.append('next-turn', nativeUser);
assert.throws(() => inbox.append('next-step', nativeUser), /already pending/);
const firstOld = { type: 'agent/inbox/spliced', seq: 0, data: { target: 'next-step', start: 0, inserted: [old] } };
const oldState = inboxProjectionDefinition.apply(inboxProjectionDefinition.init(), firstOld);
assert.throws(() => inboxProjectionDefinition.apply(oldState, {
  ...firstOld, seq: 1, data: { ...firstOld.data, start: 1 },
}), (error) => /already pending/.test(error.cause?.message));

const ctx = new Context();
const guard = ctx.plugin(plugin);
assert.ok(guard);
const lines = [];
const downstreamContext = message('Other native integration context');
for (let i = 0; i < 96; i++) {
  const name = ['read', 'edit', 'read_spreadsheet'][i % 3];
  const exec = { name, callId: String(i), arguments: { text: fixture } };
  const native = { content: [{ type: 'text', text: fixture }], isError: false };
  const allow = { kind: 'allow' };
  const accept = { kind: 'accept', additionalContexts: [downstreamContext] };
  assert.equal(await ctx.waterfall('tools/pre-execute', exec, () => Promise.resolve(allow)), allow);
  assert.equal(await ctx.waterfall('tools/post-execute', exec, native, () => Promise.resolve(accept)), accept);
  for (const event of ['PreToolUse', 'PostToolUse']) {
    lines.push({ req_id: `${i}-${event}`, event, tool_name: name, tool_input: { text: fixture } });
  }
}
const bridge = spawnSync(recalldock, ['host-event', 'dsh', '--stdio-loop'], {
  input: lines.map((line) => JSON.stringify(line)).join('\n') + '\n',
  encoding: 'utf8',
  env: { ...process.env, RECALLDOCK_GUARDS_PRIVACY: 'redact', RECALLDOCK_GUARDS_RABM: 'adaptive' },
});
assert.equal(bridge.status, 0, bridge.stderr);
assert.equal(bridge.stderr, '');
const decisions = bridge.stdout.trim().split('\n').map((line) => JSON.parse(line));
assert.deepEqual(decisions, lines.map(({ req_id }) => ({ req_id, allow: true })));
assert.equal(JSON.stringify(seed.deriveMessages()), prefix);
assert.equal(seed.surface.replaceGeneration, 0);
assert.equal(seed.surface.contentGeneration, 0);
assert.equal(inbox.nextStep.length, 0);
console.log(JSON.stringify({ version, sessionFormat: 4, malformedSourceRejected: true, duplicateIDsRejected: true,
  prefixUnchanged: true, nativeToolCalls: lines.length / 2, bridgeResponses: decisions.length, nativeCordisModuleLoaded: true }));
