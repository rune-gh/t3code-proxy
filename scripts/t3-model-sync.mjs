#!/usr/bin/env node
// t3-model-sync: keep T3 Code's hub model pickers current when the hub's lists change.
//
// Run it after a machine's existing 5-minute hub refresh job. Each run fetches the hub's
// Antigravity and xAI model lists, compares a digest of their picker fields with the state file,
// and asks the local T3 server to reload a provider only when its list changed. The run fails
// closed: a fetch error, a non-2xx response or an empty list counts as no change.
// New models or efforts reload at once; removals reload after 2 consecutive runs. An instance
// with no saved digest reloads once. State is saved only after T3 confirms the reload: for Grok,
// once T3 lists every hub xAI model ID (polled every 2 s for up to 60 s).
//
// OpenCode and Mistral Vibe list hub models from their own config files, so the script edits
// those too. For each enabled OpenCode instance it adds the hub's OpenCode catalog models that
// a hub provider in opencode.json lacks (matched by base URL). For the T3 instance "vibe" it
// records the hub's vibe/ models on its first run and later appends a [[models]] block to
// Vibe's config.toml for each model the hub newly lists. It removes only entries it added, after
// 2 runs without them, backs a file up once before its first write, and writes atomically. It
// records its entries before it writes the file; the change counts as done once T3 lists the
// added models (and no removed ones) after a reload, and the reload is retried until it does.
//
// Options:
//   --codex-config <path>  Codex config.toml holding the hub provider and its access key
//                          (default: ~/.codex-hub/config.toml, else ~/.codex/config.toml)
//   --hub <url>            Hub base URL (default: derived from the provider's base_url)
//   --state-dir <dir>      Where state and log files live (default: this script's directory, or
//                          ~/.local/state/t3-model-sync (Windows: %LOCALAPPDATA%\T3ModelSync)
//                          when the script runs from a git checkout's scripts/ directory)
//   --opencode-config <path>  OpenCode config to edit (default: opencode.json in the
//                          instance's OPENCODE_CONFIG_DIR, else ~/.config/opencode)
//   --vibe-config <path>   Vibe config to edit (default: config.toml in the instance's
//                          VIBE_HOME, else ~/.vibe)
//   --dry-run              Report what would change; write nothing and reload nothing
//
// Environment:
//   T3_CLI                 Path to the t3 CLI (default: ~/.t3/bin/t3, ~/.local/bin/t3, then PATH)
//
// Dependency-free; needs Node 18+ (global fetch) and a global WebSocket (Node 22+, or
// --experimental-websocket on Node 20/21, which this script adds itself).
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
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
const OPEN_TIMEOUT_MS = 15_000;
const CONFIRM_TIMEOUT_MS = 60_000;
const CONFIRM_POLL_MS = 2_000;
const LOG_LIMIT = 512 * 1024;
const SESSION_ID = /^[A-Za-z0-9._:-]+$/;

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

// Errors this script raises carry fixed, safe labels. Anything else (JSON.parse, fetch, CLI)
// may quote hub or CLI output, so only its code or name is ever logged.
class Fail extends Error {}
function describe(err) {
  if (err instanceof Fail) return err.message;
  return String(err?.cause?.code ?? err?.code ?? err?.name ?? 'error');
}

function option(name) {
  const i = process.argv.indexOf(name);
  return i > 0 ? process.argv[i + 1] : undefined;
}

// A copy inside a git checkout's scripts/ directory keeps its state out of the work tree.
function defaultStateDir() {
  const dir = path.dirname(scriptPath);
  if (path.basename(dir) === 'scripts') {
    for (let d = path.dirname(dir); ; d = path.dirname(d)) {
      if (fs.existsSync(path.join(d, '.git'))) {
        return win ? path.join(process.env.LOCALAPPDATA ?? path.join(home, 'AppData', 'Local'), 'T3ModelSync')
          : path.join(home, '.local', 'state', 't3-model-sync');
      }
      if (path.dirname(d) === d) break;
    }
  }
  return dir;
}

const stateDir = path.resolve(option('--state-dir') ?? defaultStateDir());
const statePath = path.join(stateDir, 't3-model-sync.state.json');
const logPath = path.join(stateDir, 't3-model-sync.log');
const lockPath = path.join(stateDir, 't3-model-sync.lock');
const t3Data = path.join(home, '.t3', 'userdata');

function readJson(file, label) {
  try { return JSON.parse(fs.readFileSync(file, 'utf8').replace(/^\uFEFF/, '')); }
  catch (err) { throw new Fail(`${label} unreadable(${describe(err)})`); }
}

// ---------- hub access ----------

