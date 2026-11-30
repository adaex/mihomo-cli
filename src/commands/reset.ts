import fs from 'node:fs';
import { assertKnownFlags } from '../argv.js';
import { colors } from '../colors.js';
import { CliError } from '../errors.js';
import { getServiceStatus } from '../launchctl.js';
import { isOverwriteFilename, listTypoOverwriteFiles } from '../overwrite.js';
import { DIRS, ensureDirs, PATHS, rmrf, USER_DATA_DIR } from '../paths.js';
import { getMihomoPids } from '../process-probe.js';
import { cleanupAll, MANUAL_PKILL_HINT, printResidueWarning, warnResidueCleanup } from '../process-stop.js';
import { stopService, uninstallService } from '../service.js';
import { updateSettings } from '../settings.js';
import type { CleanupResult, ResetTarget, Settings } from '../types.js';
import { confirmOrThrow } from './shared.js';

export const RESET_TARGETS: ResetTarget[] = [
  { id: 'subs', aliases: ['subs', 'sub'], label: '订阅', paths: () => [DIRS.subscriptions], needsStop: true },
  { id: 'logs', aliases: ['logs', 'log'], label: '日志', paths: () => [DIRS.logs], needsStop: true },
  { id: 'data', aliases: ['data'], label: '运行数据', paths: () => [DIRS.data], needsStop: true },
  { id: 'runtime', aliases: ['runtime'], label: '运行时', paths: () => [DIRS.runtime], needsStop: true },
  {
    id: 'overwrite',
    aliases: ['overwrite', 'ow'],
    label: '覆写',
    needsStop: false,
    preserveOnBare: true,
    paths: () =>
      fs.existsSync(USER_DATA_DIR)
        ? fs
            .readdirSync(USER_DATA_DIR)
            .filter(isOverwriteFilename)
            .map(f => `${USER_DATA_DIR}/${f}`)
        : [],
  },
  {
    id: 'settings',
    aliases: ['settings'],
    label: '设置',
    needsStop: false,
    preserveOnBare: true,
    paths: () => [PATHS.settingsFile, `${PATHS.settingsFile}.bak`],
  },
  { id: 'kernel', aliases: ['kernel'], label: '内核', paths: () => [DIRS.kernel], needsStop: true, preserveOnBare: true },
  { id: 'service', aliases: ['service'], label: '服务', paths: () => [], needsStop: false, preserveOnBare: true },
];

function resolveResetTargets(names: string[]): ResetTarget[] {
  const matched = new Set<ResetTarget>();
  for (const name of names) {
    const target = RESET_TARGETS.find(t => t.aliases.includes(name.toLowerCase()));
    if (!target) {
      throw new CliError(`未知的重置目标: ${name}`, { hint: [`可用目标: ${RESET_TARGETS.map(t => t.id).join(', ')}`] });
    }
    matched.add(target);
  }
  return [...matched];
}

