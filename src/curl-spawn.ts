/**
 * 全仓 curl 子进程的统一代理策略出口（订阅下载、连通性探测、release API 查询、内核产物下载）。
 * env 层置空 no_proxy/NO_PROXY 以免绕过显式 `-x`；直连通道需禁用代理时在 args 层传 `--noproxy '*'`。
 */
export function buildCurlSpawnEnv(): NodeJS.ProcessEnv {
  const env = { ...process.env };
  env.no_proxy = '';
  env.NO_PROXY = '';
  return env;
}