// Minimal TOML reader for the hub provider table: top-level model_provider, then
// [model_providers.<name>] base_url and experimental_bearer_token or env_key (basic strings).
function hubAccess() {
  const candidates = option('--codex-config') ? [option('--codex-config')]
    : [path.join(home, '.codex-hub', 'config.toml'), path.join(home, '.codex', 'config.toml')];
  const file = candidates.find(f => fs.existsSync(f));
  if (!file) throw new Fail('no Codex hub config found');
  const text = fs.readFileSync(file, 'utf8').replace(/^\uFEFF/, '');
  const str = raw => {
    if (raw.startsWith("'")) return raw.slice(1, -1);
    try { return JSON.parse(raw); } catch { throw new Fail('Codex config has a malformed string'); }
  };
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
  if (!provider) throw new Fail('Codex config has no hub provider');
  let key = provider.experimental_bearer_token;
  if (!key && provider.env_key) {
    key = process.env[provider.env_key];
    if (!key) throw new Fail('hub provider env_key variable is unset');
  }
  if (!key) throw new Fail('hub provider has no access key');
  let hub = option('--hub');
  if (!hub) {
    const base = provider.base_url ?? '';
    hub = base.replace(/\/+$/, '').replace(/\/provider\/codex\/v1$/, '').replace(/\/v1$/, '');
    if (!/^https?:\/\/[^/]+$/.test(hub)) throw new Fail('unexpected hub base_url');
  }
  return { hub: hub.replace(/\/+$/, ''), key };
}

function agyUserAgent() {
  const osName = { win32: 'windows' }[process.platform] ?? process.platform;
  const arch = { x64: 'amd64', ia32: '386' }[process.arch] ?? process.arch;
  return `antigravity/cli/1.5.25 (${osName}; ${arch})`;
}

// The hub answers /provider/xai/v1/models in Grok Shell format (names and reasoning efforts)
// only when the User-Agent contains "grok-shell", as the Grok CLI's does.
function grokUserAgent() {
  const osName = { darwin: 'macos', win32: 'windows' }[process.platform] ?? process.platform;
  const arch = { x64: 'x86_64', arm64: 'aarch64' }[process.arch] ?? process.arch;
  return `grok-pager/1.0.116 grok-shell/1.0.116 (${osName}; ${arch})`;
}

// ---------- normalization ----------

// One entry per picker model: ID -> { name, efforts[] }. Antigravity lists each effort as
// its own row named "models/<id>(<effort>)" with display name "<Name> (<effort>)". Grok rows
// carry id, name and reasoning_efforts[{value, label}].
function normalize(rows) {
  const out = {};
  const effortIds = list => Array.isArray(list)
    ? list.flatMap(e => (e && typeof e === 'object') ? [e.id, e.value, e.effort] : [e]) : [];
  for (const row of rows) {
    const raw = String(row.id ?? row.name ?? '').replace(/^models\//, '');
    if (!raw) continue;
    const m = raw.match(/^(.+)\(([^()]+)\)$/);
    const id = m ? m[1] : raw;
    const entry = out[id] ??= { name: '', efforts: [] };
    let name = String(row.displayName ?? row.display_name ?? (row.id != null ? row.name : '') ?? '').trim();
    if (m) name = name.replace(new RegExp('\\s*\\(' + m[2].replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '\\)$', 'i'), '');
    if (name && !entry.name) entry.name = name;
    const efforts = [
      ...(m ? [m[2]] : []),
      ...effortIds(row.reasoning_efforts),
      ...effortIds(row.supported_reasoning_efforts),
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
  if (!res.ok) throw new Fail('hub ' + res.status);
  let body;
  try { body = await res.json(); } catch (err) { throw new Fail(`hub list unreadable(${describe(err)})`); }
  const rows = body?.models ?? body?.data;
  if (!Array.isArray(rows)) throw new Fail('hub list has no rows');
  const models = normalize(rows);
  if (!Object.keys(models).length) throw new Fail('hub list is empty');
  return models;
}

// ---------- T3 ----------

// T3_CLI, then ~/.t3/bin/t3, then ~/.local/bin/t3 (".cmd" on Windows), then "t3" on PATH.
function t3CliPath() {
  if (process.env.T3_CLI) return process.env.T3_CLI;
  const name = win ? 't3.cmd' : 't3';
  for (const dir of [path.join(home, '.t3', 'bin'), path.join(home, '.local', 'bin')]) {
    if (fs.existsSync(path.join(dir, name))) return path.join(dir, name);
  }
  return 't3';
}

function t3Cli(args) {
  const opts = { encoding: 'utf8', windowsHide: true, timeout: 30_000, stdio: ['ignore', 'pipe', 'ignore'] };
  const cli = t3CliPath();
  if (win && (cli === 't3' || /\.(cmd|bat)$/i.test(cli))) {
    // cmd.exe parses the whole line, so run the script by bare name from its own directory.
    const base = path.basename(cli);
    if (!/^[A-Za-z0-9._-]+$/.test(base)) throw new Fail('unsafe t3 CLI name');
    return execFileSync(process.env.ComSpec ?? 'cmd.exe', ['/d', '/c', base, ...args],
      { ...opts, cwd: cli === 't3' ? undefined : path.dirname(cli) });
  }
  return execFileSync(cli, args, opts);
}

function revoke(sessionId) {
  if (!SESSION_ID.test(sessionId)) { notes.push('revoke-failed'); return; }
  try { t3Cli(['auth', 'session', 'revoke', sessionId]); } catch { notes.push('revoke-failed'); }
}

// Opens one T3 session for all refreshes in this run and revokes it afterwards.
async function withT3(fn) {
  const { origin } = readJson(path.join(t3Data, 'server-runtime.json'), 'T3 runtime file');
  if (!/^http:\/\/(127\.0\.0\.1|localhost|\[::1\]):\d+$/.test(origin)) throw new Fail('expected a local T3 server');
  let token, sessionId, ws;
  try {
    try {
      const out = t3Cli(['auth', 'session', 'issue', '--ttl', '3m', '--scope', 'orchestration:read',
        '--label', 't3-model-sync', '--json']);
      ({ token, sessionId } = JSON.parse(out.slice(out.indexOf('{'))));
    } catch {
      throw new Fail('T3 session issue failed'); // never echo CLI output, it holds the token
    }
    if (!token) throw new Fail('T3 session issue returned no token');
    const res = await fetch(origin + '/api/auth/websocket-ticket', {
      method: 'POST', headers: { Authorization: 'Bearer ' + token }, redirect: 'error',
      signal: AbortSignal.timeout(10_000),
    });
    if (!res.ok) throw new Fail('T3 ticket ' + res.status);
    let ticket;
    try { ({ ticket } = await res.json()); } catch { throw new Fail('T3 ticket unreadable'); }
    if (typeof ticket !== 'string' || !ticket) throw new Fail('T3 ticket missing');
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
      else p.reject(new Fail('T3 RPC failed'));
    };
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Fail('T3 socket open timed out')), OPEN_TIMEOUT_MS);
      ws.onopen = () => { clearTimeout(timer); resolve(); };
      ws.onerror = () => { clearTimeout(timer); reject(new Fail('T3 socket error')); };
      ws.onclose = () => { clearTimeout(timer); reject(new Fail('T3 socket closed')); };
    });
    ws.onclose = () => fail(new Fail('T3 socket closed'));
    ws.onerror = () => fail(new Fail('T3 socket error'));
    let next = 0;
    const rpc = (tag, payload) => new Promise((resolve, reject) => {
      if (closed) return reject(closed);
      const id = String(++next);
      const timer = setTimeout(() => { pending.delete(id); reject(new Fail('T3 RPC timed out')); }, RPC_TIMEOUT_MS);
      pending.set(id, {
        resolve: v => { clearTimeout(timer); resolve(v); },
        reject: e => { clearTimeout(timer); reject(e); },
      });
      ws.send(JSON.stringify({ _tag: 'Request', id, tag, payload, headers: [] }));
    });
    return await fn(rpc);
  } finally {
    try { ws?.close(); } catch {}
    if (sessionId) revoke(sessionId);
  }
}

