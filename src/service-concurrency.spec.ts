import assert from 'node:assert/strict';
import { type ChildProcess, spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, it } from 'node:test';

import { writeStubExecutable } from './test-support/stub-bin.js';

function makeFixture(prefix: string): { dataDir: string; fakeHome: string; fakeBin: string; label: string } {
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), `${prefix}-`));
  const fakeHome = fs.mkdtempSync(path.join(os.tmpdir(), `${prefix}-home-`));
  const fakeBin = fs.mkdtempSync(path.join(os.tmpdir(), `${prefix}-bin-`));
  const label = `com.mihomo-cli.test.${path.basename(dataDir)}`;
  return { dataDir, fakeHome, fakeBin, label };
}

function cleanupFixture(fixture: { dataDir: string; fakeHome: string; fakeBin: string }): void {
  for (const dir of [fixture.dataDir, fixture.fakeHome, fixture.fakeBin]) {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

function scenarioEnv(fixture: { dataDir: string; fakeHome: string; fakeBin: string; label: string }, extra: NodeJS.ProcessEnv = {}): NodeJS.ProcessEnv {
  return {
    ...process.env,
    MIHOMO_CLI_DIR: fixture.dataDir,
    MIHOMO_CLI_DAEMON_LABEL: fixture.label,
    HOME: fixture.fakeHome,
    PATH: `${fixture.fakeBin}:${process.env.PATH}`,
    MIHOMO_CLI_ALLOW_ANY_PLATFORM: '1',
    NO_COLOR: '1',
    ...extra,
  };
}

function writeFakeLaunchctl(fakeBin: string, body: string): string {
  const callsFile = JSON.stringify(path.join(fakeBin, 'launchctl.calls'));
  return writeStubExecutable(path.join(fakeBin, 'launchctl'), `echo "$1" >> ${callsFile}\n${body}`);
}

function readLaunchctlCalls(fakeBin: string): string[] {
  const file = path.join(fakeBin, 'launchctl.calls');
  return fs.existsSync(file) ? fs.readFileSync(file, 'utf8').split('\n').filter(Boolean) : [];
}

interface ScriptRun {
  child: ChildProcess;
  done: Promise<{ status: number | null; stdout: string; stderr: string }>;
}

function spawnScript(scriptFile: string, env: NodeJS.ProcessEnv, timeoutMs = 60_000): ScriptRun {
  const child = spawn(process.execPath, ['--import', 'tsx', scriptFile], { env });
  let stdout = '';
  let stderr = '';
  child.stdout.setEncoding('utf8');
  child.stdout.on('data', (chunk: string) => {
    stdout += chunk;
  });
  child.stderr.setEncoding('utf8');
  child.stderr.on('data', (chunk: string) => {
    stderr += chunk;
  });
  const timer = setTimeout(() => child.kill('SIGKILL'), timeoutMs);
  const done = new Promise<{ status: number | null; stdout: string; stderr: string }>(resolve => {
    child.on('close', status => {
      clearTimeout(timer);
      resolve({ status, stdout, stderr });
    });
  });
  return { child, done };
}

function writeScript(dir: string, name: string, content: string): string {
  const file = path.join(dir, name);
  fs.writeFileSync(file, content);
  return file;
}

const MODULES = {
  paths: JSON.stringify(path.resolve('src/paths.ts')),
  service: JSON.stringify(path.resolve('src/service.ts')),
  runtime: JSON.stringify(path.resolve('src/runtime.ts')),
  fakeKernel: JSON.stringify(path.resolve('src/test-support/fake-kernel.ts')),
};

const FAKE_LAUNCHCTL_HOT_RELOAD = `
case "$1" in
  print)
    state=running
    if [ -n "$MODE_FILE" ] && [ -f "$MODE_FILE" ] && [ "$(cat "$MODE_FILE")" = 'pending' ]; then state=xpcproxy; fi
    if [ "$START_PENDING" = '1' ] && [ "$state" = 'running' ]; then
      if [ "$PENDING_AFTER_HEALTH" != '1' ]; then
        : > "$RUNNING_SEEN_FILE"
      elif [ ! -f "$RUNNING_SEEN_FILE" ]; then
        ${JSON.stringify(process.execPath)} -e 'process.stdout.write(String(Date.now()))' > "$RUNNING_SEEN_FILE"
      elif [ -f "$RUNNING_SEEN_FILE.confirmed" ]; then
        state=xpcproxy
      else
        now_ms="$(${JSON.stringify(process.execPath)} -e 'process.stdout.write(String(Date.now()))')"
        first_ms="$(cat "$RUNNING_SEEN_FILE")"
        if [ "$((now_ms - first_ms))" -ge 1300 ]; then
          : > "$RUNNING_SEEN_FILE.confirmed"
        fi
      fi
    fi
    printf '\\tstate = %s\\n\\tpid = %s\\n' "$state" "$(cat "$PID_FILE")"
    exit 0
    ;;
  print-disabled)
    if [ "$FAIL_DISABLED_AFTER_HEALTH" = '1' ] && [ -f "$RUNNING_SEEN_FILE" ] && [ ! -f "$DISABLED_FAILED_FILE" ]; then
      : > "$DISABLED_FAILED_FILE"
      exit 112
    fi
    if [ -n "$PID_AFTER_RELOAD" ] && [ "$(cat "$PID_FILE")" = "$PID_AFTER_RELOAD" ]; then exit 112; fi
    exit 0
    ;;
esac
exit 0
`;

function hotReloadScript(): string {
  return `import http from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import { PATHS } from ${MODULES.paths};
import { writeFakeKernelFiles } from ${MODULES.fakeKernel};
import { launchOrRestart } from ${MODULES.runtime};

let reloads = 0;
const server = http.createServer((req, res) => {
  if (req.method === 'GET' && req.url === '/version') {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end('{"version":"stub-kernel"}');
  } else if (req.method === 'PUT' && req.url !== undefined && req.url.startsWith('/configs')) {
    reloads += 1;
    if (process.env.PID_AFTER_RELOAD) fs.writeFileSync(process.env.PID_FILE as string, process.env.PID_AFTER_RELOAD);
    res.writeHead(Number(process.env.PUT_STATUS ?? '204'));
    res.end();
  } else {
    res.writeHead(404);
    res.end();
  }
});
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
const port = (server.address() as import('node:net').AddressInfo).port;

fs.writeFileSync(process.env.PID_FILE as string, process.env.REPORTED_PID ?? String(process.pid));
fs.mkdirSync(path.dirname(PATHS.userAgentPlist), { recursive: true });
fs.writeFileSync(PATHS.userAgentPlist, 'stub');
fs.writeFileSync(PATHS.settingsFile, JSON.stringify({ ports: { mixed: 17890, controller: port } }));

if (process.env.START_PENDING === '1') {
  writeFakeKernelFiles({ binaries: [PATHS.mihomoBinary], configFile: PATHS.configFile });
  fs.writeFileSync(process.env.MODE_FILE as string, 'pending');
  setTimeout(() => fs.writeFileSync(process.env.MODE_FILE as string, 'running'), Number(process.env.START_AFTER_MS));
}

try {
  const pid = await launchOrRestart('mixed');
  console.log('RESULT:pid=' + pid);
  console.log('RESULT:reloads=' + reloads);
} catch (e) {
  console.log('RESULT:error=' + (e instanceof Error ? e.message : String(e)));
  process.exitCode = 1;
} finally {
  server.closeAllConnections();
  server.close();
}
`;
}

describe('热重载与慢启动附着（launchOrRestart）', () => {
  async function runHotReloadScenario(
    options: {
      putStatus?: number;
      reportedPid?: number;
      pidAfterReload?: number;
      startPending?: boolean;
      startAfterMs?: number;
      pendingAfterHealth?: boolean;
      failDisabledAfterHealth?: boolean;
    } = {},
  ): Promise<{ status: number | null; stdout: string; stderr: string; pid: number | null; calls: string[] }> {
    const fixture = makeFixture('mihomo-hotreload');
    const script = writeScript(fixture.fakeBin, 'hot-reload.mts', hotReloadScript());
    writeFakeLaunchctl(fixture.fakeBin, FAKE_LAUNCHCTL_HOT_RELOAD);
    const pidFile = path.join(fixture.fakeBin, 'server.pid');
    const env = scenarioEnv(fixture, {
      PID_FILE: pidFile,
      PUT_STATUS: String(options.putStatus ?? 204),
      PID_AFTER_RELOAD: options.pidAfterReload?.toString() ?? '',
      START_PENDING: options.startPending ? '1' : '0',
      PENDING_AFTER_HEALTH: options.pendingAfterHealth ? '1' : '0',
      FAIL_DISABLED_AFTER_HEALTH: options.failDisabledAfterHealth ? '1' : '0',
      RUNNING_SEEN_FILE: path.join(fixture.fakeBin, 'running-seen'),
      DISABLED_FAILED_FILE: path.join(fixture.fakeBin, 'disabled-failed'),
      MODE_FILE: path.join(fixture.fakeBin, 'launchd.mode'),
      START_AFTER_MS: String(options.startAfterMs ?? 100),
      ...(options.reportedPid !== undefined ? { REPORTED_PID: String(options.reportedPid) } : {}),
    });
    try {
      const run = spawnScript(script, env);
      const result = await run.done;
      const calls = readLaunchctlCalls(fixture.fakeBin);
      return { ...result, pid: run.child.pid ?? null, calls };
    } finally {
      cleanupFixture(fixture);
    }
  }

  it('热重载成功时返回的 pid 即桩 controller 的监听进程且不重启内核', async () => {
    const result = await runHotReloadScenario();
    assert.equal(result.status, 0, `应正常退出，stdout: ${result.stdout}\nstderr: ${result.stderr}`);
    assert.match(result.stdout, new RegExp(`RESULT:pid=${result.pid}\\b`));
    assert.ok(!result.calls.includes('kickstart'), '热重载成功不重启内核');
  });

  it('launchd 已装载但 3.5 秒后才 running：附着等待并热重载，不 bootout 重排', async () => {
    const result = await runHotReloadScenario({ startPending: true, startAfterMs: 3500 });
    assert.equal(result.status, 0, `超过旧健康窗口后仍应成功，stdout: ${result.stdout}\nstderr: ${result.stderr}`);
    assert.match(result.stdout, new RegExp(`RESULT:pid=${result.pid}\\b`));
    assert.match(result.stdout, /RESULT:reloads=1\b/);
    assert.ok(!result.calls.includes('bootout'));
    assert.ok(!result.calls.includes('bootstrap'));
    assert.ok(!result.calls.includes('kickstart'));
  });

  it('健康后 launchctl 又呈中间态：仍用热重载应用配置，不提前返回', async () => {
    const result = await runHotReloadScenario({ startPending: true, pendingAfterHealth: true });
    assert.equal(result.status, 0, `stdout: ${result.stdout}\nstderr: ${result.stderr}`);
    assert.match(result.stdout, /RESULT:reloads=1\b/);
    assert.ok(!result.calls.includes('bootout'));
    assert.ok(!result.calls.includes('kickstart'));
  });

  it('健康后状态刷新瞬时失败：沿用健康 PID 完成热重载', async () => {
    const result = await runHotReloadScenario({ startPending: true, failDisabledAfterHealth: true });
    assert.equal(result.status, 0, `stdout: ${result.stdout}\nstderr: ${result.stderr}`);
    assert.match(result.stdout, /RESULT:reloads=1\b/);
    assert.ok(!result.calls.includes('bootout'));
    assert.ok(!result.calls.includes('kickstart'));
  });

  it('热重载后自启状态不可查，仍返回服务的新 PID', async () => {
    const result = await runHotReloadScenario({ pidAfterReload: 1 });
    assert.equal(result.status, 0, result.stderr);
    assert.match(result.stdout, /RESULT:pid=1\b/);
    assert.equal(result.calls.filter(verb => verb === 'print-disabled').length, 1);
    assert.ok(!result.calls.includes('kickstart'));
  });

  it('PUT 返回 500：保留 kickstart 自愈', async () => {
    const result = await runHotReloadScenario({ putStatus: 500 });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(result.calls.includes('kickstart'));
  });

  it('controller 监听 PID 与服务 PID 不同：回退 kickstart', async () => {
    const result = await runHotReloadScenario({ reportedPid: 1 });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(result.calls.includes('kickstart'));
  });
});

describe('install 恢复慢启动中的原有服务', () => {
  it('已装载且未禁用但尚未 running：重装后仍恢复运行，不误关自启', async () => {
    const fixture = makeFixture('mihomo-install-pending');
    const loadedFile = path.join(fixture.fakeBin, 'install-loaded');
    const runningFile = path.join(fixture.fakeBin, 'install-running');
    const disabledFile = path.join(fixture.fakeBin, 'install-disabled');
    fs.writeFileSync(loadedFile, '');
    writeFakeLaunchctl(
      fixture.fakeBin,
      `
case "$1" in
  print)
    if [ -f "${runningFile}" ]; then
      printf '\\tstate = running\\n\\tpid = 4242\\n'
      exit 0
    fi
    if [ -f "${loadedFile}" ]; then
      printf '\\tstate = xpcproxy\\n'
      exit 0
    fi
    exit 113
    ;;
  print-disabled)
    if [ -f "${disabledFile}" ]; then printf '\\t\\t"%s" => disabled\\n' "$MIHOMO_CLI_DAEMON_LABEL"; fi
    exit 0
    ;;
  bootout) rm -f "${loadedFile}" "${runningFile}"; exit 0 ;;
  bootstrap) : > "${runningFile}"; exit 0 ;;
  enable) exit 0 ;;
  disable) : > "${disabledFile}"; exit 0 ;;
esac
exit 0
`,
    );
    const script = writeScript(
      fixture.fakeBin,
      'install-pending.mts',
      `import fs from 'node:fs';
import path from 'node:path';
import { PATHS } from ${MODULES.paths};
import { writeFakeKernelFiles } from ${MODULES.fakeKernel};
import { cmdInstall } from ${JSON.stringify(path.resolve('src/commands/service.ts'))};

writeFakeKernelFiles({ binaries: [PATHS.mihomoBinary], configFile: PATHS.configFile });
fs.mkdirSync(path.dirname(PATHS.userAgentPlist), { recursive: true });
fs.writeFileSync(PATHS.userAgentPlist, 'stub');
try {
  await cmdInstall(['install']);
  console.log('RESULT:ok');
} catch (e) {
  console.log('RESULT:error=' + (e instanceof Error ? e.message : String(e)));
  process.exitCode = 1;
}
`,
    );
    try {
      const result = await spawnScript(script, scenarioEnv(fixture)).done;
      assert.equal(result.status, 0, `stdout: ${result.stdout}\nstderr: ${result.stderr}`);
      assert.match(result.stdout, /已按原状态重新启动/);
      const calls = readLaunchctlCalls(fixture.fakeBin);
      assert.ok(calls.includes('enable') && calls.includes('bootstrap'));
      assert.ok(!calls.includes('disable'));
    } finally {
      cleanupFixture(fixture);
    }
  });
});

describe('热重载探测查询失败时回退 kickstart', () => {
  const FAKE_LAUNCHCTL_QUERY_FAILS = `
COUNT_FILE="$0.count"
n=0
[ -f "$COUNT_FILE" ] && n=$(cat "$COUNT_FILE")
n=$((n+1))
echo "$n" > "$COUNT_FILE"
case "$1" in
  print)
    if [ "$n" -eq 3 ]; then exit 112; fi
    printf '\\tstate = running\\n\\tpid = %s\\n' "$(cat "$PID_FILE")"
    exit 0
    ;;
  print-disabled) exit 0 ;;
  kickstart) exit 0 ;;
esac
exit 0
`;

  it('热重载前的状态查询退 112 → 回退 kickstart 并健康确认成功', async () => {
    const fixture = makeFixture('mihomo-hotfail');
    const script = writeScript(
      fixture.fakeBin,
      'hot-fail.mts',
      `import fs from 'node:fs';
import path from 'node:path';
import { PATHS } from ${MODULES.paths};
import { launchOrRestart } from ${MODULES.runtime};

fs.writeFileSync(process.env.PID_FILE as string, String(process.pid));
fs.mkdirSync(path.dirname(PATHS.userAgentPlist), { recursive: true });
fs.writeFileSync(PATHS.userAgentPlist, 'stub');
fs.writeFileSync(PATHS.settingsFile, JSON.stringify({ ports: { mixed: 17890, controller: 19090 } }));

try {
  const pid = await launchOrRestart('mixed');
  console.log('RESULT:pid=' + pid);
} catch (e) {
  console.log('RESULT:error=' + (e instanceof Error ? e.message : String(e)));
  process.exitCode = 1;
}
`,
    );
    writeFakeLaunchctl(fixture.fakeBin, FAKE_LAUNCHCTL_QUERY_FAILS);
    const env = scenarioEnv(fixture, { PID_FILE: path.join(fixture.fakeBin, 'server.pid') });
    try {
      const result = await spawnScript(script, env).done;
      assert.equal(result.status, 0, `stdout: ${result.stdout}\nstderr: ${result.stderr}`);
      assert.match(result.stdout, /RESULT:pid=\d+/);
      assert.ok(readLaunchctlCalls(fixture.fakeBin).includes('kickstart'));
    } finally {
      cleanupFixture(fixture);
    }
  });
});

describe('startTun 服务装载检查先于日志轮转', () => {
  const FAKE_LAUNCHCTL_TUN = `
case "$1" in
  print)
    if [ "$PRINT_MODE" = "running" ]; then
      printf '\\tstate = running\\n\\tpid = 4242\\n'
      exit 0
    fi
    exit 113
    ;;
  print-disabled)
    printf '\\t\\t"%s" => disabled\\n' "$MIHOMO_CLI_DAEMON_LABEL"
    exit 0
    ;;
esac
exit 0
`;

  async function runTunScript(script: string, printMode: 'unloaded' | 'running'): Promise<{ status: number | null; stdout: string; stderr: string }> {
    const fixture = makeFixture('mihomo-tun');
    const file = writeScript(fixture.fakeBin, 'tun-scenario.mts', script);
    writeFakeLaunchctl(fixture.fakeBin, FAKE_LAUNCHCTL_TUN);
    const env = scenarioEnv(fixture, { PRINT_MODE: printMode });
    try {
      return await spawnScript(file, env).done;
    } finally {
      cleanupFixture(fixture);
    }
  }

  it('服务已装载时拒绝启动且 mihomo.log 原样未动、无归档产生', async () => {
    const script = `import fs from 'node:fs';
import path from 'node:path';
import { PATHS } from ${MODULES.paths};
import { startTun } from ${MODULES.runtime};

fs.mkdirSync(path.dirname(PATHS.mihomoBinary), { recursive: true });
fs.writeFileSync(PATHS.mihomoBinary, 'stub-kernel');
fs.mkdirSync(path.dirname(PATHS.configFile), { recursive: true });
fs.writeFileSync(PATHS.configFile, 'stub-config');
fs.mkdirSync(path.dirname(PATHS.logFile), { recursive: true });
fs.writeFileSync(PATHS.logFile, 'service-log-line\\n');

try {
  await startTun();
  console.log('RESULT:unexpected-ok');
} catch (e) {
  console.log('RESULT:error=' + (e instanceof Error ? e.message : String(e)).split('\\n')[0]);
}
const intact = fs.existsSync(PATHS.logFile) && fs.readFileSync(PATHS.logFile, 'utf8') === 'service-log-line\\n';
console.log('LOG_INTACT:' + intact);
`;
    const result = await runTunScript(script, 'running');
    assert.match(result.stdout, /RESULT:error=服务正在运行，无法启动 TUN/);
    assert.match(result.stdout, /LOG_INTACT:true/);
  });

  it('服务未装载时放行进入提权环节', async () => {
    const script = `import fs from 'node:fs';
import path from 'node:path';
import { PATHS } from ${MODULES.paths};
import { startTun } from ${MODULES.runtime};

fs.mkdirSync(path.dirname(PATHS.mihomoBinary), { recursive: true });
fs.writeFileSync(PATHS.mihomoBinary, 'stub-kernel');
fs.mkdirSync(path.dirname(PATHS.configFile), { recursive: true });
fs.writeFileSync(PATHS.configFile, 'stub-config');

try {
  await startTun();
  console.log('RESULT:unexpected-ok');
} catch (e) {
  console.log('RESULT:error=' + (e instanceof Error ? e.message : String(e)).split('\\n')[0]);
}
`;
    const result = await runTunScript(script, 'unloaded');
    assert.match(result.stdout, /RESULT:error=当前环境无法输入管理员密码/);
  });
});

describe('startService 的卸载确认与幂等 bootstrap', () => {
  const FAKE_LAUNCHCTL_BOOTSTRAP = `
case "$1" in
  bootstrap)
    if [ "$FAKE_MODE" = 'never-load' ] || [ -f "$FAKE_STATE" ]; then
      echo 'Bootstrap failed: 5: Input/output error' >&2
      exit 5
    fi
    printf '%s\\n' "$$" > "$FAKE_STATE"
    exit 0
    ;;
  print)
    if [ -f "$FAKE_STATE" ]; then
      pid="$(cat "$FAKE_STATE")"
      printf '\\tstate = running\\n\\tpid = %s\\n' "$pid"
      exit 0
    fi
    exit 113
    ;;
  print-disabled) exit 0 ;;
  enable) exit 0 ;;
  bootout)
    if [ "$FAKE_MODE" != 'sticky' ]; then rm -f "$FAKE_STATE"; fi
    exit 0
    ;;
esac
exit 0
`;

  async function runBootstrapCase(mode: 'never-load' | 'sticky'): Promise<{ status: number | null; stdout: string; stderr: string }> {
    const fixture = makeFixture('mihomo-bootstrap');
    const statePath = path.join(fixture.fakeBin, 'loaded.state');
    if (mode === 'sticky') fs.writeFileSync(statePath, '1111\n');
    const script = writeScript(
      fixture.fakeBin,
      'start-service.mts',
      `import fs from 'node:fs';
import path from 'node:path';
import { PATHS } from ${MODULES.paths};
import { startService } from ${MODULES.service};

fs.mkdirSync(path.dirname(PATHS.mihomoBinary), { recursive: true });
fs.writeFileSync(PATHS.mihomoBinary, 'stub-kernel');
fs.mkdirSync(path.dirname(PATHS.userAgentPlist), { recursive: true });
fs.writeFileSync(PATHS.userAgentPlist, 'stub');
fs.mkdirSync(path.dirname(PATHS.configFile), { recursive: true });
fs.writeFileSync(PATHS.configFile, 'mixed-port: 17890\\n');
try {
  await startService();
  console.log('RESULT:ok');
} catch (e) {
  console.log('RESULT:error=' + (e instanceof Error ? e.message : String(e)));
  process.exitCode = 1;
}
`,
    );
    writeFakeLaunchctl(fixture.fakeBin, FAKE_LAUNCHCTL_BOOTSTRAP);
    const env = scenarioEnv(fixture, { FAKE_STATE: statePath, FAKE_MODE: mode });
    try {
      return await spawnScript(script, env).done;
    } finally {
      cleanupFixture(fixture);
    }
  }

  it('旧实例始终未卸载：报「服务卸载超时」', async () => {
    const r = await runBootstrapCase('sticky');
    assert.notEqual(r.status, 0);
    assert.match(r.stdout, /RESULT:error=服务卸载超时/);
  });

  it('bootstrap exit 5 且未装载：报「启动服务失败（launchctl 退出码 5）」', async () => {
    const r = await runBootstrapCase('never-load');
    assert.notEqual(r.status, 0);
    assert.match(r.stdout, /RESULT:error=启动服务失败（launchctl 退出码 5）/);
  });
});
