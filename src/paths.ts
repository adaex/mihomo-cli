import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';

import { SERVICE_BINARY_NAME, SERVICE_LABEL } from './constants.js';
import { CliError } from './errors.js';
import type { DirectoryTarget } from './types.js';

function getUserDataDir(): string {
  if (process.env.MIHOMO_CLI_DIR) {
    return process.env.MIHOMO_CLI_DIR;
  }
  return path.join(os.homedir(), '.mihomo-cli');
}

export const USER_DATA_DIR = getUserDataDir();

export const DIRS = {
  kernel: path.join(USER_DATA_DIR, 'kernel'),
  subscriptions: path.join(USER_DATA_DIR, 'subscriptions'),
  logs: path.join(USER_DATA_DIR, 'logs'),
  data: path.join(USER_DATA_DIR, 'data'),
  runtime: path.join(USER_DATA_DIR, 'runtime'),
} as const;

// 内核面板自升级（POST /upgrade）的固定目录，不在 ensureDirs 预建以免触发 doctor 误报
export const KERNEL_SELF_BACKUP_DIR = path.join(DIRS.kernel, 'meta-backup');
export const KERNEL_SELF_UPDATE_DIR = path.join(DIRS.kernel, 'meta-update');

export const PATHS = {
  mihomoBinary: path.join(DIRS.kernel, 'mihomo'),
  /** 服务启动符号链（→ mihomo，使「登录项与扩展」显示 mihomo-cli-service 而非裸 mihomo） */
  serviceBinary: path.join(DIRS.kernel, SERVICE_BINARY_NAME),
  settingsFile: path.join(USER_DATA_DIR, 'settings.json'),
  subscriptionsCacheFile: path.join(DIRS.subscriptions, 'cache.json'),
  configFile: path.join(DIRS.runtime, 'config.yaml'),
  logFile: path.join(DIRS.logs, 'mihomo.log'),
  pidFile: path.join(DIRS.runtime, 'pid'),
  /** installService 的 plist 暂存文件（放数据根目录，不被 runtime/ 整删波及） */
  servicePlistStage: path.join(USER_DATA_DIR, 'service.plist.stage'),
  /**
   * 跨进程锁文件：统一放在 USER_DATA_DIR 根下并以 `Lock` 结尾命名，
   * 避免被 runtime/、subscriptions/ 等子目录的整删（rmrf）误删。
   */
  commandLock: path.join(USER_DATA_DIR, 'command.lock'),
  settingsLock: path.join(USER_DATA_DIR, 'settings.lock'),
  subscriptionCacheLock: path.join(USER_DATA_DIR, 'subscription-cache.lock'),
  userAgentPlist: path.join(os.homedir(), 'Library/LaunchAgents', `${SERVICE_LABEL}.plist`),
} as const;

export const DIRECTORY_TARGETS: Record<string, DirectoryTarget> = {
  root: { path: USER_DATA_DIR, label: '根目录' },
  subs: { path: DIRS.subscriptions, label: '订阅目录' },
  logs: { path: DIRS.logs, label: '日志目录' },
  data: { path: DIRS.data, label: '运行数据目录' },
  runtime: { path: DIRS.runtime, label: '运行时目录' },
  kernel: { path: DIRS.kernel, label: '内核目录' },
};

export function ensureDirs(): void {
  for (const dir of Object.values(DIRS)) {
    if (!fs.existsSync(dir)) {
      fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
    }
  }
}

let tmpFileSeq = 0;

/**
 * 分配 `<目标>.<pid>.<序号>.tmp` 临时文件路径（与 cleanupStaleTmpFiles 的按龄清扫规则闭环对应）。
 */
export function allocateTmpPath(targetPath: string): string {
  return `${targetPath}.${process.pid}.${tmpFileSeq++}.tmp`;
}

/**
 * 原子写文件：同目录临时文件 → fchmod → write → fsync → rename → fsync 父目录。
 */
