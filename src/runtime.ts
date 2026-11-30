import fs from 'node:fs';
import { setTimeout as sleep } from 'node:timers/promises';

import { assertKernelInstalled, assertRuntimeConfigPresent, getConfigInfo } from './config.js';
import { CliError, errorMessage } from './errors.js';
import { getServiceStatus, isServiceInstalled } from './launchctl.js';
import { readLogTail, rotateAndCleanupLogs } from './log-files.js';
import { DIRS, ensureDirs, PATHS } from './paths.js';
import { getMihomoPids, getPid, getStatus, isPidFileOwnedByRoot, isRunning, MAIN_INSTANCE_PATTERN } from './process-probe.js';
import type { ServiceHealthWaitOptions } from './service.js';
import { describeExitCause, isServiceLaunchPending, restartService, startService, tunBlockedByRunningService, waitServiceHealthy } from './service.js';
import { describeSudoFailure, runSudoScript, SudoAuthError } from './sudo.js';
import { shellQuote } from './text.js';
import type { RuntimeMode, ServiceStatus } from './types.js';

function getRuntimeMode(): RuntimeMode {
  if (isServiceInstalled()) return 'mixed';
  return getConfigInfo()?.tun ? 'tun' : 'mixed';
}

export interface RunningState {
  running: boolean;
  pid: number | null;
  kind: 'service' | 'tun' | null;
  memory: string | null;
}

export function getRunningState(serviceStatus?: ServiceStatus): RunningState {
  const service = serviceStatus ?? getServiceStatus({ withDisabled: false });
  if (service.running) {
    return { running: true, pid: service.pid, kind: 'service', memory: null };
  }

  const status = getStatus();
  if (status.running) {
    return { running: true, pid: status.pid, kind: 'tun', memory: status.memory };
  }

  return { running: false, pid: null, kind: null, memory: null };
}

export function restartModeFor(state: RunningState, fallbackMode: () => RuntimeMode): RuntimeMode {
  return state.kind === 'tun' ? 'tun' : fallbackMode();
}

export function restartModeOnChange(): RuntimeMode | null {
  const state = getRunningState();
  return state.running ? restartModeFor(state, getRuntimeMode) : null;
}

/**
 * 启动内核，或（服务已在跑时）热重载/重启使新配置生效，返回 PID。
 */
export async function launchOrRestart(mode: RuntimeMode): Promise<number | null> {
  if (mode === 'tun') {
    return await startTun();
  }

  let status = getServiceStatus();

  if (isServiceLaunchPending(status)) {
    const pendingPid = await assertServiceHealthy();
    try {
      status = getServiceStatus();
    } catch {
      /* 状态刷新瞬时失败时沿用已确认的健康结果 */
    }
    if (isServiceLaunchPending(status)) status = { ...status, running: true, pid: pendingPid };
  }

  let hotReloaded = false;
  if (status.running && !status.disabled) {
    ({ hotReloaded } = await restartService(status));
  } else {
    await startService();
  }

  if (hotReloaded) {
    try {
      return getServiceStatus({ withDisabled: false }).pid;
    } catch {
      return null;
    }
  }

  return await assertServiceHealthy();
}

export function startCommandForCurrentMode(state: RunningState): string {
  return state.kind === 'tun' ? 'mihomo-cli start tun' : 'mihomo-cli start';
}

export class ServiceLaunchPendingError extends CliError {}

export async function assertServiceHealthy(label = '启动失败', options: ServiceHealthWaitOptions = {}): Promise<number | null> {
  const health = await waitServiceHealthy(options);
  if (health.healthy) return health.pid;

  if (health.pending) {
    throw new ServiceLaunchPendingError('服务仍在启动，暂未确认可用', {
      label: '启动待确认',
      hint: [
        'launchd 仍在启动该服务；本次等待已结束，但服务未被停止或重启。',
        '无需重复执行 mihomo-cli start，稍后确认: mihomo-cli status',
        '',
        '完整日志: mihomo-cli logs 0',
      ],
    });
  }

  const tail = readLogTail();
  const cause = describeExitCause(health.exitCode, health.terminatingSignal);
  const reason = health.crashed ? `内核启动后立即退出（${cause ?? '死因未记录'}）` : '内核未能进入运行状态';

  throw new CliError(reason, {
    label,
    hint: [
      ...(health.crashed ? ['launchd 会每隔约 10 秒反复拉起它，请先修正配置或执行 mihomo-cli stop。'] : []),
      ...(tail.length > 0 ? ['', '--- 日志尾部 ---', ...tail] : ['', `日志: ${PATHS.logFile}`]),
      '',
      '完整日志: mihomo-cli logs 0',
    ],
  });
}

const TUN_MODE_POST_WAIT_MS = 500;

