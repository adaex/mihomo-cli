import { colors } from './colors.js';
import { buildConfig, countConfigNodes, dumpYaml, parseConfigContent, validateConfigWithKernel, writeMihomoConfig } from './config.js';
import { DEFAULT_AUTO_UPDATE_TIMEOUT, DEFAULT_UPDATE_INTERVAL_HOURS } from './constants.js';
import { CliError, errorMessage, TimeoutError, withTimeout } from './errors.js';
import { createHttpClient } from './http.js';
import { isProxyPortListening } from './proxy-probe.js';
import { getRunningState } from './runtime.js';
import {
  getPortsOrNull,
  getSubscriptions,
  getSubscriptionsWithCache,
  readSettings,
  readSubscriptionRawConfig,
  removeSubscriptionRawConfig,
  requireSubscriptionRawConfig,
  saveSubscriptionCache,
  saveSubscriptionRawConfig,
} from './settings.js';
import { withSpinner } from './spinner.js';
import { firstLine, maskUrl, sanitizeTerminal } from './text.js';
import type { ConfigSummary, HttpResponse, PreparedConfig, RuntimeMode, Subscription, SubscriptionWithCache, TryUpdateResult, UserInfo } from './types.js';

const SUBSCRIPTION_PROXY_TIMEOUT_MS = 15_000;

export function resolveUpdateInterval(cachedInterval?: number | null): number {
  return cachedInterval && cachedInterval > 0 ? cachedInterval : DEFAULT_UPDATE_INTERVAL_HOURS;
}

export function isSubscriptionStale(cached: Pick<SubscriptionWithCache, 'updated_at' | 'update_interval'>, nowMs: number = Date.now()): boolean {
  if (!cached.updated_at) return false;
  const t = new Date(cached.updated_at).getTime();
  if (Number.isNaN(t) || t > nowMs) return false;
  const ageHours = (nowMs - t) / 3_600_000;
  return ageHours > resolveUpdateInterval(cached.update_interval);
}

const HTTP_CLIENT = createHttpClient({ timeout: 60_000 });

export function isValidHttpUrl(url: string): boolean {
  try {
    const u = new URL(url.trim());
    return u.protocol === 'http:' || u.protocol === 'https:';
  } catch {
    return false;
  }
}

/**
 * 解析 `Subscription-Userinfo` 头：只收有限非负数，无任何有效字段时返回 null。
 */
export function parseUserInfo(header: string | null): UserInfo | null {
  if (!header) return null;
  const info: Record<string, number> = {};
  let hasAny = false;
  for (const part of header.split(';')) {
    const [rawKey, rawVal] = part.split('=');
    const key = rawKey?.trim();
    const val = rawVal?.trim();
    if (!key || val === undefined || val === '') continue;
    const numVal = Number(val);
    if (!Number.isFinite(numVal) || numVal < 0) continue;
    info[key] = numVal;
    hasAny = true;
  }
  return hasAny ? (info as UserInfo) : null;
}

function parsePositiveInterval(header: string | null | undefined): number | null {
  if (!header) return null;
  const n = parseInt(header, 10);
  return Number.isFinite(n) && n > 0 ? n : null;
}

function parseUsernameFromContentDisposition(header: string | null): string | null {
  if (!header) return null;
  const match = header.match(/filename\s*=\s*["']?([^"';\s]+)["']?/i);
  if (!match) return null;
  const filename = match[1];
  const parts = filename.split('/');
  return parts[parts.length - 1] || null;
}

interface SubscriptionMeta {
  userInfo: UserInfo | null;
  updateInterval: number | null;
  webPageUrl: string | null;
  username: string | null;
}

function extractSubscriptionMeta(headers: Headers | undefined): SubscriptionMeta {
  return {
    userInfo: parseUserInfo(headers?.get('subscription-userinfo') ?? null),
    updateInterval: parsePositiveInterval(headers?.get('profile-update-interval')),
    webPageUrl: sanitizeTerminal(headers?.get('profile-web-page-url') || '') || null,
    username: sanitizeTerminal(parseUsernameFromContentDisposition(headers?.get('content-disposition') ?? null) || '') || null,
  };
}

function saveSubscriptionMeta(subName: string, meta: SubscriptionMeta): void {
  const cacheData: Record<string, unknown> = { updated_at: new Date().toISOString() };
  if (meta.userInfo) {
    const { upload, download, total, expire } = meta.userInfo;
    if (upload !== undefined) cacheData.upload = upload;
    if (download !== undefined) cacheData.download = download;
    if (total !== undefined) cacheData.total = total;
    if (expire !== undefined) cacheData.expire = expire;
  }
  if (meta.updateInterval) cacheData.update_interval = meta.updateInterval;
  if (meta.webPageUrl) cacheData.web_page_url = meta.webPageUrl;
  if (meta.username) cacheData.username = meta.username;
  saveSubscriptionCache(subName, cacheData);
}

export function formatProxySummary(info: { proxies?: number; proxyGroups?: number }): string {
  const parts: string[] = [];
  if (info.proxyGroups && info.proxyGroups > 0) parts.push(`${info.proxyGroups} 组`);
  parts.push(`${info.proxies || 0} 节点`);
  return parts.join(', ');
}