export function atomicWriteFileSync(filePath: string, content: string, options?: { mode?: number }): void {
  const tmp = allocateTmpPath(filePath);
  try {
    const fd = fs.openSync(tmp, 'w', options?.mode ?? 0o600);
    try {
      fs.fchmodSync(fd, options?.mode ?? 0o600);
      fs.writeFileSync(fd, content);
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
    fs.renameSync(tmp, filePath);
    try {
      const dirFd = fs.openSync(path.dirname(filePath), 'r');
      try {
        fs.fsyncSync(dirFd);
      } finally {
        fs.closeSync(dirFd);
      }
    } catch {
      /* 目录 fsync 不可用时退化到 rename-only */
    }
  } catch (e) {
    try {
      fs.unlinkSync(tmp);
    } catch {
      /* ignore */
    }
    throw e;
  }
}

export function rmrf(dir: string): void {
  fs.rmSync(dir, { recursive: true, force: true });
}

/**
 * 按 1 小时龄期清扫崩溃遗留的 CLI 临时产物（原子写/sudo 脚本 `*.tmp`、内核下载 `.tmp-XXXXXX`、
 * 配置校验 `check-XXXXXX`、`service.plist.stage`）。
 */
export function cleanupStaleTmpFiles(): void {
  const cutoff = Date.now() - 60 * 60 * 1000;
  const isCliMkdtempEntry = (entry: string, prefix: string): boolean => {
    const suffix = entry.startsWith(prefix) ? entry.slice(prefix.length) : '';
    return /^[A-Za-z0-9]{6}$/.test(suffix) && /[A-Z0-9]/.test(suffix);
  };
  for (const dir of [USER_DATA_DIR, DIRS.subscriptions, DIRS.runtime, DIRS.kernel]) {
    let entries: string[];
    try {
      entries = fs.readdirSync(dir);
    } catch {
      continue;
    }
    for (const entry of entries) {
      const isAtomicTmpFile = /^.+\.\d+\.\d+\.tmp$/.test(entry);
      const isKernelTmpDir = dir === DIRS.kernel && isCliMkdtempEntry(entry, '.tmp-');
      const isConfigCheckTmpDir = dir === USER_DATA_DIR && isCliMkdtempEntry(entry, 'check-');
      const isPlistStage = dir === USER_DATA_DIR && entry === 'service.plist.stage';
      if (!isAtomicTmpFile && !isKernelTmpDir && !isConfigCheckTmpDir && !isPlistStage) continue;
      const full = path.join(dir, entry);
      try {
        const stat = fs.lstatSync(full);
        if ((isAtomicTmpFile || isPlistStage) && !stat.isFile()) continue;
        if ((isKernelTmpDir || isConfigCheckTmpDir) && !stat.isDirectory()) continue;
        if (stat.mtimeMs >= cutoff) continue;
        fs.rmSync(full, { recursive: true, force: true });
      } catch {
        /* 单个条目失败跳过 */
      }
    }
  }
}

const LOCK_STALE_MS = 10_000;
const LOCK_RETRY_MS = 20;
const COMMAND_LOCK_WAIT_MS = 1_000;
const COMMAND_LOCK_POLL_MS = 50;

function isProcessAlive(pid: number): boolean {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (e) {
    return (e as NodeJS.ErrnoException).code === 'EPERM';
  }
}

function parseLockPid(raw: string): number | null {
  const first = raw.split('\n', 1)[0]?.trim() ?? '';
  if (!/^\d+$/.test(first)) return null;
  const pid = Number.parseInt(first, 10);
  return Number.isInteger(pid) && pid > 0 ? pid : null;
}

function makeLockPayload(): string {
  return `${process.pid}\n${process.pid}-${process.hrtime.bigint()}`;
}

/**
 * 用同目录临时文件 + linkSync 原子创建锁文件：目录项出现瞬间即包含完整 `${pid}\n${token}`，
 * 消除 open('wx') 与 write 之间的空锁窗口；目标已存在时 linkSync 原子抛 EEXIST。
 */
function tryCreateLockFile(lockPath: string, payload: string): boolean {
  const tmp = allocateTmpPath(lockPath);
  try {
    try {
      fs.writeFileSync(tmp, payload, { mode: 0o600 });
    } catch (e) {
      if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e;
      fs.mkdirSync(path.dirname(lockPath), { recursive: true, mode: 0o700 });
      fs.writeFileSync(tmp, payload, { mode: 0o600 });
    }
    fs.linkSync(tmp, lockPath);
    return true;
  } catch (e) {
    if ((e as NodeJS.ErrnoException).code === 'EEXIST') return false;
    throw e;
  } finally {
    try {
      fs.unlinkSync(tmp);
    } catch {
      /* ignore */
    }
  }
}

function releaseLockFile(lockPath: string, expectedPayload: string): void {
  try {
    if (fs.readFileSync(lockPath, 'utf8') === expectedPayload) {
      fs.rmSync(lockPath, { force: true });
    }
  } catch {
    /* 已释放或不可读 */
  }
}

function inspectExistingLock(
  lockPath: string,
  opts: { staleMs: number; evictLiveByAge: boolean },
): { exists: boolean; stale: boolean; holderPid: number | null; raw: string | null } {
  try {
    const raw = fs.readFileSync(lockPath, 'utf8');
    const holderPid = parseLockPid(raw);
    if (holderPid !== null) {
      if (!isProcessAlive(holderPid)) return { exists: true, stale: true, holderPid, raw };
      if (!opts.evictLiveByAge) return { exists: true, stale: false, holderPid, raw };
    }
    const ageMs = Date.now() - fs.statSync(lockPath).mtimeMs;
    return { exists: true, stale: ageMs > opts.staleMs, holderPid, raw };
  } catch {
    return { exists: false, stale: false, holderPid: null, raw: null };
  }
}

function evictStaleLock(lockPath: string, expectedRaw: string | null): void {
  try {
    if (expectedRaw === null || fs.readFileSync(lockPath, 'utf8') === expectedRaw) {
      fs.rmSync(lockPath, { force: true });
    }
  } catch {
    /* 另一进程已释放或回收 */
  }
}

/**
 * 同步文件锁（用于 settings.json / cache.json 的毫秒级原子读-改-写）。
 * 持锁进程若已崩溃退出（ESRCH）立即回收，否则等待其释放（超 staleMs 兜底强夺）。
 */
export function withFileLock<T>(lockPath: string, fn: () => T, opts?: { staleMs?: number }): T {
  const staleMs = opts?.staleMs ?? LOCK_STALE_MS;
  const payload = makeLockPayload();

  while (!tryCreateLockFile(lockPath, payload)) {
    for (;;) {
      const state = inspectExistingLock(lockPath, { staleMs, evictLiveByAge: true });
      if (!state.exists) break;
      if (state.stale) {
        evictStaleLock(lockPath, state.raw);
        break;
      }
      sleepSyncMs(LOCK_RETRY_MS);
    }
  }

  try {
    return fn();
  } finally {
    releaseLockFile(lockPath, payload);
  }
}

let heldCommandPayload: string | null = null;
let exitHookRegistered = false;

function registerCommandLockExitHook(): void {
  if (exitHookRegistered) return;
  exitHookRegistered = true;
  process.on('exit', () => {
    if (heldCommandPayload !== null) {
      releaseLockFile(PATHS.commandLock, heldCommandPayload);
      heldCommandPayload = null;
    }
  });
}

/**
 * 写命令全局互斥锁（进程内可重入，支持异步命令全程持有）：
 * - 持锁进程崩溃（ESRCH）立即自动回收；
 * - 另一活跃写命令正在运行时最多等待 waitMs（默认 1s），仍未结束则报清晰冲突提示；
 * - 存活判定完全基于 PID，慢下载或慢 sudo 密码等待期间不会被误强夺。
 */
export async function withCommandLock<T>(fn: () => T | Promise<T>, opts?: { waitMs?: number }): Promise<T> {
  if (heldCommandPayload !== null) {
    return await fn();
  }

  registerCommandLockExitHook();
  const waitMs = opts?.waitMs ?? COMMAND_LOCK_WAIT_MS;
  const deadline = Date.now() + waitMs;
  const payload = makeLockPayload();

  while (!tryCreateLockFile(PATHS.commandLock, payload)) {
    for (;;) {
      // 仅当无有效存活 PID（如损坏锁文件）时按 LOCK_STALE_MS 判陈旧；存活进程绝不按时间强夺
      const state = inspectExistingLock(PATHS.commandLock, { staleMs: LOCK_STALE_MS, evictLiveByAge: false });
      if (!state.exists) break;
      if (state.stale) {
        evictStaleLock(PATHS.commandLock, state.raw);
        break;
      }
      if (Date.now() >= deadline) {
        throw new CliError(`另一 mihomo-cli 进程${state.holderPid ? ` (PID ${state.holderPid})` : ''} 正在执行操作`, {
          label: '操作冲突',
          hint: ['请等待当前操作完成后重试'],
        });
      }
      await sleep(COMMAND_LOCK_POLL_MS);
    }
  }

  heldCommandPayload = payload;
  try {
    return await fn();
  } finally {
    releaseLockFile(PATHS.commandLock, payload);
    heldCommandPayload = null;
  }
}

function sleepSyncMs(ms: number): void {
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);
}
