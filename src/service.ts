import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';

import { assertKernelInstalled, assertRuntimeConfigPresent, getConfigInfo } from './config.js';
import { assertServiceLabelSafe } from './constants.js';
import { CliError } from './errors.js';
import {
  bootstrapDomain,
  buildPlist,
  getServiceStatus,
  isBootoutNotLoaded,
  isServiceDisabledInLaunchd,
  isServiceInstalled,
  runLaunchctl,
  runLaunchctlOrThrow,
  serviceTarget,
  waitUntilUnloaded,
} from './launchctl.js';
import { allocateArchivePath, cleanupOldLogs, rotateAndCleanupLogs } from './log-files.js';
import { atomicWriteFileSync, ensureDirs, PATHS } from './paths.js';
import { getMihomoPids } from './process-probe.js';
import { cleanupKernelsOrThrow } from './process-stop.js';
import { lsofListenPids } from './proxy-probe.js';
import { getControllerEndpoint } from './settings.js';
import type { CleanupResult, ServiceStatus } from './types.js';

const SERVICE_HEALTH_INTERVAL_MS = 100;
const SERVICE_OBSERVE_MS = 1200;
const SERVICE_STARTUP_TIMEOUT_MS = 90_000;
const SERVICE_STARTUP_MAX_INTERVAL_MS = 1000;
const SERVICE_QUERY_STALE_MS = 3_000;

export interface ServiceHealthWaitOptions {
  startupTimeoutMs?: number;
}

export interface ServiceHealth {
  healthy: boolean;
  crashed: boolean;
  pending: boolean;
  pid: number | null;
  exitCode: number | null;
  terminatingSignal: string | null;
}

function healthyResult(pid: number | null): ServiceHealth {
  return { healthy: true, crashed: false, pending: false, pid, exitCode: null, terminatingSignal: null };
}

/**
 * 等待服务真正稳定运行：从首次观察到同一 PID 处于 running 起算观察满 SERVICE_OBSERVE_MS（1.2s），
 * 覆盖内核启动后的假健康退出窗口；启动期间出现异常死因则立即返回崩溃。
 */
export async function waitServiceHealthy(options: ServiceHealthWaitOptions = {}): Promise<ServiceHealth> {
  const startedAt = Date.now();
  const initialObserveDeadline = startedAt + SERVICE_OBSERVE_MS;
  const startupDeadline = startedAt + (options.startupTimeoutMs ?? SERVICE_STARTUP_TIMEOUT_MS);
  const hardDeadline = startupDeadline + SERVICE_OBSERVE_MS;
  let lastSuccessfulQueryAt = startedAt;
  let last: ServiceStatus | null = null;
  let runningSince: number | null = null;
  let runningPid: number | null = null;
  let startupIntervalMs = SERVICE_HEALTH_INTERVAL_MS;
  const unhealthy = (state: ServiceStatus, crashed: boolean, pid: number | null = null): ServiceHealth => ({
    healthy: false,
    crashed,
    pending: !crashed && state.loaded,
    pid,
    exitCode: state.lastExitCode,
    terminatingSignal: state.lastTerminatingSignal,
  });

  while (true) {
    const nowBeforeSleep = Date.now();
    const inRunningObservation = runningSince !== null && nowBeforeSleep - runningSince < SERVICE_OBSERVE_MS;
    if (nowBeforeSleep >= startupDeadline && !inRunningObservation) break;
    if (nowBeforeSleep >= hardDeadline) break;

    const interval = nowBeforeSleep < initialObserveDeadline || runningSince !== null ? SERVICE_HEALTH_INTERVAL_MS : startupIntervalMs;
    await sleep(interval);
    if (nowBeforeSleep >= initialObserveDeadline && runningSince === null) {
      startupIntervalMs = Math.min(startupIntervalMs * 2, SERVICE_STARTUP_MAX_INTERVAL_MS);
    }

    const queriedAt = Date.now();
    try {
      last = getServiceStatus({ withDisabled: false });
      lastSuccessfulQueryAt = queriedAt;
    } catch {
      if ((last === null && queriedAt >= initialObserveDeadline) || queriedAt - lastSuccessfulQueryAt >= SERVICE_QUERY_STALE_MS) {
        return healthViaProcessProbe();
      }
      continue;
    }

    if (last.running) {
      if (runningSince === null || last.pid !== runningPid) {
        runningSince = queriedAt;
        runningPid = last.pid;
        startupIntervalMs = SERVICE_HEALTH_INTERVAL_MS;
      }
      if (queriedAt - runningSince >= SERVICE_OBSERVE_MS) {
        return healthyResult(last.pid);
      }
      continue;
    }

    runningSince = null;
    runningPid = null;
    if (isCrashed(last)) return unhealthy(last, true);
    if (!last.loaded) return unhealthy(last, false);
  }

  if (last === null) return healthViaProcessProbe();
  return unhealthy(last, false, last.pid);
}

function healthViaProcessProbe(): ServiceHealth {
  try {
    const pids = getMihomoPids();
    if (pids.length > 0) return healthyResult(pids[0]);
  } catch {
    /* pgrep 探测失败：落回未能确认 */
  }
  return { healthy: false, crashed: false, pending: false, pid: null, exitCode: null, terminatingSignal: null };
}

