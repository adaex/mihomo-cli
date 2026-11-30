import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { StringDecoder } from 'node:string_decoder';

import { VERSION } from './constants.js';
import { buildCurlSpawnEnv } from './curl-spawn.js';
import { formatBytes } from './format.js';
import { trackChildProcess } from './lifecycle.js';
import { lastCurlErrorLine, maskUrl } from './text.js';
import type { HttpClient, HttpClientOptions, HttpResponse } from './types.js';

const MAX_RESPONSE_BYTES = 50 * 1024 * 1024;
const MAX_REDIRECTS = 20;
const MAX_ERROR_BODY_BYTES = 64 * 1024;

let headerTmpSeq = 0;

export function isHttpsUrl(url: string): boolean {
  try {
    return new URL(url).protocol === 'https:';
  } catch {
    return false;
  }
}

/**
 * 构造带响应载荷的 HTTP 错误（订阅下载与内核版本查询共用）：
 * message 为 `HTTP <status>`，`response.data` 为限量摘录后尽力解析的 JSON 错误体。
 */
export function createHttpError(status: number, bodyText: string): Error & { response: { status: number; data?: Record<string, unknown> } } {
  const error = new Error(`HTTP ${status}`) as Error & { response: { status: number; data?: Record<string, unknown> } };
  error.response = { status };
  try {
    error.response.data = JSON.parse(bodyText.slice(0, MAX_ERROR_BODY_BYTES)) as Record<string, unknown>;
  } catch {
    /* 非 JSON 错误体忽略，保留 HTTP 状态码即可 */
  }
  return error;
}

function parseFinalHttpHeaders(rawHeaders: string): { status: number | null; headers: Headers } {
  const headers = new Headers();
  const blocks = rawHeaders
    .split(/\r?\n\r?\n/)
    .map(b => b.trim())
    .filter(b => b.startsWith('HTTP/'));
  const lastBlock = blocks.at(-1);
  if (!lastBlock) return { status: null, headers };

  const lines = lastBlock.split(/\r?\n/);
  const statusMatch = lines[0]?.match(/^HTTP\/\S+\s+(\d{3})\b/);
  const status = statusMatch ? Number.parseInt(statusMatch[1], 10) : null;
  for (let i = 1; i < lines.length; i++) {
    const idx = lines[i].indexOf(':');
    if (idx > 0) {
      headers.append(lines[i].slice(0, idx).trim(), lines[i].slice(idx + 1).trim());
    }
  }
  return { status, headers };
}

function makeAbortError(): Error {
  const err = new Error('This operation was aborted');
  err.name = 'AbortError';
  return err;
}

function declaredSizeError(bytes: number): Error {
  return new Error(`响应体过大（${formatBytes(bytes)}，上限 ${formatBytes(MAX_RESPONSE_BYTES)}）`);
}

