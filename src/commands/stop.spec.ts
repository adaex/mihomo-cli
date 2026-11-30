import assert from 'node:assert/strict';
import { type SpawnSyncReturns, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, it } from 'node:test';

import { makeFixture, moduleUrl, runCli, runModule } from '../test-support/cli.js';
import { isDead, killLeftovers, spawnFakeKernel, writeFakeKernelFiles } from '../test-support/fake-kernel.js';
import { pollUntil } from '../test-support/poll.js';
import { spawnEval } from '../test-support/spawn-eval.js';

function withFixture(check: (dataDir: string, run: (args: string[]) => SpawnSyncReturns<string>) => void): void {
  const fixture = makeFixture('mihomo-stop');
  const { dataDir, label } = fixture;
  try {
    assert.ok(dataDir.startsWith(os.tmpdir()));
    assert.equal(fs.existsSync(path.join(os.homedir(), 'Library/LaunchAgents', `${label}.plist`)), false);
    const run = (args: string[]) => runCli(args, fixture);
    check(dataDir, run);
    assert.equal(fs.existsSync(path.join(os.homedir(), 'Library/LaunchAgents', `${label}.plist`)), false);
  } finally {
    fixture.cleanup();
  }
}

describe('cmdStop 与全局写命令互斥', () => {
  it('未安装且无内核进程时报「不在运行」并退出 0', () =>
    withFixture((_dataDir, run) => {
      const r = run(['stop']);
      assert.equal(r.status, 0, r.stderr);
      assert.match(r.stdout, /不在运行/);
    }));

  it('只有游离内核时终止进程并报「已停止」', () =>
    withFixture((dataDir, run) => {
      const binary = path.join(dataDir, 'kernel', 'mihomo');
      const configFile = path.join(dataDir, 'runtime', 'config.yaml');
      writeFakeKernelFiles({ binaries: [binary], configFile });

      const pattern = runModule(
        `import { MAIN_INSTANCE_PATTERN } from ${JSON.stringify(moduleUrl('src/process-probe.ts'))}; process.stdout.write(MAIN_INSTANCE_PATTERN);`,
        dataDir,
        { env: { MIHOMO_CLI_ALLOW_ANY_PLATFORM: '1' }, timeout: 30_000 },
      );
      assert.equal(pattern.status, 0, pattern.stderr);
      assert.ok(pattern.stdout.includes(dataDir));

      const pid = spawnFakeKernel({ binary, dataDir: path.join(dataDir, 'data'), configFile });
      try {
        pollUntil(() => spawnSync('pgrep', ['-f', pattern.stdout], { encoding: 'utf8' }).stdout.trim() !== '');
        const result = run(['stop']);
        assert.equal(result.status, 0, result.stderr);
        assert.match(result.stdout, /已停止/);
        assert.ok(isDead(pid), '桩内核应已终止');
      } finally {
        killLeftovers(pattern.stdout, dataDir);
      }
    }));

  it('另一写命令持有 command.lock 期间：并发写命令报「操作冲突」，只读命令零阻塞放行', async () => {
    const fixture = makeFixture('mihomo-stop-lock');
    const ready = path.join(fixture.dataDir, 'holder.ready');
    const holder = spawnEval(
      `import fs from 'node:fs';
       import { withCommandLock } from ${JSON.stringify(moduleUrl('src/paths.ts'))};
       await withCommandLock(async () => {
         fs.writeFileSync(${JSON.stringify(ready)}, '1');
         await new Promise(r => setTimeout(r, 10_000));
       });`,
      { env: { MIHOMO_CLI_DIR: fixture.dataDir } },
    );
    try {
      assert.ok(
        pollUntil(() => fs.existsSync(ready), 5_000),
        '持锁进程应已就绪',
      );

      const statusStarted = Date.now();
      const ro = runCli(['status', '--no-probe'], fixture);
      assert.equal(ro.status, 0, ro.stderr);
      assert.ok(Date.now() - statusStarted < 1_000, '只读命令不应受写命令锁阻塞');

      const rw = runCli(['stop'], fixture);
      assert.notEqual(rw.status, 0);
      assert.match(rw.stderr, /操作冲突: 另一 mihomo-cli 进程.*正在执行操作/);
    } finally {
      holder.child.kill('SIGKILL');
      await holder.done;
      fixture.cleanup();
    }
  });
});
