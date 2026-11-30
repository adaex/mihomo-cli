import { assertConfigGraphSafe } from './config-graph.js';
import { maskUrl } from './text.js';

/**
 * 配置展示凭据脱敏：递归掩码各出站协议凭据字段，并对 proxy-providers / rule-providers 内的订阅/规则集 URL 遮蔽 token。
 */
const SECRET_KEYS = new Set(['password', 'uuid', 'private-key', 'pre-shared-key', 'auth-str', 'auth', 'obfs-password', 'token', 'secret']);

const URL_PROVIDER_KEYS = new Set(['proxy-providers', 'rule-providers']);

export interface RedactResult {
  config: unknown;
  changed: boolean;
}

function walk(node: unknown, withinProvider: boolean, state: { changed: boolean }): unknown {
  if (Array.isArray(node)) {
    return node.map(item => walk(item, withinProvider, state));
  }
  if (node !== null && typeof node === 'object') {
    const out: Record<string, unknown> = {};
    for (const [key, value] of Object.entries(node as Record<string, unknown>)) {
      if (key === '__proto__') continue;
      if (typeof value === 'string' && SECRET_KEYS.has(key.toLowerCase())) {
        out[key] = '***';
        state.changed = true;
      } else if (typeof value === 'string' && withinProvider && key === 'url') {
        const masked = maskUrl(value);
        out[key] = masked;
        if (masked !== value) state.changed = true;
      } else {
        out[key] = walk(value, withinProvider || URL_PROVIDER_KEYS.has(key), state);
      }
    }
    return out;
  }
  return node;
}

export function redactConfigSecrets(config: unknown): RedactResult {
  assertConfigGraphSafe(config);
  const state = { changed: false };
  return { config: walk(config, false, state), changed: state.changed };
}
