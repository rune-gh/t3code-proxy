#!/usr/bin/env node
// t3-model-sync: reload T3 Code's Antigravity and Grok Hub model lists when the hub's lists change.
//
// Run it after a machine's existing 5-minute hub refresh job. Each run fetches the hub's
// Antigravity and xAI model lists, compares a digest of their picker fields with the state file,
// and asks the local T3 server to reload a provider only when its list changed. The run fails
// closed: a fetch error, a non-2xx response or an empty list counts as no change.
// New models or efforts reload at once; removals reload after 2 consecutive runs.
//
// Options:
//   --codex-config <path>  Codex config.toml holding the hub provider and its access key
//                          (default: ~/.codex-hub/config.toml, else ~/.codex/config.toml)
//   --hub <url>            Hub base URL (default: derived from the provider's base_url)
//   --state-dir <dir>      Where state and log files live (default: this script's directory)
//
// Dependency-free; needs Node 18+ (global fetch) and a global WebSocket (Node 22+, or
// --experimental-websocket on Node 20/21, which this script adds itself).
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptPath = fileURLToPath(import.meta.url);
const home = os.homedir();
const win = process.platform === 'win32';
const REMOVAL_RUNS = 2;
const RPC_TIMEOUT_MS = 90_000;
const FETCH_TIMEOUT_MS = 20_000;
const LOG_LIMIT = 512 * 1024;

const major = Number(process.versions.node.split('.')[0]);
if (major < 18) {
  console.error(`t3-model-sync: Node ${process.versions.node} is too old (need 18+)`);
  process.exit(1);
}
if (typeof globalThis.WebSocket !== 'function') {
  // Node 20/21 ship WebSocket behind a flag. Re-run once with it.
  if (!process.execArgv.includes('--experimental-websocket') && major >= 20) {
    const child = spawnSync(process.execPath, ['--experimental-websocket', ...process.execArgv, scriptPath, ...process.argv.slice(2)],
      { stdio: 'inherit', windowsHide: true });
    process.exit(child.status ?? 1);
  }
  console.error(`t3-model-sync: Node ${process.versions.node} has no WebSocket (need 22+, or 20+ with --experimental-websocket)`);
  process.exit(1);
}

function option(name) {
  const i = process.argv.indexOf(name);
  return i > 0 ? process.argv[i + 1] : undefined;
}

const stateDir = path.resolve(option('--state-dir') ?? path.dirname(scriptPath));
const statePath = path.join(stateDir, 't3-model-sync.state.json');
const logPath = path.join(stateDir, 't3-model-sync.log');
const lockPath = path.join(stateDir, 't3-model-sync.lock');
const t3Data = path.join(home, '.t3', 'userdata');

// ---------- hub access ----------

