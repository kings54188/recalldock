#!/usr/bin/env python3
"""Run DSH headless with a deterministic loopback Messages endpoint and fixture Gateway."""
import argparse
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import re
import socket
import subprocess
import sys
import tempfile
from threading import Thread
import time

ROOT = Path(__file__).resolve().parents[1]
PUBLICATION = ROOT / "internal/gateway/testdata/guards_publication.json"
PLUGIN = ROOT / "integrations/host-plugins/plugins/dsh/rabm-cordis-plugin.mjs"
MODEL = "deepseek-v4-pro"
MODEL_FIELDS = ("system", "tools", "messages")


def encoded(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode()


def model_wire_fields(raw):
    """Extract exact JSON value bytes for the provider's model input fields."""
    decoder = json.JSONDecoder()
    source = raw.decode()
    whitespace = re.compile(r"\s*")
    offset = whitespace.match(source).end()
    assert source[offset] == "{"
    fields = {}
    while source[offset] != "}":
        start = whitespace.match(source, offset + 1).end()
        key, end = decoder.raw_decode(source, start)
        assert source[whitespace.match(source, end).end()] == ":"
        start = whitespace.match(source, whitespace.match(source, end).end() + 1).end()
        _, end = decoder.raw_decode(source, start)
        if key in MODEL_FIELDS:
            fields[key] = source[start:end].encode()
        offset = whitespace.match(source, end).end()
        assert source[offset] in ",}"
    assert set(fields) == set(MODEL_FIELDS)
    return fields


def office_fixture(path):
    tool = {
        "name": "lookup", "description": "Read a synthetic publication table",
        "inputSchema": {"type": "object", "properties": {"table": {"type": "string"}},
                        "required": ["table"], "additionalProperties": False},
    }
    publication = json.loads(PUBLICATION.read_bytes())
    for line in sys.stdin:
        message = json.loads(line)
        if "id" not in message:
            continue
        match message["method"]:
            case "initialize":
                result = {"protocolVersion": message["params"]["protocolVersion"],
                          "serverInfo": {"name": "publication-fixture", "version": "1"},
                          "capabilities": {"tools": {}}}
            case "tools/list":
                result = {"tools": [tool]}
            case "tools/call":
                assert message["params"]["name"] == "lookup"
                table = message["params"]["arguments"]["table"]
                stamp = time.monotonic_ns()
                time.sleep(0.30)
                with path.open("ab") as trace:
                    trace.write(encoded({"table": table, "start": stamp, "end": time.monotonic_ns()}) + b"\n")
                data = {"table": table, "publication": publication}
                result = {"content": [{"type": "text", "text": encoded(data).decode()}],
                          "structuredContent": data, "isError": False}
            case method:
                raise RuntimeError(f"unexpected fixture MCP method {method}")
        print(json.dumps({"jsonrpc": "2.0", "id": message["id"], "result": result}), flush=True)


def usage(index):
    return {"input_tokens": 1024 if index == 0 else 24 + index,
            "cache_read_input_tokens": 0 if index == 0 else 4096 + 1024 * index,
            "cache_creation_input_tokens": 0, "output_tokens": 24}


class Messages(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def do_POST(self):
        server = self.server
        try:
            assert self.path == "/v1/messages"
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            request = json.loads(raw)
            index = len(server.requests)
            server.requests.append((request, model_wire_fields(raw)))
            assert request["model"] == MODEL and 0 <= index < 4
            available = {tool["name"]: tool for tool in request["tools"]}
            # The actual host tool catalog determines its MCP name prefix.
            gateway = next(name for name in available if name.endswith("__tools_call"))
            if index in (0, 2):
                stage = "fresh" if index == 0 else "resumed"
                document = "manuscript.md" if index == 0 else "appendix.md"
                calls = [("read", {"file_path": document}), ("read", {"file_path": "tables.json"})]
                calls.extend((gateway, {"server": "office", "tool": "lookup", "root": str(server.workspace),
                              "arguments": {"table": f"{stage}-{table}"}}) for table in ("A", "B"))
                blocks = [{"type": "tool_use", "id": f"call_{index}_{i}", "name": name, "input": args}
                          for i, (name, args) in enumerate(calls)]
                stop = "tool_use"
            else:
                stage = "fresh" if index == 1 else "resumed"
                assert_tool_results(request, index - 1, stage, server.publication)
                blocks = [{"type": "text", "text": "CANARY_OK"}]
                stop = "end_turn"

            events = [{"type": "message_start", "message": {"usage": usage(index)}}]
            for i, block in enumerate(blocks):
                events.extend([{"type": "content_block_start", "index": i, "content_block": block},
                               {"type": "content_block_stop", "index": i}])
            events.extend([{"type": "message_delta", "delta": {"stop_reason": stop}},
                           {"type": "message_stop"}])
            body = b"".join(b"data: " + encoded(event) + b"\n\n" for event in events)
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except Exception as exc:
            server.error = exc
            self.send_error(400, "fixture assertion failed")


def assert_tool_results(request, index, stage, publication):
    results = {block["tool_use_id"]: block for item in request["messages"]
               for block in item["content"] if block["type"] == "tool_result"}
    native = results[f"call_{index}_0"]
    assert not native.get("is_error"), native
    assert ("manuscript fixture" if stage == "fresh" else "appendix fixture") in encoded(native).decode(), native
    table_read = results[f"call_{index}_1"]
    assert not table_read.get("is_error") and "publication table fixture" in encoded(table_read).decode(), table_read
    for i, table in enumerate(("A", "B"), 2):
        block = results[f"call_{index}_{i}"]
        assert not block.get("is_error"), block
        assert len(block["content"]) == 1, block
        expected = {"table": f"{stage}-{table}", "publication": publication}
        text = block["content"][0]
        assert text["type"] == "text" and text["text"].encode() == encoded(expected), block


def overlay(address, binary, sessions, mount_guard):
    rows = [{"id": component, "disabled": True} for component in (
        "session-title-llm", "otel", "session-telemetry-otel")]
    rows += [
        {"id": "session-persistence-jsonl", "config": {"root": str(sessions), "compression": "none"}},
        {"id": "agent-default-model", "config": {"provider": "deepseek-official", "model": MODEL}},
        {"id": "agent-loop", "config": {"maxParallelToolCalls": 3}},
        {"id": "llm-deepseek", "config": {"baseURL": address, "thinking": "disabled",
                                         "streamIdleTimeoutMs": 5000, "models": [{"id": MODEL}]}},
        {"insert": [{"id": "mcp-recalldock-gateway", "name": "@deepseek-ai/dsh-mcp-client",
                     "config": {"serverName": "recalldock_gateway", "transport": "stdio", "command": str(binary),
                                "args": ["gateway", "serve", "--host", "dsh"], "failOnStartupError": True}}]},
    ]
    if mount_guard:
        rows.append({"insert": [{"id": "recalldock-rabm-cordis", "name": str(PLUGIN),
                                 "config": {"command": str(binary)}}]})
    # DSH parses YAML patches. JSON is a YAML subset, which keeps absolute paths quoted.
    return json.dumps(rows, indent=2)


def command(argv, workspace, env, trace):
    proc = subprocess.run(argv, cwd=workspace, env=env, stdin=subprocess.DEVNULL,
                          capture_output=True, timeout=25, check=False)
    trace.with_suffix(".stdout").write_bytes(proc.stdout)
    trace.with_suffix(".stderr").write_bytes(proc.stderr)
    if proc.returncode:
        raise RuntimeError(f"{argv[0]} exited {proc.returncode}, see {trace.with_suffix('.stderr')}")
    return proc.stdout


def strict_session(node, entry, log, copy, env, workspace):
    js = r"""
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {pathToFileURL} from 'node:url';
import {dirname, join} from 'node:path';
const [entry, log, copy] = process.argv.slice(1);
const packages = join(dirname(entry), '..', '..');
const load = name => import(pathToFileURL(join(packages, name, 'lib/index.js')).href);
const {sessionFormatCatalog} = await load('dsh-session-format-catalog');
const {Session} = await load('dsh-session');
const restore = path => {
  const [header,...rows] = readFileSync(path, 'utf8').trimEnd().split('\n').map(JSON.parse);
  assert.equal(header.version, 4);
  const reader = sessionFormatCatalog.createRestore(header, {recovery:'strict',validation:'current'});
  for (const row of rows) reader.decodeRow(row);
  const a = reader.finish();
  return {session: Session.fromRestore(a.header.id, a.events, a.header, a.inheritedEventCount, 'owned'), events: a.events};
};
const before = restore(copy);
const after = restore(log);
assert.equal(after.session.id, before.session.id);
const prefix = before.session.deriveMessages();
const messages = after.session.deriveMessages();
assert.deepEqual(messages.slice(0, prefix.length), prefix);
assert.equal(new Set(messages.map(m => m.id)).size, messages.length);
assert.ok(messages.every(m => m.id && typeof m.source?.kind === 'string'));
const properties = (type, field) => after.events.filter(e => e.type === type).map(e => e.data[field]);
const sequence = (type, id) => after.events.find(e => e.type === type &&
  (e.data.callId ?? e.data.message?.toolCallId) === id).seq;
for (const step of [0, 2]) {
  const ids = [`call_${step}_0`, `call_${step}_1`];
  assert.ok(Math.max(...ids.map(id => sequence('tool/call', id))) <
            Math.min(...ids.map(id => sequence('tool/result', id))));
}
console.log(JSON.stringify({format:4, sameSession:true, messagePrefix:prefix.length,
  totalMessages:messages.length, parallelReadBatches:2, turns:properties('turn/start','turn'),
  usage:properties('assistant/message','usage'), nativeToolCalls:properties('tool/call','name'),
  guardMarkers:messages.filter(m => JSON.stringify(m).includes('[RecallDock')).length}));
"""
    child = subprocess.run([str(node), "--input-type=module", "-e", js, str(entry), str(log), str(copy)],
                           env=env, cwd=workspace, capture_output=True, timeout=20, text=True, check=True)
    return json.loads(child.stdout)


def run_arm(args, server, workspace, workspace_data, arm, mount_guard):
    folder = workspace_data / arm
    folder.mkdir()
    for name in ("home", "profile", "data", "tmp"):
        (folder / name).mkdir()
    data = folder / "data"
    env = {"PATH": "/usr/bin:/bin", "HOME": str(folder / "home"), "DSH_HOME": str(folder / "profile"),
           "TMPDIR": str(folder / "tmp"), "RECALLDOCK_DATA_DIR": str(data),
           "RECALLDOCK_GUARDS": "on" if mount_guard else "off", "DEEPSEEK_API_KEY": "loopback-fixture",
           "LANG": "C.UTF-8", "NO_COLOR": "1", "TZ": "Asia/Shanghai"}
    trace = folder / "backend.jsonl"
    backends = folder / "mcp.json"
    backends.write_text(json.dumps({"mcpServers": {"office": {
        "command": sys.executable, "args": ["-I", "-B", str(Path(__file__).resolve()), "--fixture-backend", str(trace)],
        "type": "stdio", "cwd": str(workspace),
    }}}))
    gateway = [str(args.binary), "gateway"]
    command([*gateway, "add", "--server", "office", "--source-file", str(backends),
             "--keys", "mcpServers,office", "--enable"], workspace, env, folder / "add")
    command([*gateway, "discover", "--server", "office"], workspace, env, folder / "discover")
    config = folder / "overlay.yml"
    config.write_text(overlay(f"http://127.0.0.1:{server.server_port}", args.binary, folder / "profile" / "sessions", mount_guard))
    dsh = [str(args.node), str(args.entry), "--profile", "headless", "--patch", str(config)]
    dump = command([*dsh, "--dump-config"], workspace, env, folder / "profile-dump")
    assert (b"id: recalldock-rabm-cordis" in dump) == mount_guard
    server.requests, server.error = [], None
    invoke = [*dsh, "--permission-mode", "workspace-write", "--approval-policy", "never", "--json"]
    for stage, prompt in (("fresh", "Read the manuscript and compare the two tables."),
                          ("resumed", "Continue the same task with the appendix and the next two tables.")):
        resume = [] if stage == "fresh" else ["--session-id", session]
        try:
            stdout = command([*invoke, *resume, prompt], workspace, env, folder / stage)
        finally:
            if server.error is not None:
                raise server.error
        assert b"entries did not activate" not in (folder / f"{stage}.stderr").read_bytes()
        events = [json.loads(line) for line in stdout.splitlines()]
        session = next(event["sessionId"] for event in events if event["type"] == "session")
        assert b"CANARY_OK" in stdout, events[-3:]
        log, = (folder / "profile").glob(f"sessions/**/{session}/session.v4.jsonl")
        if stage == "fresh":
            before = folder / "before-resume.jsonl"
            before.write_bytes(log.read_bytes())
    checks = strict_session(args.node, args.entry, log, before, env, workspace)
    assert checks["guardMarkers"] == 0 and len(checks["nativeToolCalls"]) == 8, checks
    assert [row["cacheReadTokens"] for row in checks["usage"]] == [usage(i)["cache_read_input_tokens"] for i in range(4)], checks
    assert [row["inputTokens"] for row in checks["usage"]] == [usage(i)["input_tokens"] for i in range(4)], checks
    batches = [json.loads(line) for line in trace.read_bytes().splitlines()]
    checks["gatewaySerializedBatches"] = 0
    for stage in ("fresh", "resumed"):
        pair = [item for item in batches if item["table"].startswith(stage)]
        assert len(pair) == 2, batches
        assert pair[0]["end"] <= pair[1]["start"], batches
        checks["gatewaySerializedBatches"] += 1
    checks["guardRuntimeDirectoryCreated"] = (data / "runtime").exists()
    assert not checks["guardRuntimeDirectoryCreated"]
    return server.requests, checks


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("node", "entry", "binary", "scratch", "report"):
        parser.add_argument(f"--{arg}", type=Path)
    parser.add_argument("--fixture-backend", type=Path)
    args = parser.parse_args()
    if args.fixture_backend:
        return office_fixture(args.fixture_backend)
    assert all(getattr(args, arg) is not None and getattr(args, arg).is_absolute()
               for arg in ("node", "entry", "binary", "scratch", "report"))
    assert {name for _, name in socket.if_nameindex()} == {"lo"}, "run in a loopback-only network namespace"
    base = Path(tempfile.mkdtemp(dir=args.scratch, prefix="native-"))
    workspace = base / "workspace"
    workspace.mkdir()
    (workspace / "manuscript.md").write_text("manuscript fixture, DOI 10.1109/13910001000\n")
    (workspace / "appendix.md").write_text("appendix fixture, timestamp 17500000000\n")
    (workspace / "tables.json").write_text('{"label":"publication table fixture","study_id":13910001000}\n')
    server = HTTPServer(("127.0.0.1", 0), Messages)
    server.workspace = workspace
    server.publication = json.loads(PUBLICATION.read_bytes())
    thread = Thread(target=server.serve_forever)
    thread.start()
    try:
        control, control_checks = run_arm(args, server, workspace, base, "control", False)
        candidate, candidate_checks = run_arm(args, server, workspace, base, "candidate", True)
    finally:
        server.shutdown()
        server.server_close()
        thread.join()
    assert len(control) == len(candidate) == 4
    compare = []
    for i, ((old, old_wire), (new, new_wire)) in enumerate(zip(control, candidate, strict=True)):
        equal = {key: old_wire[key] == new_wire[key] for key in MODEL_FIELDS}
        compare.append({"request": i + 1, "modelFieldsEqual": equal,
                        "modelFieldSha256": {key: sha256(new_wire[key]).hexdigest() for key in MODEL_FIELDS},
                        "otherDifferingFields": sorted(key for key in old.keys() | new.keys()
                                                       if key not in equal and old.get(key) != new.get(key))})
    version = json.loads((args.entry.parent.parent / "package.json").read_bytes())["version"]
    out = {"endpoint": "loopback Messages SSE fixture", "dshVersion": version, "model": MODEL, "billed": False,
           "control": control_checks, "candidate": candidate_checks, "pairedRequests": compare}
    args.report.write_text(json.dumps(out, indent=2, ensure_ascii=False) + "\n")
    assert all(all(pair["modelFieldsEqual"].values()) for pair in compare), compare
    print(f"DSH native canary passed, report {args.report}")


if __name__ == "__main__":
    main()
