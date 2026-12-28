package piext

// jsAPIShim is injected into the isolated host runtime for
// @earendil-works/pi-coding-agent and @mariozechner/pi-coding-agent.
const jsAPIShim = `
import os from 'node:os';
import path from 'node:path';

const api = () => globalThis.__PIEXT_API__;
export const CONFIG_DIR_NAME = '.pi';
export const getAgentDir = () => process.env.PI_CODING_AGENT_DIR || path.join(os.homedir(), '.pi', 'agent');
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
export const defineTool = (spec) => spec;
export const convertToLlm = (messages) => Array.isArray(messages) ? messages : [];
export const estimateTokens = (value) => {
  const s = typeof value === 'string' ? value : JSON.stringify(value || '');
  return Math.ceil(s.length / 4);
};
export const calculateContextTokens = (usage) => {
  if (!usage || typeof usage !== 'object') return 0;
  if (typeof usage.totalTokens === 'number') return usage.totalTokens;
  return (Number(usage.input) || 0) + (Number(usage.output) || 0) + (Number(usage.cacheRead) || 0) + (Number(usage.cacheWrite) || 0);
};
export const buildSessionContext = (entries, leafId) => ({
  messages: Array.isArray(entries) ? entries.filter((e) => e && e.type === 'message' && e.message).map((e) => e.message) : [],
  thinkingLevel: 'off',
  model: null,
  leafId: leafId || null,
});
export const getMarkdownTheme = () => ({});
export const getSelectListTheme = () => ({});
export const getSettingsListTheme = () => ({});
export const parseFrontmatter = (raw) => {
  const text = String(raw || '').replace(/\r\n/g, '\n');
  if (!text.startsWith('---')) return { frontmatter: {}, body: text };
  const lines = text.split('\n');
  if (lines[0].trim() !== '---') return { frontmatter: {}, body: text };
  let endLine = -1;
  for (let i = 1; i < lines.length; i++) {
    const trimmed = lines[i].trimEnd();
    if (trimmed === '---' || trimmed === '...') { endLine = i; break; }
  }
  if (endLine < 0) return { frontmatter: {}, body: text };
  const frontmatter = {};
  const fmLines = lines.slice(1, endLine);
  for (let i = 0; i < fmLines.length; i++) {
    const line = fmLines[i];
    if (!line || line[0] === ' ' || line[0] === '\t' || line.trim().startsWith('#')) continue;
    const idx = line.indexOf(':');
    if (idx <= 0) continue;
    const key = line.slice(0, idx).trim();
    const rawVal = line.slice(idx + 1).trim();
    const header = rawVal.replace(/\s+#.*$/, '');
    if (/^[>|][+-]?[1-9]?$/.test(header) || /^[>|][1-9][+-]?$/.test(header)) {
      const style = header[0];
      const chomp = header.includes('-') ? '-' : (header.includes('+') ? '+' : '');
      const block = [];
      let j = i + 1;
      for (; j < fmLines.length; j++) {
        const next = fmLines[j];
        if (next.trim() === '') { block.push(''); continue; }
        if (next[0] !== ' ' && next[0] !== '\t') break;
        block.push(next);
      }
      i = j - 1;
      let minIndent = Infinity;
      for (const b of block) {
        if (b.trim() === '') continue;
        const m = b.match(/^[ \t]*/)[0].length;
        if (m < minIndent) minIndent = m;
      }
      if (!Number.isFinite(minIndent)) { frontmatter[key] = ''; continue; }
      const dedented = block.map((b) => (b.trim() === '' ? '' : b.slice(minIndent)));
      let trailing = 0;
      while (dedented.length > 0 && dedented[dedented.length - 1] === '') { dedented.pop(); trailing++; }
      let out = style === '|' ? dedented.join('\n') : dedented.join('\n').replace(/([^\n])\n([^\n \t])/g, '$1 $2');
      if (chomp === '+') out += '\n'.repeat(trailing + 1);
      frontmatter[key] = out;
    } else {
      frontmatter[key] = rawVal.replace(/^["']|["']$/g, '');
    }
  }
  return { frontmatter, body: lines.slice(endLine + 1).join('\n') };
};
export class AgentSession {}
export class SessionManager {
  constructor(id = 'headless-session') { this._id = id; this._entries = []; this._name = ''; }
  static inMemory() { return new SessionManager(); }
  static create() { return new SessionManager(); }
  static open() { return new SessionManager(); }
  static continueRecent() { return new SessionManager(); }
  getSessionId() { return this._id; }
  getCwd() { return process.env.PIEXT_WORKSPACE || process.cwd(); }
  getSessionDir() { return process.env.PIEXT_RUNTIME_DIR || ''; }
  getHeader() { return { id: this._id, cwd: this.getCwd(), version: 1 }; }
  getSessionName() { return this._name; }
  getEntries() { return this._entries.slice(); }
  getBranch() { return this._entries.slice(); }
  getLeafId() { return this._entries.length ? this._entries[this._entries.length - 1].id || null : null; }
  getLeafEntry() { return this._entries.length ? this._entries[this._entries.length - 1] : undefined; }
  getSessionFile() { return null; }
  appendEntry(entry) { if (entry) this._entries.push(entry); return this.getLeafId(); }
  appendCustomEntry(type, data) { const id = 'entry-' + (this._entries.length + 1); this._entries.push({ id, type: 'custom', customType: type, data }); return id; }
}
export class SettingsManager {
  static inMemory() { return new SettingsManager(); }
  static create() { return new SettingsManager(); }
  get() { return undefined; }
}
export class DefaultResourceLoader {}
export class DefaultPackageManager {}
export class ProjectTrustStore {}
export const createAgentSession = async () => { throw new Error('tier 3 unsupported: createAgentSession'); };
export const createCodemodeExtension = () => () => {};
export const createMcpExtension = () => () => {};
export const createToolSearchExtension = () => () => {};
export const createCodingTools = () => [];
export const createReadOnlyTools = () => [];
class HeadlessComponent {
  constructor(...args) { this._args = args; }
  render() { return []; }
  invalidate() {}
  dispose() {}
}
export class ToolExecutionComponent extends HeadlessComponent {}
export class AssistantMessageComponent extends HeadlessComponent {}
export class UserMessageComponent extends HeadlessComponent {}
export class CustomMessageComponent extends HeadlessComponent {}
export class FooterComponent extends HeadlessComponent {}
export class HeaderComponent extends HeadlessComponent {}
export class StatusBarComponent extends HeadlessComponent {}
export class BorderedLoader extends HeadlessComponent {}
export class DynamicBorder extends HeadlessComponent {}
export class Theme { fg(_k, t) { return String(t ?? ''); } bg(_k, t) { return String(t ?? ''); } bold(t) { return String(t ?? ''); } dim(t) { return String(t ?? ''); } }
export const keyHint = (k, label) => String(label || k || '');
export const formatToolCall = (name, args) => String(name || '') + '(' + JSON.stringify(args || {}) + ')';
export const DEFAULT_MAX_BYTES = 50 * 1024;
export const DEFAULT_MAX_LINES = 2000;
export const truncateHead = (text, opts = {}) => ({ content: String(text || '').slice(0, opts.maxBytes || DEFAULT_MAX_BYTES), truncated: false });
export const truncateTail = (text, opts = {}) => ({ content: String(text || '').slice(-(opts.maxBytes || DEFAULT_MAX_BYTES)), truncated: false });

export default {
  CONFIG_DIR_NAME,
  getAgentDir,
  ExtensionAPI,
  AbortSignal,
  exec,
  registerTool,
  registerCommand,
  on,
  events,
  tool,
  defineTool,
  convertToLlm,
  estimateTokens,
  calculateContextTokens,
  buildSessionContext,
  getMarkdownTheme,
  getSelectListTheme,
  getSettingsListTheme,
  parseFrontmatter,
  AgentSession,
  SessionManager,
  SettingsManager,
  DefaultResourceLoader,
  DefaultPackageManager,
  ToolExecutionComponent,
  AssistantMessageComponent,
  UserMessageComponent,
  CustomMessageComponent,
  FooterComponent,
  HeaderComponent,
  StatusBarComponent,
  BorderedLoader,
  DynamicBorder,
  Theme,
  keyHint,
  formatToolCall,
  DEFAULT_MAX_BYTES,
  DEFAULT_MAX_LINES,
  truncateHead,
  truncateTail,
  ProjectTrustStore,
  createAgentSession,
  createCodemodeExtension,
  createMcpExtension,
  createToolSearchExtension,
  createCodingTools,
  createReadOnlyTools,
};
`

