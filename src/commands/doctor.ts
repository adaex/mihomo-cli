import fs from 'node:fs';

import { compareVersions } from 'compare-versions';
import { assertKnownFlags, assertPositionalCount } from '../argv.js';
import { colors } from '../colors.js';
import { deriveRuntimeMode, getConfigInfo, getKernelVersion, hasKernel, probeKernelVersion } from '../config.js';
import { CONTROLLER_PORT, DEFAULT_MIXED_PORT, VERSION } from '../constants.js';
import { CliError } from '../errors.js';
import { formatDate, formatRelativeTime } from '../format.js';
import { checkUpdate, hasGh, resolveReleaseQuery } from '../kernel.js';
import { getServiceStatus } from '../launchctl.js';
import { KERNEL_SELF_BACKUP_DIR, KERNEL_SELF_UPDATE_DIR, PATHS, USER_DATA_DIR } from '../paths.js';
import { isProxyPortListening, lsofListenPids, probeProxyConnectivity } from '../proxy-probe.js';
import { getRunningState } from '../runtime.js';
import { describeAbnormalExit } from '../service.js';
import { getPorts, getPortsOrNull, getSubscriptionsWithCache, isValidSettingsContent, requireSubscriptionRawConfig } from '../settings.js';
import { getActiveSubscription, isSubscriptionStale, prepareConfigForStart, resolveUpdateInterval } from '../subscription.js';
import { firstLine, shellQuote } from '../text.js';
import type { KernelUpdateInfo } from '../types.js';
import { getLatestNpmVersion } from './update.js';

/** 限时等待：GitHub 查询在 doctor 里只给数秒，超时按「不可达」降级为 skip，不拖慢体检。
 * 用 AbortSignal 而非单纯弃掉 promise：弃置后子进程的 stdio 管道仍占住事件循环，
 * 报告打完后进程要等满子进程自身超时（curl --max-time 120s）才退——abort 会把
 * 子进程一并杀掉（checkUpdate 把 signal 透传给 gh/curl 两路，abort 以 AbortError 原样上抛）。
 * 刻意不叫 withTimeout：errors.ts 有同名函数接 Promise（无 AbortSignal 语义），
 * 同名异构是搬运陷阱——误用 errors 版会丢 abort，恰是本函数存在的理由 */
function withAbortableTimeout<T>(promise: (signal: AbortSignal) => Promise<T>, ms: number): Promise<T> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), ms);
  return promise(controller.signal).finally(() => clearTimeout(timer));
}

type CheckStatus = 'ok' | 'warn' | 'fail' | 'skip';

interface Check {
  name: string;
  status: CheckStatus;
  detail: string;
  fix?: string;
  /** 失败详情（如内核原文与本次生效的覆写清单）。行自带缩进，原样打印即挂在该项之下 */
  notes?: string[];
}

