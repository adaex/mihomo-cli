# 发布流程

用户要求发布 mihomo-cli 时执行本流程。本地准备版本、验证并推送；`.github/workflows/publish.yml` 在版本 tag 推送后通过 npm Trusted Publishing（OIDC）发布，并在成功后创建 GitHub Release。不在本地或 GitHub Secrets 保存长期 npm token

## 版本号规则：年.月.序号（如 26.9.90）

- **年.月**取发布当日的日历（两位年），**序号**是**全局发布计数**——从 npm 上全部历史版本延续、**永不重置**：本次序号 = `npm view mihomo-cli versions --json` 的数组长度 + 1
- 年月与序号都只增，semver 比较天然反映发布先后，`compare-versions` 与 npm 均按普通三元组处理，无需特判

## 一次性：npm Trusted Publisher 绑定

在 npmjs.com 的包设置中打开 **Trusted publishing**，添加 **GitHub Actions**：

- Organization / username：`adaex`
- Repository：`mihomo-cli`
- Workflow filename：`publish.yml`（只写文件名，不写 `.github/workflows/` 路径）
- Environment：留空；workflow 未使用 GitHub deployment environment
- Allowed actions：允许直接 `npm publish`；不开放独立的 dist-tag 管理

这些值区分大小写，必须与 GitHub 仓库和 `.github/workflows/publish.yml` 完全一致。仓库与包保持公开，`package.json` 的 `repository.url` 指向同一仓库；新绑定需在 2 天内完成首次成功发布，否则会过期。修改绑定时删除旧配置后重建

CI 使用 GitHub-hosted runner、npm CLI >= 11.5.1 与 `id-token: write`。Trusted Publishing 自动生成 provenance，不再传 `--provenance`，也不配置 `NPM_TOKEN`

## 发布前检查清单

- [ ] `npm run typecheck`、`npm test`、`npm run check` 全绿；检查输出确认 `Checked N files` 且 N > 0，warn/info 已逐条审阅
- [ ] 所有新增功能已在 README 或其链接的用户文档中说明；每类复杂行为只有一个详版，不在多处复制规则
- [ ] 命令列表与 `src/commands/registry.ts` 实际注册一致
- [ ] `CHANGELOG.md` 已有本次版本小节（由顶部 `## [Unreleased]` 改名，没有则新增），只写用户可见变化，每条 1–3 句
- [ ] 若本轮改了 [架构决策与实测边界](decisions.md) 记录的决策、实测结论或边界涉及的代码，同步更新该文档对应节
- [ ] 版本号定得对：序号 = registry 全部版本数 + 1（`npm view mihomo-cli versions --json` 数组长度 + 1），年.月 按发布当日日历
- [ ] `git log vX.Y.Z(上一个)..main` 过一遍——**发布区间可能含上轮遗留的未发布提交**，CHANGELOG 要覆盖它们，不只是本次会话做的事
- [ ] npm Trusted Publisher 绑定仍存在且允许 `npm publish`；GitHub 的 `publish.yml` 已合入 main

命令列表那条不用肉眼比对 README，直接把注册表打出来：

```bash
npx tsx -e "
import { allCommandTokens, findCommand } from './src/commands/registry.ts';
const commands = [...new Set(allCommandTokens().map(token => findCommand(token)))];
for (const c of commands) if (c) console.log([c.name, ...c.aliases].join(', ').padEnd(46), c.usage.length ? '(有 usage)' : '(无 usage)');
"
```

注册表只包含当前支持的命令与别名；「无 usage」的快捷命令（tun）由主命令的用法行覆盖。本轮未改注册表时可跳过这项

## 步骤

