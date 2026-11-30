import { CliError } from './errors.js';

/** 脱敏与覆写合并均为递归遍历，限制最大嵌套深度以防深链耗尽调用栈 */
const CONFIG_GRAPH_MAX_DEPTH = 200;

function cycleError(source: string): CliError {
  return new CliError(`${source}包含循环引用，无法安全处理配置图`, {
    label: '配置错误',
    hint: ['检查 YAML 别名是否引用了自身或祖先；若由覆写脚本产生，请移除写回祖先对象的引用。'],
  });
}

function depthError(source: string): CliError {
  return new CliError(`${source}的嵌套深度超过 ${CONFIG_GRAPH_MAX_DEPTH} 层，无法安全递归处理`, {
    label: '配置错误',
    hint: ['请缩减配置嵌套；YAML 别名与覆写脚本都不能生成过深的配置图。'],
  });
}

/**
 * 检查配置对象图无循环引用且嵌套深度不超过上限。
 * active 与 completed 分离并缓存子树高度：合法共享子图按节点数线性遍历，且从更深路径复用时仍校验总深度。
 */
export function assertConfigGraphSafe(root: unknown, source = '配置', options?: { stripOwnProto?: boolean }): void {
  const active = new WeakSet<object>();
  const completed = new WeakMap<object, number>();
  const stripOwnProto = options?.stripOwnProto === true;

  const visit = (value: unknown, depth: number): number => {
    if (depth > CONFIG_GRAPH_MAX_DEPTH) throw depthError(source);
    if (value === null || typeof value !== 'object') return 0;
    if (active.has(value)) throw cycleError(source);
    const cachedHeight = completed.get(value);
    if (cachedHeight !== undefined) {
      if (depth + cachedHeight > CONFIG_GRAPH_MAX_DEPTH) throw depthError(source);
      return cachedHeight;
    }

    active.add(value);
    const isArr = Array.isArray(value);
    const children: unknown[] = isArr ? value : Object.values(value);
    let height = 0;
    for (const child of children) {
      height = Math.max(height, visit(child, depth + 1) + 1);
    }
    if (stripOwnProto && !isArr && Object.hasOwn(value, '__proto__')) {
      Reflect.deleteProperty(value, '__proto__');
    }
    active.delete(value);
    completed.set(value, height);
    return height;
  };

  visit(root, 0);
}