export async function cmdReset(args: string[]): Promise<void> {
  assertKnownFlags(args, ['--full', '--yes', '-y'], 'reset [目标...] [--full] [-y]');
  const names = args.slice(1).filter(a => !a.startsWith('-'));
  if (names.length > 0 && args.includes('--full')) {
    throw new CliError('不能同时指定重置目标与 --full', {
      hint: [`只删指定目标: mihomo-cli reset ${names.join(' ')}`, '重置全部: mihomo-cli reset --full'],
    });
  }
  const namedTargets = resolveResetTargets(names);
  const targets = args.includes('--full') ? RESET_TARGETS : names.length > 0 ? namedTargets : RESET_TARGETS.filter(t => !t.preserveOnBare);
  const ids = new Set(targets.map(t => t.id));
  const needsStop = targets.some(t => t.needsStop);
  const serviceTargeted = ids.has('service');
  const needsServiceState = needsStop || serviceTargeted;
  const readServiceActive = (): boolean => {
    if (!needsServiceState) return false;
    const service = getServiceStatus();
    return service.installed || service.loaded;
  };
  let serviceActive = readServiceActive();

  if (targets.length === 1 && serviceTargeted && !serviceActive) {
    console.log('服务未安装，无需删除');
    return;
  }

  if (ids.has('kernel') && getMihomoPids().length > 0) {
    console.log(colors.yellow('将停止正在运行的内核，删除后需重新下载才能启动'));
  }
  if (serviceTargeted && serviceActive) {
    console.log(colors.yellow('将卸载 launchd 服务（Mixed 模式需重新 install 才能使用）'));
  } else if (needsStop && serviceActive) {
    console.log(colors.yellow('将停止服务并关闭登录自启（安装保留，mihomo-cli start 可重新启动）'));
  }
  console.log(`将删除: ${targets.map(t => t.label).join('、')}`);
  if (ids.has('subs')) {
    console.log(colors.yellow('订阅链接与本地配置将被删除且无法恢复，需重新从机场获取订阅地址'));
  }
  if (
    !args.includes('-y') &&
    !args.includes('--yes') &&
    !(await confirmOrThrow('确认?', {
      nonTtyMessage: '非交互环境无法确认',
      hint: ['跳过确认请加 -y: mihomo-cli reset ... -y'],
    }))
  ) {
    console.log('已取消');
    return;
  }

  serviceActive = readServiceActive();

  let cleanup: CleanupResult | null = null;
  if (serviceActive) {
    if (serviceTargeted) cleanup = await uninstallService();
    else if (needsStop) cleanup = await stopService();
  } else if (needsStop) {
    cleanup = await cleanupAll();
  }
  if (needsStop && cleanup !== null) {
    if (cleanup.remaining.length > 0) {
      throw new CliError(cleanup.remaining.join(', '), {
        label: '进程未能停止，重置中止',
        hint: [MANUAL_PKILL_HINT],
      });
    }
    if (!serviceActive && cleanup.incomplete !== null) {
      warnResidueCleanup(cleanup, { mainOutcome: '重置继续执行', retryCommand: 'mihomo-cli stop' });
    }
  }

  if (!needsStop && serviceTargeted && cleanup !== null && cleanup.remaining.length > 0) {
    printResidueWarning(cleanup.remaining);
  }

  const deleted = new Set<string>();
  for (const target of targets) {
    let hadContent = target.id === 'service' && serviceActive;
    for (const filePath of target.paths()) {
      if (!fs.existsSync(filePath)) continue;
      try {
        rmrf(filePath);
      } catch (e) {
        throw new CliError(`无法删除 ${filePath}: ${(e as Error).message}`, { label: '重置失败' });
      }
      hadContent = true;
    }
    if (hadContent) deleted.add(target.id);
  }

  if (!ids.has('settings') && (ids.has('subs') || ids.has('overwrite'))) {
    updateSettings(settings => {
      const patch: Partial<Settings> = {};
      if (ids.has('subs') && (settings.subscriptions !== undefined || settings.active_subscription !== undefined)) {
        patch.subscriptions = undefined;
        patch.active_subscription = undefined;
        deleted.add('subs');
      }
      if (ids.has('overwrite') && settings.overwrite_enabled !== undefined) {
        patch.overwrite_enabled = undefined;
        deleted.add('overwrite');
      }
      return patch;
    });
  }
  ensureDirs();
  const labels = targets.filter(t => deleted.has(t.id)).map(t => t.label);
  console.log(labels.length > 0 ? colors.green(`已重置: ${labels.join('、')}`) : '没有需要重置的内容');

  if (ids.has('overwrite')) {
    const typos = listTypoOverwriteFiles();
    if (typos.length > 0) {
      console.log(colors.yellow(`另有 ${typos.length} 个疑似覆写文件未被识别、保留未删: ${typos.join('、')}`));
      console.log(colors.gray('  这些文件名不会被加载（合法：overwrite.yaml、overwrite.*.yaml/yml、overwrite.js 等）；确认无用可手动删除'));
    }
  }
}