1. 更新 `package.json` 中的 `version`；`npm install --package-lock-only` 让 lock 的 version 跟上，避免 package 与 lock 版本漂移
2. `CHANGELOG.md`：把顶部 `## [Unreleased]` 改成 `## [X.Y.Z] - YYYY-MM-DD`（没有则新增；分组用 新增/变更/修复/移除/安全），按 [文档归属](development.md#文档归属) 写用户可见变化，必要时一句根因。主文件超过 10 个版本小节时，把最旧整节**原样**搬进 `docs/changelog/CHANGELOG-archive.md`，不改写历史。`publish.yml` 按 `## [X.Y.Z]` 标题截取发布说明，标题格式不能改
3. 检查并更新 README 及其链接的用户文档（新增功能、命令变更、示例）
4. 执行 `npm run prepublishOnly`，依次完成类型检查、测试、Biome 检查和构建，再完成下方产物自检
5. 逐文件核对 `git status --short`，只显式暂存已确认的发布相关文件（禁止 `git add .` / `git add -A`）；用 `git diff --cached --stat` 复核后提交：`git commit -m "chore: 发布 vX.Y.Z"`
6. 推送 main：`git push`
7. 打 tag 并推送：`git tag -a vX.Y.Z -m "…"`，然后 `git push origin vX.Y.Z`。tag 触发 Publish workflow，**不要在本地执行 `npm publish`**
8. 用 `gh run list --workflow publish.yml --limit 1` 找到本次 run，再 `gh run watch <run-id>`。`publish` 任务负责 npm，`release` 任务仅在成功后按 CHANGELOG 创建 GitHub Release
9. 核实 `gh release view vX.Y.Z` 与 workflow 结果；若 npm 已成功而 `release` 任务失败，只重跑失败任务，不要重复整个发布 workflow

tag 与 GitHub Release 让每个 npm 版本对应到确定源码；发布时立即创建，不能省略

## 发布结果核实

**CI 的 `npm publish` 成功即视为发布成功，不等 CDN 落地。**

registry 的 CDN 同步可滞后数分钟：期间版本文档与产物 URL 都是 404、`npm view` 的 `latest` 仍是旧版本、重跑发布会得到 `409 Cannot publish over previously staged version`（staged ≠ published，说明还在处理队列）。这些都不是发布失败信号，不要盲目重跑整个 workflow；在线 edge 的更新仍需按后文等到指定版本可安装，不能据此跳过

若确实需要确认某个版本已对外可见（比如要通知别人升级），再查：

```bash
curl -s -o /dev/null -w "%{http_code}\n" https://registry.npmjs.org/mihomo-cli/X.Y.Z
```

200 即已落地。重跑发布得到 `403 You cannot publish over the previously published versions` 同样是已落地的证据

## 产物自检

CI 先核对 tag 与 `package.json` 版本，再显式执行一次 `npm run prepublishOnly`。`npm pack --ignore-scripts` 生成 `.tgz` 后，CI 在临时目录解包，检查发布文件并运行包内 CLI 核对版本。通过后用 `npm publish <同一个 .tgz>` 发布。从源码目录直接执行 `npm publish` 时，npm 仍会自动运行 `prepublishOnly`

本地构建后、推送 tag 前，先核对 CLI 版本，再把待打包文件与发布工作流中 `Pack and verify release tarball` 步骤的清单逐项对照。[发布工作流](../.github/workflows/publish.yml)

```bash
MIHOMO_CLI_DIR="/tmp/mihomo-cli-pack-smoke-$$" \
MIHOMO_CLI_DAEMON_LABEL="com.mihomo-cli.pack-smoke-$$" \
node dist/index.js version    # 必须是本次要发的版本，不读取真实数据目录或服务
npm pack --dry-run --ignore-scripts
```

若本轮有用户可见的行为变化，可在 CDN 同步后从 registry 下载已发布的包，再验证对应行为：

```bash
cd /tmp && mkdir vp && cd vp
npm pack mihomo-cli@X.Y.Z && tar -xzf mihomo-cli-X.Y.Z.tgz
MIHOMO_CLI_DIR=/tmp/vp/data MIHOMO_CLI_DAEMON_LABEL="com.mihomo-cli.pack-smoke-$$" node package/dist/index.js version
# 再选本轮改动验证；所有服务操作都必须保持一次性 label 与临时目录隔离，避免触碰用户 LaunchAgent
```

完成后清理临时目录、进程与测试 plist

## 发布后：更新在线 edge

每次 CI 的 npm publish 与 GitHub Release 都成功后，立即更新自己的在线 edge；这一步是发布收尾，不能省略

1. 从 `/etc/wg-net/peers.conf` 与 `~/.ssh/config` 核对当前 edge 别名清单与入口，不把当前主机名硬编码成永久清单（外出经 WireGuard 虚拟地址、在办公室经 `~/.ssh/edge-addr/` 直连）
2. 对可连接的 edge 先只读核对 `node --version`、`npm --version` 与 `mihomo-cli version`；版本满足要求且不是本次版本时执行：

   ```bash
   ssh <edge别名> 'npm install -g mihomo-cli@X.Y.Z --prefer-online && mihomo-cli version'
   ```

   已是本次版本的只核实，不重复安装；输出必须确认实际运行的就是本次版本
3. 可连接的 edge 遇到 registry 尚未落地时，不能跳过收尾：继续等待并重试，直到指定版本安装且实际运行版本核实成功，不退回 `@latest`。安装固定使用 `--prefer-online`，避免独立版本 URL 已返回 200、npm 却仍因本地旧版本清单缓存报 `ETARGET`；不清空整个 npm 缓存
4. 无法解析地址、连接失败或已离线的 edge 直接忽略，不尝试唤醒、不守候，也不给用户布置恢复步骤
5. 收尾按「已更新 <清单>；已跳过 <清单及原因>」汇报，跳过不等于已更新，不必把离线机器当阻塞事项
