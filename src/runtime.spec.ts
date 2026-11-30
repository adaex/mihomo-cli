import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { after, before, describe, it } from 'node:test';

import type { RunningState } from './runtime.js';
import { makeFixture, moduleUrl, runModule } from './test-support/cli.js';
import { type FakeKernelLayout, killLeftovers, spawnFakeKernel, writeFakeKernelFiles } from './test-support/fake-kernel.js';
import { pollUntil } from './test-support/poll.js';
import { writeStubExecutable } from './test-support/stub-bin.js';

const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-runtime-'));
process.env.MIHOMO_CLI_DIR = tmpDir;
process.env.MIHOMO_CLI_DAEMON_LABEL = `com.mihomo-cli.spec-${process.pid}`;

const { SERVICE_LABEL } = await import('./constants.js');
const { PATHS, DIRS } = await import('./paths.js');
const { isRunning, MAIN_INSTANCE_PATTERN } = await import('./process-probe.js');
const { restartModeFor, restartModeOnChange } = await import('./runtime.js');

function stateOf(kind: RunningState['kind']): RunningState {
  return { running: kind !== null, pid: kind === null ? null : 4321, kind, memory: null };
}

describe('restartModeFor：重启模式取决于实际在跑的东西', () => {
  it('TUN 在跑 → tun，不读取备用模式', () => {
    assert.equal(
      restartModeFor(stateOf('tun'), () => assert.fail('TUN 已在跑，不应读取备用模式')),
      'tun',
    );
  });

  it('服务在跑 → 回落 fallback（服务在跑必已装，getRuntimeMode 恒答 mixed）', () => {
    assert.equal(
      restartModeFor(stateOf('service'), () => 'mixed'),
      'mixed',
    );
  });

  it('没在跑 → 原样回落 fallback', () => {
    assert.equal(
      restartModeFor(stateOf(null), () => 'mixed'),
      'mixed',
    );
    assert.equal(
      restartModeFor(stateOf(null), () => 'tun'),
      'tun',
    );
  });
});

const fakeKernel: FakeKernelLayout = { binary: PATHS.mihomoBinary, dataDir: DIRS.data, configFile: PATHS.configFile };

before(() => {
  writeFakeKernelFiles({ binaries: [PATHS.mihomoBinary], configFile: PATHS.configFile, dirs: [DIRS.data] });
});

after(() => {
  killLeftovers(MAIN_INSTANCE_PATTERN, tmpDir);
  fs.rmSync(tmpDir, { recursive: true, force: true });
});

describe('restartModeOnChange：真实探测下的模式决策', () => {
  it('隔离前提：pattern 锚定临时数据目录，label 与生产服务不同名', () => {
    assert.ok(MAIN_INSTANCE_PATTERN.includes(tmpDir), `pattern 必须锚定隔离目录: ${MAIN_INSTANCE_PATTERN}`);
    assert.equal(SERVICE_LABEL, process.env.MIHOMO_CLI_DAEMON_LABEL, '隔离 label 必须实际生效');
  });

  it('没有实例在跑 → null（不重启，也不顺手拉起已装服务）', () => {
    assert.equal(fs.existsSync(PATHS.pidFile), false, '前置：无 pid 文件');
    assert.equal(restartModeOnChange(), null);
  });

  it('TUN 在跑且配置无 tun 字段（getRuntimeMode 会答 mixed）→ 仍按 tun 重启', () => {
    const pid = spawnFakeKernel(fakeKernel);
    fs.writeFileSync(PATHS.pidFile, String(pid));
    assert.ok(
      pollUntil(() => isRunning()),
      '桩内核应已运行',
    );

    assert.equal(restartModeOnChange(), 'tun');

    killLeftovers(MAIN_INSTANCE_PATTERN, tmpDir);
    fs.rmSync(PATHS.pidFile, { force: true });
  });
});

