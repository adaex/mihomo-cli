import { createRequire } from 'node:module';
import { CliError } from './errors.js';

interface BundledPackageMeta {
  name: string;
  version: string;
  bin: Record<string, string>;
  engines?: { node?: string };
}

declare const __BUNDLED_PKG__: BundledPackageMeta | undefined;

const pkg: BundledPackageMeta =
  typeof __BUNDLED_PKG__ !== 'undefined' ? __BUNDLED_PKG__ : (createRequire(import.meta.url)('../package.json') as BundledPackageMeta);

/** YAML 别名上限（config.ts 与 overwrite.ts 共用） */
export const YAML_MAX_ALIASES = 200;

/** CLI 自身版本与包名（package.json 单一来源） */
export const VERSION: string = pkg.version;
export const PKG_NAME: string = pkg.name;
export const CLI_ALIASES = Object.keys(pkg.bin).filter(name => name !== PKG_NAME);

/** package.json 的 `engines.node` 原文（入口守卫与 pretest 共用） */
export const NODE_ENGINES: string | null = typeof pkg.engines?.node === 'string' ? pkg.engines.node : null;

/** 镜像单一真相源：短别名 → 完整地址，AVAILABLE_MIRRORS 由此派生 */
export const MIRROR_HOST = 'gh-proxy.org';

/** --mirror <短别名> 映射：cdn/v4/v6/axisnow → 完整镜像地址 */
export const MIRROR_ALIASES: Record<string, string> = {
  v4: `https://v4.${MIRROR_HOST}/`,
  v6: `https://v6.${MIRROR_HOST}/`,
  cdn: `https://cdn.${MIRROR_HOST}/`,
  axisnow: `https://axisnow.${MIRROR_HOST}/`,
};

/** 裸域镜像（无子域）：裸 `--mirror` 不给值时的默认选择 */
export const MIRROR_BARE = `https://${MIRROR_HOST}/`;

/**
 * 可用镜像的展示清单（帮助/错误提示用），从 MIRROR_ALIASES 派生。
 * 裸域排最前，与裸 `--mirror` 的默认选择一致。
 */
export const AVAILABLE_MIRRORS: string[] = [MIRROR_HOST, ...Object.values(MIRROR_ALIASES).map(url => new URL(url).hostname)];

export const UI_URLS: Record<string, string> = {
  zash: 'https://board.zash.run.place',
  dash: 'https://metacubex.github.io/metacubexd',
  yacd: 'https://yacd.metacubex.one',
};

/**
 * launchd 服务的标签（同时用作用户级 plist 文件名：~/Library/LaunchAgents/）。
 * 可用 MIHOMO_CLI_DAEMON_LABEL 覆盖，供隔离测试使用一次性 label，避免碰生产 plist 文件名。
 *
 * 非法值在此静默回退到默认标签，另由本文件的 assertServiceLabelSafe()
 * （launchctl 写操作的入口校验）抛出可读错误——不能在模块顶层抛：constants 在 import 阶段求值，早于 index.ts 的
 * main().catch 注册，抛出会直接打印堆栈而绕过统一收口。
 *
 * **值与环境变量名都保持 `daemon` 字样不变**：label 是持久化注册键——plist 文件名与
 * launchd 域条目都以它为键，随意改名会让已装的服务变成新 CLI 看不见的幽灵，而它带
 * KeepAlive 会持续拉起内核，用户没有任何途径卸载它。
 */
const DEFAULT_SERVICE_LABEL = 'com.mihomo-cli.daemon';

/**
 * 合法 label 字符集。必须校验：该值经 path.join 拼成用户级 plist 路径，
 * path.join 会折叠 `..`（`../../evil` → `~/evil.plist` 越出 LaunchAgents），
 * 未校验时可把自启 plist 写到任意用户可写位置（持久化原语）、或把已装的
 * 服务 plist 删到任意路径。同时该值也拼进 launchctl 的服务目标（`gui/<uid>/<label>`）。
 */
const SERVICE_LABEL_RE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

export function isValidServiceLabel(label: string): boolean {
  return SERVICE_LABEL_RE.test(label) && !label.includes('..');
}

const RAW_SERVICE_LABEL = process.env.MIHOMO_CLI_DAEMON_LABEL;
export const SERVICE_LABEL: string = RAW_SERVICE_LABEL && isValidServiceLabel(RAW_SERVICE_LABEL) ? RAW_SERVICE_LABEL : DEFAULT_SERVICE_LABEL;

/** 服务二进制符号链名。见 paths.ts 的 serviceBinary 与 service.ts 的 ensureServiceSymlink。 */
export const SERVICE_BINARY_NAME = 'mihomo-cli-service';

