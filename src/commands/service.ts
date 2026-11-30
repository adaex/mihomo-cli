import fs from 'node:fs';
import { assertKnownFlags, assertPositionalCount } from '../argv.js';
import { colors } from '../colors.js';
import { assertKernelInstalled } from '../config.js';
import { SERVICE_BINARY_NAME } from '../constants.js';
import { CliError, relabelCliError } from '../errors.js';
import { getServiceStatus } from '../launchctl.js';
import { PATHS } from '../paths.js';
import { getMihomoPids } from '../process-probe.js';
import { printResidueWarning } from '../process-stop.js';
import * as runtime from '../runtime.js';
import { installService, isServiceLaunchPending, uninstallService } from '../service.js';

export async function cmdInstall(args: string[]): Promise<void> {
  assertKnownFlags(args.slice(1), [], 'install');
  assertPositionalCount(args, 0, 1, 'mihomo-cli install');
  assertKernelInstalled();

  const serviceBefore = getServiceStatus();
  const restoreAfterInstall = serviceBefore.running || isServiceLaunchPending(serviceBefore);

  await installService(restoreAfterInstall);

  console.log(`${colors.green('已安装服务')}`);
  console.log(colors.gray(`  plist: ${PATHS.userAgentPlist}`));
  console.log(colors.gray(`  登录项与扩展中显示为: ${SERVICE_BINARY_NAME}`));
  console.log('');

  if (restoreAfterInstall) {
    try {
      await runtime.assertServiceHealthy('恢复运行失败');
    } catch (e) {
      if (!(e instanceof CliError)) throw e;
      throw relabelCliError(e, {
        hint:
          e instanceof runtime.ServiceLaunchPendingError
            ? [...e.hint, '', '服务已安装成功；恢复运行尚未确认，不影响 launchd 继续启动。']
            : [...e.hint, '', '服务已安装成功，仅恢复运行失败；修正配置后可执行 mihomo-cli start 重试。'],
      });
    }
    console.log(colors.green('已按原状态重新启动'));
  } else {
    console.log('启动: mihomo-cli start');
    if (!fs.existsSync(PATHS.configFile)) {
      console.log(colors.gray('  尚无运行时配置，start 会先要求添加订阅'));
    }
  }
  console.log('');
}

export async function cmdUninstall(args: string[]): Promise<void> {
  assertKnownFlags(args.slice(1), [], 'uninstall');
  assertPositionalCount(args, 0, 1, 'mihomo-cli uninstall');
  const status = getServiceStatus();
  const residue = getMihomoPids();

  if (!status.installed && !status.loaded && residue.length === 0) {
    console.log('服务未安装');
    return;
  }

  if (!status.installed && status.loaded) {
    console.log(colors.yellow('未找到 plist，但服务仍处装载状态（plist 可能被手动删除）'));
    console.log('将执行 launchctl bootout 卸载残留任务');
  }

  let remaining: number[];
  if (status.installed || status.loaded) {
    const cleanup = await uninstallService();
    console.log(colors.green('已卸载服务'));
    remaining = cleanup.remaining;
  } else {
    remaining = residue;
  }

  if (remaining.length > 0) {
    console.log('');
    printResidueWarning(remaining);
  }

  console.log(colors.gray('重新安装: mihomo-cli install'));
  console.log(colors.gray('彻底移除 mihomo-cli:'));
  console.log(colors.gray('  mihomo-cli reset --full      # 删除受管数据（订阅/内核/日志等）'));
  console.log(colors.gray('  npm uninstall -g mihomo-cli'));
  console.log('');
}
