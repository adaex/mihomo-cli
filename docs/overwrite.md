# 覆写配置

覆写文件存放在 `~/.mihomo-cli/` 下，按 **全部 JS 脚本 → 全部 YAML 文件** 顺序执行（每段内主文件优先，其余按文件名码点序）：

- `overwrite.js` / `overwrite.mjs` / `overwrite.*.js` / `overwrite.*.mjs`：JS 覆写脚本（按需通过 `bun` 执行，适合按订阅筛选与动态改造）
- `overwrite.yaml` / `overwrite.*.yaml` / `overwrite.*.yml`：声明式 YAML 覆写（对全部订阅生效，适合静态规则与分组注入）

## YAML 顶层操作符与开关

操作符仅在覆写文件顶层生效（嵌套映射按字面键合并，保留 `+.example.com` 等原生通配键）：

| 语法 | 作用 |
| --- | --- |
| `key!` | 强制替换整个值，不做深度合并 |
| `+key` | 数组前置插入 |
| `key+` | 数组追加 |
| `enabled: false` | 临时禁用该 YAML 覆写文件（仅接受真布尔 `true`/`false`） |

```yaml
+rules:
  - IP-CIDR,172.31.250.0/24,DIRECT,no-resolve
```

## JS 覆写脚本（Bun 运行时）

仅当目录中存在 `.js` / `.mjs` 覆写文件时才需要 `bun`（`brew install bun`）；纯 YAML 覆写零额外依赖。脚本默认 10 秒超时，导出默认函数（`export default function`）或具名 `export function main` 均可：

- **入参**：`(config, ctx)`
  - `config`：当前合成中的配置对象，可直接原地修改
  - `ctx.subscription`：`{ name, url, host }`
  - `ctx.warn(msg)`：输出非致命提示（展示在 `mh config` / `mh start`）
- **返回值**：
  - `undefined` / `null` / `false`：表示不适用当前订阅（`status` 归入「不适用」）
  - `true`：表示已命中并沿用原地修改后的 `config`
  - 普通对象：表示已命中并以返回对象替换 `config`

```js
export default function (config, ctx) {
  const { name, host } = ctx.subscription;
  if (!name.startsWith('edu') || !host.endsWith('example.com')) return;

  const groups = Array.isArray(config['proxy-groups']) ? config['proxy-groups'] : [];
  const dev = groups.find(g => g && g.name === 'Developer');
  if (dev) {
    dev['default-selected'] = 'TW Fixed IP';
  } else {
    ctx.warn('当前订阅无 Developer 分组，跳过注入');
  }
  return true;
}
```
