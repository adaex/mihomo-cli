import { assertKnownFlags, assertPositionalCount, getNonFlagArg, hasFlag, parseIntArg } from '../argv.js';
import { colors } from '../colors.js';
import { assertKernelInstalled, runtimeModeLabel } from '../config.js';
import { DEFAULT_AUTO_UPDATE_TIMEOUT, DEFAULT_MIXED_PORT } from '../constants.js';
import { CliError, relabelCliError } from '../errors.js';
import { START_RESTART_FLAG_FORMS as START_FLAGS } from '../flags.js';
import { getServiceStatus } from '../launchctl.js';
import * as runtime from '../runtime.js';
import { disableServiceAutoStart, tunBlockedByRunningService } from '../service.js';
import { getPortsOrNull } from '../settings.js';
import * as subscription from '../subscription.js';
import { firstLine } from '../text.js';
import type { PreparedConfig, RuntimeMode } from '../types.js';

import { printStatus } from './status.js';

export function resolveStartMode(args: string[]): RuntimeMode {
  const modeArg = getNonFlagArg(args, 1);
  const modeToken = modeArg?.toLowerCase();
  if (modeToken !== undefined && modeToken !== 'tun' && modeToken !== 'mixed') {
    throw new CliError(`未知的启动模式: ${modeArg}`, { hint: '用法: mihomo-cli start [tun|mixed]（默认 mixed）' });
  }
  return modeToken === 'tun' ? 'tun' : 'mixed';
}

export async function cmdStart(args: string[]): Promise<void> {
  assertKnownFlags(args, START_FLAGS, 'start [tun|mixed]');
  assertPositionalCount(args, 1, 1, 'mihomo-cli start [tun|mixed] [-s] [-u ms]');
  const targetMode = resolveStartMode(args);
  const skipUpdate = hasFlag(args, '-s', '--no-update');
  const updateTimeout = parseIntArg(args, '-u', '--update-timeout', DEFAULT_AUTO_UPDATE_TIMEOUT);
  let disabledAutoStartForTun = false;

  assertKernelInstalled();

  const serviceBefore = getServiceStatus();

  if (targetMode === 'tun') {
    if (serviceBefore.loaded) {
      throw tunBlockedByRunningService();
    }

    if (serviceBefore.installed && !serviceBefore.disabled) {
      disableServiceAutoStart();
      disabledAutoStartForTun = true;
      console.log(colors.gray('已临时关闭服务自启（避免重启后服务拿 TUN 配置启动）'));
      console.log(colors.gray('TUN 用完后 mihomo-cli start 可恢复'));
      console.log('');
    }
  } else if (!serviceBefore.installed) {
    if (serviceBefore.loaded) {
      throw new CliError('服务处于异常状态（plist 不存在，但任务仍装载）', {
        hint: ['先清理残留任务，再重新安装:', '  mihomo-cli uninstall', '  mihomo-cli install'],
      });
    }
    throw new CliError('服务未安装', {
      hint: ['Mixed 模式由 launchd 服务托管，需先安装:', '  mihomo-cli install', '', '临时使用可走 TUN: mihomo-cli tun'],
    });
  }

  try {
    const sub = subscription.requireActiveSubscription();

    if (!skipUpdate) {
      await subscription.autoUpdateStaleSubscription({ timeout: updateTimeout });
    }

    const prepared: PreparedConfig = await subscription.prepareConfigForStart(targetMode, sub.name);
    const configInfo = subscription.commitPreparedConfig(prepared);

    console.log([colors.cyan(runtimeModeLabel(targetMode)), sub.name, subscription.formatProxySummary(configInfo)].join(' · '));

    const pid = await runtime.launchOrRestart(targetMode);
    console.log(`${colors.green('已启动')}${pid ? ` (PID ${pid})` : ''}`);
  } catch (e) {
    if (e instanceof CliError && disabledAutoStartForTun) {
      throw relabelCliError(e, {
        hint: [...e.hint, '', '服务自启已被关闭（启动 TUN 前关闭以避免自启失败循环）。', '恢复 Mixed 模式: mihomo-cli start'],
      });
    }
    throw e;
  }

  try {
    await printStatus();
  } catch (e) {
    console.log(colors.yellow(`状态展示失败（不影响已完成的启动）: ${firstLine((e as Error).message)}`));
  }

  if (targetMode === 'mixed') {
    const mixedPort = getPortsOrNull()?.mixed ?? DEFAULT_MIXED_PORT;
    console.log(colors.gray(`提示: Mixed 不自动修改 macOS 系统代理；需要代理的具体应用请配置 HTTP/SOCKS5 127.0.0.1:${mixedPort}（TUN 模式无需）`));
  } else {
    console.log(colors.gray('TUN 为临时进程，关闭终端不会停止；停止: mihomo-cli stop（之后 mihomo-cli start 恢复 Mixed）'));
  }
  console.log('');
}