export function createHttpClient(options: HttpClientOptions = {}): HttpClient {
  const { timeout = 60_000 } = options;

  return {
    async get(url: string, config?: { signal?: AbortSignal; proxy?: string | null; timeout?: number }): Promise<HttpResponse> {
      if (config?.signal?.aborted) {
        throw makeAbortError();
      }
      if (!/^https?:/i.test(url.trim())) {
        throw new Error(`不支持的 URL 协议: ${maskUrl(url)}`);
      }

      const effectiveTimeoutMs = config?.timeout ?? timeout;
      const maxTimeSec = Math.max(1, Math.ceil(effectiveTimeoutMs / 1000));
      const connectTimeoutSec = Math.min(10, maxTimeSec);
      const httpsInitial = isHttpsUrl(url);
      const headerFile = path.join(os.tmpdir(), `mihomo-cli-hdr-${process.pid}-${headerTmpSeq++}.tmp`);

      const args = [
        '-sS',
        '--location',
        '--max-redirs',
        String(MAX_REDIRECTS),
        '--proto',
        '=http,https',
        '--proto-redir',
        httpsInitial ? '=https' : '=http,https',
        '--connect-timeout',
        String(connectTimeoutSec),
        '--max-time',
        String(maxTimeSec),
        '-A',
        `mihomo-cli/${VERSION}`,
        '-D',
        headerFile,
        ...(config?.proxy ? ['-x', config.proxy] : []),
        '--',
        url,
      ];

      try {
        return await new Promise<HttpResponse>((resolve, reject) => {
          const child = spawn('curl', args, {
            env: buildCurlSpawnEnv(),
            stdio: ['ignore', 'pipe', 'pipe'],
          });
          const untrack = trackChildProcess(child);

          const decoder = new StringDecoder('utf8');
          let text = '';
          let stderr = '';
          let totalBytes = 0;
          let finalStatus: number | null = null;
          let declaredLen = Number.NaN;
          let abortReason: 'external' | 'timeout' | 'declared-limit' | 'stream-limit' | 'error-truncate' | null = null;

          const killChild = (reason: NonNullable<typeof abortReason>): void => {
            if (abortReason !== null) return;
            abortReason = reason;
            child.kill('SIGTERM');
          };

          const onExternalAbort = (): void => killChild('external');
          config?.signal?.addEventListener('abort', onExternalAbort, { once: true });

          // JS 层硬超时兜底（略宽于 curl --max-time，防极端挂死，也支持毫秒级单测超时）
          const timer = setTimeout(() => killChild('timeout'), effectiveTimeoutMs + 250);

          const readFinalHeaders = (): { status: number | null; headers: Headers } => {
            try {
              return parseFinalHttpHeaders(fs.readFileSync(headerFile, 'utf8'));
            } catch {
              return { status: null, headers: new Headers() };
            }
          };

          const ensureHeaderSnapshot = (): void => {
            if (finalStatus !== null) return;
            const parsed = readFinalHeaders();
            if (parsed.status !== null) {
              finalStatus = parsed.status;
              declaredLen = Number(parsed.headers.get('content-length'));
            }
          };

          child.stdout.on('data', (chunk: Buffer) => {
            if (abortReason !== null) return;
            ensureHeaderSnapshot();

            if (finalStatus !== null && finalStatus >= 200 && finalStatus < 300 && Number.isFinite(declaredLen) && declaredLen > MAX_RESPONSE_BYTES) {
              killChild('declared-limit');
              return;
            }

            const isErrorStatus = finalStatus !== null && (finalStatus < 200 || finalStatus >= 300);
            const limit = isErrorStatus ? MAX_ERROR_BODY_BYTES : MAX_RESPONSE_BYTES;
            const nextTotal = totalBytes + chunk.byteLength;

            if (nextTotal > limit) {
              if (isErrorStatus) {
                const allowed = limit - totalBytes;
                if (allowed > 0) text += decoder.write(chunk.subarray(0, allowed));
                totalBytes = limit;
                killChild('error-truncate');
              } else {
                killChild('stream-limit');
              }
              return;
            }

            totalBytes = nextTotal;
            text += decoder.write(chunk);
          });

          child.stderr.setEncoding('utf8');
          child.stderr.on('data', (chunk: string) => {
            stderr += chunk;
          });

          child.on('error', err => {
            untrack();
            clearTimeout(timer);
            config?.signal?.removeEventListener('abort', onExternalAbort);
            reject(err);
          });

          child.on('close', code => {
            untrack();
            clearTimeout(timer);
            config?.signal?.removeEventListener('abort', onExternalAbort);
            text += decoder.end();

            if (abortReason === 'external' || config?.signal?.aborted) {
              reject(makeAbortError());
              return;
            }
            if (abortReason === 'timeout' || code === 28) {
              reject(new Error(`请求超时（${Math.max(1, Math.round(effectiveTimeoutMs / 1000))}s）: ${maskUrl(url)}`));
              return;
            }
            if (abortReason === 'declared-limit') {
              reject(declaredSizeError(declaredLen));
              return;
            }
            if (abortReason === 'stream-limit') {
              reject(new Error(`响应体超过大小上限（${formatBytes(MAX_RESPONSE_BYTES)}）`));
              return;
            }

            const parsed = readFinalHeaders();

            if (abortReason === 'error-truncate' && parsed.status !== null) {
              reject(createHttpError(parsed.status, text));
              return;
            }

            if (code !== 0) {
              if (code === 47) {
                reject(new Error(`重定向次数超过 ${MAX_REDIRECTS}，已中止: ${maskUrl(url)}`));
                return;
              }
              if (code === 1 && httpsInitial && /protocol.*http.*(disabled|not supported)/i.test(stderr)) {
                reject(new Error(`请求被重定向到非 https 地址，已拒绝: ${maskUrl(url)}`));
                return;
              }
              const detail = lastCurlErrorLine(stderr) || `curl 退出码 ${code ?? '未知'}`;
              reject(new Error(`${detail} (${maskUrl(url)})`));
              return;
            }

            if (parsed.status !== null && (parsed.status < 200 || parsed.status >= 300)) {
              reject(createHttpError(parsed.status, text));
              return;
            }

            const finalDeclared = Number(parsed.headers.get('content-length'));
            if (Number.isFinite(finalDeclared) && finalDeclared > MAX_RESPONSE_BYTES) {
              reject(declaredSizeError(finalDeclared));
              return;
            }

            resolve({ data: text, headers: parsed.headers });
          });
        });
      } finally {
        try {
          fs.rmSync(headerFile, { force: true });
        } catch {
          /* ignore */
        }
      }
    },
  };
}