// Reloads one instance and confirms it. The RPC can succeed while T3 keeps serving cached
// providers, so require the instance to be enabled, ready, and checked after the request.
// With expect (instances that load their list after the RPC returns, or whose list this run
// changed), instead wait until the instance lists every model ID in expect.want and none in
// expect.gone.
async function refreshInstance(rpc, instanceId, expect) {
  const since = Date.now();
  const find = reply => reply?.providers?.find?.(p => p?.instanceId === instanceId);
  const reply = await rpc('server.refreshProviders', { instanceId, refreshModels: true });
  if (expect) {
    for (const deadline = Date.now() + CONFIRM_TIMEOUT_MS; ;) {
      const slugs = new Set((find(await rpc('server.getConfig', {}))?.models ?? []).map(m => m?.slug));
      if ((expect.want ?? []).every(id => slugs.has(id)) && !(expect.gone ?? []).some(id => slugs.has(id))) return;
      if (Date.now() + CONFIRM_POLL_MS > deadline) throw new Fail('refresh-unconfirmed');
      await new Promise(resolve => setTimeout(resolve, CONFIRM_POLL_MS));
    }
  }
  const provider = find(reply) ?? find(await rpc('server.getConfig', {}));
  const checked = Date.parse(provider?.checkedAt ?? '');
  if (provider?.enabled !== true || provider.status !== 'ready' || !(checked >= since)) {
    throw new Fail('refresh-unconfirmed');
  }
}

// Grok keeps its own model cache. Move it aside so the reload asks the hub again, and return
// a function that moves it back if the reload fails and Grok wrote no new cache.
function moveGrokCache(instance) {
  const env = Object.fromEntries((instance.environment ?? []).map(e => [e.name, e.value]));
  let grokHome = env.GROK_HOME;
  const command = instance.config?.commandPath;
  if (!grokHome && command && path.basename(path.dirname(command)) === 'bin') grokHome = path.dirname(path.dirname(command));
  grokHome ||= path.join(home, '.grok-hub');
  const cache = path.join(grokHome, 'models_cache.json');
  const aside = cache + '.t3-model-sync-old';
  try {
    fs.renameSync(cache, aside);
  } catch (err) {
    if (err.code === 'ENOENT') return () => {};
    throw new Fail(`Grok cache move failed(${describe(err)})`);
  }
  return () => {
    if (fs.existsSync(cache)) return;
    try { fs.renameSync(aside, cache); } catch { notes.push('grok-cache-restore-failed'); }
  };
}