// jsTUIShim provides a headless compatibility shim for @earendil-works/pi-tui
// and @mariozechner/pi-tui so Pi 1.8.0 extensions that import TUI components
// load cleanly without a terminal UI.
const jsTUIShim = `
export const stripTerminalSequences = (text) => String(text == null ? '' : text).replace(/\x1b\[[0-9;]*[a-zA-Z]/g, '');
export const visibleWidth = (text) => stripTerminalSequences(text).length;
export const truncateToWidth = (text, maxWidth, ellipsis = '...') => {
  const s = String(text == null ? '' : text);
  if (!maxWidth || maxWidth <= 0 || s.length <= maxWidth) return s;
  const cut = Math.max(0, maxWidth - ellipsis.length);
  return s.slice(0, cut) + ellipsis;
};
export const wrapTextWithAnsi = (text, width) => {
  const s = String(text == null ? '' : text);
  if (!width || width <= 0) return s.split('\n');
  const out = [];
  for (const line of s.split('\n')) {
    if (line.length <= width) { out.push(line); continue; }
    for (let i = 0; i < line.length; i += width) out.push(line.slice(i, i + width));
  }
  return out;
};
export const matchesKey = () => false;
export const isKeyRelease = () => false;
export const decodeKittyPrintable = () => null;
export const fuzzyMatch = (query, target) => {
  const q = String(query == null ? '' : query).toLowerCase();
  const t = String(target == null ? '' : target).toLowerCase();
  return { matched: t.includes(q), score: t.includes(q) ? 1 : 0 };
};
export const fuzzyFilter = (items, query, getText) => {
  const list = Array.isArray(items) ? items : [];
  const q = String(query == null ? '' : query).toLowerCase();
  if (!q) return list;
  return list.filter((item) => String(getText ? getText(item) : item).toLowerCase().includes(q));
};
export class Text {
  constructor(text = '', paddingX = 0, paddingY = 0) {
    this.text = String(text == null ? '' : text);
    this.paddingX = paddingX;
    this.paddingY = paddingY;
  }
  render() { return this.text.split('\n'); }
  invalidate() {}
}
export class Box {
  constructor(...args) { this.children = []; this.args = args; }
  addChild(child) { this.children.push(child); }
  removeChild(child) { this.children = this.children.filter((c) => c !== child); }
  clear() { this.children = []; }
  render() { return []; }
  invalidate() {}
}
export class Container {
  constructor() { this.children = []; }
  addChild(child) { this.children.push(child); }
  removeChild(child) { this.children = this.children.filter((c) => c !== child); }
  clear() { this.children = []; }
  render() { return []; }
  invalidate() {}
}
export class Markdown {
  constructor(text = '') { this.text = String(text == null ? '' : text); }
  render() { return this.text.split('\n'); }
  invalidate() {}
}
export class SelectList {
  constructor(items = []) { this.items = items; }
  render() { return []; }
  handleInput() {}
  invalidate() {}
}
export class SettingsList {
  constructor(items = []) { this.items = items; }
  render() { return []; }
  handleInput() {}
  invalidate() {}
}
export class Editor {
  constructor() { this.text = ''; }
  getText() { return this.text; }
  setText(text) { this.text = String(text == null ? '' : text); }
  render() { return []; }
  handleInput() {}
  invalidate() {}
}
export class Input {
  constructor() { this.value = ''; }
  getValue() { return this.value; }
  setValue(val) { this.value = String(val == null ? '' : val); }
  render() { return []; }
  handleInput() {}
  invalidate() {}
}
export class Spacer {
  constructor(lines = 1) { this.lines = lines; }
  render() { return Array(Math.max(0, Number(this.lines) || 0)).fill(''); }
  invalidate() {}
}
export class ScrollView {
  constructor(...args) { this.children = []; this.scrollOffset = 0; this.args = args; }
  addChild(child) { this.children.push(child); }
  removeChild(child) { this.children = this.children.filter((c) => c !== child); }
  clear() { this.children = []; }
  scrollTo(offset = 0) { this.scrollOffset = Math.max(0, Number(offset) || 0); }
  scrollBy(delta = 0) { this.scrollOffset = Math.max(0, this.scrollOffset + (Number(delta) || 0)); }
  getScrollOffset() { return this.scrollOffset; }
  render() { return []; }
  handleInput() {}
  invalidate() {}
}
export class TruncatedText extends Text {
  render() { return this.text ? [this.text.split('\n')[0]] : []; }
}
export class Loader {
  constructor(...args) { this.args = args; }
  start() {}
  stop() {}
  setMessage() {}
  render() { return []; }
  invalidate() {}
}
export class CancellableLoader extends Loader {
  cancel() {}
}
export class Image {
  constructor(...args) { this.args = args; }
  render() { return []; }
  invalidate() {}
}
export class ProcessTerminal {
  constructor() { this.columns = 80; this.rows = 24; }
  start() {}
  stop() {}
  write() {}
}
export class TUI {
  constructor(terminal) { this.terminal = terminal || new ProcessTerminal(); this.children = []; }
  addChild(child) { this.children.push(child); }
  removeChild(child) { this.children = this.children.filter((c) => c !== child); }
  requestRender() {}
  start() {}
  stop() {}
}
export const Key = new Proxy({
  up: 'up', down: 'down', left: 'left', right: 'right',
  enter: 'enter', return: 'return', escape: 'escape', tab: 'tab',
  space: 'space', backspace: 'backspace', delete: 'delete',
  home: 'home', end: 'end', pageUp: 'pageUp', pageDown: 'pageDown',
  ctrl: (k) => 'ctrl+' + String(k || ''),
  alt: (k) => 'alt+' + String(k || ''),
  shift: (k) => 'shift+' + String(k || ''),
  ctrlShift: (k) => 'ctrl+shift+' + String(k || ''),
}, {
  get(target, prop) {
    if (prop in target) return target[prop];
    return typeof prop === 'string' ? prop : '';
  },
});
export default {
  stripTerminalSequences,
  visibleWidth,
  truncateToWidth,
  wrapTextWithAnsi,
  matchesKey,
  isKeyRelease,
  decodeKittyPrintable,
  fuzzyMatch,
  fuzzyFilter,
  Text,
  TruncatedText,
  Box,
  Container,
  Markdown,
  SelectList,
  SettingsList,
  Editor,
  Input,
  Spacer,
  ScrollView,
  Loader,
  CancellableLoader,
  Image,
  ProcessTerminal,
  TUI,
  Key,
};
`

