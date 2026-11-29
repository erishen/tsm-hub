#!/usr/bin/env node
// 轻量 MCP fetch server —— 替代已丢失的 fetch-mcp-server.cjs。
// 标准 JSON-RPC 2.0 over newline-delimited stdio（对齐 agent-httpd mcp.c 协议）：
//   initialize → notifications/initialized → tools/list → tools/call
// 暴露单个工具 fetch_url（url, max_bytes?），用已随包提供的 node-fetch。
// 安全：仅 http/https；拒绝私网/回环（SSRF 防护，与 tsm-hub fetch_url 语义一致）。

const fetch = require('node-fetch');
const readline = require('readline');

const SERVER_INFO = { name: 'fetch-mcp-server', version: '1.0.0' };
const PROTOCOL_VERSION = '2025-06-18';

const TOOL = {
  name: 'fetch_url',
  description: '抓取一个 http(s) URL 的文本内容（拒绝内网/回环地址）。',
  inputSchema: {
    type: 'object',
    properties: {
      url: { type: 'string', description: 'http(s) URL' },
      max_bytes: { type: 'number', description: '最大返回字节（默认 16384，上限 1048576）' },
    },
    required: ['url'],
  },
};

function isPrivateHost(hostname) {
  const h = (hostname || '').toLowerCase();
  if (h === 'localhost' || h === '::1' || h === '0.0.0.0') return true;
  if (h.endsWith('.localhost') || h.endsWith('.local')) return true;
  // IPv4 私网/回环/链路本地
  const m = h.match(/^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/);
  if (m) {
    const a = parseInt(m[1], 10), b = parseInt(m[2], 10);
    if (a === 10 || a === 127 || (a === 192 && b === 168) ||
        (a === 172 && b >= 16 && b <= 31) || a === 169) return true;
  }
  return false;
}

async function fetchUrl(args) {
  const url = String((args && args.url) || '');
  const maxBytes = Math.min(parseInt((args && args.max_bytes) || 16384, 10) || 16384, 1048576);
  let u;
  try { u = new URL(url); } catch (e) { return 'error: invalid URL'; }
  if (u.protocol !== 'http:' && u.protocol !== 'https:') return 'error: only http/https allowed';
  if (isPrivateHost(u.hostname)) return 'error: private/internal addresses not allowed';
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 15000);
  try {
    const res = await fetch(url, {
      signal: controller.signal,
      redirect: 'follow',
      headers: { 'User-Agent': 'tsm-hub-fetch-mcp/1.0' },
    });
    const buf = await res.buffer();
    const slice = buf.slice(0, maxBytes);
    const truncated = buf.length > maxBytes ? '\n...[truncated]' : '';
    return `[status ${res.status}]\n${slice.toString('utf8')}${truncated}`;
  } catch (e) {
    return 'error: ' + (e && e.message ? e.message : String(e));
  } finally {
    clearTimeout(timer);
  }
}

function reply(id, result) {
  process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id, result }) + '\n');
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on('line', async (line) => {
  let msg;
  try { msg = JSON.parse(line); } catch (e) { return; }
  const id = msg.id === undefined ? null : msg.id;
  const method = msg.method || '';
  if (method === 'initialize') {
    reply(id, {
      protocolVersion: PROTOCOL_VERSION,
      capabilities: { tools: {} },
      serverInfo: SERVER_INFO,
    });
  } else if (method === 'notifications/initialized') {
    // 通知无 id，无需回复
  } else if (method === 'tools/list') {
    reply(id, { tools: [TOOL] });
  } else if (method === 'tools/call') {
    const name = (msg.params && msg.params.name) || '';
    let text;
    if (name !== 'fetch_url') text = 'error: unknown tool ' + name;
    else {
      const args = (msg.params && msg.params.arguments) || {};
      text = await fetchUrl(args);
    }
    reply(id, { content: [{ type: 'text', text }] });
  } else {
    process.stdout.write(JSON.stringify({
      jsonrpc: '2.0', id,
      error: { code: -32601, message: 'method not found' },
    }) + '\n');
  }
});