/**
 * 默认混合端口（HTTP + SOCKS5）与 external-controller 端口。
 * 系统强制、不受订阅/覆写影响：端口是 UI 与热重载的统一依赖地址。
 * 可在 settings.json 的 `ports` 里覆盖（见 settings.ts 的 getPorts）——
 * 供默认端口被其他代理工具占用的场景逃生，不是给订阅/覆写的配置面。
 */
export const DEFAULT_MIXED_PORT = 7890;
export const CONTROLLER_PORT = 9090;

/**
 * 端口合法性的唯一谓词：number、整数、1–65535。settings 校验、入口守卫的自代理
 * 判定、--proxy 裸端口归一三处共用——端口范围口径变化只改这里（报错文案各调用方自管）
 */
export function isValidPortNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value) && value >= 1 && value <= 65535;
}

/** 「非 null、非数组的对象」形态守卫：settings / 订阅缓存 / 配置 / 覆写解析外部 JSON·YAML 时共用的唯一谓词 */
export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

export const TUN_CONFIG = {
  tun: {
    enable: true,
    stack: 'mixed',
    'dns-hijack': ['any:53', 'tcp://any:53'],
    'auto-route': true,
    'auto-detect-interface': true,
    'strict-route': true,
  },
};

/**
 * 系统锁定的入站/控制面键：只允许来自 settings 或系统约束，订阅与覆写（YAML 与
 * JS 脚本 alike）显式提供时一律剥除（buildConfig）。判据与「刻意不锁」的清单见
 * docs/decisions.md D5——新增入站/控制器键时按同一判据核对（上游 `config.Inbound`
 * 字段全集 + `hub/executor.updateListeners()` 的逐个消费，不是按键名眼熟程度），
 * 并把不在表内的键的理由写进 config-inbound-snapshot.spec 的 NOT_IN_LOCKED_TABLE。
 *
 * 物理上住在本表而非 config.ts：overwrite.ts 的脚本执行要拿它做前后快照告警
 * （脚本设置的锁定键剥除时提示，不静默），而 config.ts import overwrite.ts，
 * 反向 import 会循环依赖。
 */
export const LOCKED_CONFIG_KEYS = [
  'mixed-port',
  'port',
  'socks-port',
  'redir-port',
  'tproxy-port',
  'external-controller',
  'external-controller-tls',
  'external-controller-unix',
  'external-controller-pipe',
  'external-controller-cors',
  'external-controller-routing-mark',
  'external-doh-server',
  'external-ui',
  'external-ui-name',
  'external-ui-url',
  'secret',
  'tuic-server',
  'ss-config',
  'vmess-config',
  'listeners',
  'tunnels',
  'allow-lan',
  'bind-address',
  'authentication',
  'skip-auth-prefixes',
  'lan-allowed-ips',
  'lan-disallowed-ips',
] as const;

/** 实际剥除执行集：快照表 LOCKED_CONFIG_KEYS + 顶层 `tls` 段（D5） */
export const EFFECTIVELY_LOCKED_KEYS: readonly string[] = [...LOCKED_CONFIG_KEYS, 'tls'];

/** 用户未显式指定时的默认基础配置（锁定项由 config.ts 的 systemConfig 单独写入，不入本表） */
export const BASE_CONFIG: Record<string, unknown> = {
  'unified-delay': true,
  'tcp-concurrent': true,
  'geo-auto-update': true,
  'geo-update-interval': 24,
  'geodata-mode': true,
  'log-level': 'warning',
  profile: {
    'store-selected': true,
  },
};

// === 订阅更新默认值 ===

/** 默认更新间隔（小时）：国内直连 GitHub 更难，更频繁的更新只会产生撞墙失败噪音 */
export const DEFAULT_UPDATE_INTERVAL_HOURS = 12;
/** 启动时自动更新订阅的默认超时（毫秒），超时后使用缓存配置 */
export const DEFAULT_AUTO_UPDATE_TIMEOUT = 10_000;

/** 校验 MIHOMO_CLI_DAEMON_LABEL：该值经 path.join 折叠 `..` 后会越出
 * ~/Library/LaunchAgents（路径穿越），不校验即任意位置的 plist 写/删。
 * constants 已把非法值回退为默认标签，此处在执行写/删前拒绝并告知用户。 */
export function assertServiceLabelSafe(): void {
  if (RAW_SERVICE_LABEL !== undefined && !isValidServiceLabel(RAW_SERVICE_LABEL)) {
    throw new CliError(`MIHOMO_CLI_DAEMON_LABEL 无效: "${RAW_SERVICE_LABEL}"`, {
      label: '配置错误',
      hint: ['只允许字母、数字、点、下划线、短横线，且不能含 ".."。', '该值会成为 launchd plist 的文件名，参与 plist 写入与删除路径。'],
    });
  }
}
