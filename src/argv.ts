import { DEFAULT_AUTO_UPDATE_TIMEOUT } from './constants.js';
import { CliError } from './errors.js';
import { collectFlagValues, consumesNextToken, matchValueFlagToken, START_RESTART_FLAGS, VALUE_FLAGS } from './flags.js';

/**
 * argv 解析：白名单校验、位置参数计数、带值选项取值、start 选项透传。
 * 带值选项的三种形式（exact / attached 短选项 / 等号长选项）统一走 flags.ts 登记表的
 * matchValueFlagToken 判定——白名单、取值、透传三处共用，不允许「白名单放行、
 * 解析器静默丢弃或回退默认」的漂移。
 */

/** 是否出现某布尔选项（短或长形式） */
export function hasFlag(args: string[] | undefined, short: string, long?: string): boolean {
  return !!args && (args.includes(short) || (long !== undefined && args.includes(long)));
}

/**
 * 校验 args 中的 flag 是否都在白名单内。拼错的 flag 被静默跳过会让用户以为选项生效了、
 * 实际行为完全没变，故未知即报错。**裸 `-` 不豁免**：本 CLI 没有「- 表示 stdin」的
 * 约定，静默吞掉它会让 `sub update -` 被当成无参形态去批量更新、`start -` 静默起
 * 默认代理——必须当未知选项报错。
 *
 * 带值选项的 attached 短选项（`-n200`）与等号长选项（`--lines=200`）由 matchValueFlagToken
 * 统一判定，且基础形式必须同时在白名单内（`logs` 认 `-n200` 但不认 `-u30000`）。
 * 布尔选项不接受任何附加形式（`-s x`、`--no-update=1` 一律报错）。
 */
export function assertKnownFlags(args: string[] | undefined, known: readonly string[], command: string): void {
  if (!args) return;
  const knownSet = new Set(known);
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (!a.startsWith('-')) continue;
    const match = matchValueFlagToken(a);
    if (knownSet.has(a)) {
      // 白名单内的带值选项按统一规则消费下一个值 token（如 `-u -5` 的 `-5` 交由值解析器报数值错误）
      if (match && consumesNextToken(match, args[i + 1])) i++;
      continue;
    }
    // 带值选项的非 exact 形式（`-n200` / `--lines=200`，含可选值选项的 `--mirror=x`）：
    // 判定收口在 matchValueFlagToken
    if (match && match.form !== 'exact' && knownSet.has(match.baseForm)) continue;
    // 白名单为空的命令（dir/stop 等不接受任何选项）不打「可用选项: 」——
    // 那会渲染成空列表，看着像是工具自己没填上。改说「该命令不接受任何选项」。
    // `-h`/`--help` 单独点一句：它只在紧跟命令名的位置生效（index.ts 的命令级帮助
    // 拦截），出现在别处（`start -s -h`、`sub use -h`）才走到这里——只说「顶层可用」
    // 会把存在命令级帮助这件事说没了，用户被引去翻综合帮助
    const isHelpFlag = a === '-h' || a === '--help';
    const helpNote = isHelpFlag ? ['', `${a} 要紧跟命令名才显示该命令的帮助（例: mihomo-cli start ${a}）；综合帮助: mihomo-cli help`] : [];
    // 单横线 + 多字符（`-name`、`-my-sub`）走到这里不是任何本命令选项形态：用户极可能
    // 是在填名称位置写了 `-` 开头（订阅名/文件名 argv 一律当选项拦）。判据取「本命令
    // 不带任何带值选项」——有带值选项时 `-n200`/`-u30000` 这类 attached 误用更可能是
    // 选项写法问题，「可用选项」列表即修正指引；单字符（`-x`）是拼错的短选项同理
    const hasValueFlag = known.some(f => VALUE_FLAGS.has(f));
    const looksLikeName = a.length > 2 && !a.startsWith('--') && !hasValueFlag;
    const nameNote = looksLikeName ? ['', `若这是在填写名称：名称不能以 \`-\` 开头（argv 会把它当选项拦截），请去掉前导 \`-\``] : [];
    throw new CliError(`未知的选项: ${a}`, {
      label: '参数错误',
      hint: [known.length > 0 ? `可用选项: ${known.join(', ')}` : '该命令不接受任何选项', ...helpNote, ...nameNote, '', `用法: mihomo-cli ${command}`],
    });
  }
}

/**
 * 位置参数（非 flag、且不是带值选项的值）按出现顺序。assertPositionalCount 与 getNonFlagArg 共用，
 * 两处跳值口径不许漂移。
 *
 * 带值选项的值不算位置参数；跳值只在下一个 token **不是 flag** 时进行——可选值选项
 * （`--mirror`）裸写后跟 `--proxy 7897` 时它没有值，无条件跳会吞掉 `--proxy` 本身、
 * 把 7897 误判成多余位置参数。
 */
