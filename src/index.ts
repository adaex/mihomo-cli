import fs from 'node:fs';
import { satisfies } from 'compare-versions';
import { assertKnownFlags, assertPositionalCount } from './argv.js';
import { stderrColors } from './colors.js';
import { printCommandHelp } from './commands/help.js';
import { allCommandTokens, findCommand } from './commands/registry.js';
import { DEFAULT_MIXED_PORT, isValidPortNumber, NODE_ENGINES } from './constants.js';
import { CliError, errorMessage } from './errors.js';
import { isSilentSigint, terminateActiveChildren } from './lifecycle.js';
import { cleanupStaleTmpFiles, ensureDirs, PATHS, withCommandLock } from './paths.js';
import { clearSelfProxyEnv, recordClearedProxyEnv } from './proxy-env.js';
import { isRoot } from './sudo.js';
import { suggestSimilar } from './suggest.js';

process.on('SIGINT', () => {
  terminateActiveChildren('SIGINT');
  if (!isSilentSigint()) {
    console.error('\n正在退出...');
  }
  process.exit(130);
});

process.on('SIGTERM', () => {
  terminateActiveChildren('SIGTERM');
  process.exit(143);
});

process.on('uncaughtException', (e: unknown) => {
  console.error(`\n未捕获的异常: ${errorMessage(e)}`);
  if (e instanceof Error && e.stack) {
    console.error(e.stack.split('\n').slice(1).join('\n'));
  }
  process.exit(1);
});

process.on('unhandledRejection', (reason: unknown) => {
  console.error(`\n未处理的 Promise 拒绝: ${errorMessage(reason)}`);
  process.exit(1);
});

/** 在守卫与建目录前纯读 Mixed 端口；文件缺失、损坏或端口非法时回退默认值。 */
function readSelfMixedPortEarly(): number {
  try {
    const raw = JSON.parse(fs.readFileSync(PATHS.settingsFile, 'utf8')) as { ports?: { mixed?: unknown } } | null;
    const mixed = raw?.ports?.mixed;
    if (isValidPortNumber(mixed)) return mixed;
  } catch {
    // 仅服务自指代理判断，不能提前阻断命令
  }
  return DEFAULT_MIXED_PORT;
}

function clearProxyEnv(): void {
  const cleared = clearSelfProxyEnv(process.env, readSelfMixedPortEarly());
  if (Object.keys(cleared).length > 0) recordClearedProxyEnv(cleared);
}

/** 跳过入口检查、目录初始化和临时文件清扫的只读元命令（无参默认路由至 help，同样零副作用） */
const GUARD_EXEMPT_COMMANDS = new Set(['help', 'version']);

function assertNotRoot(commandName: string): void {
  if (!isRoot()) return;

  throw new CliError('请不要用 sudo 运行 mihomo-cli', {
    label: '身份错误',
    hint: [
      '服务是用户级 LaunchAgent（域 gui/<uid>）。以 root 运行时域变成 gui/0，',
      'launchctl 一律返回 125，会导致服务状态判断与安装域错位。',
      '',
      `请去掉 sudo 重试:  mihomo-cli ${commandName}`,
      '',
      'TUN 模式需要的 root 权限由 CLI 内部按需申请，无需在外层加 sudo。',
    ],
  });
}

function assertSupportedNodeVersion(): void {
  if (!NODE_ENGINES) return;
  const current = process.versions.node;
  if (satisfies(current, NODE_ENGINES)) return;
  throw new CliError(`Node 版本过低（当前 ${current}，需要 ${NODE_ENGINES}）`, {
    label: 'Node 版本不支持',
    hint: ['升级 Node 后重试，例如:', '  brew upgrade node', '  或用 nvm: nvm install --lts && nvm use --lts', '', `当前解释器: ${process.execPath}`],
  });
}

function assertSupportedPlatform(): void {
  if (process.platform === 'darwin') return;
  if (process.env.MIHOMO_CLI_ALLOW_ANY_PLATFORM === '1') return;
  throw new CliError(`mihomo-cli 目前仅支持 macOS（当前平台: ${process.platform}）`, {
    label: '平台不支持',
    hint: [
      '服务托管依赖 launchd、目录/UI 打开依赖 open、提权依赖 sudo，均无其他平台实现。',
      'Windows / Linux 适配尚无时间表。',
      '如需在非 macOS 上开发调试，可设 MIHOMO_CLI_ALLOW_ANY_PLATFORM=1（功能不保证可用）。',
    ],
  });
}

async function main(): Promise<void> {
  clearProxyEnv();

  const args = process.argv.slice(2);
  const effectiveRawArgs = args.length === 0 ? ['help'] : args;
  const token = effectiveRawArgs[0].toLowerCase();
  const command = findCommand(token);

  if (!command) {
    const suggestion = suggestSimilar(token, allCommandTokens());
    throw new CliError(`未知命令: ${token}`, {
      hint: [suggestion.length > 0 ? `是否想输入: ${suggestion.join(' / ')}?` : '使用 "mihomo-cli help" 查看帮助'],
    });
  }

  if (!GUARD_EXEMPT_COMMANDS.has(command.name)) {
    assertSupportedNodeVersion();
    assertSupportedPlatform();
    assertNotRoot(command.name);
    ensureDirs();
    cleanupStaleTmpFiles();
  }

  if (command.group === 'meta') {
    assertKnownFlags(effectiveRawArgs.slice(1), [], command.name);
    assertPositionalCount(effectiveRawArgs, command.name === 'help' ? 1 : 0, 1, `mihomo-cli ${command.name}`);
  }

  if (command.group !== 'meta' && (effectiveRawArgs[1] === '-h' || effectiveRawArgs[1] === '--help' || effectiveRawArgs[1] === 'help')) {
    printCommandHelp(command);
    return;
  }

  const handlerArgs = command.rewrite ? command.rewrite(effectiveRawArgs) : effectiveRawArgs;
  const shouldLock = typeof command.mutates === 'function' ? command.mutates(handlerArgs) : Boolean(command.mutates);
  if (shouldLock) {
    await withCommandLock(() => command.handler(handlerArgs));
  } else {
    await command.handler(handlerArgs);
  }
}

main().catch(e => {
  if (e instanceof CliError) {
    console.error(`${stderrColors.red(`${e.label}:`)} ${e.message}`);
    for (const line of e.hint) console.error(line);
    process.exit(e.exitCode);
  }
  console.error(`${stderrColors.red('错误:')} ${errorMessage(e)}`);
  if (e instanceof Error && e.stack) console.error(e.stack.split('\n').slice(1).join('\n'));
  process.exit(1);
});