// ---------- state, lock, log ----------

function readState() {
  try { return JSON.parse(fs.readFileSync(statePath, 'utf8')); }
  catch (err) {
    if (err.code === 'ENOENT') return {};
    throw new Fail(`state unreadable(${describe(err)})`);
  }
}

function writeState(state) {
  if (dryRun) return;
  const tmp = `${statePath}.${process.pid}.tmp`;
  fs.writeFileSync(tmp, JSON.stringify(state, null, 1) + '\n', { mode: 0o600 });
  fs.renameSync(tmp, statePath);
}

// Takes the run lock. Another run may create or release it between any two steps, so EEXIST
// and ENOENT are expected outcomes, not errors.
function lock() {
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      fs.writeFileSync(lockPath, String(process.pid), { flag: 'wx', mode: 0o600 });
      return true;
    } catch (err) {
      if (err.code !== 'EEXIST') throw err;
    }
    let age;
    try {
      age = Date.now() - fs.statSync(lockPath).mtimeMs;
    } catch (err) {
      if (err.code === 'ENOENT') continue; // released meanwhile; try again
      throw err;
    }
    // A lock older than 10 minutes belongs to a run that died.
    if (age < 600_000) return false;
    // Move it aside under a name no other run uses: of the runs that found it stale, only the
    // one whose rename succeeded takes over.
    const stale = `${lockPath}.${process.pid}.${randomBytes(4).toString('hex')}.stale`;
    try {
      fs.renameSync(lockPath, stale);
    } catch (err) {
      if (err.code === 'ENOENT') return false; // another run took it over
      throw err;
    }
    // Another run may have replaced the stale lock with its own after the stat: put that back.
    let fresh = false;
    try { fresh = Date.now() - fs.statSync(stale).mtimeMs < 600_000; } catch {}
    if (fresh) {
      try { fs.linkSync(stale, lockPath); } catch {}
      fs.rmSync(stale, { force: true });
      return false;
    }
    fs.rmSync(stale, { force: true });
    try {
      fs.writeFileSync(lockPath, String(process.pid), { flag: 'wx', mode: 0o600 });
      return true;
    } catch (err) {
      if (err.code === 'EEXIST') return false;
      throw err;
    }
  }
  return false;
}

function log(line) {
  const text = new Date().toISOString() + ' ' + line + '\n';
  process.stdout.write(text);
  if (dryRun) return;
  try {
    if (fs.existsSync(logPath) && fs.statSync(logPath).size > LOG_LIMIT) {
      const old = fs.readFileSync(logPath, 'utf8');
      fs.writeFileSync(logPath, old.slice(old.indexOf('\n', old.length / 2) + 1), { mode: 0o600 });
    }
    fs.appendFileSync(logPath, text, { mode: 0o600 });
  } catch {}
}

// ---------- client config files: OpenCode and Mistral Vibe ----------

// OpenCode and Mistral Vibe read their hub models from hand-written config files, which T3
// re-reads when it reloads the instance. The script adds what the hub newly serves, records
// what it added in the state file (before it writes the config, so an interrupted run never
// orphans an entry), and later removes only its own entries. It leaves everything else as is.

const MODEL_ID = /^[A-Za-z0-9][A-Za-z0-9._:/-]*$/;
const VIBE_MARK = '# t3-model-sync: added this model; edit or remove the comment to keep it';
const NON_CHAT = /(gpt-image|imagine|imagen|veo-|-tts|tts-|transcribe|whisper|embed|moderation|ocr)/i;

function instanceEnv(instance) {
  return Object.fromEntries((instance.environment ?? []).map(e => [e.name, e.value]));
}

function stamp() {
  return new Date().toISOString().replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z');
}

function textDigest(value) {
  return createHash('sha256').update(typeof value === 'string' ? value : JSON.stringify(value)).digest('hex').slice(0, 16);
}

// Copies the file once, before the script first writes it, unless an earlier run already did.
function backupOnce(file) {
  const prefix = path.basename(file) + '.bak-t3-model-sync-';
  if (fs.readdirSync(path.dirname(file)).some(name => name.startsWith(prefix))) return;
  fs.copyFileSync(file, path.join(path.dirname(file), prefix + stamp()), fs.constants.COPYFILE_EXCL);
}

function writeAtomic(file, text) {
  const mode = fs.statSync(file).mode & 0o777;
  const tmp = `${file}.${process.pid}.t3-model-sync.tmp`;
  try {
    fs.writeFileSync(tmp, text, { mode });
    fs.renameSync(tmp, file);
  } catch (err) {
    fs.rmSync(tmp, { force: true });
    throw new Fail(`config write failed(${describe(err)})`);
  }
}