function positionalArgs(args: readonly string[], startIdx: number): string[] {
  const out: string[] = [];
  for (let i = startIdx; i < args.length; i++) {
    const a = args[i];
    if (!a.startsWith('-')) {
      out.push(a);
      continue;
    }
    const match = matchValueFlagToken(a);
    if (match && consumesNextToken(match, args[i + 1])) i++;
  }
  return out;
}

/**
 * 校验非 flag 位置参数的个数不超过命令声明的上限（max），与 assertKnownFlags 配对：
 * flag 侧早已「未知即报错」，位置参数却只认第一个的话，`start mixed garbage` 会忽略
 * garbage 继续执行，不对称。
 */
export function assertPositionalCount(args: string[] | undefined, max: number, startIdx: number, usage: string): void {
  if (!args) return;
  const extra = positionalArgs(args, startIdx)[max];
  if (extra !== undefined) {
    throw new CliError(`多余的参数: ${extra}`, {
      label: '参数错误',
      hint: [`用法: ${usage}`],
    });
  }
}

/**
 * 解析整数选项。全部调用点语义上都是正整数，故 <1、非数字、带尾随垃圾（`5s`）一律
 * 抛错而非静默取值：`-u 5s` 静默取 5（ms）会让自动更新立刻超时。
 * 宁可报错也不给用户一个看似成功的错误结果。三种形式与 assertKnownFlags 同口径。
 * 重复给出（含 exact 与 attached/等号混写）显式报错，不静默取先者——「后写的没生效」
 * 正是 assertKnownFlags 头注释要防的形态，口径与 kernel 的 --mirror/--proxy 一致。
 */
export function parseIntArg(args: string[] | undefined, short: string, long: string, defaultValue: number): number {
  if (!args) return defaultValue;

  const hits = collectFlagValues(args, [short, long]);
  if (hits.length === 0) return defaultValue;

  const { flag, value } = hits[0];
  const hint = [`例如: ${flag} ${defaultValue}`];
  if (hits.length > 1) {
    throw new CliError(`选项 ${flag} 只能指定一次（出现 ${hits.length} 次）`, { hint });
  }
  if (value === null) {
    throw new CliError(`选项 ${flag} 缺少值`, { hint });
  }
  // 只接受纯十进制整数：parseInt('5s') === 5 会静默吞掉单位
  if (!/^\d+$/.test(value.trim())) {
    throw new CliError(`选项 ${flag} 需要正整数，收到 "${value}"`, { hint });
  }
  const val = Number(value);
  if (!Number.isSafeInteger(val) || val < 1) {
    throw new CliError(`选项 ${flag} 需要 >= 1 的整数，收到 "${value}"`, { hint });
  }
  return val;
}

/**
 * 从任意命令的 argv 中抽取 start 支持的启动选项（含其值），供 sub use / ow on|off 触发的
 * 重启透传——`mihomo-cli sub use foo -s` 里的 -s 等选项不透传的话，重启会走默认行为。
 * 选项集合从 flags.ts 的 START_RESTART_FLAGS 派生（单一登记表）。
 */
export function extractStartOptions(args: string[] | undefined): string[] {
  if (!args) return [];
  const out: string[] = [];
  for (let i = 0; i < args.length; i++) {
    const token = args[i];
    // 布尔 start 选项（-s / --no-update）：整 token 精确匹配
    if (START_RESTART_FLAGS.some(f => !f.takesValue && f.forms.includes(token))) {
      out.push(token);
      continue;
    }
    const match = matchValueFlagToken(token);
    if (!match) continue;
    const takesNext = consumesNextToken(match, args[i + 1]);
    if (!match.spec.passthroughToRestart) {
      if (takesNext) i++;
      continue;
    }
    out.push(token);
    // 仅 exact 形式消费下一个值 token；attached / 等号形式自包含，透传整个 token 即可
    if (takesNext) {
      out.push(args[++i]);
    }
  }
  return out;
}

/**
 * 提前校验重启透传选项的值形态。`sub use` / `ow on|off` 的白名单放行 START_RESTART_FLAGS
 * 是为了运行中重启时透传，但未运行、不触发重启时这些选项无人消费——`ow on -u`（缺值）、
 * `sub use foo -u5s`（非法值）必须在这里就报错，不能静默成功。
 * 解析结果不在这里用，cmdStart 重启时自行再取。
 */
export function assertRestartOptionValues(args: string[] | undefined): void {
  if (!args) return;
  parseIntArg(args, '-u', '--update-timeout', DEFAULT_AUTO_UPDATE_TIMEOUT);
}

/** 取第一个非 flag 位置参数（跳值口径与 assertPositionalCount 同源，见 positionalArgs） */
export function getNonFlagArg(args: string[] | undefined, startIdx: number): string | null {
  if (!args) return null;
  return positionalArgs(args, startIdx)[0] ?? null;
}