describe('startTun 的错误收口与服务装载检查', () => {
  it('startTun 遇 sudo 取消（退出码 1）：抛 label 为「已取消」的 CliError 并带标准短语', () => {
    const fixture = makeFixture('mihomo-tun-sudo-cancel');
    const fakeHome = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-tun-cancel-home-'));
    const fakeBin = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-tun-cancel-bin-'));
    try {
      writeStubExecutable(path.join(fakeBin, 'launchctl'), 'if [ "$1" = "print" ]; then exit 113; fi\nexit 0\n');
      writeStubExecutable(path.join(fakeBin, 'sudo'), 'exit 1\n');

      const script = String.raw`
import fs from 'node:fs';
import { CliError } from ${JSON.stringify(moduleUrl('src/errors.ts'))};
import { PATHS, ensureDirs } from ${JSON.stringify(moduleUrl('src/paths.ts'))};
import { launchOrRestart } from ${JSON.stringify(moduleUrl('src/runtime.ts'))};
import { writeStubExecutable } from ${JSON.stringify(moduleUrl('src/test-support/stub-bin.ts'))};

ensureDirs();
writeStubExecutable(PATHS.mihomoBinary, 'setInterval(() => {}, 1000);', '/usr/bin/env node');
fs.writeFileSync(PATHS.configFile, 'tun:\n  enable: true\n');
Object.defineProperty(process.stdin, 'isTTY', { value: true, configurable: true });
try {
  await launchOrRestart('tun');
  console.log('NO_ERROR');
} catch (e) {
  console.log('IS_CLI_ERROR:' + (e instanceof CliError));
  if (e instanceof CliError) {
    console.log('LABEL:' + e.label);
    console.log('MESSAGE:' + e.message);
  }
}
`;
      const result = runModule(script, fixture.dataDir, {
        env: {
          HOME: fakeHome,
          MIHOMO_CLI_DAEMON_LABEL: fixture.label,
          PATH: `${fakeBin}:${process.env.PATH}`,
        },
        timeout: 30_000,
      });
      assert.equal(result.status, 0, result.stderr);
      assert.match(result.stdout, /IS_CLI_ERROR:true/, `startTun 预期取消应抛 CliError: ${result.stdout}`);
      assert.match(result.stdout, /LABEL:已取消/, result.stdout);
      assert.match(result.stdout, /MESSAGE:sudo 已取消或密码错误/, result.stdout);
    } finally {
      fs.rmSync(fakeHome, { recursive: true, force: true });
      fs.rmSync(fakeBin, { recursive: true, force: true });
      fixture.cleanup();
    }
  });
});

describe('buildTunLaunchScript：观察窗判定（12×0.1s，窗内死亡即失败）', () => {
  function runTunScript(stubKernelBody: string): { code: number | null; stdout: string } {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-tun-script-'));
    let pid = '';
    try {
      for (const sub of ['kernel', 'logs', 'runtime', 'data']) fs.mkdirSync(path.join(dataDir, sub), { recursive: true });
      const kernelStub = path.join(dataDir, 'kernel', 'mihomo');
      fs.writeFileSync(kernelStub, `#!/bin/sh\n${stubKernelBody}\n`, { mode: 0o755 });
      fs.chmodSync(kernelStub, 0o755);
      const script = [
        "import fs from 'node:fs';",
        "import path from 'node:path';",
        "import { spawnSync } from 'node:child_process';",
        `const { buildTunLaunchScript } = await import(${JSON.stringify(moduleUrl('src/runtime.ts'))});`,
        `const { MAIN_INSTANCE_PATTERN } = await import(${JSON.stringify(moduleUrl('src/process-probe.ts'))});`,
        `const { assertIsolatedCleanupPattern } = await import(${JSON.stringify(moduleUrl('src/test-support/fake-kernel.ts'))});`,
        'const dir = process.env.MIHOMO_CLI_DIR;',
        'assertIsolatedCleanupPattern(MAIN_INSTANCE_PATTERN, dir);',
        "const scriptPath = path.join(dir, 'tun-launch.sh');",
        'fs.writeFileSync(scriptPath, buildTunLaunchScript());',
        'fs.chmodSync(scriptPath, 0o755);',
        'const r = spawnSync("bash", [scriptPath], { encoding: "utf8", timeout: 30_000 });',
        "console.log('CODE:' + r.status);",
        "console.log('PID_FILE_EXISTS:' + fs.existsSync(dir + '/runtime/pid'));",
        "const pidContent = fs.existsSync(dir + '/runtime/pid') ? fs.readFileSync(dir + '/runtime/pid', 'utf8').trim() : '';",
        "console.log('PID:' + pidContent);",
      ].join('\n');
      const r = runModule(script, dataDir, { timeout: 60_000 });
      pid = (r.stdout.match(/PID:(\d+)/) ?? [])[1] ?? '';
      assert.equal(r.status, 0, r.stderr);
      const code = Number((r.stdout.match(/CODE:(-?\d+)/) ?? [])[1]);
      return { code, stdout: r.stdout };
    } finally {
      if (pid) {
        try {
          process.kill(Number(pid), 'SIGKILL');
        } catch {
          /* 已退出 */
        }
      }
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  }

  it('桩内核观察窗内死亡（sleep 0.3）→ 退 2 且 pid 文件被清', () => {
    const { code, stdout } = runTunScript('sleep 0.3; exit 1');
    assert.equal(code, 2);
    assert.match(stdout, /PID_FILE_EXISTS:false/);
  });

  it('桩内核存活过观察窗（sleep 30）→ 退 0 且 pid 文件是真实 pid', () => {
    const { code, stdout } = runTunScript('exec sleep 30');
    assert.equal(code, 0);
    assert.match(stdout, /PID_FILE_EXISTS:true/);
    const pid = Number((stdout.match(/PID:(\d+)/) ?? [])[1]);
    assert.ok(Number.isInteger(pid) && pid > 0);
  });
});