// jsAIShim provides a compatibility shim for @earendil-works/pi-ai (and /compat).
const jsAIShim = `
export const createAssistantMessageEventStream = () => ({
  push() {},
  end() {},
  [Symbol.asyncIterator]: async function* () {},
});
export const isContextOverflow = () => false;
export const streamSimple = async () => { throw new Error('tier 3 unsupported: pi-ai streamSimple'); };
export const stream = async () => { throw new Error('tier 3 unsupported: pi-ai stream'); };
export const completeSimple = async () => { throw new Error('tier 3 unsupported: pi-ai completeSimple'); };
export const complete = async () => { throw new Error('tier 3 unsupported: pi-ai complete'); };
export default {
  createAssistantMessageEventStream,
  isContextOverflow,
  streamSimple,
  stream,
  completeSimple,
  complete,
};
`

// jsAgentCoreShim provides a compatibility shim for @earendil-works/pi-agent-core.
const jsAgentCoreShim = `
export const agentLoop = async () => { throw new Error('tier 3 unsupported: pi-agent-core agentLoop'); };
export default { agentLoop };
`

// jsTypeBoxShim provides a lightweight JSON Schema builder fallback when a Pi
// package imports "typebox" or "@sinclair/typebox" as a peer dependency that is
// not installed in node_modules.
const jsTypeBoxShim = `
const OPTIONAL = Symbol('piext.typebox.optional');
function merge(base, opts) {
  return opts && typeof opts === 'object' ? Object.assign({}, base, opts) : base;
}
const typeTarget = {
  Object(properties, opts) {
    const props = {};
    const required = [];
    if (properties && typeof properties === 'object') {
      for (const [key, schema] of Object.entries(properties)) {
        if (schema && typeof schema === 'object' && schema[OPTIONAL]) {
          const copy = Object.assign({}, schema);
          delete copy[OPTIONAL];
          props[key] = copy;
        } else {
          props[key] = schema;
          required.push(key);
        }
      }
    }
    const out = merge({ type: 'object', properties: props }, opts);
    if (required.length > 0 && !out.required) out.required = required;
    return out;
  },
  String(opts) { return merge({ type: 'string' }, opts); },
  Number(opts) { return merge({ type: 'number' }, opts); },
  Integer(opts) { return merge({ type: 'integer' }, opts); },
  Boolean(opts) { return merge({ type: 'boolean' }, opts); },
  Null(opts) { return merge({ type: 'null' }, opts); },
  Any(opts) { return merge({}, opts); },
  Unknown(opts) { return merge({}, opts); },
  Never(opts) { return merge({ not: {} }, opts); },
  Array(items, opts) { return merge({ type: 'array', items }, opts); },
  Tuple(items, opts) { return merge({ type: 'array', items }, opts); },
  Optional(schema) {
    const out = schema && typeof schema === 'object' ? Object.assign({}, schema) : { type: 'string' };
    out[OPTIONAL] = true;
    return out;
  },
  Readonly(schema) { return schema && typeof schema === 'object' ? Object.assign({}, schema) : {}; },
  Literal(value, opts) { return merge({ const: value }, opts); },
  Union(anyOf, opts) { return merge({ anyOf: Array.isArray(anyOf) ? anyOf : [] }, opts); },
  Intersect(allOf, opts) { return merge({ allOf: Array.isArray(allOf) ? allOf : [] }, opts); },
  Enum(enumObj, opts) {
    const values = Array.isArray(enumObj) ? enumObj : (enumObj && typeof enumObj === 'object' ? Object.values(enumObj) : []);
    return merge({ enum: values }, opts);
  },
  Record(_key, value, opts) { return merge({ type: 'object', additionalProperties: value }, opts); },
  Partial(schema, opts) {
    const out = schema && typeof schema === 'object' ? Object.assign({}, schema) : { type: 'object' };
    delete out.required;
    return merge(out, opts);
  },
  Required(schema, opts) {
    const out = schema && typeof schema === 'object' ? Object.assign({}, schema) : { type: 'object' };
    if (out.properties && typeof out.properties === 'object') out.required = Object.keys(out.properties);
    return merge(out, opts);
  },
  Pick(schema, keys, opts) {
    const props = {};
    const keyList = Array.isArray(keys) ? keys : [];
    for (const k of keyList) {
      if (schema && schema.properties && k in schema.properties) props[k] = schema.properties[k];
    }
    return merge({ type: 'object', properties: props }, opts);
  },
  Omit(schema, keys, opts) {
    const omit = new Set(Array.isArray(keys) ? keys : []);
    const props = {};
    if (schema && schema.properties) {
      for (const [k, v] of Object.entries(schema.properties)) {
        if (!omit.has(k)) props[k] = v;
      }
    }
    return merge({ type: 'object', properties: props }, opts);
  },
  Ref(id, opts) { return merge({ $ref: id }, opts); },
  Recursive(fn, opts) { return merge(typeof fn === 'function' ? fn({ $ref: '#' }) : { type: 'object' }, opts); },
};
export const Type = new Proxy(typeTarget, {
  get(obj, prop) {
    if (prop in obj) return obj[prop];
    if (typeof prop === 'string') return (opts) => merge({ type: 'object' }, opts);
    return undefined;
  },
});
export const Kind = Symbol.for('TypeBox.Kind');
export const OptionalKind = OPTIONAL;
export default { Type, Kind, OptionalKind };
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

const noopTheme = new Proxy({
  name: 'headless',
  fg(_color, text) { return String(text == null ? '' : text); },
  bg(_color, text) { return String(text == null ? '' : text); },
  bold(text) { return String(text == null ? '' : text); },
  italic(text) { return String(text == null ? '' : text); },
  underline(text) { return String(text == null ? '' : text); },
  strikethrough(text) { return String(text == null ? '' : text); },
  dim(text) { return String(text == null ? '' : text); },
  inverse(text) { return String(text == null ? '' : text); },
  getFgAnsi() { return ''; },
  getBgAnsi() { return ''; },
  getColorMode() { return 'none'; },
}, {
  get(obj, prop) {
    if (prop in obj) return obj[prop];
    if (typeof prop === 'string') return (...args) => (args.length > 0 ? String(args[args.length - 1] ?? '') : '');
    return undefined;
  },
});

class HeadlessUnsupportedError extends Error {
  constructor(surface, detail) {
    const msg = detail
      ? 'UNSUPPORTED_IN_HEADLESS: ' + surface + ' (' + detail + ')'
      : 'UNSUPPORTED_IN_HEADLESS: ' + surface + ' is unavailable in headless mode';
    super(msg);
    this.name = 'HeadlessUnsupportedError';
    this.code = 'UNSUPPORTED_IN_HEADLESS';
    this.surface = surface;
  }
}

function createHeadlessUI(overrides) {
  const base = Object.assign({
    hasUI: false,
    isHeadless: true,
    notify(message, type) {
      return rpc('notify', {
        message: String(message == null ? '' : message),
        type: type ? String(type) : undefined,
      }).catch(() => ({ ok: false }));
    },
    async confirm() {
      warn('ui.confirm', 3, 'UNSUPPORTED_IN_HEADLESS: interactive UI unavailable in headless mode');
      return false;
    },
    async select() {
      warn('ui.select', 3, 'UNSUPPORTED_IN_HEADLESS: interactive UI unavailable in headless mode');
      return undefined;
    },
    async input() {
      warn('ui.input', 3, 'UNSUPPORTED_IN_HEADLESS: interactive UI unavailable in headless mode');
      return undefined;
    },
    async editor() {
      warn('ui.editor', 3, 'UNSUPPORTED_IN_HEADLESS: interactive UI unavailable in headless mode');
      return undefined;
    },
    async custom() {
      warn('ui.custom', 3, 'UNSUPPORTED_IN_HEADLESS: interactive UI unavailable in headless mode');
      return undefined;
    },
    setStatus() {},
    setWidget() {},
    setWorkingMessage() {},
    setTitle() {},
    setFooter() {},
    setHeader() {},
    setEditorText() {},
    getEditorText() { return ''; },
    pasteToEditor() {},
    addAutocompleteProvider() {},
    setEditorComponent() {},
    getEditorComponent() { return undefined; },
    setToolsExpanded() {},
    getToolsExpanded() { return false; },
    onTerminalInput() { return () => {}; },
    rerenderMessage() {},
    refreshTranscript() {},
    getLinkClicksAvailable() { return false; },
    theme: noopTheme,
    getAllThemes() { return Promise.resolve([]); },
    getTheme() { return Promise.resolve(undefined); },
    setTheme() { return Promise.resolve({ success: false, error: 'UNSUPPORTED_IN_HEADLESS: UI not available' }); },
  }, overrides || {});
  return new Proxy(base, {
    get(obj, prop) {
      if (prop in obj) return obj[prop];
      if (typeof prop === 'symbol' || prop === 'then' || prop === 'toJSON') return undefined;
      if (typeof prop === 'string') {
        return () => {
          warn('ui.' + prop, 3, 'UNSUPPORTED_IN_HEADLESS: ui.' + prop + ' is unavailable in headless mode');
          return undefined;
        };
      }
      return undefined;
    },
  });
}

const headlessUI = createHeadlessUI();

const flags = new Map();
const target = {
  name: NAME,
  cwd: WORKSPACE,
  permissions: PERMISSIONS,
  events,
  AbortSignal: globalThis.AbortSignal,
  getActiveTools() { return Array.from(tools.keys()); },
  getAllTools() { return toolMetadata(); },
  getCommands() { return commandMetadata(); },
  setActiveTools() { return undefined; },
  registerFlag(name, spec) { flags.set(String(name || ''), spec && spec.default); },
  getFlag(name) { return flags.get(String(name || '')); },
  registerShortcut() {
    warn('registerShortcut', 3, 'shortcut registration is unsupported and was ignored');
    return () => {};
  },
  appendEntry() {
    warn('appendEntry', 3, 'session appendEntry is unsupported and was ignored');
  },
  sendMessage() {
    warn('sendMessage', 3, 'sendMessage is unsupported and was ignored');
  },
  sendUserMessage() {
    warn('sendUserMessage', 3, 'sendUserMessage is unsupported and was ignored');
  },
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
  ui: headlessUI,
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
      try { return mod.stripTypeScriptTypes(code, { mode: 'transform' }); } catch (_) {}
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

function shimPathForSpecifier(spec) {
  if (spec === '@earendil-works/pi-coding-agent' || spec.startsWith('@earendil-works/pi-coding-agent/') ||
      spec === '@mariozechner/pi-coding-agent' || spec.startsWith('@mariozechner/pi-coding-agent/')) {
    return path.join(RUNTIME_DIR, 'shim.mjs');
  }
  if (spec === '@earendil-works/pi-tui' || spec.startsWith('@earendil-works/pi-tui/') ||
      spec === '@mariozechner/pi-tui' || spec.startsWith('@mariozechner/pi-tui/')) {
    return path.join(RUNTIME_DIR, 'tui-shim.mjs');
  }
  if (spec === '@earendil-works/pi-ai' || spec.startsWith('@earendil-works/pi-ai/') ||
      spec === '@mariozechner/pi-ai' || spec.startsWith('@mariozechner/pi-ai/')) {
    return path.join(RUNTIME_DIR, 'ai-shim.mjs');
  }
  if (spec === '@earendil-works/pi-agent-core' || spec.startsWith('@earendil-works/pi-agent-core/') ||
      spec === '@mariozechner/pi-agent-core' || spec.startsWith('@mariozechner/pi-agent-core/')) {
    return path.join(RUNTIME_DIR, 'agent-core-shim.mjs');
  }
  return null;
}

function isTypeBoxSpecifier(spec) {
  return spec === 'typebox' || spec.startsWith('typebox/') ||
    spec === '@sinclair/typebox' || spec.startsWith('@sinclair/typebox/');
}

let moduleHooksRegistered = false;
async function registerModuleHooks() {
  if (moduleHooksRegistered) return;
  moduleHooksRegistered = true;

  if (globalThis.Bun && typeof globalThis.Bun.plugin === 'function') {
    const [apiMod, tuiMod, aiMod, coreMod, typeboxMod] = await Promise.all([
      import(pathToFileURL(path.join(RUNTIME_DIR, 'shim.mjs')).href),
      import(pathToFileURL(path.join(RUNTIME_DIR, 'tui-shim.mjs')).href),
      import(pathToFileURL(path.join(RUNTIME_DIR, 'ai-shim.mjs')).href),
      import(pathToFileURL(path.join(RUNTIME_DIR, 'agent-core-shim.mjs')).href),
      import(pathToFileURL(path.join(RUNTIME_DIR, 'typebox-shim.mjs')).href),
    ]);
    const entryReq = Module.createRequire(ENTRY || __filename);
    const hasPackage = (spec) => {
      try { entryReq.resolve(spec); return true; } catch (_) { return false; }
    };
    const asExports = (mod) => Object.assign({}, mod);
    await globalThis.Bun.plugin({
      name: 'piext-peer-shims',
      setup(build) {
        for (const spec of ['@earendil-works/pi-coding-agent', '@mariozechner/pi-coding-agent']) {
          build.module(spec, () => ({ exports: asExports(apiMod), loader: 'object' }));
        }
        for (const spec of ['@earendil-works/pi-tui', '@mariozechner/pi-tui']) {
          build.module(spec, () => ({ exports: asExports(tuiMod), loader: 'object' }));
        }
        for (const spec of ['@earendil-works/pi-ai', '@earendil-works/pi-ai/compat', '@mariozechner/pi-ai', '@mariozechner/pi-ai/compat']) {
          build.module(spec, () => ({ exports: asExports(aiMod), loader: 'object' }));
        }
        for (const spec of ['@earendil-works/pi-agent-core', '@mariozechner/pi-agent-core']) {
          build.module(spec, () => ({ exports: asExports(coreMod), loader: 'object' }));
        }
        for (const spec of ['typebox', '@sinclair/typebox']) {
          if (!hasPackage(spec)) {
            build.module(spec, () => ({ exports: asExports(typeboxMod), loader: 'object' }));
          }
        }
      },
    });
    return;
  }

  if (typeof Module.registerHooks === 'function') {
    const { fileURLToPath } = require('node:url');
    Module.registerHooks({
      resolve(specifier, context, nextResolve) {
        const shim = shimPathForSpecifier(specifier);
        if (shim) {
          return { url: pathToFileURL(shim).href, shortCircuit: true };
        }
        if (isTypeBoxSpecifier(specifier)) {
          try { return nextResolve(specifier, context); }
          catch (_) {
            return { url: pathToFileURL(path.join(RUNTIME_DIR, 'typebox-shim.mjs')).href, shortCircuit: true };
          }
        }
        try {
          return nextResolve(specifier, context);
        } catch (err) {
          if (specifier.startsWith('.') && context && context.parentURL && context.parentURL.startsWith('file://')) {
            const parentDir = path.dirname(fileURLToPath(context.parentURL));
            const base = path.resolve(parentDir, specifier);
            for (const candidate of [base + '.ts', base + '.mts', base + '.js', base + '.mjs', path.join(base, 'index.ts'), path.join(base, 'index.js')]) {
              if (fs.existsSync(candidate) && fs.statSync(candidate).isFile()) {
                return { url: pathToFileURL(candidate).href, shortCircuit: true };
              }
            }
          }
          throw err;
        }
      },
      load(url, context, nextLoad) {
        if (url.startsWith('file://')) {
          const filePath = fileURLToPath(url);
          const ext = path.extname(filePath).toLowerCase();
          if (ext === '.ts' || ext === '.mts' || ext === '.cts') {
            const raw = fs.readFileSync(filePath, 'utf8');
            const stripped = stripTypes(raw);
            const format = ext === '.cts' ? 'commonjs' : 'module';
            return { format, source: stripped, shortCircuit: true };
          }
        }
        return nextLoad(url, context);
      },
    });
  }
}

async function loadExtension(entry) {
  await registerModuleHooks();
  const extension = path.extname(entry).toLowerCase();
  if (extension === '.cjs' || extension === '.cts') {
    const realRequire = Module.createRequire(entry);
    return realRequire(entry);
  }
  const url = pathToFileURL(entry).href;
  return await import(url);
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

function baseContext(controller, extra) {
  const ctx = Object.assign({
    cwd: WORKSPACE,
    pi: api,
    signal: controller.signal,
    hasUI: false,
    ui: createHeadlessUI(),
    isProjectTrusted() { return true; },
    isIdle() { return true; },
    hasPendingMessages() { return false; },
    model: null,
    modelRegistry: { getAvailable() { return []; }, find() { return null; } },
    sessionManager: {
      getSessionId() { return 'headless-' + String(process.pid); },
      getCwd() { return WORKSPACE; },
      getSessionDir() { return RUNTIME_DIR; },
      getHeader() { return { id: 'headless-' + String(process.pid), cwd: WORKSPACE, version: 1 }; },
      getSessionName() { return ''; },
      getEntries() { return []; },
      getBranch() { return []; },
      getLeafId() { return null; },
      getLeafEntry() { return undefined; },
      getSessionFile() { return null; },
      appendEntry() { return null; },
      appendCustomEntry() { return null; },
    },
  }, extra || {});
  if (!ctx.ui || typeof ctx.ui !== 'object') {
    ctx.ui = createHeadlessUI();
  }
  return ctx;
}

function parseParamNames(fn) {
  try {
    const src = Function.prototype.toString.call(fn).replace(/\/\*[\s\S]*?\*\//g, '').replace(/\/\/[^\n]*/g, '');
    const m = src.match(/^[^(]*\(([^)]*)\)/);
    if (!m) return [];
    const inner = m[1].trim();
    if (!inner) return [];
    return inner.split(',').map((part) => part.trim().replace(/^\.\.\./, '').split('=')[0].split(':')[0].trim());
  } catch (_) {
    return [];
  }
}

function isUIContextTypeError(err) {
  if (!(err instanceof TypeError)) return false;
  const msg = String(err.message || '');
  return /\b(?:ui|ctx|theme|setStatus|setWidget|notify|confirm|select|input|custom|editor)\b/i.test(msg) ||
    /Cannot read propert/i.test(msg) ||
    /undefined is not an object/i.test(msg);
}

async function invokeTool(payload) {
  const name = String(payload.name || '');
  const tool = tools.get(name);
  if (!tool) throw new Error('unknown tool: ' + name);
  const args = payload.args && typeof payload.args === 'object' ? payload.args : {};
  const callId = payload.callId || ('call-' + Date.now());
  const controller = abortController();
  const updates = [];
  const onUpdate = (update) => {
    updates.push(update);
    const list = hooks.get('tool_execution_update') || [];
    for (const handler of list) {
      try { handler({ tool: name, update, event: 'tool_execution_update' }, baseContext(controller)); }
      catch (err) { warn('tool_execution_update', 0, String(err && err.message || err)); }
    }
  };
  const toolUI = createHeadlessUI();
  const context = baseContext(controller, { ui: toolUI, onUpdate, callId });

  const params = parseParamNames(tool.execute);
  const arity = tool.arity;
  const callFive = () => tool.execute(callId, args, controller.signal, onUpdate, context);
  const callFour = () => tool.execute(callId, args, onUpdate, context);
  const callThree = () => tool.execute(callId, args, context);
  const callTwo = () => tool.execute(args, context);

  let primary = callFive;
  let fallbacks = [];
  if (arity >= 5) {
    primary = callFive;
    fallbacks = [callFour, callTwo];
  } else if (arity === 4) {
    const p3 = (params[2] || '').toLowerCase();
    const p4 = (params[3] || '').toLowerCase();
    if ((p4.includes('ctx') || p4.includes('context')) && !p3.includes('sig') && !p3.includes('abort')) {
      primary = callFour;
      fallbacks = [callFive, callTwo];
    } else {
      primary = callFive;
      fallbacks = [callFour, callTwo];
    }
  } else if (arity === 3) {
    const p3 = (params[2] || '').toLowerCase();
    if (p3.includes('ctx') || p3.includes('context')) {
      primary = callThree;
      fallbacks = [callFive, callTwo];
    } else {
      primary = callFive;
      fallbacks = [callThree, callTwo];
    }
  } else if (arity === 2) {
    const p1 = (params[0] || '').toLowerCase();
    const p2 = (params[1] || '').toLowerCase();
    if (p2.includes('ctx') || p2.includes('context')) {
      primary = callTwo;
      fallbacks = [callFive];
    } else if (/^(?:_?id|callid|toolcallid|_)$/.test(p1)) {
      primary = callFive;
      fallbacks = [callTwo];
    } else {
      primary = callTwo;
      fallbacks = [callFive];
    }
  } else {
    primary = callTwo;
    fallbacks = [callFive];
  }

  let result;
  let lastErr = null;
  try {
    result = await primary();
  } catch (err) {
    lastErr = err;
    if (err instanceof HeadlessUnsupportedError) {
      throw err;
    }
    if (updates.length === 0 && isUIContextTypeError(err)) {
      let recovered = false;
      for (const alt of fallbacks) {
        try {
          result = await alt();
          recovered = true;
          lastErr = null;
          break;
        } catch (altErr) {
          lastErr = altErr;
          if (altErr instanceof HeadlessUnsupportedError) {
            throw altErr;
          }
        }
      }
      if (!recovered && lastErr) {
        if (isUIContextTypeError(lastErr)) {
          throw new HeadlessUnsupportedError('ctx.ui', String(lastErr.message || lastErr));
        }
        throw lastErr;
      }
    } else {
      throw err;
    }
  }
  return { result, updates, carrier: 'pi_extension', untrusted_source: true };
}

function normalizeCommandArgs(raw) {
  if (typeof raw === 'string') return raw;
  if (Array.isArray(raw)) return raw.map((x) => String(x == null ? '' : x)).join(' ');
  if (raw && typeof raw === 'object') {
    if (typeof raw.args === 'string') return raw.args;
    if (typeof raw.raw === 'string') return raw.raw;
    if (typeof raw.input === 'string') return raw.input;
    if (typeof raw.text === 'string') return raw.text;
    const keys = Object.keys(raw);
    if (keys.length === 0) return '';
    return keys.map((k) => '--' + k + ' ' + String(raw[k] ?? '')).join(' ');
  }
  return '';
}

function resolveCommandArg(rawArgs) {
  if (rawArgs === undefined || rawArgs === null) return '';
  if (typeof rawArgs === 'string') return rawArgs;
  if (typeof rawArgs === 'object' && !Array.isArray(rawArgs)) {
    const keys = Object.keys(rawArgs);
    if (keys.length === 0) return '';
    if (keys.length === 1 && (keys[0] === 'args' || keys[0] === 'raw' || keys[0] === 'text') && typeof rawArgs[keys[0]] === 'string') {
      return rawArgs[keys[0]];
    }
    return rawArgs;
  }
  return normalizeCommandArgs(rawArgs);
}

async function invokeCommand(payload) {
  const name = String(payload.name || '');
  const command = commands.get(name);
  if (!command) throw new Error('unknown command: ' + name);
  const primaryArg = resolveCommandArg(payload.args);
  const controller = abortController();
  const notifications = [];
  const baseUI = api.ui;
  const cmdUI = createHeadlessUI({
    notify(message, type) {
      notifications.push({ message: String(message == null ? '' : message), type: type ? String(type) : 'info' });
      return baseUI.notify(message, type);
    },
  });
  const context = baseContext(controller, { ui: cmdUI });
  const runWith = async (argVal) => {
    if (command.arity >= 2) return await command.handler(argVal, context);
    if (command.arity === 1) return await command.handler(argVal);
    return await command.handler();
  };
  let res;
  try {
    res = await runWith(primaryArg);
  } catch (err) {
    if (err instanceof TypeError && typeof primaryArg !== 'string') {
      res = await runWith(normalizeCommandArgs(payload.args));
    } else {
      throw err;
    }
  }
  if ((res === undefined || res === null) && notifications.length > 0) {
    return {
      ok: true,
      message: notifications.map((n) => n.message).join('\n'),
      notifications,
    };
  }
  return res;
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
    const context = baseContext(controller, { event });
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

function classifyPeerIncompatibility(err) {
  const msg = String(err && err.message || err || '');
  const bunMatch = msg.match(/Export named ['"]([^'"]+)['"] not found in module ['"](@(?:earendil-works|mariozechner)\/pi-[^'"]+)['"]/);
  if (bunMatch) {
    return {
      tier: 3,
      export: bunMatch[1],
      module: bunMatch[2],
      reason: 'requires Tier-3 Pi API export "' + bunMatch[1] + '" from ' + bunMatch[2] + ' (unsupported in headless harness)',
    };
  }
  const nodeMatch = msg.match(/The requested module ['"](@(?:earendil-works|mariozechner)\/pi-[^'"]+)['"] does not provide an export named ['"]([^'"]+)['"]/);
  if (nodeMatch) {
    return {
      tier: 3,
      export: nodeMatch[2],
      module: nodeMatch[1],
      reason: 'requires Tier-3 Pi API export "' + nodeMatch[2] + '" from ' + nodeMatch[1] + ' (unsupported in headless harness)',
    };
  }
  return null;
}

async function main() {
  let exported;
  try { exported = await loadExtension(ENTRY); }
  catch (err) {
    const incompat = classifyPeerIncompatibility(err);
    if (incompat) {
      process.stdout.write('PIEXT_INCOMPATIBLE ' + JSON.stringify(incompat) + '\n');
      process.exit(0);
      return;
    }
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