export function getActiveSubscription(): Subscription | null {
  const settings = readSettings();
  const subs = getSubscriptions(settings);
  if (subs.length === 0) return null;
  const activeName = settings.active_subscription;
  if (activeName) {
    const found = subs.find(s => s.name === activeName);
    if (found) return found;
  }
  return subs[0];
}

export function noSubscriptionsError(): CliError {
  return new CliError('没有订阅，请先添加订阅', { hint: '添加订阅: mihomo-cli sub add <url>' });
}

export function requireActiveSubscription(): Subscription {
  const sub = getActiveSubscription();
  if (!sub) {
    throw noSubscriptionsError();
  }
  return sub;
}

export function resolveSubscription<T extends Subscription>(subs: T[], pattern: string): T {
  const lowerPattern = pattern.toLowerCase();
  const exact: T[] = [];
  const prefix: T[] = [];
  const includes: T[] = [];

  for (const s of subs) {
    const name = s.name.toLowerCase();
    if (name === lowerPattern) {
      exact.push(s);
    } else if (name.startsWith(lowerPattern)) {
      prefix.push(s);
    } else if (name.includes(lowerPattern)) {
      includes.push(s);
    }
  }

  if (exact.length > 1) {
    throw new CliError(`订阅名称 "${pattern}" 有多个精确匹配（名称不区分大小写）`, {
      hint: [
        '请手工编辑 settings.json，删除多余条目，或将名称与对应 YAML 文件一起改名，确保忽略大小写后仍唯一',
        '冲突的订阅:',
        ...exact.map(s => `  ${s.name}`),
      ],
    });
  }

  const matched = exact.length > 0 ? exact : prefix.length > 0 ? prefix : includes;
  if (matched.length === 0) {
    throw new CliError(`未找到匹配 "${pattern}" 的订阅`);
  }
  if (matched.length === 1) return matched[0];
  throw new CliError('匹配到多个订阅，请更精确指定', {
    hint: ['', '匹配的订阅:', ...matched.map(s => `  ${s.name}`)],
  });
}

function assertLooksLikeSubscription(parsed: Record<string, unknown>, maskedUrl: string): void {
  const hasProxies = Array.isArray(parsed.proxies) && parsed.proxies.length > 0;
  const hasGroups = Array.isArray(parsed['proxy-groups']) && (parsed['proxy-groups'] as unknown[]).length > 0;
  const providers = parsed['proxy-providers'];
  const hasProviders = providers != null && typeof providers === 'object' && Object.keys(providers as object).length > 0;

  if (hasProxies || hasGroups || hasProviders) return;

  const serverMsg = sanitizeTerminal(
    (['error', 'message', 'msg', 'info'].map(k => parsed[k]).find(v => typeof v === 'string' && v.length > 0) as string | undefined) ?? '',
  );

  throw new CliError('订阅内容不含任何节点来源（proxies / proxy-groups / proxy-providers 均为空）', {
    label: '订阅无效',
    hint: [
      ...(serverMsg ? [`服务端返回: ${serverMsg}`] : []),
      `URL: ${maskedUrl}`,
      '常见原因：订阅链接过期、流量耗尽、需要重新获取订阅地址。',
      '磁盘上原有的订阅配置未被覆盖。',
    ],
  });
}

async function detectActiveLocalMixedProxy(): Promise<string | null> {
  try {
    if (!getRunningState().running) return null;
    const mixedPort = getPortsOrNull()?.mixed;
    if (!mixedPort) return null;
    const listening = await isProxyPortListening('127.0.0.1', mixedPort);
    return listening ? `http://127.0.0.1:${mixedPort}` : null;
  } catch {
    return null;
  }
}

/**
 * 下载并提交订阅配置。
 * 本机代理正在运行且 Mixed 端口可达时优先经本机代理拉取，失败（如节点失效或机场拦截海外代理 IP）自动回退直连重试。
 */
export async function downloadSubscription(url: string, subName: string, signal?: AbortSignal, resolvedLocalProxy?: string | null): Promise<ConfigSummary> {
  const localProxy = resolvedLocalProxy === undefined ? await detectActiveLocalMixedProxy() : resolvedLocalProxy;
  let response: HttpResponse;
  try {
    if (localProxy) {
      try {
        response = await HTTP_CLIENT.get(url, { signal, proxy: localProxy, timeout: SUBSCRIPTION_PROXY_TIMEOUT_MS });
      } catch (proxyErr) {
        if (signal?.aborted) throw proxyErr;
        response = await HTTP_CLIENT.get(url, { signal });
      }
    } else {
      response = await HTTP_CLIENT.get(url, { signal });
    }
  } catch (e) {
    throw new Error(`获取订阅失败: ${errorMessage(e)}\n  URL: ${maskUrl(url)}`);
  }

  const content = response.data;
  if (!content?.trim()) {
    throw new Error('订阅内容为空');
  }

  const parsed = parseConfigContent(content, '订阅内容');
  assertLooksLikeSubscription(parsed, maskUrl(url));
  const { proxies, proxyGroups } = countConfigNodes(parsed);

  const meta = extractSubscriptionMeta(response.headers);
  const previousContent = readSubscriptionRawConfig(subName);
  saveSubscriptionRawConfig(subName, content);

  try {
    saveSubscriptionMeta(subName, meta);
  } catch (e) {
    let rollbackHint: string;
    try {
      if (previousContent === null) {
        removeSubscriptionRawConfig(subName);
        rollbackHint = '订阅文件已随失败回滚删除';
      } else {
        saveSubscriptionRawConfig(subName, previousContent);
        rollbackHint = '订阅文件已恢复为更新前内容';
      }
    } catch (rollbackError) {
      rollbackHint = `订阅文件回滚失败（${(rollbackError as Error).message}），当前内容未确认，请手工检查`;
    }
    throw new CliError(`订阅缓存写入失败: ${(e as Error).message}`, {
      label: '更新失败',
      hint: [rollbackHint, '若 cache.json 被手工改动，修复后重试'],
    });
  }

  return { proxies, proxyGroups };
}