// Text with its byte-order mark and line endings, so a rewrite keeps both.
function splitText(text) {
  const bom = text.startsWith('\uFEFF') ? '\uFEFF' : '';
  const body = text.slice(bom.length);
  const eol = body.includes('\r\n') ? '\r\n' : '\n';
  return { body: body.replace(/\r\n/g, '\n'), join: lf => bom + lf.replace(/\n/g, eol) };
}

function readConfig(file, label) {
  try { return fs.readFileSync(file, 'utf8'); }
  catch (err) { throw new Fail(`${label} unreadable(${describe(err)})`); }
}

// The hub's OpenCode catalog (models.dev format). The access key is part of the URL, so
// neither the URL nor a fetch error message is ever logged.
async function fetchCatalog(access) {
  const res = await fetch(`${access.hub}/opencode/${encodeURIComponent(access.key)}/api.json`, {
    headers: { 'User-Agent': 't3-model-sync' }, redirect: 'error', signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
  if (!res.ok) throw new Fail('hub ' + res.status);
  let body;
  try { body = await res.json(); } catch (err) { throw new Fail(`hub catalog unreadable(${describe(err)})`); }
  const byApi = new Map();
  for (const provider of Object.values(body ?? {})) {
    if (typeof provider?.api !== 'string' || !provider.models || typeof provider.models !== 'object') continue;
    byApi.set(provider.api.replace(/\/+$/, ''), provider.models);
  }
  if (!byApi.size) throw new Fail('hub catalog is empty');
  return byApi;
}

// A local OpenCode model entry in the shape of the hand-written ones. The hub names a model
// after its ID and adds " (<id>)" when two IDs share a name; the suffix is dropped here.
function openCodeEntry(id, model) {
  let name = String(model?.name ?? '').trim() || id;
  if (name !== id && name.endsWith(` (${id})`)) name = name.slice(0, -(id.length + 3));
  const entry = { name };
  const limit = {};
  if (model?.limit?.context > 0) limit.context = model.limit.context;
  if (model?.limit?.output > 0) limit.output = model.limit.output;
  if (Object.keys(limit).length) entry.limit = limit;
  if (model?.reasoning !== true) {
    entry.capabilities = { reasoning: { supported: false } };
    return entry;
  }
  entry.capabilities = { reasoning: { supported: true, effort: [] } };
  const efforts = (Array.isArray(model.reasoning_options) ? model.reasoning_options : [])
    .filter(o => o?.type === 'effort' && Array.isArray(o.values)).flatMap(o => o.values)
    .filter(e => typeof e === 'string' && /^[a-z]+$/.test(e));
  if (efforts.length) {
    entry.variants = [...new Set(efforts)].map(e => ({ id: e === 'none' ? 'off' : e, settings: { reasoningEffort: e } }));
  }
  return entry;
}

function openCodeConfigFile(instance) {
  if (option('--opencode-config')) return path.resolve(option('--opencode-config'));
  const env = instanceEnv(instance);
  const dir = env.OPENCODE_CONFIG_DIR
    || path.join(env.XDG_CONFIG_HOME || process.env.XDG_CONFIG_HOME || path.join(home, '.config'), 'opencode');
  return path.join(dir, 'opencode.json');
}

// Plans one OpenCode instance: adds catalog models its hub providers lack, removes its own
// entries after REMOVAL_RUNS runs without them, and queues a reload while one is unconfirmed.
// Local providers match catalog providers by base URL.
function planOpenCode(id, instance, catalog, state, due) {
  if (String(instance.config?.serverUrl ?? '').trim()) { parts.push(`${id}=skip(external server)`); return; }
  const file = openCodeConfigFile(instance);
  if (!fs.existsSync(file)) { parts.push(`${id}=no-config`); return; }
  const text = readConfig(file, 'OpenCode config');
  const { body, join } = splitText(text);
  let doc;
  try { doc = JSON.parse(body); } catch (err) { throw new Fail(`OpenCode config unreadable(${describe(err)})`); }
  // Rewrite only a file that serializes back to itself, so its indentation and key order stay.
  const indent = body.match(/^\{\n([ \t]+)"/)?.[1] ?? 2;
  const trailing = body.match(/\n*$/)[0];
  const render = () => join(JSON.stringify(doc, null, indent) + trailing);
  if (render() !== text) throw new Fail('OpenCode config is not plain JSON in a reproducible format');
  const saved = state[id]?.config === file ? state[id] : { config: file };
  const owned = saved.owned ??= {};
  const added = [];
  const removed = [];
  const pending = [];
  const seen = [];
  let counted = false;
  const providers = doc.providers ?? doc.provider ?? {};
  for (const [key, provider] of Object.entries(providers)) {
    const base = String(provider?.settings?.baseURL ?? provider?.options?.baseURL ?? '').replace(/\/+$/, '');
    const models = base && catalog.get(base);
    if (!models) continue;
    seen.push(`${key}:${Object.keys(models).length}`);
    for (const [model, meta] of Object.entries(models)) {
      const slug = `${key}/${model}`;
      if (owned[slug]?.missing) { owned[slug].missing = 0; counted = true; }
      if (!MODEL_ID.test(model) || Object.hasOwn(provider.models ?? {}, model)) continue;
      const entry = openCodeEntry(model, meta);
      (provider.models ??= {})[model] = entry;
      owned[slug] = { provider: key, model, digest: textDigest(entry), missing: 0 };
      added.push(slug);
    }
    for (const [slug, own] of Object.entries(owned)) {
      if (own.provider !== key || Object.hasOwn(models, own.model)) continue;
      const entry = provider.models?.[own.model];
      // Gone already, or edited since the script added it: no longer the script's.
      if (!entry || textDigest(entry) !== own.digest) { delete owned[slug]; counted = true; continue; }
      own.missing = (own.missing ?? 0) + 1;
      counted = true;
      if (own.missing < REMOVAL_RUNS) { pending.push(`-${slug} ${own.missing}/${REMOVAL_RUNS}`); continue; }
      delete provider.models[own.model];
      delete owned[slug];
      removed.push(slug);
    }
  }
  if (!seen.length) { parts.push(`${id}=no-hub-provider`); return; }
  const change = [...added.map(s => '+' + s), ...removed.map(s => '-' + s)].join(',');
  if (dryRun) { parts.push(`${id}=${change ? `would-write(${change})` : `unchanged(${seen.join(' ')})`}`); return; }
  if (change) {
    const want = new Set(saved.expect?.want ?? []);
    const gone = new Set(saved.expect?.gone ?? []);
    for (const s of added) { want.add(s); gone.delete(s); }
    for (const s of removed) { gone.add(s); want.delete(s); }
    saved.expect = { want: [...want], gone: [...gone] };
  }
  state[id] = saved;
  if (change || counted) writeState(state);
  if (change) {
    backupOnce(file);
    writeAtomic(file, render());
  }
  if (saved.expect) {
    due.push({ id, change: change || 'retry', expect: saved.expect, commit: () => { delete saved.expect; } });
  } else {
    parts.push(pending.length ? `${id}=removal-pending(${pending.join(',')})` : `${id}=unchanged(${seen.join(' ')})`);
  }
}

async function syncOpenCode(instances, access, state, due) {
  const targets = Object.entries(instances).filter(([, i]) => i?.driver === 'opencode' && i.enabled !== false);
  if (!targets.length) { parts.push('opencode=not-enabled'); return; }
  let catalog;
  try {
    catalog = await fetchCatalog(access);
  } catch (err) {
    for (const [id] of targets) parts.push(`${id}=fetch-failed(${describe(err)})`);
    return;
  }
  for (const [id, instance] of targets) {
    try {
      planOpenCode(id, instance, catalog, state, due);
    } catch (err) {
      failed = true;
      parts.push(`${id}=error(${describe(err)})`);
    }
  }
}

// The hub's vibe/ chat models, as Mistral Vibe sees them (no OpenCode User-Agent, so a
// model reserved for OpenCode is not listed). The list carries no modalities, so obvious
// non-chat IDs are dropped by name.
async function fetchVibeIds(access) {
  const res = await fetch(access.hub + '/provider/mistral-vibe/v1/models', {
    headers: { 'User-Agent': 't3-model-sync', Authorization: 'Bearer ' + access.key },
    redirect: 'error', signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
  if (!res.ok) throw new Fail('hub ' + res.status);
  let body;
  try { body = await res.json(); } catch (err) { throw new Fail(`hub list unreadable(${describe(err)})`); }
  if (!Array.isArray(body?.data)) throw new Fail('hub list has no rows');
  const ids = [...new Set(body.data.map(m => String(m?.id ?? '')))]
    .filter(id => id.startsWith('vibe/') && MODEL_ID.test(id) && !NON_CHAT.test(id)).sort();
  if (!ids.length) throw new Fail('hub list is empty');
  return ids;
}

// Reads the [[providers]] and [[models]] tables of Vibe's config.toml (string values only)
// and the blocks this script appended, each from its marker line to the next table.
function parseVibe(lines) {
  const providers = [];
  const models = [];
  let current;
  lines.forEach((line, i) => {
    const header = line.match(/^\s*\[\[?\s*([A-Za-z0-9_.-]+)\s*\]\]?\s*(?:#.*)?$/);
    if (header) {
      if (current) current.end ??= i;
      const own = lines[i - 1] === VIBE_MARK && header[1] === 'models';
      current = { table: line.trim().startsWith('[[') ? header[1] : '', values: {}, start: own ? i - 1 : i, own };
      if (current.table === 'providers') providers.push(current);
      if (current.table === 'models') models.push(current);
      return;
    }
    if (line === VIBE_MARK && current) { current.end = i; return; }
    const kv = current && line.match(/^\s*([A-Za-z0-9_-]+)\s*=\s*"((?:[^"\\]|\\.)*)"\s*(?:#.*)?$/);
    if (kv && current.end === undefined) {
      try { current.values[kv[1]] = JSON.parse(`"${kv[2]}"`); } catch {}
    }
  });
  if (current) current.end ??= lines.length;
  for (const m of models) while (m.end > m.start && lines[m.end - 1].trim() === '') m.end--;
  return { providers, models };
}

function vibeConfigFile(instance) {
  if (option('--vibe-config')) return path.resolve(option('--vibe-config'));
  return path.join(instanceEnv(instance).VIBE_HOME || path.join(home, '.vibe'), 'config.toml');
}

// Mistral Vibe keeps a curated list, so the first run only records the hub's vibe/ models.
// Later runs append a [[models]] block for each model the hub newly lists, aliased by its ID,
// and remove only those blocks, after REMOVAL_RUNS runs without the model.
async function syncVibe(instances, access, state, due) {
  const id = 'vibe';
  const instance = instances[id];
  if (!instance || instance.enabled === false) { parts.push(`${id}=not-enabled`); return; }
  const file = vibeConfigFile(instance);
  if (!fs.existsSync(file)) { parts.push(`${id}=no-config`); return; }
  let ids;
  try {
    ids = await fetchVibeIds(access);
  } catch (err) {
    parts.push(`${id}=fetch-failed(${describe(err)})`);
    return;
  }
  const text = readConfig(file, 'Vibe config');
  const { body, join } = splitText(text);
  const lines = body.split('\n');
  const toml = parseVibe(lines);
  const hubOrigin = new URL(access.hub).origin;
  const provider = toml.providers.find(p => {
    try { return new URL(p.values.api_base).origin === hubOrigin; } catch { return false; }
  })?.values.name;
  if (!provider || !MODEL_ID.test(provider)) { parts.push(`${id}=no-hub-provider`); return; }
  const saved = state[id];
  if (!saved || saved.config !== file) {
    if (dryRun) { parts.push(`${id}=would-baseline(${ids.length})`); return; }
    state[id] = { config: file, known: ids, owned: {} };
    writeState(state);
    parts.push(`${id}=baseline(${ids.length})`);
    return;
  }
  const known = new Set(saved.known ?? []);
  const owned = saved.owned ??= {};
  const names = new Set(toml.models.map(m => m.values.name));
  const aliases = new Set(toml.models.map(m => m.values.alias));
  const listed = new Set(ids);
  const added = [];
  const removed = [];
  const pending = [];
  const cut = [];
  let counted = false;
  for (const [model, own] of Object.entries(owned)) {
    const block = toml.models.find(m => m.own && m.values.name === model);
    const blockText = block && lines.slice(block.start, block.end).join('\n');
    if (!block || textDigest(blockText) !== own.digest) { delete owned[model]; counted = true; continue; }
    if (listed.has(model)) {
      if (own.missing) { own.missing = 0; counted = true; }
      continue;
    }
    own.missing = (own.missing ?? 0) + 1;
    counted = true;
    if (own.missing < REMOVAL_RUNS) { pending.push(`-${own.alias} ${own.missing}/${REMOVAL_RUNS}`); continue; }
    cut.push(block);
    delete owned[model];
    known.delete(model);
    removed.push(own.alias);
  }
  const blocks = [];
  for (const model of ids) {
    if (known.has(model)) continue;
    known.add(model);
    counted = true;
    if (names.has(model)) continue;
    let alias = model.slice('vibe/'.length);
    if (aliases.has(alias)) alias = model;
    if (aliases.has(alias)) continue;
    aliases.add(alias);
    const block = [VIBE_MARK, '[[models]]', `name = ${JSON.stringify(model)}`,
      `provider = ${JSON.stringify(provider)}`, `alias = ${JSON.stringify(alias)}`];
    blocks.push(block);
    owned[model] = { alias, digest: textDigest(block.join('\n')), missing: 0 };
    added.push(alias);
  }
  const change = [...added.map(a => '+' + a), ...removed.map(a => '-' + a)].join(',');
  if (dryRun) { parts.push(`${id}=${change ? `would-write(${change})` : `unchanged(${ids.length})`}`); return; }
  saved.known = [...known].sort();
  if (change) {
    const want = new Set(saved.expect?.want ?? []);
    const gone = new Set(saved.expect?.gone ?? []);
    for (const a of added) { want.add(a); gone.delete(a); }
    for (const a of removed) { gone.add(a); want.delete(a); }
    saved.expect = { want: [...want], gone: [...gone] };
  }
  if (change || counted) writeState(state);
  if (change) {
    let out = lines;
    for (const block of cut.sort((a, b) => b.start - a.start)) {
      // Take the blank line the script put before its block, too.
      const start = block.start > 0 && out[block.start - 1].trim() === '' ? block.start - 1 : block.start;
      out = [...out.slice(0, start), ...out.slice(block.end)];
    }
    while (out.length && out[out.length - 1] === '') out = out.slice(0, -1);
    for (const block of blocks) out = [...out, '', ...block];
    backupOnce(file);
    writeAtomic(file, join(out.join('\n') + '\n'));
  }
  if (saved.expect) {
    due.push({ id, change: change || 'retry', expect: saved.expect, commit: () => { delete saved.expect; } });
  } else {
    parts.push(pending.length ? `${id}=removal-pending(${pending.join(',')})` : `${id}=unchanged(${ids.length})`);
  }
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
    headers: key => ({ 'User-Agent': grokUserAgent(), Authorization: 'Bearer ' + key }),
    beforeRefresh: moveGrokCache,
    // Grok publishes its reloaded list after the RPC returns, so wait for the hub's IDs.
    confirmIds: true,
  },
];

const dryRun = process.argv.includes('--dry-run');
const parts = [];
const notes = [];
let failed = false;

async function main() {
  let locked = false;
  try {
    fs.mkdirSync(stateDir, { recursive: true });
    locked = lock();
    if (!locked) { parts.push('skip: another run holds the lock'); return 0; }
    const settings = readJson(path.join(t3Data, 'settings.json'), 'T3 settings');
    const instances = settings.providerInstances ?? {};
    const access = hubAccess();
    const state = readState();
    // Each due item reloads one instance; commit records what the confirmed reload settled.
    const due = [];
    for (const watch of WATCHES) {
      const id = watch.instanceId;
      const instance = instances[id];
      if (!instance || instance.enabled === false) { parts.push(`${id}=not-enabled`); continue; }
      let models;
      try {
        models = await fetchList(watch, access);
      } catch (err) {
        // Not an observation: state, including any pending removal count, stays as it was.
        parts.push(`${id}=fetch-failed(${describe(err)})`);
        continue;
      }
      const d = digest(models);
      const count = Object.keys(models).length;
      const saved = state[id];
      const item = change => ({
        id, change,
        before: watch.beforeRefresh && (() => watch.beforeRefresh(instance)),
        expect: watch.confirmIds ? { want: Object.keys(models) } : undefined,
        commit: () => { state[id] = { digest: d, models }; },
      });
      if (!saved) {
        // The hub may already list a model T3 lacks, so the first run reloads too.
        due.push(item(`first-run(${count})`));
        continue;
      }
      if (saved.digest === d) {
        if (saved.pendingRemoval) { delete saved.pendingRemoval; writeState(state); }
        parts.push(`${id}=unchanged(${count})`);
        continue;
      }
      const { added, removed } = compare(saved.models ?? {}, models);
      // Removal-only changes wait for 2 consecutive runs with the same list. When a list both
      // adds and removes, reload at once: the additions need it, and the removals ride along.
      if (!added.length) {
        const runs = saved.pendingRemoval?.digest === d ? saved.pendingRemoval.runs + 1 : 1;
        if (runs < REMOVAL_RUNS) {
          saved.pendingRemoval = { digest: d, runs };
          writeState(state);
          parts.push(`${id}=removal-pending(-${removed.join(',-')}; ${runs}/${REMOVAL_RUNS})`);
          continue;
        }
      }
      due.push(item([...added.map(m => '+' + m), ...removed.map(m => '-' + m)].join(',')));
    }
    await syncOpenCode(instances, access, state, due);
    await syncVibe(instances, access, state, due);
    if (dryRun) {
      for (const { id, change } of due) if (!parts.some(p => p.startsWith(id + '='))) parts.push(`${id}=would-refresh(${change})`);
    } else if (due.length) {
      await withT3(async rpc => {
        for (const { id, change, before, expect, commit } of due) {
          let restore;
          try {
            restore = before?.();
            await refreshInstance(rpc, id, expect);
            commit();
            writeState(state);
            parts.push(`${id}=refreshed(${change})`);
          } catch (err) {
            failed = true;
            restore?.();
            const label = describe(err);
            parts.push(label === 'refresh-unconfirmed' ? `${id}=refresh-unconfirmed(${change})`
              : `${id}=refresh-failed(${change}; ${label})`);
          }
        }
      }).catch(err => {
        failed = true;
        for (const { id, change } of due) {
          if (!parts.some(p => p.startsWith(id + '='))) parts.push(`${id}=refresh-failed(${change}; ${describe(err)})`);
        }
      });
    }
  } catch (err) {
    failed = true;
    parts.push(`error(${describe(err)})`);
  } finally {
    if (locked) fs.rmSync(lockPath, { force: true });
    log([...parts, ...notes].join(' '));
  }
  return failed ? 1 : 0;
}

process.exitCode = await main();
// Do not let a lingering socket keep the job alive.
setTimeout(() => process.exit(process.exitCode), 1000).unref();
