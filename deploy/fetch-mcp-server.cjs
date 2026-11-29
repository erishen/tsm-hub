#!/usr/bin/env node
// 轻量 MCP fetch server —— 替代已丢失的 fetch-mcp-server.cjs。
// 标准 JSON-RPC 2.0 over newline-delimited stdio（对齐 agent-httpd mcp.c 协议）：
//   initialize → notifications/initialized → tools/list → tools/call
// 暴露单个工具 fetch_url（url, max_bytes?），用已随包提供的 node-fetch。
//
// SSRF 防护要点（审计后加固）：
//   - 拒绝 userinfo、非 http(s)、私网/特殊用途 IP（含 IPv6 与数字型主机）
//   - 逐跳手动跟随重定向，每跳重新校验；DNS 解析结果被 pin 到 agent，避免重绑定
//   - 流式读取并按 max_bytes 截断，不再先读完整响应
//   - 错误信息不回显 URL，避免 user:pass@host 之类凭据进入 LLM 上下文

const fetch = require('node-fetch');
const net = require('net');
const dns = require('dns').promises;
const http = require('http');
const https = require('https');
const readline = require('readline');

const SERVER_INFO = { name: 'fetch-mcp-server', version: '1.1.0' };
const PROTOCOL_VERSION = '2025-06-18';
class SafeError extends Error {
  constructor(code) { super(code); this.safe = true; }
}

const MAX_HOPS = 3;
const DEFAULT_MAX_BYTES = 16384;
const HARD_MAX_BYTES = 1048576;
const TIMEOUT_MS = 15000;

const TOOL = {
  name: 'fetch_url',
  description: '抓取一个公网 http(s) URL 的文本内容（拒绝内网/回环/元数据地址）。',
  inputSchema: {
    type: 'object',
    properties: {
      url: { type: 'string', description: 'http(s) URL' },
      max_bytes: { type: 'number', description: '最大返回字节（默认 16384，上限 1048576）' },
    },
    required: ['url'],
  },
};

// 公网 IP 判定：返回 false 表示必须拒绝（私网/回环/保留/多播/未指定）
function isPublicIP(ip) {
  const fam = net.isIP(ip);
  if (!fam) return false;
  if (fam === 4) {
    const b = ip.split('.').map(Number);
    if (b[0] === 0 || b[0] === 10 || b[0] === 127) return false;
    if (b[0] === 169 && b[1] === 254) return false;
    if (b[0] === 172 && b[1] >= 16 && b[1] <= 31) return false;
    if (b[0] === 192 && b[1] === 168) return false;
    if (b[0] === 100 && b[1] >= 64 && b[1] <= 127) return false; // CGNAT
    if (b[0] === 192 && b[1] === 0 && b[2] === 0) return false;  // IETF protocol assignments
    if (b[0] === 198 && (b[1] === 18 || b[1] === 19)) return false; // benchmarking
    if (b[0] >= 224) return false; // multicast + reserved
    return true;
  }
  // IPv6：映射 IPv4 走上面判定；其余默认拒绝私有/特殊段
  const v = ip.toLowerCase();
  if (v.startsWith('::ffff:')) return isPublicIP(v.slice(7));
  if (v === '::1' || v === '::' || v === '[::1]') return false;
  if (/^f[cd]/.test(v)) return false;          // fc00::/7 unique local
  if (/^fe[89ab]/.test(v)) return false;       // fe80::/10 link-local
  if (v.startsWith('2001:db8')) return false;  // documentation
  if (v.startsWith('::ffff')) return false;
  return true; // global unicast
}

function validateURL(u) {
  if (u.protocol !== 'http:' && u.protocol !== 'https:') throw new SafeError('bad_protocol');
  if (u.username || u.password) throw new SafeError('userinfo_not_allowed');
  const h = u.hostname.toLowerCase().replace(/^\[|\]$/g, '');
  if (h === 'localhost' || h.endsWith('.localhost') || h.endsWith('.local') ||
      h.endsWith('.internal')) throw new SafeError('bad_host');
  // 数字型主机（2130706433 / 0x7f000001 / 0177.0.0.1）或 IP 字面量一律拒绝
  if (net.isIP(h) || /^[0-9xXa-fA-F.]+$/.test(h)) throw new SafeError('literal_host_not_allowed');
}

// 解析一次并固定 IP：node-fetch 用自定义 lookup，避免校验后再解析造成 DNS rebinding
async function pinnedAgent(u) {
  let addrs;
  try { addrs = await dns.lookup(u.hostname, { all: true }); }
  catch (e) { throw new SafeError('dns_failed'); }
  const good = addrs.filter((a) => isPublicIP(a.address));
  if (good.length === 0) throw new SafeError('private_target');
  const chosen = good[0];
  const lookup = (_host, _opts, cb) => cb(null, chosen.address, chosen.family);
  return u.protocol === 'https:'
    ? new https.Agent({ lookup })
    : new http.Agent({ lookup });
}

async function fetchUrl(args) {
  const rawURL = String((args && args.url) || '');
  let maxBytes = parseInt((args && args.max_bytes) || DEFAULT_MAX_BYTES, 10);
  if (!Number.isFinite(maxBytes) || maxBytes < 1) maxBytes = DEFAULT_MAX_BYTES;
  maxBytes = Math.min(maxBytes, HARD_MAX_BYTES);

  let current;
  try { current = new URL(rawURL); }
  catch (e) { return 'error: invalid URL'; }

  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), TIMEOUT_MS);
  try {
    for (let hop = 0; hop <= MAX_HOPS; hop++) {
      validateURL(current);
      const agent = await pinnedAgent(current);
      const res = await fetch(current.href, {
        method: 'GET',
        agent,
        redirect: 'manual',
        signal: controller.signal,
        headers: { 'User-Agent': 'tsm-hub-fetch-mcp/1.1', Accept: 'text/plain,*/*' },
      });

      const loc = res.headers.get('location');
      if (res.status >= 300 && res.status < 400 && loc) {
        if (hop === MAX_HOPS) { await res.body?.cancel?.(); throw new SafeError('too_many_redirects'); }
        current = new URL(loc, current.href);
        if (res.body) { try { await res.body.cancel?.(); } catch (e) { /* drain best effort */ } }
        continue;
      }

      if (!res.body) return `[status ${res.status}]\n(empty body)`;
      const reader = res.body.getReader ? res.body.getReader() : null;
      const parts = [];
      let size = 0;
      if (reader) {
        for (;;) {
          const { done, value } = await reader.read();
          if (done) break;
          size += value.length;
          if (size > maxBytes) {
            try { await reader.cancel(); } catch (e) { /* ignore */ }
            throw new SafeError('response_too_large');
          }
          parts.push(Buffer.from(value));
        }
      } else {
        // 老的 node-fetch v2 流
        for await (const chunk of res.body) {
          size += chunk.length;
          if (size > maxBytes) { res.body.destroy(); throw new SafeError('response_too_large'); }
          parts.push(Buffer.from(chunk));
        }
      }
      const body = Buffer.concat(parts).toString('utf8');
      return `[status ${res.status}]\n${body}`;
    }
    throw new SafeError('too_many_redirects');
  } catch (e) {
    // 不回显 e.message：node-fetch 的报错通常带完整 URL（可能含凭据）
    const kind = (e && e.name === 'AbortError') ? 'timeout'
      : (e && e.safe ? e.message : 'fetch_failed');
    return 'error: ' + kind;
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