async function collectChecks(): Promise<Check[]> {
  const checks: Check[] = [];
  const push = (name: string, status: CheckStatus, detail: string, fix?: string, notes?: string[]): void => {
    checks.push({ name, status, detail, fix, notes });
  };

  // npm 查询与本地检查并行。先接住查询错误，即使体检提前退出也不会留下未处理的 Promise 拒绝
  const latestVersionPromise = getLatestNpmVersion(4_000).catch(() => null);

  // 服务状态与内核版本各探测一次，版本查询和本地检查使用同一份结果
  const earlyService = getServiceStatus();
  const earlyState = getRunningState(earlyService);
  // 端口只用于选通道：settings.ports 损坏时降级为「不探测本机代理」（getPortsOrNull），
  // 非法值由下方「端口配置」检查项单独报出
  const kernelProxyPort = earlyState.running ? (getPortsOrNull()?.mixed ?? null) : null;
  const kernelProbe = hasKernel() ? probeKernelVersion() : null;
  // 版本查询出网与 mihomo-cli kernel 同口径（代理在跑直接经代理、无代理才 gh 认证），
  // 决策走 kernel.resolveReleaseQuery 唯一出口——doctor 无 --mirror/--proxy，按无覆盖传入。
  // 只有安装了内核且无代理可用时，版本查询才可能用到 gh
  const releaseQuery = resolveReleaseQuery({
    mirror: null,
    isOverride: false,
    ghAvailable: kernelProbe !== null && kernelProxyPort === null && hasGh(),
    proxyPort: kernelProxyPort,
    proxyOverride: null,
  });
  // 失败原因要带进跳过项（catch 保留 Error 而非折叠成 null）：checkUpdate 的失败不只有
  // 网络一类——「全部是预发行版」「响应不是合法 JSON」「未找到 curl」都曾真实发生，
  // 一律渲染成「GitHub 不可达」会把数据形态/缺依赖问题误导成网络问题，体检恰恰是
  // 干诊断的。超时（withAbortableTimeout 的 abort，name 为 AbortError）仍按不可达说
  const kernelVersionPromise: Promise<KernelUpdateInfo | Error | null> = kernelProbe
    ? withAbortableTimeout(
        signal =>
          checkUpdate({
            proxy: releaseQuery.proxy,
            useGh: releaseQuery.useGh,
            signal,
            currentVersion: getKernelVersion(kernelProbe),
          }),
        4_000,
      ).catch((e: unknown) => (e instanceof Error ? e : null))
    : Promise.resolve(null);

  // === 内核 ===
  if (!kernelProbe) {
    push('内核', 'fail', '未安装', 'mihomo-cli kernel');
  } else if (kernelProbe.status === 0 && kernelProbe.version !== null) {
    push('内核', 'ok', getKernelVersion(kernelProbe) || '可执行');
  } else if (kernelProbe.spawnError) {
    push('内核', 'fail', `二进制无法执行（${kernelProbe.spawnError.message}）`, '重新下载: mihomo-cli kernel');
  } else {
    push('内核', 'fail', `二进制无法执行（退出码 ${kernelProbe.status}）`, '重新下载: mihomo-cli kernel');
  }

  // === 内核面板自升级目录 ===
  // 两个目录性质不同，不能合并成一条「残留」告警（上游 update_core.go 已核对）：
  // - meta-update 是下载暂存，updater defer 清理——存在即升级被异常中断，真残留，warn
  // - meta-backup 是旧内核副本，成功路径**从不清理**（有意保留供回滚，每次升级覆盖写），
  //   面板升级成功一次它就常在——按残留 warn 等于永久误报，会训练用户无视 doctor 告警；
  //   归为信息项，删除口径写进 detail（ok 项不渲染 fix/notes），且绝不与暂存共用一条 rm -rf
  if (fs.existsSync(KERNEL_SELF_UPDATE_DIR)) {
    push('内核自升级残留', 'warn', `中断的下载暂存: ${KERNEL_SELF_UPDATE_DIR}`, `rm -rf -- ${shellQuote(KERNEL_SELF_UPDATE_DIR)}`);
  }
  if (fs.existsSync(KERNEL_SELF_BACKUP_DIR)) {
    push('内核自升级备份', 'ok', `旧内核副本（面板升级自动保留，供回滚；确认新版稳定后可删: rm -rf -- ${shellQuote(KERNEL_SELF_BACKUP_DIR)}）`);
  }

  // === 数据目录 ===
  try {
    fs.accessSync(USER_DATA_DIR, fs.constants.W_OK);
    push('数据目录', 'ok', USER_DATA_DIR);
  } catch {
    push('数据目录', 'fail', `不可写: ${USER_DATA_DIR}`, '检查目录权限');
  }

  // === settings.json ===
  if (fs.existsSync(PATHS.settingsFile)) {
    if (isValidSettingsContent(fs.readFileSync(PATHS.settingsFile, 'utf8'))) {
      push('设置文件', 'ok', '格式有效');
    } else {
      push('设置文件', 'warn', '格式损坏或非对象，读取时会回退默认并备份为 .bak', '删除或修复 settings.json');
    }
  } else {
    push('设置文件', 'ok', '未创建（使用默认设置）');
  }

  // === 订阅 ===
  const subs = getSubscriptionsWithCache();
  const active = getActiveSubscription();
  if (subs.length === 0) {
    push('订阅', 'warn', '未配置', 'mihomo-cli sub add <url>');
  } else {
    push('订阅', 'ok', `${subs.length} 个${active ? `，当前: ${active.name}` : ''}`);
    if (active) {
      // 名称非法（手改 settings.json 写入路径形态等）或条目在而本地文件没了，
      // 都由 requireSubscriptionRawConfig 抛 CliError——体检是诊断面，不能被坏状态
      // 击穿（同列表面板的姿态），包成 fail 检查项继续；fix 直接取错误自带的指引
      try {
        requireSubscriptionRawConfig(active.name);
        push('订阅配置', 'ok', `"${active.name}" 配置文件存在`);
      } catch (e) {
        const err = e as CliError;
        push('订阅配置', 'fail', err.message, err.hint[0] ?? '手工修正 settings.json 中的订阅名后重试');
      }
      // 缓存新鲜度：超过更新间隔未更新 → 提醒（不判失败，start 会自动更新）
      const cached = subs.find(s => s.name === active.name);
      if (cached?.updated_at) {
        const rel = formatRelativeTime(cached.updated_at);
        if (isSubscriptionStale(cached)) {
          // stale 判据要求 updated_at 不晚于当前时间，此时 rel 必非 null（?? 仅为类型兜底）
          push('订阅新鲜度', 'warn', `${rel ?? '未知'}更新，已超过 ${resolveUpdateInterval(cached.update_interval)} 小时间隔`, 'mihomo-cli sub update');
        } else {
          // rel 为 null 只可能是未来/非法时间戳（时钟偏移或缓存被手改），如实标注
          push('订阅新鲜度', 'ok', rel ? `${rel}更新` : `更新时间记录异常（${formatDate(cached.updated_at)}）`);
        }
      }
    }
  }

  // === 服务 ===（earlyService 在函数开头取，全段复用同一份快照）
  if (!earlyService.installed && !earlyService.loaded) {
    push('服务', 'warn', '未安装（Mixed 模式需要）', 'mihomo-cli install');
  } else if (!earlyService.installed) {
    push('服务', 'fail', 'plist 不存在但任务仍装载，KeepAlive 会持续拉起内核', 'mihomo-cli uninstall');
  } else if (earlyService.running) {
    const abnormalExit = describeAbnormalExit(earlyService);
    push('服务', 'ok', `运行中${earlyService.disabled ? '（自启已关闭）' : ''}${abnormalExit ? `，上次异常退出（${abnormalExit}）` : ''}`);
    if (abnormalExit) {
      push('服务稳定性', 'warn', `内核上次异常退出（${abnormalExit}）`, 'mihomo-cli logs 0 查看原因');
    }
  } else {
    // installed && !running：装着、自启开着、却没在跑且上次异常退出 —— 内核在被
    // KeepAlive 反复拉起。与「用户主动 stop」（disabled）区分开，前者是崩溃循环，必须醒目告警。
    // 判据经 describeAbnormalExit 收口，信号死亡（不写 last exit code）同样能检出
    const abnormalExit = describeAbnormalExit(earlyService);
    if (!earlyService.disabled && abnormalExit) {
      push('服务', 'fail', `内核上次异常退出（${abnormalExit}），launchd 正在反复拉起`, 'mihomo-cli logs 0 查看原因，mihomo-cli stop 停止重试');
    } else {
      push('服务', 'ok', `已安装，未运行${earlyService.disabled ? '（自启已关闭）' : ''}`);
    }
  }

  // === 端口 ===
  // getPorts 对非法 ports 抛错：转成检查项（fail），不能让整个体检崩在半路。
  // 兜底用默认端口继续查——配置非法已单独报出，端口检查项用默认值不产生误导
  const info = getConfigInfo();
  // 连通性探测（经代理 curl gstatic，不通时固定等满 2s）与下方配置原生校验（mihomo -t，
  // 可达数百 ms、超时 30s）互不依赖，需要的 state/info 此刻已齐——先发起、到连通性段
  // 再 await，让两段网络/子进程等待重叠，代理不通时少等约 2s。push 顺序不变，展示顺序不变。
  // probeProxyConnectivity 全 try/catch 永不 reject（与上方 npm promise 的防御同构），
  // 提前发起无 unhandled rejection 风险；体检内只在此处 await 一次，不会重复发请求
  const connectivityPromise = earlyState.running && info?.mixedPort ? probeProxyConnectivity(info.mixedPort) : null;
  let configuredPorts = { mixed: DEFAULT_MIXED_PORT, controller: CONTROLLER_PORT };
  try {
    configuredPorts = getPorts();
  } catch (e) {
    push('端口配置', 'fail', (e as Error).message, '修正 settings.json 的 ports（1-65535 整数，mixed 与 controller 不能相同）');
  }
  const mixedPort = earlyState.running ? (info?.mixedPort ?? configuredPorts.mixed) : configuredPorts.mixed;
  const controllerPort = earlyState.running ? (info?.controllerPort ?? configuredPorts.controller) : configuredPorts.controller;

  const checkEndpointPort = async (name: string, portKey: 'mixed' | 'controller', port: number): Promise<void> => {
    const listenerPids = lsofListenPids(port);
    if (earlyState.running) {
      if (listenerPids && listenerPids.length > 0) {
        if (earlyState.pid !== null && !listenerPids.includes(earlyState.pid)) {
          push(
            name,
            'fail',
            `${port} 被其他进程占用（PID ${listenerPids.join(', ')}），非当前内核（PID ${earlyState.pid}）`,
            `lsof -nP -iTCP:${port} 查看占用者，或在 settings.json 配置 ports.${portKey}`,
          );
        } else {
          push(name, 'ok', `${port} 正在监听`);
        }
        return;
      }
      // macOS 非 root 用户的 lsof 看不到 root 属主进程（TUN 内核）的监听 socket：
      // TUN 运行时回退回环 TCP 探活，避免对正常运行的 TUN 误报未监听
      if (earlyState.kind === 'tun' && (await isProxyPortListening('127.0.0.1', port))) {
        push(name, 'ok', `${port} 正在监听`);
        return;
      }
      push(name, 'fail', `内核在跑但 ${port} 未监听`, 'mihomo-cli logs 0 查看原因');
      return;
    }

    if ((listenerPids && listenerPids.length > 0) || (await isProxyPortListening('127.0.0.1', port))) {
      const ownerNote = listenerPids && listenerPids.length > 0 ? `（PID ${listenerPids.join(', ')}）` : '';
      push(name, 'warn', `${port} 被其他进程占用${ownerNote}，start 会失败`, `lsof -nP -iTCP:${port} 查看占用者，或在 settings.json 配置 ports.${portKey}`);
    } else {
      push(name, 'ok', `${port} 空闲`);
    }
  };

  await checkEndpointPort('混合端口', 'mixed', mixedPort);
  await checkEndpointPort('控制器端口', 'controller', controllerPort);

  // === 配置原生校验 ===
  if (active && hasKernel()) {
    try {
      const mode = deriveRuntimeMode(info);
      const { warnings } = await prepareConfigForStart(mode, active.name);
      if (warnings.length > 0) {
        // 内核校验是通过的，不升为 fail；但 warnings 是「配置没按用户预期生效」的信号
        // （脚本 ctx.warn、锁定键被剥除、TUN 强制开 DNS），丢掉的话体检反而成了盲区。逐条挂
        // notes，缩进沿用 hint 的样式；措辞强调校验已过，提示不等于失败
        push(
          '配置构建',
          'warn',
          `当前订阅通过内核校验（${mode}），另有 ${warnings.length} 条配置提示`,
          undefined,
          warnings.map(w => `  ${w}`),
        );
      } else {
        push('配置构建', 'ok', `当前订阅通过内核校验（${mode}）`);
      }
    } catch (e) {
      // hint 带着内核原文与本次生效的覆写清单；只取 message 首行会把唯一有用的线索丢掉
      // （体检是紧凑列表，滤掉纯排版空行）
      const notes = e instanceof CliError ? e.hint.filter(l => l.trim().length > 0) : undefined;
      push('配置构建', 'fail', firstLine((e as Error).message), '修正订阅或覆写后 mihomo-cli start', notes);
    }
  } else {
    push('配置构建', 'skip', active ? '未安装内核，跳过校验' : '无订阅，跳过');
  }

  // === 连通性 ===
  // 探测在端口段之前已发起（见 connectivityPromise），此处收口
  if (connectivityPromise) {
    const probe = await connectivityPromise;
    if (probe.ok) {
      push('代理连通', 'ok', `HTTP ${probe.statusCode}（${probe.durationMs}ms）`);
    } else {
      push('代理连通', 'warn', `不通: ${probe.error}`, '节点可能失效，mihomo-cli ui 切换节点');
    }
  } else {
    push('代理连通', 'skip', '未运行');
  }

  // === 内核版本 ===
  // 与 CLI 版本同结构：查询在函数开头发起、此处收口。未装内核时「内核」项已 fail，
  // 不再重复列版本；GitHub 不可达/超时 skip（内核更新不是本机体检能解决的问题）
  const kernelInfo = await kernelVersionPromise;
  const kernelPresent = hasKernel();
  // 失败（不可达/超时/数据形态）与「查询发起时有内核、收口时已无」收敛为一个 skip 分支：
  // 超时（AbortError）按不可达说、不带原因——它就是「不可达」的一种；内核已无时去掉
  // 「GitHub 不可达」前缀（两者隔着多个 await，并发 reset 删内核即如此），不把 Error
  // 漏进 needsUpdate 分支；其余失败带首行原因（多行错误的其余行有各自的渲染归属）
  if (kernelInfo instanceof Error || (kernelInfo === null && kernelPresent)) {
    const detail = kernelInfo instanceof Error && (kernelInfo.name !== 'AbortError' || !kernelPresent) ? `（${firstLine(kernelInfo.message)}）` : '';
    push('内核版本', 'skip', `${kernelPresent ? 'GitHub 不可达，跳过检查' : '跳过检查'}${detail}`);
  } else if (kernelInfo?.needsUpdate) {
    push('内核版本', 'warn', `当前 ${kernelInfo.current}，最新 ${kernelInfo.latest}`, 'mihomo-cli kernel');
  } else if (kernelInfo) {
    push('内核版本', 'ok', `${kernelInfo.current}（最新）`);
  }

  // === CLI 版本 ===
  // 查询在本函数开头就已发起（与本地检查重叠），这里只取结果。
  // 短超时 + 失败 skip：registry 不可达很常见（国内网络），体检不该因此多红一项；
  // 用 compareVersions 判方向，本地比 latest 新（dev 链接/beta）不告警
  const latest = await latestVersionPromise;
  if (latest === null) {
    push('CLI 版本', 'skip', 'npm registry 不可达，跳过检查');
  } else {
    // 非 semver 的 latest（私有 registry、异常 npm 输出）按 skip 渲染，不击穿体检——
    // update.ts 的 resolveUpdateAction 有同款 try/catch，两侧口径一致
    try {
      if (compareVersions(latest, VERSION) > 0) {
        push('CLI 版本', 'warn', `当前 ${VERSION}，最新 ${latest}`, 'mihomo-cli update');
      } else {
        push('CLI 版本', 'ok', `${VERSION}（最新）`);
      }
    } catch {
      push('CLI 版本', 'skip', `最新版本号无法比较（${latest}），跳过检查`);
    }
  }

  return checks;
}