export function buildTunLaunchScript(): string {
  const binary = shellQuote(PATHS.mihomoBinary);
  const configFile = shellQuote(PATHS.configFile);
  const logFile = shellQuote(PATHS.logFile);
  const pidFile = shellQuote(PATHS.pidFile);
  const dataDir = shellQuote(DIRS.data);
  const killPattern = shellQuote(MAIN_INSTANCE_PATTERN);

  return (
    '#!/bin/bash\n' +
    `BINARY=${binary}\n` +
    `CONFIG_FILE=${configFile}\n` +
    `LOG_FILE=${logFile}\n` +
    `PID_FILE=${pidFile}\n` +
    `DATA_DIR=${dataDir}\n` +
    `KILL_PATTERN=${killPattern}\n` +
    '\n' +
    '# 终止旧进程\n' +
    'pkill -9 -f "${KILL_PATTERN}" 2>/dev/null || true\n' +
    'sleep 0.2\n' +
    'rm -f "${PID_FILE}" 2>/dev/null || true\n' +
    '\n' +
    '# 写入启动标记\n' +
    'echo "=== TUN 启动: $(date) ===" >> "${LOG_FILE}"\n' +
    '\n' +
    '# 启动\n' +
    'cd /tmp\n' +
    '"${BINARY}" -d "${DATA_DIR}" -f "${CONFIG_FILE}" >> "${LOG_FILE}" 2>&1 &\n' +
    'NEW_PID=$!\n' +
    'echo ${NEW_PID} > "${PID_FILE}"\n' +
    '\n' +
    '# 进程判定：ps 能查到且状态非 Z（kill -0 对尚未收割的僵尸子进程仍返回 0）\n' +
    'is_alive() {\n' +
    '  local stat\n' +
    '  stat=$(ps -p "$1" -o stat= 2>/dev/null) || return 1\n' +
    '  case "${stat}" in\n' +
    "    Z*|'') return 1 ;;\n" +
    '    *) return 0 ;;\n' +
    '  esac\n' +
    '}\n' +
    '\n' +
    '# 观察满 1.2s（12 × 0.1s，与服务路径 SERVICE_OBSERVE_MS 对齐）\n' +
    'i=0\n' +
    'while [ $i -lt 12 ]; do\n' +
    '  sleep 0.1\n' +
    '  is_alive ${NEW_PID} || break\n' +
    '  i=$((i+1))\n' +
    'done\n' +
    'if is_alive ${NEW_PID}; then\n' +
    '  exit 0\n' +
    'fi\n' +
    '\n' +
    '# 失败，显示日志（退出码 2 避开 sudo 鉴权失败/取消的退出码 1）\n' +
    'rm -f "${PID_FILE}" 2>/dev/null || true\n' +
    'echo "TUN 启动失败"\n' +
    'echo ""\n' +
    'echo "--- 日志 ---"\n' +
    'tail -25 "${LOG_FILE}" 2>/dev/null\n' +
    'exit 2\n'
  );
}

export async function startTun(): Promise<number> {
  ensureDirs();
  assertKernelInstalled();
  assertRuntimeConfigPresent();

  if (getServiceStatus({ withDisabled: false }).loaded) {
    throw tunBlockedByRunningService();
  }

  rotateAndCleanupLogs();

  const logFile = PATHS.logFile;
  if (fs.existsSync(logFile)) {
    try {
      fs.accessSync(logFile, fs.constants.W_OK);
    } catch {
      try {
        fs.unlinkSync(logFile);
      } catch {
        /* ignore */
      }
    }
  }

  const stalePids = getMihomoPids();
  if (stalePids.length > 0) {
    console.log(`清理 ${stalePids.length} 个残留进程...`);
  } else if (isPidFileOwnedByRoot()) {
    console.log('清理残留的 root pid 文件...');
  }
  console.log('TUN 模式需要 sudo 权限...');

  try {
    runSudoScript(buildTunLaunchScript(), {
      action: 'TUN 启动',
      file: 'launch-tun.sh',
      codeMessages: { 2: 'TUN 启动失败（详见上方日志）' },
    });
  } catch (e) {
    if (e instanceof SudoAuthError) {
      throw new CliError(describeSudoFailure(e), { label: '已取消' });
    }
    const lines = errorMessage(e).split('\n');
    throw new CliError(lines[0], { label: '启动失败', hint: lines.slice(1) });
  }

  await sleep(TUN_MODE_POST_WAIT_MS);

  const finalPid = getPid();
  if (!finalPid || !isRunning()) {
    const tail = readLogTail();
    throw new CliError('TUN 启动失败（内核未能保持运行）', {
      hint: [...(tail.length > 0 ? ['--- 日志尾部 ---', ...tail, ''] : [`日志: ${PATHS.logFile}`]), '', '完整日志: mihomo-cli logs 0'],
    });
  }

  return finalPid;
}
