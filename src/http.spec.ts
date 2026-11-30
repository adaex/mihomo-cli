import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import type { AddressInfo } from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, it } from 'node:test';

import { createHttpClient, createHttpError, isHttpsUrl } from './http.js';
import { writeStubExecutable } from './test-support/stub-bin.js';

describe('isHttpsUrl：降级守卫的 scheme 判据（URL 解析，非 startsWith）', () => {
  it('小写与大写 https 均判定为 https', () => {
    assert.equal(isHttpsUrl('https://example.com/sub?token=x'), true);
    assert.equal(isHttpsUrl('HTTPS://example.com/sub'), true);
    assert.equal(isHttpsUrl('Https://Example.com/sub'), true);
  });

  it('http 明文、其他 scheme 与非法 URL 返回 false', () => {
    assert.equal(isHttpsUrl('http://example.com'), false);
    assert.equal(isHttpsUrl('ftp://example.com'), false);
    assert.equal(isHttpsUrl(''), false);
    assert.equal(isHttpsUrl('not a url'), false);
  });
});

describe('createHttpError：HTTP 错误的统一形态', () => {
  it('message 为 HTTP <status>，JSON 错误体解析进 response.data', () => {
    const body = JSON.stringify({
      message: 'API rate limit exceeded for 203.0.113.7.',
      documentation_url: 'https://docs.github.com/rest/overview/resources-in-the-rest-api#rate-limiting',
    });
    const error = createHttpError(403, body);
    assert.equal(error.message, 'HTTP 403');
    assert.equal(error.response.status, 403);
    assert.equal(error.response.data?.message, 'API rate limit exceeded for 203.0.113.7.');
  });

  it('错误体非 JSON 或超 64KB 截断后非合法 JSON 时 response.data 缺失', () => {
    assert.equal(createHttpError(502, '<html>Bad Gateway</html>').response.data, undefined);
    const bigJson = `{"msg":"${'y'.repeat(200 * 1024)}"}`;
    assert.equal(createHttpError(500, bigJson).response.data, undefined);
  });
});

describe('createHttpClient（curl 统一传输与安全边界）', () => {
  const servers: http.Server[] = [];

  const startServer = (handler: http.RequestListener): Promise<string> =>
    new Promise(resolve => {
      const server = http.createServer(handler);
      servers.push(server);
      server.listen(0, '127.0.0.1', () => {
        resolve(`http://127.0.0.1:${(server.address() as AddressInfo).port}`);
      });
    });

  afterEach(() => Promise.all(servers.splice(0).map(s => new Promise<void>(r => s.close(() => r())))));

  it('跟随重定向并提取最终响应的头与多字节正文', async () => {
    const base = await startServer((req, res) => {
      if (req.url === '/redirect') {
        res.writeHead(302, { location: '/final', 'subscription-userinfo': 'upload=1; total=2' });
        res.end();
        return;
      }
      res.writeHead(200, { 'content-type': 'text/plain; charset=utf-8', 'subscription-userinfo': 'upload=10; total=100' });
      res.end('\uFEFF订阅🌐');
    });
    const client = createHttpClient({ timeout: 10_000 });
    const response = await client.get(`${base}/redirect`);
    assert.equal(response.data, '\uFEFF订阅🌐');
    assert.equal(response.headers.get('subscription-userinfo'), 'upload=10; total=100');
  });

  it('4xx 抛 HTTP <status> 并带 response.data', async () => {
    const base = await startServer((_req, res) => {
      res.writeHead(403, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ message: 'API rate limit exceeded', documentation_url: 'https://docs.github.com/rest/rate-limit' }));
    });
    const client = createHttpClient({ timeout: 10_000 });
    await assert.rejects(client.get(`${base}/releases`), e => {
      const err = e as Error & { response?: { status?: number; data?: { message?: string } } };
      assert.equal(err.message, 'HTTP 403');
      assert.equal(err.response?.status, 403);
      assert.equal(err.response?.data?.message, 'API rate limit exceeded');
      return true;
    });
  });

  it('重定向环在超过 20 跳上限时中止', async () => {
    const base = await startServer((_req, res) => {
      res.writeHead(302, { location: '/loop' });
      res.end();
    });
    const client = createHttpClient({ timeout: 10_000 });
    await assert.rejects(client.get(`${base}/loop`), /重定向次数超过 20/);
  });

  it('https→http 降级重定向被 --proto-redir =https 拦截且错误消息脱敏 URL token', async () => {
    const fakeBin = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-http-curl-'));
    const origPath = process.env.PATH;
    writeStubExecutable(
      path.join(fakeBin, 'curl'),
      `
for arg in "$@"; do
  if [ "$prev" = "--proto-redir" ] && [ "$arg" = "=https" ]; then
    echo 'curl: (1) Protocol "http" disabled (in redirect)' >&2
    exit 1
  fi
  prev="$arg"
done
exit 0
`,
    );
    process.env.PATH = `${fakeBin}:${origPath}`;
    try {
      const client = createHttpClient({ timeout: 5_000 });
      await assert.rejects(client.get('https://airport.example.com/sub?token=SECRETTOKEN1234567890'), e => {
        const message = (e as Error).message;
        assert.match(message, /非 https/);
        assert.doesNotMatch(message, /SECRETTOKEN1234567890/);
        assert.match(message, /token=\*\*\*/);
        return true;
      });
    } finally {
      process.env.PATH = origPath;
      fs.rmSync(fakeBin, { recursive: true, force: true });
    }
  });

  it('声明 Content-Length 超 50MB 上限：中止并报响应体过大', async () => {
    const base = await startServer((_req, res) => {
      res.writeHead(200, { 'content-length': String(51 * 1024 * 1024) });
      res.end('tiny');
    });
    const client = createHttpClient({ timeout: 10_000 });
    await assert.rejects(client.get(`${base}/big`), /响应体过大/);
  });

  it('分块传输无 Content-Length：流式计数超过 50MB 即终止子进程并报错', async () => {
    const base = await startServer((_req, res) => {
      res.writeHead(200);
      res.end(Buffer.alloc(52 * 1024 * 1024, 0x61));
    });
    const client = createHttpClient({ timeout: 30_000 });
    await assert.rejects(client.get(`${base}/chunked`), /响应体超过大小上限/);
  });

  it('错误体超过 64KB：截断保留前 64KB 诊断前缀，不丢失 JSON 消息也不升级为大小错误', async () => {
    const jsonPart = JSON.stringify({ message: 'Upstream quota exceeded' });
    const paddedBody = `${jsonPart}${' '.repeat(120 * 1024)}`;
    const base = await startServer((_req, res) => {
      res.writeHead(403, { 'content-type': 'application/json' });
      res.end(paddedBody);
    });
    const client = createHttpClient({ timeout: 10_000 });
    await assert.rejects(client.get(`${base}/err-json`), e => {
      const err = e as Error & { response?: { status?: number; data?: { message?: string } } };
      assert.equal(err.message, 'HTTP 403');
      assert.equal(err.response?.status, 403);
      assert.equal(err.response?.data?.message, 'Upstream quota exceeded');
      return true;
    });
  });

  it('请求超时翻译为可读超时消息，外部 signal 中止保持原始 AbortError', async () => {
    const base = await startServer(() => {
      /* 挂起不响应 */
    });
    const client = createHttpClient({ timeout: 300 });
    await assert.rejects(client.get(`${base}/hang`), /请求超时/);

    const external = new AbortController();
    external.abort();
    await assert.rejects(client.get(`${base}/sub`, { signal: external.signal }), e => {
      assert.equal((e as Error).name, 'AbortError');
      return true;
    });
  });
});
