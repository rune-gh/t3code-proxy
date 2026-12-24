// Tests for t3-model-sync.mjs's OpenCode, Mistral Vibe and Cursor sync. Each test runs the script in a
// throwaway HOME against a fake hub and a fake T3 server. Run: node --test scripts/
import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { after, before, test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';

const script = path.join(path.dirname(fileURLToPath(import.meta.url)), 't3-model-sync.mjs');
const isRoot = process.getuid?.() === 0;

// ---------- fake hub ----------

const hub = { catalog: {}, vibe: [], listed: true };
const hubServer = http.createServer((req, res) => {
  res.setHeader('Content-Type', 'application/json');
  if (req.url === '/opencode/test-key/api.json') {
    res.end(JSON.stringify({
      other: { api: 'https://other.example/v1', models: {} },
      ...(hub.listed && { 't3code-proxy-mistral-vibe': { api: hubUrl + '/provider/mistral-vibe/v1', models: hub.catalog } }),
    }));
  } else if (req.url === '/provider/mistral-vibe/v1/models' && req.headers.authorization === 'Bearer test-key') {
    res.end(JSON.stringify({ object: 'list', data: hub.vibe.map(id => ({ id, object: 'model' })) }));
  } else {
    res.statusCode = 404;
    res.end('{}');
  }
});
let hubUrl;

function catalogModel(id, reasoning = false) {
  return { id, name: id, reasoning, limit: { context: 1000, output: 100 },
    ...(reasoning ? { reasoning_options: [{ type: 'effort', values: ['none', 'high'] }] } : {}) };
}

// ---------- fake T3 ----------

// Lists what each instance's config offers when asked to reload, as T3 does: OpenCode models
// as "<provider>/<model>" unless disabled, Vibe models by alias.
const t3 = { home: '', mode: 'ok', lists: {} };
function listModels(instanceId) {
  if (instanceId === 'opencode') {
    const doc = JSON.parse(fs.readFileSync(path.join(t3.home, 'oc', 'opencode.json'), 'utf8'));
    return Object.entries(doc.providers).flatMap(([key, p]) =>
      Object.entries(p.models ?? {}).filter(([, m]) => !m.disabled).map(([id]) => `${key}/${id}`));
  }
  const text = fs.readFileSync(path.join(t3.home, 'vibe', 'config.toml'), 'utf8');
  return [...text.matchAll(/^alias = (?:"([^"]*)"|'([^']*)')$/gm)].map(m => m[1] ?? m[2]);
}
function providers() {
  return Object.entries(t3.lists).map(([instanceId, slugs]) => ({
    instanceId, enabled: true, status: 'ready', checkedAt: new Date().toISOString(), models: slugs.map(slug => ({ slug })),
  }));
}
function answer(tag, payload) {
  if (tag === 'server.refreshProviders') {
    if (t3.mode === 'fail') return null;
    t3.lists[payload.instanceId] = listModels(payload.instanceId);
  }
  const settings = readSettings(t3.home);
  if (tag === 'server.updateSettings') {
    if (t3.mode === 'fail') return null;
    for (const { provider, model, hidden } of payload.patch.setModelsHidden) {
      const prefs = (settings.providerModelPreferences ??= {})[provider] ??= { hiddenModels: [], modelOrder: [] };
      prefs.hiddenModels = [...prefs.hiddenModels.filter(m => m !== model), ...(hidden ? [model] : [])];
    }
    writeSettings(t3.home, settings);
  }
  return { providers: providers(), settings };
}
const settingsFile = home => path.join(home, '.t3', 'userdata', 'settings.json');
const readSettings = home => JSON.parse(fs.readFileSync(settingsFile(home), 'utf8'));
const writeSettings = (home, settings) => fs.writeFileSync(settingsFile(home), JSON.stringify(settings));

function sendFrame(socket, text) {
  const data = Buffer.from(text);
  const head = data.length < 126 ? Buffer.from([0x81, data.length])
    : data.length < 65536 ? Buffer.from([0x81, 126, data.length >> 8, data.length & 255]) : null;
  if (!head) throw new Error('frame too large for the fake');
  socket.write(Buffer.concat([head, data]));
}

const t3Server = http.createServer((req, res) => {
  res.setHeader('Content-Type', 'application/json');
  res.end(req.url === '/api/auth/websocket-ticket' ? '{"ticket":"t"}' : '{}');
});
t3Server.on('upgrade', (req, socket) => {
  const accept = createHash('sha1').update(req.headers['sec-websocket-key'] + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11').digest('base64');
  socket.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`);
  let buf = Buffer.alloc(0);
  socket.on('error', () => {});
  socket.on('data', chunk => {
    buf = Buffer.concat([buf, chunk]);
    for (;;) {
      if (buf.length < 2) return;
      let len = buf[1] & 0x7f;
      let at = 2;
      if (len === 126) { if (buf.length < 4) return; len = buf.readUInt16BE(2); at = 4; }
      if (buf.length < at + 4 + len) return;
      const mask = buf.subarray(at, at + 4);
      const data = Buffer.from(buf.subarray(at + 4, at + 4 + len)).map((b, i) => b ^ mask[i % 4]);
      const opcode = buf[0] & 0x0f;
      buf = buf.subarray(at + 4 + len);
      if (opcode === 8) { socket.end(); return; }
      if (opcode !== 1) continue;
      const msg = JSON.parse(data.toString());
      if (msg._tag !== 'Request') continue;
      const value = answer(msg.tag, msg.payload);
      sendFrame(socket, JSON.stringify({ _tag: 'Exit', requestId: msg.id,
        exit: value ? { _tag: 'Success', value } : { _tag: 'Failure' } }));
    }
  });
});

before(async () => {
  await new Promise(r => hubServer.listen(0, '127.0.0.1', r));
  await new Promise(r => t3Server.listen(0, '127.0.0.1', r));
  hubUrl = `http://127.0.0.1:${hubServer.address().port}`;
});
after(() => { hubServer.close(); t3Server.close(); });

// ---------- harness ----------

function setup({ opencode = {}, vibe = '' } = {}) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 't3-model-sync-test-'));
  t3.home = home;
  t3.mode = 'ok';
  t3.lists = {};
  hub.catalog = {};
  hub.vibe = [];
  hub.listed = true;
  fs.mkdirSync(path.join(home, '.t3', 'userdata'), { recursive: true });
  fs.writeFileSync(path.join(home, '.t3', 'userdata', 'settings.json'), JSON.stringify({ providerInstances: {
    opencode: { driver: 'opencode', enabled: true, environment: [{ name: 'OPENCODE_CONFIG_DIR', value: path.join(home, 'oc') }] },
    vibe: { driver: 'acpRegistry', enabled: true, environment: [{ name: 'VIBE_HOME', value: path.join(home, 'vibe') }] },
  } }));
  fs.writeFileSync(path.join(home, '.t3', 'userdata', 'server-runtime.json'),
    JSON.stringify({ origin: `http://127.0.0.1:${t3Server.address().port}` }));
  const cli = path.join(home, 't3');
  fs.writeFileSync(cli, '#!/bin/sh\n[ "$3" = issue ] && echo \'{"token":"x","sessionId":"s1"}\'\nexit 0\n', { mode: 0o755 });
  fs.writeFileSync(path.join(home, 'codex.toml'),
    'model_provider = "hub"\n[model_providers.hub]\nbase_url = "http://hub/v1"\nexperimental_bearer_token = "test-key"\n');
  fs.mkdirSync(path.join(home, 'oc'));
  fs.writeFileSync(path.join(home, 'oc', 'opencode.json'), JSON.stringify({ providers: {
    hub150: { package: '@ai-sdk/openai-compatible', settings: { baseURL: hubUrl + '/provider/mistral-vibe/v1', apiKey: 'k' }, models: opencode },
  } }, null, 2) + '\n');
  fs.mkdirSync(path.join(home, 'vibe'));
  fs.writeFileSync(path.join(home, 'vibe', 'config.toml'),
    `[[providers]]\nname = "mistral"\napi_base = "${hubUrl}/v1"\n${vibe}`);
  return home;
}