/** 异常退出判据的唯一出处（信号死亡与非 0 退出码互斥，需同时覆盖） */
export function describeExitCause(exitCode: number | null, terminatingSignal: string | null): string | null {
  if (terminatingSignal !== null) return `被信号终止（${terminatingSignal}）`;
  if (exitCode !== null && exitCode !== 0) return `退出码 ${exitCode}`;
  return null;
}

function isCrashed(status: ServiceStatus): boolean {
  if (status.running) return false;
  return describeExitCause(status.lastExitCode, status.lastTerminatingSignal) !== null;
}

export function isServiceLaunchPending(status: ServiceStatus): boolean {
  return status.loaded && !status.running && !status.disabled && !isCrashed(status);
}

export function describeAbnormalExit(status: ServiceStatus): string | null {
  return describeExitCause(status.lastExitCode, status.lastTerminatingSignal);
}

export function tunBlockedByRunningService(): CliError {
  return new CliError('服务正在运行，无法启动 TUN', {
    hint: ['两者会抢占同一组端口与配置。请先停止服务:', '  mihomo-cli stop', '', 'TUN 用完后 mihomo-cli start 可恢复服务'],
  });
}

function ensureServiceSymlink(): void {
  assertKernelInstalled();
  try {
    if (fs.readlinkSync(PATHS.serviceBinary) === 'mihomo') return;
  } catch {
    /* 不存在或非预期条目，统一重建 */
  }
  fs.rmSync(PATHS.serviceBinary, { force: true });
  fs.symlinkSync('mihomo', PATHS.serviceBinary);
}

function bootstrapServiceOrThrow(what: string, fallbackStderr = ''): boolean {
  const result = runLaunchctl(['bootstrap', bootstrapDomain(), PATHS.userAgentPlist]);
  if (result.status === 0) return true;
  if (result.status === 5 && runLaunchctl(['print', serviceTarget()]).status === 0) return false;
  const detail = (fallbackStderr || result.stderr).trim();
  throw new CliError(`${what}失败（launchctl 退出码 ${result.status ?? '执行失败'}）`, {
    hint: [detail, `手动确认: launchctl print ${serviceTarget()}`].filter(Boolean),
  });
}

function bootoutService(): void {
  const result = runLaunchctl(['bootout', serviceTarget()]);
  if (result.status === 0 || isBootoutNotLoaded(result.status)) return;
  const detail = result.stderr.trim();
  throw new CliError(`卸载旧服务实例失败（launchctl bootout 退出码 ${result.status ?? '执行失败'}）`, {
    hint: [detail, `手动确认: launchctl print ${serviceTarget()}`].filter(Boolean),
  });
}

/**
 * 安装/重装用户级 LaunchAgent 服务（幂等）。
 * `restoreAfterInstall` 为真时装完恢复运行，否则显式关闭自启。
 */
export async function installService(restoreAfterInstall: boolean): Promise<void> {
  assertServiceLabelSafe();
  ensureDirs();
  ensureServiceSymlink();

  const stagePath = PATHS.servicePlistStage;
  atomicWriteFileSync(stagePath, buildPlist(), { mode: 0o600 });

  try {
    const lint = spawnSync('plutil', ['-lint', stagePath], { encoding: 'utf8', timeout: 10_000 });
    if (lint.status !== 0) {
      throw new CliError('plist 语法校验失败（plutil -lint）', {
        hint: [(lint.stderr || lint.stdout || '').trim()].filter(Boolean),
      });
    }

    bootoutService();
    await waitUntilUnloaded();

    fs.mkdirSync(path.dirname(PATHS.userAgentPlist), { recursive: true });
    atomicWriteFileSync(PATHS.userAgentPlist, fs.readFileSync(stagePath, 'utf8'), { mode: 0o644 });

    if (restoreAfterInstall) {
      runLaunchctlOrThrow(['enable', serviceTarget()], '启用服务');
      bootstrapServiceOrThrow('装载服务');
    }
  } finally {
    try {
      fs.unlinkSync(stagePath);
    } catch {
      /* ignore */
    }
  }

  if (!restoreAfterInstall) {
    disableServiceAutoStart();
  }
}

/**
 * 启动服务并开启登录自启（enable 必须先于 bootstrap，因为 stop 会置 disable 位）。
 */
export async function startService(): Promise<void> {
  assertServiceLabelSafe();
  ensureServiceSymlink();

  if (!isServiceInstalled()) {
    throw new CliError('服务未安装', { hint: '安装服务: mihomo-cli install' });
  }
  assertRuntimeConfigPresent();

  if (getConfigInfo()?.tun) {
    throw new CliError('运行时配置为 TUN 模式，服务无法使用', {
      hint: [
        '服务以普通用户身份运行（用户级 LaunchAgent），无权创建 TUN 设备，',
        '强行启动只会让内核反复崩溃重启。',
        '',
        '按 Mixed 重建配置并启动:  mihomo-cli start mixed',
        '确实要用 TUN:            mihomo-cli tun',
      ],
    });
  }

  await cleanupKernelsOrThrow({ mainOutcome: '服务尚未启动', retryCommand: 'mihomo-cli start' });

  bootoutService();
  await waitUntilUnloaded();
  rotateAndCleanupLogs();

  runLaunchctlOrThrow(['enable', serviceTarget()], '启用服务');
  bootstrapServiceOrThrow('启动服务');
}