export async function cmdDoctor(args: string[] = []): Promise<void> {
  assertKnownFlags(args.slice(1), [], 'doctor');
  // 不接受位置参数：校验先于探测/网络等慢速副作用
  assertPositionalCount(args, 0, 1, 'mihomo-cli doctor');
  const checks = await collectChecks();

  console.log('');
  for (const c of checks) {
    const mark = c.status === 'ok' ? colors.green('✓') : c.status === 'warn' ? colors.yellow('!') : c.status === 'fail' ? colors.red('✗') : colors.gray('·');
    console.log(`${mark} ${colors.bold(c.name)}: ${c.detail}`);
    if (c.status !== 'ok' && c.status !== 'skip') {
      for (const line of c.notes ?? []) console.log(colors.gray(line));
      if (c.fix) console.log(colors.gray(`  修复: ${c.fix}`));
    }
  }

  const ok = checks.filter(c => c.status === 'ok').length;
  const warn = checks.filter(c => c.status === 'warn').length;
  const fail = checks.filter(c => c.status === 'fail').length;
  const skip = checks.filter(c => c.status === 'skip').length;
  console.log('');
  console.log(`体检完成: ${ok} 项正常，${warn} 项警告，${fail} 项异常${skip > 0 ? `，${skip} 项跳过` : ''}`);
  console.log('');

  if (fail > 0) {
    throw new CliError(`发现 ${fail} 项异常`, {
      label: '体检未通过',
      hint: checks.filter(c => c.status === 'fail' && c.fix).map(c => `${c.name}: ${c.fix}`),
    });
  }
}