function run(home, extraArgs = []) {
  return new Promise(resolve => {
    const child = spawn(process.execPath, [script, '--codex-config', path.join(home, 'codex.toml'), '--hub', hubUrl,
      '--state-dir', path.join(home, 'state'), ...extraArgs],
    { env: { ...process.env, HOME: home, XDG_CONFIG_HOME: path.join(home, '.config'), T3_CLI: path.join(home, 't3') } });
    let out = '';
    child.stdout.on('data', d => { out += d; });
    child.stderr.on('data', d => { out += d; });
    child.on('close', code => resolve({ code, out }));
  });
}

const read = (home, ...p) => fs.readFileSync(path.join(home, ...p), 'utf8');
const ocModels = home => JSON.parse(read(home, 'oc', 'opencode.json')).providers.hub150.models;
const state = home => JSON.parse(read(home, 'state', 't3-model-sync.state.json'));

// ---------- tests ----------

test('OpenCode: first run is a baseline, later models are added and removed after 2 runs', async () => {
  const home = setup({ opencode: { 'vibe/a': { name: 'A' } } });
  hub.catalog = { 'vibe/a': catalogModel('vibe/a'), 'vibe/b': catalogModel('vibe/b') };
  let r = await run(home);
  assert.match(r.out, /opencode=baseline\(hub150:2\)/);
  assert.deepEqual(Object.keys(ocModels(home)), ['vibe/a'], 'the baseline does not backfill vibe/b');
  r = await run(home);
  assert.match(r.out, /opencode=unchanged/);
  assert.equal(r.code, 0);

  hub.catalog['vibe/c'] = catalogModel('vibe/c', true);
  r = await run(home);
  assert.match(r.out, /opencode=refreshed\(\+hub150\/vibe\/c\)/);
  assert.equal(r.code, 0);
  assert.deepEqual(ocModels(home)['vibe/c'].variants.map(v => v.id), ['off', 'high']);
  assert.equal(fs.readdirSync(path.join(home, 'oc')).filter(n => n.includes('.bak-t3-model-sync-')).length, 1);
  assert.equal(state(home).opencode.expect, undefined);

  delete hub.catalog['vibe/c'];
  r = await run(home);
  assert.match(r.out, /opencode=removal-pending/);
  assert.ok(ocModels(home)['vibe/c']);
  r = await run(home);
  assert.match(r.out, /opencode=refreshed\(-hub150\/vibe\/c\)/);
  assert.equal(ocModels(home)['vibe/c'], undefined);
  assert.equal(r.code, 0);
});