// Minimal TOML reader for the hub provider table: top-level model_provider, then
// [model_providers.<name>] base_url and experimental_bearer_token (basic strings).
function hubAccess() {
  const candidates = option('--codex-config') ? [option('--codex-config')]
    : [path.join(home, '.codex-hub', 'config.toml'), path.join(home, '.codex', 'config.toml')];
  const file = candidates.find(f => fs.existsSync(f));
  if (!file) throw Error('no Codex hub config found');
  const text = fs.readFileSync(file, 'utf8').replace(/^\uFEFF/, '');
  const str = raw => raw.startsWith("'") ? raw.slice(1, -1) : JSON.parse(raw);
  const value = /^\s*([A-Za-z0-9_-]+)\s*=\s*("(?:[^"\\]|\\.)*"|'[^']*')\s*(?:#.*)?$/;
  let section = '';
  let selected;
  const tables = {};
  for (const line of text.split(/\r?\n/)) {
    const header = line.match(/^\s*\[([^\]]+)\]\s*(?:#.*)?$/);
    if (header) { section = header[1].replace(/\s+/g, '').replace(/"/g, ''); continue; }
    const m = line.match(value);
    if (!m) continue;
    if (section === '' && m[1] === 'model_provider') selected = str(m[2]);
    (tables[section] ??= {})[m[1]] = str(m[2]);
  }
  const provider = tables['model_providers.' + selected];
  if (!provider?.experimental_bearer_token) throw Error('hub provider has no access key');
  let hub = option('--hub');
  if (!hub) {
    const base = provider.base_url ?? '';
    hub = base.replace(/\/+$/, '').replace(/\/provider\/codex\/v1$/, '').replace(/\/v1$/, '');
    if (!/^https?:\/\/[^/]+$/.test(hub)) throw Error('unexpected hub base_url');
  }
  return { hub: hub.replace(/\/+$/, ''), key: provider.experimental_bearer_token };
}

function agyUserAgent() {
  const osName = { win32: 'windows' }[process.platform] ?? process.platform;
  const arch = { x64: 'amd64', ia32: '386' }[process.arch] ?? process.arch;
  return `antigravity/cli/1.5.25 (${osName}; ${arch})`;
}

// ---------- normalization ----------

// One entry per picker model: ID -> { name, efforts[] }. Antigravity lists each effort as
// its own row named "models/<id>(<effort>)" with display name "<Name> (<effort>)".
function normalize(rows) {
  const out = {};
  for (const row of rows) {
    const raw = String(row.id ?? row.name ?? '').replace(/^models\//, '');
    if (!raw) continue;
    const m = raw.match(/^(.+)\(([^()]+)\)$/);
    const id = m ? m[1] : raw;
    const entry = out[id] ??= { name: '', efforts: [] };
    let name = String(row.displayName ?? row.display_name ?? '').trim();
    if (m) name = name.replace(new RegExp('\\s*\\(' + m[2].replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '\\)$', 'i'), '');
    if (name && !entry.name) entry.name = name;
    const efforts = [
      ...(m ? [m[2]] : []),
      ...(Array.isArray(row.reasoning_efforts) ? row.reasoning_efforts.map(e => e?.id ?? e) : []),
      ...(Array.isArray(row.supported_reasoning_efforts) ? row.supported_reasoning_efforts.map(e => e?.id ?? e?.effort ?? e) : []),
    ].filter(e => typeof e === 'string' && e);
    for (const e of efforts) if (!entry.efforts.includes(e)) entry.efforts.push(e);
  }
  for (const entry of Object.values(out)) entry.efforts.sort();
  return Object.fromEntries(Object.keys(out).sort().map(k => [k, out[k]]));
}

function digest(models) {
  return createHash('sha256').update(JSON.stringify(models)).digest('hex').slice(0, 16);
}

// Additions: new IDs, new efforts, changed names. Removals: lost IDs or lost efforts.
function compare(before, after) {
  const added = [];
  const removed = [];
  for (const [id, entry] of Object.entries(after)) {
    const old = before[id];
    if (!old) { added.push(id); continue; }
    if (old.name !== entry.name || entry.efforts.some(e => !old.efforts.includes(e))) added.push(id);
    if (old.efforts.some(e => !entry.efforts.includes(e))) removed.push(id);
  }
  for (const id of Object.keys(before)) if (!after[id]) removed.push(id);
  return { added, removed };
}

async function fetchList(watch, access) {
  const res = await fetch(access.hub + watch.path, {
    headers: watch.headers(access.key), redirect: 'error', signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
  if (!res.ok) throw Error('hub ' + res.status);
  const body = await res.json();
  const rows = body?.models ?? body?.data;
  if (!Array.isArray(rows)) throw Error('hub list has no rows');
  const models = normalize(rows);
  if (!Object.keys(models).length) throw Error('hub list is empty');
  return models;
}

// ---------- T3 ----------

function t3Cli(args) {
  if (win) {
    const bin = path.join(home, '.t3', 'bin');
    return execFileSync(process.env.ComSpec ?? 'cmd.exe', ['/d', '/c', 't3.cmd', ...args],
      { cwd: bin, encoding: 'utf8', windowsHide: true, timeout: 30_000, stdio: ['ignore', 'pipe', 'ignore'] });
  }
  const cli = path.join(home, process.platform === 'linux' ? '.local/bin/t3' : '.t3/bin/t3');
  return execFileSync(cli, args, { encoding: 'utf8', timeout: 30_000, stdio: ['ignore', 'pipe', 'ignore'] });
}

// Opens one T3 session for all refreshes in this run and revokes it afterwards.
async function withT3(fn) {
  const { origin } = JSON.parse(fs.readFileSync(path.join(t3Data, 'server-runtime.json'), 'utf8'));
  if (!/^http:\/\/(127\.0\.0\.1|localhost|\[::1\]):\d+$/.test(origin)) throw Error('expected a local T3 server');
  let token, sessionId;
  try {
    const out = t3Cli(['auth', 'session', 'issue', '--ttl', '3m', '--scope', 'orchestration:read',
      '--label', 't3-model-sync', '--json']);
    ({ token, sessionId } = JSON.parse(out.slice(out.indexOf('{'))));
  } catch {
    throw Error('T3 session issue failed'); // never echo CLI output, it holds the token
  }
  if (!token) throw Error('T3 session issue returned no token');
  let ws;
  try {
    const res = await fetch(origin + '/api/auth/websocket-ticket', {
      method: 'POST', headers: { Authorization: 'Bearer ' + token }, redirect: 'error',
      signal: AbortSignal.timeout(10_000),
    });
    if (!res.ok) throw Error('T3 ticket ' + res.status);
    const { ticket } = await res.json();
    ws = new WebSocket(origin.replace(/^http/, 'ws') + '/ws?orchestrationProtocol=2&wsTicket=' + encodeURIComponent(ticket));
    const pending = new Map();
    let closed;
    const fail = err => { closed = err; for (const p of pending.values()) p.reject(err); pending.clear(); };
    ws.onmessage = ({ data }) => {
      let msg;
      try { msg = JSON.parse(data); } catch { return; }
      if (msg._tag === 'Ping') { ws.send(JSON.stringify({ _tag: 'Pong' })); return; }
      if (msg._tag !== 'Exit' || !pending.has(msg.requestId)) return;
      const p = pending.get(msg.requestId);
      pending.delete(msg.requestId);
      if (msg.exit?._tag === 'Success') p.resolve(msg.exit.value);
      else p.reject(Error('T3 RPC failed'));
    };
    await new Promise((resolve, reject) => {
      ws.onopen = resolve;
      ws.onerror = () => reject(Error('T3 socket error'));
      ws.onclose = () => reject(Error('T3 socket closed'));
    });
    ws.onclose = () => fail(Error('T3 socket closed'));
    ws.onerror = () => fail(Error('T3 socket error'));
    let next = 0;
    const rpc = (tag, payload) => new Promise((resolve, reject) => {
      if (closed) return reject(closed);
      const id = String(++next);
      const timer = setTimeout(() => { pending.delete(id); reject(Error('T3 RPC timed out')); }, RPC_TIMEOUT_MS);
      pending.set(id, {
        resolve: v => { clearTimeout(timer); resolve(v); },
        reject: e => { clearTimeout(timer); reject(e); },
      });
      ws.send(JSON.stringify({ _tag: 'Request', id, tag, payload, headers: [] }));
    });
    return await fn(rpc);
  } finally {
    try { ws?.close(); } catch {}
    if (sessionId) {
      try { t3Cli(['auth', 'session', 'revoke', sessionId]); } catch {}
    }
  }
}

function refreshInstance(rpc, instanceId) {
  return rpc('server.refreshProviders', { instanceId, refreshModels: true, omitProviders: true });
}

// Grok keeps its own model cache. Move it aside so the reload asks the hub again.
function moveGrokCache(instance) {
  const env = Object.fromEntries((instance.environment ?? []).map(e => [e.name, e.value]));
  let grokHome = env.GROK_HOME;
  const command = instance.config?.commandPath;
  if (!grokHome && command && path.basename(path.dirname(command)) === 'bin') grokHome = path.dirname(path.dirname(command));
  grokHome ||= path.join(home, '.grok-hub');
  const cache = path.join(grokHome, 'models_cache.json');
  try {
    fs.renameSync(cache, cache + '.t3-model-sync-old');
  } catch (err) {
    if (err.code !== 'ENOENT') throw err;
  }
}

// ---------- state, lock, log ----------

function readState() {
  try { return JSON.parse(fs.readFileSync(statePath, 'utf8')); }
  catch (err) { if (err.code === 'ENOENT') return {}; throw err; }
}

function writeState(state) {
  const tmp = statePath + '.tmp';
  fs.writeFileSync(tmp, JSON.stringify(state, null, 1) + '\n', { mode: 0o600 });
  fs.renameSync(tmp, statePath);
}

function lock() {
  try {
    fs.writeFileSync(lockPath, String(process.pid), { flag: 'wx', mode: 0o600 });
  } catch (err) {
    if (err.code !== 'EEXIST') throw err;
    // A lock older than 10 minutes belongs to a run that died.
    if (Date.now() - fs.statSync(lockPath).mtimeMs < 600_000) return false;
    fs.rmSync(lockPath, { force: true });
    fs.writeFileSync(lockPath, String(process.pid), { flag: 'wx', mode: 0o600 });
  }
  return true;
}

function log(line) {
  const text = new Date().toISOString() + ' ' + line + '\n';
  process.stdout.write(text);
  try {
    if (fs.existsSync(logPath) && fs.statSync(logPath).size > LOG_LIMIT) {
      const old = fs.readFileSync(logPath, 'utf8');
      fs.writeFileSync(logPath, old.slice(old.indexOf('\n', old.length / 2) + 1), { mode: 0o600 });
    }
    fs.appendFileSync(logPath, text, { mode: 0o600 });
  } catch {}
}

// ---------- main ----------

const WATCHES = [
  {
    instanceId: 'antigravity',
    path: '/provider/antigravity/v1beta/models',
    headers: key => ({ 'User-Agent': agyUserAgent(), 'x-goog-api-key': key }),
  },
  {
    instanceId: 'grokHub',
    path: '/provider/xai/v1/models',
    headers: key => ({ Authorization: 'Bearer ' + key }),
    beforeRefresh: moveGrokCache,
  },
];

async function main() {
  fs.mkdirSync(stateDir, { recursive: true });
  if (!lock()) { log('skip: another run holds the lock'); return 0; }
  const parts = [];
  let failed = false;
  try {
    const settings = JSON.parse(fs.readFileSync(path.join(t3Data, 'settings.json'), 'utf8'));
    const instances = settings.providerInstances ?? {};
    const access = hubAccess();
    const state = readState();
    const due = [];
    for (const watch of WATCHES) {
      const id = watch.instanceId;
      const instance = instances[id];
      if (!instance || instance.enabled === false) { parts.push(`${id}=not-enabled`); continue; }
      let models;
      try {
        models = await fetchList(watch, access);
      } catch (err) {
        parts.push(`${id}=fetch-failed(${err.message})`);
        continue;
      }
      const d = digest(models);
      const count = Object.keys(models).length;
      const saved = state[id];
      if (!saved) {
        state[id] = { digest: d, models };
        writeState(state);
        parts.push(`${id}=recorded(${count})`);
        continue;
      }
      if (saved.digest === d) {
        if (saved.pendingRemoval) { delete saved.pendingRemoval; writeState(state); }
        parts.push(`${id}=unchanged(${count})`);
        continue;
      }
      const { added, removed } = compare(saved.models ?? {}, models);
      if (!added.length) {
        const runs = saved.pendingRemoval?.digest === d ? saved.pendingRemoval.runs + 1 : 1;
        if (runs < REMOVAL_RUNS) {
          saved.pendingRemoval = { digest: d, runs };
          writeState(state);
          parts.push(`${id}=removal-pending(-${removed.join(',-')}; ${runs}/${REMOVAL_RUNS})`);
          continue;
        }
      }
      due.push({ watch, instance, d, models, added, removed });
    }
    if (due.length) {
      await withT3(async rpc => {
        for (const { watch, instance, d, models, added, removed } of due) {
          const id = watch.instanceId;
          const change = [...added.map(m => '+' + m), ...removed.map(m => '-' + m)].join(',');
          try {
            watch.beforeRefresh?.(instance);
            await refreshInstance(rpc, id);
            state[id] = { digest: d, models };
            writeState(state);
            parts.push(`${id}=refreshed(${change})`);
          } catch (err) {
            failed = true;
            parts.push(`${id}=refresh-failed(${change}; ${err.message})`);
          }
        }
      }).catch(err => {
        failed = true;
        for (const { watch } of due) {
          if (!parts.some(p => p.startsWith(watch.instanceId + '='))) parts.push(`${watch.instanceId}=refresh-failed(${err.message})`);
        }
      });
    }
  } catch (err) {
    failed = true;
    parts.push(`error(${err.message})`);
  } finally {
    fs.rmSync(lockPath, { force: true });
  }
  log(parts.join(' '));
  return failed ? 1 : 0;
}

process.exitCode = await main();
// Do not let a lingering socket keep the job alive.
setTimeout(() => process.exit(process.exitCode), 1000).unref();
