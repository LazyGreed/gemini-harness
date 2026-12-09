package piext

// jsAPIShim is injected into the isolated host runtime. Both supported Pi
// package aliases resolve to this module.
const jsAPIShim = `
const api = () => globalThis.__PIEXT_API__;
export const ExtensionAPI = class ExtensionAPI {};
export const AbortSignal = globalThis.AbortSignal;
export const exec = (...args) => api().exec(...args);
export const registerTool = (...args) => api().registerTool(...args);
export const registerCommand = (...args) => api().registerCommand(...args);
export const on = (...args) => api().on(...args);
export const events = {
  on: (...args) => api().events.on(...args),
  once: (...args) => api().events.once(...args),
  off: (...args) => api().events.off(...args),
  emit: (...args) => api().events.emit(...args),
};
export const tool = (spec) => spec;
export default { ExtensionAPI, AbortSignal, exec, registerTool, registerCommand, on, events, tool };
`

// jsHostHarness loads one extension, exposes its registered surface to the Go
// runtime, and bridges Tier 1/Tier 2 APIs. It intentionally contains no
// template literals so it can be embedded as a Go raw string.
const jsHostHarness = `
const fs = require('node:fs');
const path = require('node:path');
const http = require('node:http');
const crypto = require('node:crypto');
const Module = require('node:module');
const { pathToFileURL } = require('node:url');

const ENTRY = process.env.PIEXT_ENTRY || '';
const NAME = process.env.PIEXT_NAME || 'extension';
const TOKEN = process.env.PIEXT_TOKEN || '';
const RPC_URL = process.env.PIEXT_RPC_URL || '';
const RPC_SOCKET = process.env.PIEXT_RPC_SOCKET || '';
const HOST_SOCKET = process.env.PIEXT_HOST_SOCKET || '';
const WORKSPACE = process.env.PIEXT_WORKSPACE || process.cwd();
const RUNTIME_DIR = process.env.PIEXT_RUNTIME_DIR || __dirname;
let PERMISSIONS = {};
try { PERMISSIONS = JSON.parse(process.env.PIEXT_PERMISSIONS || '{}'); } catch (_) {}

const TIER3_HOOKS = new Set(['context', 'context_with_system', 'before_provider_headers', 'model_select', 'compaction']);
const TIER2_HOOKS = new Set([
  'tool_execution_start', 'tool_call', 'tool_execution_update', 'tool_result', 'tool_execution_end',
  'session_start', 'session_shutdown',
]);
const TIER3_METHODS = [
  'registerTuiComponent', 'registerComponent', 'registerEntryRenderer', 'registerMessageRenderer',
  'registerTheme', 'registerWidget', 'setEditorComponent', 'registerProvider', 'registerModel',
  'registerPanel', 'registerCommandPalette',
];

const warnings = [];
function warn(event, tier, message) {
  warnings.push({ event, tier, message });
}

class EventEmitter {
  constructor() { this.handlers = new Map(); }
  on(name, fn) {
    if (typeof fn !== 'function') return () => {};
    const list = this.handlers.get(name) || [];
    list.push(fn);
    this.handlers.set(name, list);
    return () => this.off(name, fn);
  }
  once(name, fn) {
    const wrapped = (...args) => { this.off(name, wrapped); return fn(...args); };
    return this.on(name, wrapped);
  }
  off(name, fn) {
    const list = this.handlers.get(name);
    if (!list) return;
    this.handlers.set(name, list.filter((item) => item !== fn));
  }
  emit(name, ...args) {
    const list = this.handlers.get(name) || [];
    for (const fn of list.slice()) {
      try { fn(...args); } catch (err) { warn(name, 0, String(err && err.message || err)); }
    }
  }
}

const events = new EventEmitter();
const tools = new Map();
const commands = new Map();
const hooks = new Map();

function addHook(name, fn) {
  const list = hooks.get(name) || [];
  list.push(fn);
  hooks.set(name, list);
  return () => {
    const current = hooks.get(name) || [];
    hooks.set(name, current.filter((item) => item !== fn));
  };
}

function rpc(action, args) {
  return new Promise((resolve, reject) => {
    const payload = Buffer.from(JSON.stringify({ action, args: args || {} }));
    const headers = {
      'Content-Type': 'application/json',
      'Content-Length': payload.length,
      'X-Piext-Token': TOKEN,
    };
    const onResponse = (res) => {
      const chunks = [];
      res.on('data', (chunk) => chunks.push(chunk));
      res.on('end', () => {
        let data;
        try { data = JSON.parse(Buffer.concat(chunks).toString('utf8')); }
        catch (err) { reject(new Error('invalid harness rpc response: ' + err.message)); return; }
        if (!data.ok) { reject(new Error(data.error || 'harness rpc failed')); return; }
        resolve(data.result);
      });
    };
    const req = RPC_SOCKET
      ? http.request({ socketPath: RPC_SOCKET, path: '/rpc', method: 'POST', headers }, onResponse)
      : http.request(RPC_URL, { method: 'POST', headers }, onResponse);
    req.on('error', reject);
    req.end(payload);
  });
}

function rejectTier3(feature) {
  warn(feature, 3, 'unsupported by the Gemini Harness Pi compatibility layer');
  return Promise.reject(new Error('tier 3 unsupported: ' + feature));
}

const target = {
  name: NAME,
  cwd: WORKSPACE,
  permissions: PERMISSIONS,
  events,
  AbortSignal: globalThis.AbortSignal,
  on(event, handler) {
    if (typeof handler !== 'function') throw new TypeError('pi.on requires a handler function');
    if (TIER3_HOOKS.has(event)) {
      warn(event, 3, 'hook is unsupported and was not registered');
      return () => {};
    }
    if (!TIER2_HOOKS.has(event)) {
      warn(event, 0, 'unknown hook registered without a harness bridge');
    }
    return addHook(event, handler);
  },
  registerTool(spec) {
    if (!spec || typeof spec !== 'object') throw new TypeError('registerTool requires a tool object');
    const name = String(spec.name || '').trim();
    if (!name) throw new TypeError('registerTool requires a name');
    const execute = spec.execute || spec.handler || spec.run;
    if (typeof execute !== 'function') throw new TypeError('tool ' + name + ' requires an execute handler');
    tools.set(name, {
      name,
      description: spec.description || spec.label || '',
      parameters: spec.parameters || spec.inputSchema || spec.schema || { type: 'object', properties: {} },
      execute,
      arity: execute.length,
    });
    return name;
  },
  registerCommand(first, second) {
    let name = '';
    let spec = {};
    if (typeof first === 'string') {
      name = first;
      spec = second && typeof second === 'object' ? second : {};
      if (typeof second === 'function') spec = { handler: second };
    } else if (first && typeof first === 'object') {
      spec = first;
      name = String(first.name || '').trim();
    }
    if (!name) throw new TypeError('registerCommand requires a name');
    const handler = spec.handler || spec.run || spec.execute || spec.command;
    if (typeof handler !== 'function') throw new TypeError('command ' + name + ' requires a handler');
    commands.set(name, { name, description: spec.description || '', handler, arity: handler.length });
    return name;
  },
  async exec(command, args, options) {
    if (args && typeof args === 'object' && !Array.isArray(args)) {
      options = args;
      args = [];
    }
    options = options || {};
    return rpc('exec', {
      command,
      args: Array.isArray(args) ? args : [],
      cwd: options.cwd,
      timeout_sec: options.timeout_sec,
      stdin: options.stdin,
    });
  },
  ui: {
    notify(message) { return rpc('notify', { message: String(message == null ? '' : message) }); },
    confirm() { return rejectTier3('ui.confirm'); },
    select() { return rejectTier3('ui.select'); },
    input() { return rejectTier3('ui.input'); },
    editor() { return rejectTier3('ui.editor'); },
  },
};
for (const method of TIER3_METHODS) {
  target[method] = () => {
    warn(method, 3, 'registration is unsupported and was ignored');
    return false;
  };
}
const api = new Proxy(target, {
  get(obj, prop) {
    if (prop in obj) return obj[prop];
    if (typeof prop === 'string') {
      warn(prop, 0, 'unknown ExtensionAPI member ignored');
      return () => false;
    }
    return undefined;
  },
});
globalThis.__PIEXT_API__ = api;
globalThis.__PIEXT_SHIM__ = {
  ExtensionAPI: class ExtensionAPI {},
  AbortSignal: globalThis.AbortSignal,
  default: api,
  exec: (...args) => api.exec(...args),
  registerTool: (...args) => api.registerTool(...args),
  registerCommand: (...args) => api.registerCommand(...args),
  on: (...args) => api.on(...args),
  events,
  tool: (spec) => spec,
};

function stripTypes(code) {
  if (globalThis.Bun && typeof globalThis.Bun.Transpiler === 'function') {
    try { return new globalThis.Bun.Transpiler({ loader: 'ts' }).transformSync(code); } catch (_) {}
  }
  try {
    const mod = require('node:module');
    if (typeof mod.stripTypeScriptTypes === 'function') {
      return mod.stripTypeScriptTypes(code, { mode: 'strip' });
    }
  } catch (_) {}
  return naiveStrip(code);
}

function naiveStrip(code) {
  code = code.replace(/^\s*import\s+type\s+[^;]+;?\s*$/gm, '');
  code = code.replace(/^\s*export\s+type\s+[^;]+;?\s*$/gm, '');
  code = code.replace(/\binterface\s+[A-Za-z_$][\w$]*(?:\s+extends\s+[^{]+)?\s*\{[^}]*\}/g, '');
  code = code.replace(/^\s*type\s+[A-Za-z_$][\w$]*\s*=\s*[^;]+;?\s*$/gm, '');
  code = code.replace(/\s+as\s+[A-Za-z_$][\w$.<>\[\]|& ]*(?=[,;)\]\n])/g, '');
  code = code.replace(/\)\s*:\s*[A-Za-z_$][\w$.<>\[\]|& ]*\s*\{/g, ') {');
  code = code.replace(/:\s*[A-Za-z_$][\w$.<>\[\]|& ]*(?=[=,);{])/g, '');
  return code;
}

function resolveSpecifier(spec, dir, shimURL) {
  if (spec === '@earendil-works/pi-coding-agent' || spec.startsWith('@earendil-works/pi-coding-agent/')) return shimURL;
  if (spec === '@mariozechner/pi-coding-agent' || spec.startsWith('@mariozechner/pi-coding-agent/')) return shimURL;
  if (spec.startsWith('node:') || spec.startsWith('data:') || spec.startsWith('file:')) return spec;
  if (spec.startsWith('.')) return pathToFileURL(path.resolve(dir, spec)).href;
  if (path.isAbsolute(spec)) return pathToFileURL(spec).href;
  try {
    const resolved = require.resolve(spec, { paths: [dir, process.cwd()] });
    if (path.isAbsolute(resolved)) return pathToFileURL(resolved).href;
  } catch (_) {}
  return spec;
}

function rewriteESM(code, entry) {
  const dir = path.dirname(entry);
  const shimURL = pathToFileURL(path.join(RUNTIME_DIR, 'shim.mjs')).href;
  return code.replace(/(\bfrom\s*|\bimport\s*\(\s*|\bimport\s*)(['"])([^'"]+)\2/g, (match, prefix, quote, spec) => {
    return prefix + quote + resolveSpecifier(spec, dir, shimURL) + quote;
  });
}

function isAlias(spec) {
  return spec === '@earendil-works/pi-coding-agent' || spec.startsWith('@earendil-works/pi-coding-agent/') ||
    spec === '@mariozechner/pi-coding-agent' || spec.startsWith('@mariozechner/pi-coding-agent/');
}

async function loadExtension(entry) {
  const extension = path.extname(entry).toLowerCase();
  const isTS = extension === '.ts' || extension === '.mts' || extension === '.cts';
  let source = fs.readFileSync(entry, 'utf8');
  if (isTS) source = stripTypes(source);
  const esm = extension === '.mjs' || extension === '.mts' ||
    (extension !== '.cjs' && extension !== '.cts' &&
      /\bexport\s+(default|const|function|async|class|let|var)\b/.test(source));
  if (esm) {
    const transformed = rewriteESM(source, entry);
    const url = 'data:text/javascript;base64,' + Buffer.from(transformed, 'utf8').toString('base64');
    return await import(url);
  }
  const mod = new Module(entry, module);
  mod.filename = entry;
  mod.paths = Module._nodeModulePaths(path.dirname(entry));
  const realRequire = Module.createRequire(entry);
  mod.require = (spec) => isAlias(spec) ? globalThis.__PIEXT_SHIM__ : realRequire(spec);
  mod._compile(source, entry);
  return mod.exports;
}

function pickActivate(exported) {
  const candidates = [
    exported,
    exported && exported.activate,
    exported && exported.default,
    exported && exported.default && exported.default.activate,
    exported && exported.default && exported.default.default,
  ];
  for (const candidate of candidates) {
    if (typeof candidate === 'function') return candidate;
  }
  return null;
}

function toolMetadata() {
  return Array.from(tools.values()).map((tool) => ({
    name: tool.name,
    description: tool.description,
    input_schema: tool.parameters,
  }));
}

function commandMetadata() {
  return Array.from(commands.values()).map((command) => ({
    name: command.name,
    description: command.description,
  }));
}

function abortController() {
  if (typeof AbortController === 'function') return new AbortController();
  return { signal: undefined, abort() {} };
}

async function invokeTool(payload) {
  const name = String(payload.name || '');
  const tool = tools.get(name);
  if (!tool) throw new Error('unknown tool: ' + name);
  const args = payload.args && typeof payload.args === 'object' ? payload.args : {};
  const controller = abortController();
  const updates = [];
  const onUpdate = (update) => {
    updates.push(update);
    const list = hooks.get('tool_execution_update') || [];
    for (const handler of list) {
      try { handler({ tool: name, update, event: 'tool_execution_update' }, { cwd: WORKSPACE, pi: api, signal: controller.signal }); }
      catch (err) { warn('tool_execution_update', 0, String(err && err.message || err)); }
    }
  };
  const context = { cwd: WORKSPACE, pi: api, signal: controller.signal, onUpdate, callId: payload.callId || '' };
  let result;
  if (tool.arity >= 2) {
    result = await tool.execute(payload.callId || ('call-' + Date.now()), args, controller.signal, onUpdate, context);
  } else {
    result = await tool.execute(args, context);
  }
  return { result, updates };
}

async function invokeCommand(payload) {
  const name = String(payload.name || '');
  const command = commands.get(name);
  if (!command) throw new Error('unknown command: ' + name);
  const args = payload.args && typeof payload.args === 'object' ? payload.args : {};
  const controller = abortController();
  const context = { cwd: WORKSPACE, pi: api, signal: controller.signal };
  if (command.arity >= 2) return await command.handler(args, context);
  if (command.arity === 1) return await command.handler(args);
  return await command.handler();
}

function extractContentText(content) {
  if (typeof content === 'string') return { ok: true, text: content };
  if (Array.isArray(content)) {
    const parts = [];
    for (const block of content) {
      if (typeof block === 'string') {
        parts.push(block);
      } else if (block && typeof block === 'object' && typeof block.text === 'string' && (!block.type || block.type === 'text')) {
        parts.push(block.text);
      }
    }
    if (parts.length > 0 || content.length === 0) {
      return { ok: true, text: parts.join('\n') };
    }
  }
  return { ok: false, text: '' };
}

function applyHookReturn(decision, value) {
  if (value === undefined || value === null) return;
  decision.value = value;
  if (value === false) {
    decision.block = true;
    decision.reason = decision.reason || 'blocked by extension';
    return;
  }
  if (typeof value !== 'object') return;
  if (value.block === true || value.action === 'block') {
    decision.block = true;
    decision.reason = value.reason || value.message || 'blocked by extension';
  }
  const nextArgs = (value.args && typeof value.args === 'object')
    ? value.args
    : (value.input && typeof value.input === 'object' ? value.input : null);
  if (nextArgs) {
    decision.args = nextArgs;
    decision.has_args = true;
  }
  if (Object.prototype.hasOwnProperty.call(value, 'result')) {
    decision.result = value.result;
    decision.has_result = true;
    decision.from_content = false;
  } else if (Object.prototype.hasOwnProperty.call(value, 'content') && value.content !== undefined && value.content !== null) {
    const extracted = extractContentText(value.content);
    decision.result = extracted.ok ? extracted.text : value.content;
    decision.has_result = true;
    decision.from_content = true;
  }
  if (value.redact === true || value.action === 'redact') decision.redacted = true;
}

async function invokeHook(payload) {
  const event = String(payload.event || '');
  const list = hooks.get(event) || [];
  const decision = {
    block: false, reason: '', has_args: false, has_result: false, from_content: false, redacted: false,
    args: undefined, result: undefined, value: undefined, warnings: [],
  };
  for (const handler of list) {
    const controller = abortController();
    const context = { cwd: WORKSPACE, pi: api, signal: controller.signal, event };
    const eventObject = Object.assign({}, payload.payload || {}, { event, signal: controller.signal });
    try {
      const value = handler.length >= 2 ? await handler(eventObject, context) : await handler(eventObject);
      applyHookReturn(decision, value);
    } catch (err) {
      decision.warnings.push({ event, tier: 0, message: String(err && err.message || err) });
    }
  }
  return decision;
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let size = 0;
    req.on('data', (chunk) => {
      size += chunk.length;
      if (size > 8 * 1024 * 1024) { reject(new Error('rpc body too large')); req.destroy(); return; }
      chunks.push(chunk);
    });
    req.on('end', () => resolve(Buffer.concat(chunks).toString('utf8')));
    req.on('error', reject);
  });
}

function tokenMatches(header) {
  const given = Buffer.from(String(header || ''));
  const expected = Buffer.from(TOKEN);
  if (given.length !== expected.length) return false;
  return crypto.timingSafeEqual(given, expected);
}

function send(res, status, payload) {
  res.writeHead(status, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(payload));
}

const server = http.createServer(async (req, res) => {
  if (req.method !== 'POST' || req.url !== '/rpc') { send(res, 404, { ok: false, error: 'not found' }); return; }
  if (!tokenMatches(req.headers['x-piext-token'])) { send(res, 403, { ok: false, error: 'forbidden' }); return; }
  let body;
  try { body = JSON.parse(await readBody(req)); }
  catch (err) { send(res, 400, { ok: false, error: String(err && err.message || err) }); return; }
  try {
    switch (body.action) {
      case 'invoke_tool': {
        const result = await invokeTool(body.payload || {});
        send(res, 200, { ok: true, result });
        return;
      }
      case 'invoke_command': {
        const result = await invokeCommand(body.payload || {});
        send(res, 200, { ok: true, result });
        return;
      }
      case 'hook': {
        const result = await invokeHook(body.payload || {});
        send(res, 200, { ok: true, result });
        return;
      }
      case 'event': {
        events.emit(String(body.payload && body.payload.name || ''), body.payload && body.payload.payload);
        send(res, 200, { ok: true, result: { ok: true } });
        return;
      }
      case 'shutdown': {
        send(res, 200, { ok: true, result: { ok: true } });
        setTimeout(() => process.exit(0), 20);
        return;
      }
      default:
        send(res, 200, { ok: false, error: 'unknown action' });
    }
  } catch (err) {
    send(res, 200, { ok: false, error: String(err && err.message || err) });
  }
});

async function main() {
  let exported;
  try { exported = await loadExtension(ENTRY); }
  catch (err) {
    process.stderr.write('failed to load extension: ' + String(err && err.stack || err) + '\n');
    process.exit(1);
    return;
  }
  const activate = pickActivate(exported);
  if (!activate) {
    process.stderr.write('extension does not export an activate function\n');
    process.exit(1);
    return;
  }
  try { await activate(api); }
  catch (err) {
    process.stderr.write('extension activation failed: ' + String(err && err.stack || err) + '\n');
    process.exit(1);
    return;
  }
  if (HOST_SOCKET) {
    try { fs.unlinkSync(HOST_SOCKET); } catch (_) {}
    server.listen(HOST_SOCKET, () => {
      process.stdout.write('PIEXT_READY ' + JSON.stringify({
        tools: toolMetadata(), commands: commandMetadata(), hooks: Array.from(hooks.keys()), warnings,
      }) + '\n');
    });
  } else {
    server.listen(0, '127.0.0.1', () => {
      process.stdout.write('PIEXT_READY ' + JSON.stringify({
        port: server.address().port, tools: toolMetadata(), commands: commandMetadata(),
        hooks: Array.from(hooks.keys()), warnings,
      }) + '\n');
    });
  }
}

main().catch((err) => {
  process.stderr.write('extension host failure: ' + String(err && err.stack || err) + '\n');
  process.exit(1);
});
`