test('OpenCode: a reload T3 never confirms is given up after 3 runs', async () => {
  const home = setup();
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  await run(home);
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  t3.mode = 'fail';
  for (let i = 0; i < 3; i++) {
    const r = await run(home);
    assert.match(r.out, /opencode=refresh-failed/);
    assert.equal(r.code, 1);
  }
  let r = await run(home);
  assert.match(r.out, /opencode=refresh-abandoned/);
  r = await run(home);
  assert.match(r.out, /opencode=unchanged/);
  assert.equal(r.code, 0);
});

test('OpenCode: a failed removal keeps ownership and is retried', { skip: isRoot && 'needs a non-root user' }, async () => {
  const home = setup();
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  await run(home);
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  await run(home);
  delete hub.catalog['vibe/b'];
  await run(home);
  fs.chmodSync(path.join(home, 'oc'), 0o555);
  let r = await run(home);
  fs.chmodSync(path.join(home, 'oc'), 0o755);
  assert.match(r.out, /opencode=error\(config write failed/);
  assert.ok(state(home).opencode.owned['hub150/vibe/b'], 'still owned');
  assert.equal(state(home).opencode.expect, undefined, 'nothing expected from a write that failed');
  r = await run(home);
  assert.match(r.out, /opencode=refreshed\(-hub150\/vibe\/b\)/);
  assert.equal(ocModels(home)['vibe/b'], undefined);
});

test('OpenCode: a symlinked config stays a symlink', async () => {
  const home = setup();
  const real = path.join(home, 'real.json');
  fs.renameSync(path.join(home, 'oc', 'opencode.json'), real);
  fs.symlinkSync(real, path.join(home, 'oc', 'opencode.json'));
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  await run(home);
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  const r = await run(home);
  assert.match(r.out, /opencode=refreshed/);
  assert.ok(fs.lstatSync(path.join(home, 'oc', 'opencode.json')).isSymbolicLink());
  assert.ok(JSON.parse(fs.readFileSync(real, 'utf8')).providers.hub150.models['vibe/b']);
});

test('Vibe: a failed add is retried, not left expected forever', { skip: isRoot && 'needs a non-root user' }, async () => {
  const home = setup();
  hub.vibe = ['vibe/a'];
  let r = await run(home);
  assert.match(r.out, /vibe=baseline\(1\)/);
  hub.vibe.push('vibe/c');
  fs.chmodSync(path.join(home, 'vibe'), 0o555);
  r = await run(home);
  fs.chmodSync(path.join(home, 'vibe'), 0o755);
  assert.match(r.out, /vibe=error\(config write failed/);
  assert.deepEqual(state(home).vibe.known, ['vibe/a'], 'not marked known');
  r = await run(home);
  assert.match(r.out, /vibe=refreshed\(\+c\)/);
  assert.equal(r.code, 0);
  assert.match(read(home, 'vibe', 'config.toml'), /\[\[models\]\]\nname = "vibe\/c"\nprovider = "mistral"\nalias = "c"\n$/);
});

test('Vibe: an error in one target does not stop the others', async () => {
  const home = setup();
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  hub.vibe = ['vibe/a'];
  await run(home);
  fs.rmSync(path.join(home, 'vibe', 'config.toml'));
  fs.mkdirSync(path.join(home, 'vibe', 'config.toml'));
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  const r = await run(home);
  assert.match(r.out, /vibe=error\(/);
  assert.match(r.out, /opencode=refreshed\(\+hub150\/vibe\/b\)/);
  assert.equal(r.code, 1);
});

test('Vibe: a block with a sub-table after it is left in place', async () => {
  const home = setup();
  hub.vibe = ['vibe/a'];
  await run(home);
  hub.vibe.push('vibe/c');
  await run(home);
  fs.appendFileSync(path.join(home, 'vibe', 'config.toml'), '\n[models.extra]\nnote = "mine"\n');
  const before = read(home, 'vibe', 'config.toml');
  hub.vibe = ['vibe/a'];
  await run(home);
  const r = await run(home);
  assert.match(r.out, /vibe=unchanged/);
  assert.equal(read(home, 'vibe', 'config.toml'), before);
  assert.deepEqual(state(home).vibe.owned, {});
});

test('Vibe: names and aliases in any string form are not duplicated', async () => {
  const home = setup({ vibe: "\n[[models]]\nname = 'vibe/other'\nprovider = 'mistral'\nalias = 'c'\n\n[[models]]\nname = 'vibe/d'\nprovider = 'mistral'\nalias = 'dee'\n" });
  hub.vibe = ['vibe/a'];
  await run(home);
  hub.vibe.push('vibe/c', 'vibe/d');
  const r = await run(home);
  assert.match(r.out, /vibe=refreshed\(\+vibe\/c\)/);
  const text = read(home, 'vibe', 'config.toml');
  assert.match(text, /name = "vibe\/c"\nprovider = "mistral"\nalias = "vibe\/c"/);
  assert.doesNotMatch(text, /name = "vibe\/d"/);
});

test('Vibe: a block written by a run that died before saving state is taken back', async () => {
  const home = setup();
  hub.vibe = ['vibe/a'];
  await run(home);
  fs.appendFileSync(path.join(home, 'vibe', 'config.toml'),
    '\n# t3-model-sync: added this model; edit or remove the comment to keep it\n[[models]]\nname = "vibe/c"\nprovider = "mistral"\nalias = "c"\n');
  hub.vibe.push('vibe/c');
  const r = await run(home);
  assert.match(r.out, /vibe=refreshed\(\+c\)/);
  assert.equal(read(home, 'vibe', 'config.toml').match(/name = "vibe\/c"/g).length, 1);
  assert.ok(state(home).vibe.owned['vibe/c']);
});

test('OpenCode: an added entry the user deletes is not added again', async () => {
  const home = setup();
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  await run(home);
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  await run(home);
  const file = path.join(home, 'oc', 'opencode.json');
  const doc = JSON.parse(fs.readFileSync(file, 'utf8'));
  delete doc.providers.hub150.models['vibe/b'];
  fs.writeFileSync(file, JSON.stringify(doc, null, 2) + '\n');
  const r = await run(home);
  assert.match(r.out, /opencode=unchanged/);
  assert.equal(ocModels(home)['vibe/b'], undefined);
  assert.deepEqual(state(home).opencode.owned, {});
});

// Catalog entries for IDs that are all one model, named as the hub names them.
const sameModel = (name, ...ids) => Object.fromEntries(ids.map(id => [id, { ...catalogModel(id), name: `${name} (${id})` }]));
const shown = home => Object.entries(ocModels(home)).filter(([, m]) => !m.disabled).map(([id]) => id);
function editConfig(home, change) {
  const file = path.join(home, 'oc', 'opencode.json');
  const doc = JSON.parse(fs.readFileSync(file, 'utf8'));
  change(doc, doc.providers.hub150.models);
  fs.writeFileSync(file, JSON.stringify(doc, null, 2) + '\n');
}

test('OpenCode: aliases of a listed model are hidden, and new ones are not added', async () => {
  const home = setup({ opencode: { 'vibe/glm-5': { name: 'GLM-5' }, 'vibe/glm-5-3': { name: 'GLM-5.3' }, 'vibe/other': { name: 'Other' } } });
  hub.catalog = { ...sameModel('glm-5-3', 'vibe/glm-5', 'vibe/glm-5-3'), 'vibe/other': catalogModel('vibe/other') };
  await run(home);
  let r = await run(home);
  assert.match(r.out, /opencode=refreshed\(-hub150\/vibe\/glm-5\)/);
  assert.equal(r.code, 0);
  assert.deepEqual(shown(home), ['vibe/glm-5-3', 'vibe/other']);

  Object.assign(hub.catalog, sameModel('glm-5-3', 'vibe/glm-latest'));
  Object.assign(hub.catalog, sameModel('new-1', 'vibe/new-latest', 'vibe/new-1'));
  r = await run(home);
  assert.match(r.out, /opencode=refreshed\(\+hub150\/vibe\/new-1\)/);
  assert.deepEqual(shown(home), ['vibe/glm-5-3', 'vibe/other', 'vibe/new-1']);

  hub.catalog['vibe/glm-latest'] = catalogModel('vibe/glm-latest');
  hub.catalog['vibe/glm-5'] = catalogModel('vibe/glm-5');
  await run(home);
  assert.deepEqual(shown(home), ['vibe/glm-5', 'vibe/glm-5-3', 'vibe/other', 'vibe/new-1', 'vibe/glm-latest'],
    'an ID that becomes its own model is shown');
});

test('OpenCode: an alias an earlier run added is taken out again', async () => {
  const home = setup({ opencode: { 'vibe/glm-5-3': { name: 'GLM-5.3' } } });
  hub.catalog = { 'vibe/glm-5-3': catalogModel('vibe/glm-5-3') };
  await run(home);
  hub.catalog['vibe/glm-latest'] = catalogModel('vibe/glm-latest');
  await run(home);
  assert.ok(ocModels(home)['vibe/glm-latest']);
  hub.catalog = sameModel('glm-5-3', 'vibe/glm-5-3', 'vibe/glm-latest');
  await run(home);
  assert.deepEqual(Object.keys(ocModels(home)), ['vibe/glm-5-3']);
  assert.match((await run(home)).out, /opencode=unchanged/);
});

test('OpenCode: an alias stays when it is the default model, re-enabled, or its model is hidden by the user', async () => {
  const home = setup({ opencode: { 'vibe/a-1': { name: 'A' }, 'vibe/a-default': { name: 'A' }, 'vibe/a-kept': { name: 'A' },
    'vibe/b-1': { name: 'B', disabled: true }, 'vibe/b-latest': { name: 'B' } } });
  editConfig(home, doc => { doc.model = 'hub150/vibe/a-default'; });
  hub.catalog = { ...sameModel('a-1', 'vibe/a-1', 'vibe/a-default', 'vibe/a-kept'), ...sameModel('b-1', 'vibe/b-1', 'vibe/b-latest') };
  await run(home);
  await run(home);
  assert.deepEqual(shown(home), ['vibe/a-1', 'vibe/a-default', 'vibe/b-latest']);
  editConfig(home, (_, models) => { delete models['vibe/a-kept'].disabled; });
  await run(home);
  assert.deepEqual(shown(home), ['vibe/a-1', 'vibe/a-default', 'vibe/a-kept', 'vibe/b-latest']);
});

test('OpenCode: models of a provider the hub stops listing are hidden until it is back', async () => {
  const home = setup({ opencode: { 'vibe/a': { name: 'A' }, 'vibe/off': { name: 'Off', disabled: true } } });
  hub.catalog = { 'vibe/a': catalogModel('vibe/a'), 'vibe/off': catalogModel('vibe/off') };
  await run(home);
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  await run(home);
  const before = read(home, 'oc', 'opencode.json');
  hub.listed = false;
  await run(home);
  assert.equal(read(home, 'oc', 'opencode.json'), before, 'one run is not enough');
  let r = await run(home);
  assert.match(r.out, /opencode=refreshed\(-hub150\/vibe\/a,-hub150\/vibe\/b\)/);
  assert.deepEqual(shown(home), []);
  r = await run(home);
  assert.match(r.out, /opencode=unchanged/);
  hub.listed = true;
  await run(home);
  assert.equal(read(home, 'oc', 'opencode.json'), before);
  assert.ok(state(home).opencode.owned['hub150/vibe/b'], 'still owned');
});

test('OpenCode: a model the hub lists by its bare ID gets a readable name', async () => {
  const home = setup();
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  await run(home);
  const names = {
    'mistral-5-flash': 'Mistral 5 Flash', 'mistral-large-4': 'Mistral Large 4', 'mistral-medium-3-5': 'Mistral Medium 3.5',
    'mistral-medium-latest': 'Mistral Medium (latest)', 'codestral-2508': 'Codestral 25.08', 'ministral-14b-2512': 'Ministral 14B 25.12',
    'zai-glm-5-3-flash': 'GLM-5.3 Flash', 'deepseek-v4-1-flash-1017': 'DeepSeek V4.1 Flash 1017',
  };
  for (const id of Object.keys(names)) Object.assign(hub.catalog, sameModel(id, `vibe/${id}`));
  hub.catalog['vibe/named'] = { ...catalogModel('vibe/named'), name: 'Named by the hub' };
  await run(home);
  assert.deepEqual(Object.fromEntries(Object.entries(ocModels(home)).map(([id, m]) => [id.slice(5), m.name])),
    { ...names, named: 'Named by the hub' });
});

test('OpenCode: an entry an earlier version added under its bare ID is renamed, unless someone edited it', async () => {
  const home = setup();
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  await run(home);
  Object.assign(hub.catalog, sameModel('new-5-flash', 'vibe/new-5-flash'), sameModel('new-5-nano', 'vibe/new-5-nano'));
  await run(home);
  const file = path.join(home, 'state', 't3-model-sync.state.json');
  const saved = state(home);
  editConfig(home, (_, models) => {
    for (const id of ['new-5-flash', 'new-5-nano']) {
      models[`vibe/${id}`].name = id;
      const digest = createHash('sha256').update(JSON.stringify(models[`vibe/${id}`])).digest('hex');
      const own = saved.opencode.owned[`hub150/vibe/${id}`];
      own.digest = digest.slice(0, own.digest.length);
    }
    models['vibe/new-5-nano'].limit.context = 5;
  });
  fs.writeFileSync(file, JSON.stringify(saved));
  const r = await run(home);
  assert.match(r.out, /opencode=refreshed\(~hub150\/vibe\/new-5-flash\)/);
  assert.equal(ocModels(home)['vibe/new-5-flash'].name, 'New 5 Flash');
  assert.equal(ocModels(home)['vibe/new-5-nano'].name, 'new-5-nano');
  assert.ok(state(home).opencode.owned['hub150/vibe/new-5-flash'], 'still owned');
  assert.match((await run(home)).out, /opencode=unchanged/);
});

const week = 7 * 24 * 60;
function setCursor(home, slugs, windows) {
  const settings = readSettings(home);
  settings.providerInstances.cursor = { driver: 'cursor', enabled: true };
  writeSettings(home, settings);
  fs.mkdirSync(path.join(home, '.t3', 'caches'), { recursive: true });
  fs.writeFileSync(path.join(home, '.t3', 'caches', 'cursor.json'), JSON.stringify({
    models: slugs.map(slug => ({ slug, isCustom: slug.startsWith('my-') })),
    usageLimits: { windows: Object.entries(windows).map(([id, windowDurationMins]) => ({ id, windowDurationMins })) },
  }));
}
const cursorHidden = home => readSettings(home).providerModelPreferences?.cursor?.hiddenModels ?? [];

test('Cursor: models outside the weekly pool are hidden, and new ones as they appear', async () => {
  const home = setup();
  const pool = { autoPercentUsed: week, totalPercentUsed: week };
  const slugs = ['default', 'grok-4.7', 'composer-2.5', 'my-model', 'claude-x', 'gpt-x'];
  setCursor(home, slugs, pool);
  t3.mode = 'fail';
  assert.equal((await run(home)).code, 1);
  t3.mode = 'ok';
  let r = await run(home);
  assert.match(r.out, /cursor=refreshed\(-claude-x,-gpt-x\)/, 'a failed change is retried');
  assert.deepEqual(cursorHidden(home), ['claude-x', 'gpt-x']);
  assert.match((await run(home)).out, /cursor=unchanged\(2 hidden\)/);

  const settings = readSettings(home);
  settings.providerModelPreferences.cursor.hiddenModels = ['gpt-x'];
  writeSettings(home, settings);
  setCursor(home, [...slugs, 'gemini-x', 'grok-5'], pool);
  r = await run(home);
  assert.match(r.out, /cursor=refreshed\(-gemini-x\)/);
  assert.deepEqual(cursorHidden(home), ['gpt-x', 'gemini-x'], 'a model shown again by hand stays shown');

  setCursor(home, slugs, { autoPercentUsed: 30 * 24 * 60, apiPercentUsed: 30 * 24 * 60 });
  await run(home);
  assert.deepEqual(cursorHidden(home), [], 'a plan with an allowance for other models shows them');
});

test('Cursor: an unclear plan changes nothing', async () => {
  const home = setup();
  for (const windows of [{}, { totalPercentUsed: week }, { autoPercentUsed: 30 * 24 * 60 }]) {
    setCursor(home, ['grok-4.7', 'claude-x'], windows);
    assert.match((await run(home)).out, /cursor=plan-unknown/);
  }
  fs.rmSync(path.join(home, '.t3', 'caches', 'cursor.json'));
  assert.match((await run(home)).out, /cursor=no-model-cache/);
  assert.deepEqual(cursorHidden(home), []);
});

function writeDefaultOpenCode(home, baseURL, models = {}) {
  const dir = path.join(home, '.config', 'opencode');
  fs.mkdirSync(dir, { recursive: true });
  const file = path.join(dir, 'opencode.json');
  fs.writeFileSync(file, JSON.stringify({ providers: {
    hub150: { package: '@ai-sdk/openai-compatible', settings: { baseURL, apiKey: 'k' }, models },
  } }, null, 2) + '\n');
  return file;
}

test('OpenCode: default profile pointing at the hub is synced without reloading T3', async () => {
  const home = setup();
  const defFile = writeDefaultOpenCode(home, hubUrl + '/provider/mistral-vibe/v1', {
    'vibe/a': { name: 'A' },
    'vibe/alias-a': { name: 'Alias A' },
  });
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  let r = await run(home);
  assert.match(r.out, /opencode=baseline\(hub150:1\)/);
  assert.match(r.out, /opencode-default=baseline\(hub150:2\)/);
  assert.equal(r.code, 0);

  Object.assign(hub.catalog, sameModel('mistral-5-flash', 'vibe/mistral-5-flash'), sameModel('a', 'vibe/a', 'vibe/alias-a'));
  r = await run(home);
  assert.match(r.out, /opencode=refreshed\(\+hub150\/vibe\/mistral-5-flash\)/);
  assert.match(r.out, /opencode-default=updated\(\+hub150\/vibe\/mistral-5-flash,-hub150\/vibe\/alias-a\)/);
  assert.equal(r.code, 0);
  const defModels = JSON.parse(fs.readFileSync(defFile, 'utf8')).providers.hub150.models;
  assert.equal(defModels['vibe/mistral-5-flash'].name, 'Mistral 5 Flash');
  assert.equal(defModels['vibe/alias-a'].disabled, true);
  assert.equal(state(home)['opencode-default'].expect, undefined);
  assert.match((await run(home)).out, /opencode-default=unchanged\(hub150:3\)/);
});

test('OpenCode: default profile is skipped when it matches T3, uses another host, or --opencode-config is set', async () => {
  // Same file via symlink.
  const homeSame = setup();
  const defDir = path.join(homeSame, '.config', 'opencode');
  fs.mkdirSync(defDir, { recursive: true });
  fs.symlinkSync(path.join(homeSame, 'oc', 'opencode.json'), path.join(defDir, 'opencode.json'));
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  let r = await run(homeSame);
  assert.doesNotMatch(r.out, /opencode-default=/);

  // Separate file pointing elsewhere.
  const homeOther = setup();
  const otherFile = writeDefaultOpenCode(homeOther, 'https://unrelated.example/v1', { 'vibe/a': { name: 'A' } });
  const before = fs.readFileSync(otherFile, 'utf8');
  r = await run(homeOther);
  assert.doesNotMatch(r.out, /opencode-default=/);
  assert.equal(fs.readFileSync(otherFile, 'utf8'), before);
  assert.equal(state(homeOther)['opencode-default'], undefined);

  // Explicit --opencode-config stays isolated.
  const homeOpt = setup();
  writeDefaultOpenCode(homeOpt, hubUrl + '/provider/mistral-vibe/v1', { 'vibe/a': { name: 'A' } });
  r = await run(homeOpt, ['--opencode-config', path.join(homeOpt, 'oc', 'opencode.json')]);
  assert.doesNotMatch(r.out, /opencode-default=/);
  assert.equal(state(homeOpt)['opencode-default'], undefined);
});

test('OpenCode: default profile syncs even when no T3 OpenCode instance is enabled', async () => {
  const home = setup();
  const settings = readSettings(home);
  settings.providerInstances.opencode.enabled = false;
  writeSettings(home, settings);
  const defFile = writeDefaultOpenCode(home, hubUrl + '/provider/mistral-vibe/v1', { 'vibe/a': { name: 'A' } });
  hub.catalog = { 'vibe/a': catalogModel('vibe/a') };
  let r = await run(home);
  assert.match(r.out, /opencode-default=baseline\(hub150:1\)/);
  assert.doesNotMatch(r.out, /opencode=not-enabled/);
  hub.catalog['vibe/b'] = catalogModel('vibe/b');
  r = await run(home);
  assert.match(r.out, /opencode-default=updated\(\+hub150\/vibe\/b\)/);
  assert.ok(JSON.parse(fs.readFileSync(defFile, 'utf8')).providers.hub150.models['vibe/b']);
  assert.deepEqual(t3.lists, {});
});
