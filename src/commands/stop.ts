import { assertKnownFlags, assertPositionalCount } from '../argv.js';
import { colors } from '../colors.js';
import { CliError } from '../errors.js';
import { getServiceStatus } from '../launchctl.js';
import { getMihomoPids } from '../process-probe.js';
import { MANUAL_PKILL_HINT, stop } from '../process-stop.js';
import { stopService } from '../service.js';
import type { StopResult } from '../types.js';

function handleStopResult(result: StopResult): void {
  if (result.remaining && result.remaining.length > 0) {
    throw new CliError(result.remaining.join(', '), { label: '部分进程未终止', hint: MANUAL_PKILL_HINT });
  }
}

export async function cmdStop(args: string[]): Promise<void> {
  assertKnownFlags(args.slice(1), [], 'stop');
  assertPositionalCount(args, 0, 1, 'mihomo-cli stop');

  const status = getServiceStatus();
  const pids = getMihomoPids();

  const needsServiceWork = status.loaded || (status.installed && !status.disabled);
  if (!needsServiceWork && pids.length === 0) {
    console.log(colors.yellow('不在运行'));
    return;
  }

  if (!needsServiceWork) {
    console.log(`停止 ${pids.length} 个进程...`);
    handleStopResult(await stop());
    console.log(colors.green('已停止'));
    return;
  }

  const cleanup = await stopService();
  handleStopResult(cleanup);

  console.log(`${colors.green('已停止')}${colors.gray('（已关闭登录自启，mihomo-cli start 可重新启动）')}`);
}