/**
 * 关闭服务登录自启并经 print-disabled 复核生效。
 */
export function disableServiceAutoStart(): void {
  assertServiceLabelSafe();
  runLaunchctlOrThrow(['disable', serviceTarget()], '关闭服务自启');

  if (!isServiceDisabledInLaunchd()) {
    throw new CliError('关闭服务自启失败：disable 位未生效', {
      hint: [`手动确认: launchctl print-disabled ${bootstrapDomain()}`, '', '不关闭自启的话，重启后服务会拿 TUN 配置反复拉起必然失败的内核。'],
    });
  }
}

async function bootoutAndDisable(): Promise<void> {
  bootoutService();
  disableServiceAutoStart();
  await waitUntilUnloaded();
}

export async function stopService(): Promise<CleanupResult> {
  assertServiceLabelSafe();
  await bootoutAndDisable();
  return cleanupKernelsOrThrow({ mainOutcome: '服务已停止，登录自启已关闭', retryCommand: 'mihomo-cli stop' });
}

export async function uninstallService(): Promise<CleanupResult> {
  assertServiceLabelSafe();
  await bootoutAndDisable();

  try {
    fs.rmSync(PATHS.userAgentPlist, { force: true });
  } catch (e) {
    throw new CliError(`删除 plist 失败（${PATHS.userAgentPlist}）: ${(e as Error).message}`);
  }

  const cleanup = await cleanupKernelsOrThrow({ mainOutcome: '服务已卸载', retryCommand: 'mihomo-cli stop' });

  try {
    fs.rmSync(PATHS.serviceBinary, { force: true });
  } catch {
    /* ignore */
  }

  return cleanup;
}

const HOT_RELOAD_TIMEOUT_MS = 5000;
const LOG_ROTATE_MAX_BYTES = 10 * 1024 * 1024;

function logOversized(): boolean {
  try {
    return fs.statSync(PATHS.logFile).size > LOG_ROTATE_MAX_BYTES;
  } catch {
    return false;
  }
}

async function tryHotReload(prefetched?: ServiceStatus): Promise<boolean> {
  try {
    const status = prefetched ?? getServiceStatus({ withDisabled: false });
    if (!status.running || status.pid === null) return false;

    const endpoint = getControllerEndpoint();
    if (endpoint.port === null) return false;
    const baseUrl = `http://127.0.0.1:${endpoint.port}`;
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (endpoint.secret) headers.Authorization = `Bearer ${endpoint.secret}`;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), HOT_RELOAD_TIMEOUT_MS);
    try {
      const probe = await fetch(`${baseUrl}/version`, { headers, signal: controller.signal });
      if (!probe.ok) return false;
      const info = (await probe.json()) as { version?: unknown };
      if (typeof info?.version !== 'string') return false;

      if (lsofListenPids(endpoint.port)?.[0] !== status.pid) return false;

      const res = await fetch(`${baseUrl}/configs?force=true`, {
        method: 'PUT',
        headers,
        body: '{}',
        signal: controller.signal,
      });
      return res.ok;
    } finally {
      clearTimeout(timer);
    }
  } catch {
    return false;
  }
}

/**
 * 重启托管内核使新配置生效：优先热重载（PUT /configs），失败或日志超阈值时回退 kickstart。
 */
export async function restartService(prefetched?: ServiceStatus): Promise<{ hotReloaded: boolean }> {
  assertServiceLabelSafe();
  if (!isServiceInstalled()) {
    throw new CliError('服务未安装，无法重启', { hint: '安装服务: mihomo-cli install' });
  }

  const oversized = logOversized();
  const hotReloaded = !oversized && (await tryHotReload(prefetched));
  if (hotReloaded) {
    return { hotReloaded: true };
  }

  if (oversized) {
    const archiveFile = allocateArchivePath();
    try {
      fs.copyFileSync(PATHS.logFile, archiveFile);
      fs.writeFileSync(PATHS.logFile, '');
    } catch {
      /* 轮转失败不阻塞重启 */
    }
  }

  const kick = runLaunchctl(['kickstart', '-k', serviceTarget()], 60_000);
  if (kick.status !== 0) {
    runLaunchctl(['enable', serviceTarget()]);
    if (!bootstrapServiceOrThrow('重启服务', kick.stderr)) {
      throw new CliError(`重启服务失败（kickstart 退出码 ${kick.status ?? '执行失败'}）：服务仍已装载，本次未重新装载`, {
        hint: [kick.stderr.trim(), '旧进程可能仍在运行，新配置未确认生效；请重试: mihomo-cli start', `手动确认: launchctl print ${serviceTarget()}`].filter(
          Boolean,
        ),
      });
    }
  }

  cleanupOldLogs();
  return { hotReloaded: false };
}