/** 构建配置并交给内核校验；不替换现有 config.yaml，不停止正在运行的内核 */
export async function prepareConfigForStart(mode: RuntimeMode, subName: string): Promise<PreparedConfig> {
  const rawContent = requireSubscriptionRawConfig(subName);
  const subUrl = getSubscriptions().find(s => s.name === subName)?.url;
  const { config, warnings, overwriteSummaries } = buildConfig(rawContent, mode, { subName, subUrl });
  const candidateContent = dumpYaml(config);

  await validateConfigWithKernel(candidateContent, overwriteSummaries);
  return { warnings, candidateContent, info: countConfigNodes(config) };
}

/** 校验成功后才原子替换配置；仅保留内核实际使用的配置文件 */
export function commitPreparedConfig(prepared: PreparedConfig): ConfigSummary {
  if (prepared.warnings.length > 0) {
    for (const warning of prepared.warnings) {
      console.log(`${colors.yellow('配置提示:')} ${warning}`);
    }
    console.log('');
  }

  writeMihomoConfig(prepared.candidateContent);
  return prepared.info;
}

export function needsAutoUpdate(sub: SubscriptionWithCache): boolean {
  if (!sub.updated_at) return true;
  const lastUpdate = new Date(sub.updated_at).getTime();
  if (Number.isNaN(lastUpdate)) return true;
  if (lastUpdate > Date.now()) return true;
  const intervalHours = resolveUpdateInterval(sub.update_interval);
  const intervalMs = intervalHours * 60 * 60 * 1000;
  return Date.now() - lastUpdate > intervalMs;
}

export async function tryUpdateOne(sub: Subscription, signal?: AbortSignal, localProxy?: string | null): Promise<TryUpdateResult> {
  try {
    const info = await downloadSubscription(sub.url, sub.name, signal, localProxy);
    return { name: sub.name, success: true, proxies: info.proxies, proxyGroups: info.proxyGroups };
  } catch (e) {
    return { name: sub.name, success: false, aborted: signal?.aborted === true, error: (e as Error).message };
  }
}

export function printUpdateResult(r: TryUpdateResult): void {
  if (r.success) {
    console.log(`${colors.green('✓')} ${r.name}: ${colors.green('已更新')} (${formatProxySummary(r)})`);
  } else if (r.aborted) {
    console.log(`${colors.gray('·')} ${r.name}: ${colors.gray('跳过（更新超时，使用本地缓存）')}`);
  } else {
    console.log(`${colors.red('✗')} ${r.name}: ${colors.red('失败')} (${firstLine(r.error || '')})`);
  }
}

export async function autoUpdateStaleSubscription(options: { timeout?: number } = {}): Promise<void> {
  const allSubs = getSubscriptionsWithCache();
  const staleSubs = allSubs.filter(needsAutoUpdate);

  if (staleSubs.length === 0) return;

  if (staleSubs.length === 1) {
    const sub = staleSubs[0];
    const interval = resolveUpdateInterval(sub.update_interval);
    console.log(`订阅 "${sub.name}" 超过 ${interval} 小时未更新，正在更新...`);
  } else {
    console.log(`检测到 ${staleSubs.length} 个订阅需要更新，正在并行更新...`);
  }

  const timeoutMs = options.timeout ?? DEFAULT_AUTO_UPDATE_TIMEOUT;
  const controller = new AbortController();
  const results: TryUpdateResult[] = [];
  const localProxy = await detectActiveLocalMixedProxy();
  const updatePromise = Promise.all(
    staleSubs.map(sub =>
      tryUpdateOne(sub, controller.signal, localProxy).then(r => {
        results.push(r);
        return r;
      }),
    ),
  );
  try {
    await withSpinner('更新订阅中', () => withTimeout(updatePromise, timeoutMs));
  } catch (e) {
    controller.abort();
    if (!(e instanceof TimeoutError)) throw e;
    await updatePromise.catch(() => undefined);
    console.log(colors.yellow(`订阅更新超时（>${Math.round(timeoutMs / 1000)}s），将使用本地缓存配置继续启动`));
  }

  for (const r of results) printUpdateResult(r);
  console.log('');
}
