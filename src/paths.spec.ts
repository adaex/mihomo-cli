import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, it } from 'node:test';

import { DIRS, PATHS, USER_DATA_DIR, withFileLock } from './paths.js';
import { moduleUrl, runModule } from './test-support/cli.js';
import { pollUntil } from './test-support/poll.js';
import { spawnEval } from './test-support/spawn-eval.js';
import { writeStubExecutable } from './test-support/stub-bin.js';

let tmpDir: string;
/** 锁文件路径。withFileLock 收的就是锁本身（不再是被保护的数据文件 + 内部拼 .lock） */
let lockPath: string;

/**
 * 轮询等待子进程写出的时刻标记，读到**完整数字串**才算就绪，超时返回 null。
 * 不能只看文件存在就读：writeFileSync 是 open→write 的非原子序列，高负载下
 * 子进程可能被抢占在 open 与 write 之间——此刻文件存在但内容为空，而
 * Number('') === 0，时刻断言会拿 0 去和真实时间戳比较，误报
 * 「子进程提前进入临界区」（并行负载下实测偶发）。读到空内容继续轮询。
 */
function waitForMoment(file: string, deadlineAt: number): number | null {
  while (Date.now() < deadlineAt) {
    try {
      const raw = fs.readFileSync(file, 'utf8').trim();
      if (/^\d+$/.test(raw)) return Number(raw);
    } catch {
      /* 尚未创建，继续等 */
    }
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 20);
  }
  return null;
}

beforeEach(() => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-lock-'));
  lockPath = path.join(tmpDir, 'settings.lock');
});

afterEach(() => {
  fs.rmSync(tmpDir, { recursive: true, force: true });
});

describe('withFileLock', () => {
  it('执行 fn 并返回其结果', () => {
    assert.equal(
      withFileLock(lockPath, () => 42),
      42,
    );
  });

  it('正常路径结束后释放锁', () => {
    withFileLock(lockPath, () => undefined);
    assert.equal(fs.existsSync(lockPath), false, '锁文件应已删除');
  });

  it('fn 抛错也释放锁（否则一次失败会锁死后续所有命令）', () => {
    assert.throws(() => {
      withFileLock(lockPath, () => {
        throw new Error('boom');
      });
    }, /boom/);
    assert.equal(fs.existsSync(lockPath), false, '异常路径也必须释放锁');
  });

  it('持锁期间锁文件存在（互斥的前提）', () => {
    let seenDuringFn = false;
    withFileLock(lockPath, () => {
      seenDuringFn = fs.existsSync(lockPath);
    });
    assert.equal(seenDuringFn, true);
  });

  it('强夺陈旧锁：持锁进程崩溃留下的锁不能永久卡死 CLI', () => {
    // 造一把 11 秒前的锁（超过 LOCK_STALE_MS=10s）
    fs.writeFileSync(lockPath, '');
    const old = new Date(Date.now() - 11_000);
    fs.utimesSync(lockPath, old, old);

    const started = Date.now();
    const result = withFileLock(lockPath, () => 'ok');
    assert.equal(result, 'ok');
    assert.ok(Date.now() - started < 2000, '强夺陈旧锁应立即完成，而非等满超时');
    assert.equal(fs.existsSync(lockPath), false);
  });

  it('锁被强夺后，原持有者的释放不得误删新持有者的锁', () => {
    // 三进程竞态的中间一步（A 持锁 12s 被 B 强夺、A 的 finally 误删 B 的锁 → C 直接进门）。
    // 在 fn 内模拟强夺：删除当前锁，让「新持有者」写入自己的 token。
    // 旧实现无条件 rmSync 会把 B 的锁删掉；新实现只认自己的 token，B 的锁必须原样保留
    withFileLock(lockPath, () => {
      fs.rmSync(lockPath);
      fs.writeFileSync(lockPath, '999-123456789');
    });
    assert.equal(fs.readFileSync(lockPath, 'utf8'), '999-123456789', '新持有者的锁被误删，第三方将直接进入临界区');
    fs.rmSync(lockPath);
  });

  it('新鲜锁拦住并发获取，持锁者放锁后才轮到（真实互斥）', () => {
    // 用真实的第二个持锁者验证互斥，而不是只检查锁文件属性。
    // 主进程先拿锁，在锁内记录时刻；子进程尝试拿同一把锁并记录拿到的时刻。
    // 子进程必须在主进程放锁之后才拿到。
    const marker = path.join(tmpDir, 'child-acquired-at');
    const { child } = spawnEval(`import { withFileLock } from ${JSON.stringify(path.resolve('src/paths.ts'))};
         import fs from 'node:fs';
         withFileLock(${JSON.stringify(lockPath)}, () => {
           fs.writeFileSync(${JSON.stringify(marker)}, String(Date.now()));
         });`);

    try {
      let releasedAt = 0;
      withFileLock(lockPath, () => {
        // 持锁 300ms，给子进程充分的尝试时间
        Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 300);
        assert.equal(fs.existsSync(marker), false, '持锁期间子进程不得拿到锁');
        releasedAt = Date.now();
      });

      // 等子进程拿到锁。注意不能等 child.exitCode：本用例全程同步阻塞事件循环，
      // 'exit' 事件永远派发不了，只能轮询文件系统这个跨进程可见的信号
      // （waitForMoment：存在 ≠ 写完，见其注释）
      const childAcquiredAt = waitForMoment(marker, Date.now() + 10_000);
      assert.ok(childAcquiredAt !== null, '放锁后子进程应能拿到锁');
      assert.ok(childAcquiredAt >= releasedAt, '子进程必须在主进程放锁之后才拿到锁');
    } finally {
      child.kill('SIGKILL');
    }
  });

  it('等待者绝不强夺新鲜锁：锁龄未到阈值只能睡等持有者释放', () => {
    // 强夺的唯一依据是锁龄：等待者排了多久都不参与判定。子进程在主进程持锁期间
    // 忙等多轮（每轮 20ms，120ms 覆盖 6 个重试轮），锁始终新鲜（默认 staleMs=10s），
    // 任何一轮抢进临界区都是回归——等待超时本身永远不构成强夺理由
    const ready = path.join(tmpDir, 'waiter-ready');
    const entered = path.join(tmpDir, 'waiter-entered-at');
    const { child } = spawnEval(`import { withFileLock } from ${JSON.stringify(path.resolve('src/paths.ts'))};
         import fs from 'node:fs';
         fs.writeFileSync(${JSON.stringify(ready)}, '1');
         withFileLock(${JSON.stringify(lockPath)}, () => {
           fs.writeFileSync(${JSON.stringify(entered)}, String(Date.now()));
         });`);

    try {
      let releasedAt = 0;
      withFileLock(lockPath, () => {
        // 等子进程就位（写出 ready 后立刻进 withFileLock），确保它的忙等
        // 发生在主进程持锁期间，而不是压根还没开始等
        assert.ok(
          pollUntil(() => fs.existsSync(ready), 5_000),
          '子进程未就位',
        );
        // 子进程已忙等多个重试轮，而锁对它仍新鲜（默认 staleMs=10s），不得抢进
        Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 120);
        assert.equal(fs.existsSync(entered), false, '等待者不得抢进新鲜锁');
        releasedAt = Date.now();
      });

      const enteredAt = waitForMoment(entered, Date.now() + 10_000);
      assert.ok(enteredAt !== null, '放锁后子进程应能拿到锁');
      assert.ok(enteredAt >= releasedAt, '子进程必须在主进程放锁之后才拿到锁');
    } finally {
      child.kill('SIGKILL');
    }
  });

  it('双等待者临界区不重叠：只按锁龄排队，绝不删等待者同伴刚建的锁', async () => {
    // 三进程编排：A（父进程直接造的锁）持有后一直不释放，模拟持锁进程已死；
    // B、C 两个等待者先后排队。B 的 staleMs 较短，到点按陈旧路径强夺 A 的锁进入；
    // C 的 staleMs 拉到远超整个时间线——它没有陈旧路径可走，只能等 B 释放。
    // 旧实现的 deadline 兜底此刻会删掉 B 刚建几毫秒的新鲜锁抢进临界区
    // （实测 B/C 临界区重叠 1.24s）。B 与 C 的 staleMs 错开还避免了两人在陈旧
    // 边界同时强夺的竞态，让「B 强夺、C 等待」这条路径确定可测
    const createdA = Date.now();
    fs.writeFileSync(lockPath, 'A-token');

    // 等待者子进程：记录进入/退出临界区的时刻（跨进程可见的文件信号）
    const spawnWaiter = (tag: string, holdMs: number, staleMs: number) =>
      spawnEval(`import { withFileLock } from ${JSON.stringify(path.resolve('src/paths.ts'))};
           import fs from 'node:fs';
           withFileLock(${JSON.stringify(lockPath)}, () => {
             fs.writeFileSync(${JSON.stringify(path.join(tmpDir, `${tag}-enter`))}, String(Date.now()));
             Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ${holdMs});
             fs.writeFileSync(${JSON.stringify(path.join(tmpDir, `${tag}-exit`))}, String(Date.now()));
           }, { staleMs: ${staleMs} });`);

    const waiters = [spawnWaiter('B', 150, 250), spawnWaiter('C', 60, 2000)];
    try {
      // 修复正确时两个子进程约 600ms 内自行退出；spawnEval 的默认超时只兜底挂起，
      // 外层 finally 负责异常与超时后的清理，不再维护第二套看门狗
      const codes = await Promise.all(waiters.map(waiter => waiter.done));
      for (const code of codes) {
        assert.equal(code, 0, '等待者子进程应正常退出；null 表示超时，可能互相死等或死循环');
      }

      const readMoment = (tag: 'B' | 'C', phase: 'enter' | 'exit') => Number(fs.readFileSync(path.join(tmpDir, `${tag}-${phase}`), 'utf8'));
      const bEnter = readMoment('B', 'enter');
      const bExit = readMoment('B', 'exit');
      const cEnter = readMoment('C', 'enter');
      const cExit = readMoment('C', 'exit');

      assert.ok(bEnter < bExit && cEnter < cExit, '进入时刻必须早于退出时刻（标记文件损坏？）');
      assert.ok(bEnter >= createdA + 250, `B 只能经陈旧强夺进入：最早也得等 A 的锁龄超过 B 的 staleMs(250ms)，实际提前到 ${bEnter - createdA}ms`);
      assert.ok(bExit <= cEnter || cExit <= bEnter, `两个等待者的临界区重叠：B [${bEnter}, ${bExit}]，C [${cEnter}, ${cExit}]（等待者删掉了同伴刚建的新鲜锁）`);
    } finally {
      for (const waiter of waiters) waiter.child.kill('SIGKILL');
    }
  });
});

describe('时刻标记的就绪判据（waitForMoment）', () => {
  it('空文件（子进程停在 open 与 write 之间的窗口形态）：数字判据不误读为 0，写入完成后才返回', () => {
    const f = path.join(tmpDir, 'moment-marker');
    // 空窗的稳态再现：writeFileSync 先 open（文件立即可见）后 write（内容才可见），
    // 高负载下子进程被抢停在两者之间就是这个形态——真实竞态没法确定性复现，
    // 直接构造空文件验证判据行为
    fs.writeFileSync(f, '');
    assert.equal(fs.existsSync(f), true, '前置：空文件已可见（存在性判据此刻就会放行）');
    assert.equal(Number(fs.readFileSync(f, 'utf8')), 0, 'Number("") === 0：存在即读会拿 0 与真实时间戳比较，误报「提前进入临界区」');
    assert.equal(waitForMoment(f, Date.now() + 100), null, '未就绪必须返回 null（调用方报「应能拿到锁」），不得把空内容读成时刻 0');

    const written = Date.now();
    fs.writeFileSync(f, String(written));
    assert.equal(waitForMoment(f, Date.now() + 1000), written, '写入完成后读到所写时刻');
  });
});

describe('锁文件的存放位置', () => {
  // 判据是「锁不在会被整体删除的目录里」，不是「锁在某个具体路径」——
  // 后者会在目录结构调整时误报，前者才是真正要守的不变量。
  const wipedDirs: [string, string][] = [
    ['runtime', DIRS.runtime],
    ['logs', DIRS.logs],
    ['data', DIRS.data],
    ['subscriptions', DIRS.subscriptions],
    ['kernel', DIRS.kernel],
  ];

  // 按命名约定枚举**所有**锁，不逐个点名：v4.7.4 给 serviceLock 修这个缺陷时，
  // 断言只写了 `PATHS.serviceLock`，于是 cache.json 的锁（当时位于
  // `subscriptions/cache.json.lock`）带着同一个缺陷躺在测试的盲区里，
  // reset subs 的 rmrf 照样能把它连目录带走。
  // 现在新增锁只要以 Lock 结尾就自动进这条断言。
  const lockEntries = Object.entries(PATHS).filter(([key]) => key.endsWith('Lock'));

  it('锁常量命名约定成立（否则下面的枚举会空转、断言变成永真）', () => {
    assert.ok(
      lockEntries.length >= 3,
      `应至少有 3 把以 Lock 结尾的锁常量（command/settings/subscriptionCache），实际 ${lockEntries.length} 个: ${lockEntries.map(([k]) => k).join(', ')}`,
    );
  });

  it('所有锁文件都不在会被 rmrf 的目录下', () => {
    for (const [lockName, lockPath] of lockEntries) {
      for (const [dirName, dir] of wipedDirs) {
        assert.ok(
          !lockPath.startsWith(`${dir}${path.sep}`),
          `${lockName} 不能放在 ${dirName}/ 下（${lockPath}）：该目录会被整体删除，锁会连带消失导致互斥失效`,
        );
      }
    }
  });

  it('锁文件被第三方连目录删掉后互斥即失效（上面那条断言守的就是这个）', () => {
    // 复现机制本身，锁死「为什么位置很重要」。用独立的临时目录模拟被删的 runtime/。
    const wiped = path.join(tmpDir, 'runtime');
    fs.mkdirSync(wiped, { recursive: true });
    const lockFile = path.join(wiped, 'service.lock');

    // A 持锁
    const fdA = fs.openSync(lockFile, 'wx');
    fs.writeSync(fdA, 'A-token');

    // B 执行 clearRuntime()：rmrf 整个目录，A 的锁一起没了
    fs.rmSync(wiped, { recursive: true, force: true });
    fs.mkdirSync(wiped, { recursive: true });

    // C 立刻就能拿到锁——A 仍在临界区内
    let cGotLock = false;
    try {
      const fdC = fs.openSync(lockFile, 'wx');
      cGotLock = true;
      fs.closeSync(fdC);
    } catch {
      /* 拿不到才是安全的 */
    }
    fs.closeSync(fdA);

    assert.equal(cGotLock, true, '本用例是在记录缺陷机制：锁文件被连目录删掉后，第三方必然能立刻进入临界区');
  });

  it('订阅缓存锁在 reset subs 的 rmrf 之后依然幸存（本次修的那条同族缺陷）', async () => {
    // v4.7.4 只把 serviceLock 移出 runtime/，cache.json 的锁仍在 subscriptions/ 里，
    // 于是「慢速 sub update 持缓存锁期间另一终端 reset」照样让两进程同进临界区。
    // 这里用真实的 rmrf(DIRS.subscriptions) 验证锁位置：删完目录后，
    // 持锁者的锁必须还在（否则第三方能立刻拿到锁）。
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-cachelock-'));
    try {
      // 子进程持缓存锁，锁内 rmrf subscriptions/（模拟另一终端 reset subs），
      // 再检查自己的锁是否幸存 —— 幸存则退 0
      const script = [
        `import fs from 'node:fs';`,
        `import assert from 'node:assert/strict';`,
        `import { withFileLock, rmrf, DIRS, PATHS, ensureDirs } from ${JSON.stringify(path.resolve('src/paths.ts'))};`,
        `ensureDirs();`,
        `withFileLock(PATHS.subscriptionCacheLock, () => {`,
        `  assert.ok(fs.existsSync(PATHS.subscriptionCacheLock), '持锁期间锁文件应存在');`,
        `  rmrf(DIRS.subscriptions);`,
        `  assert.ok(fs.existsSync(PATHS.subscriptionCacheLock), 'reset subs 的 rmrf 把正被持有的缓存锁一起删掉了：第三方可立刻进入临界区');`,
        `});`,
      ].join('\n');
      const { child, done } = spawnEval(script, { env: { MIHOMO_CLI_DIR: dataDir } });
      try {
        const code = await done;
        assert.equal(code, 0, '缓存锁应在 rmrf(subscriptions/) 后幸存（子进程退出码非 0 表示断言失败）');
      } finally {
        child.kill('SIGKILL');
      }
    } finally {
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  });
});

describe('有生命周期的瞬态文件位置约定', () => {
  // installService 的 plist 暂存（stage）要活到 plutil/bootout/waitUntilUnloaded 之后的
  // copyFileSync，中间隔着最多 5s——放 runtime/ 的话，并发 stop（rmrf runtime/）或
  // 含 runtime 目标的 reset 会删掉它，copyFileSync 裸 ENOENT。与锁文件同族：凡是要
  // 跨多个调用存活、又会被整体删除目录殃及的文件，一律放 USER_DATA_DIR 根下
  it('service.plist.stage 在数据根目录、不在会被整体删除的目录里', () => {
    assert.equal(PATHS.servicePlistStage, path.join(USER_DATA_DIR, 'service.plist.stage'));
    for (const dir of [DIRS.runtime, DIRS.logs, DIRS.data, DIRS.subscriptions, DIRS.kernel]) {
      assert.ok(!PATHS.servicePlistStage.startsWith(dir + path.sep), `stage 不得在 ${dir} 内`);
    }
  });
});

/**
 * cleanupStaleTmpFiles 扫的是真实 USER_DATA_DIR，用子进程 + 一次性 MIHOMO_CLI_DIR
 * 隔离（同「订阅缓存锁」用例范式）。
 */
describe('cleanupStaleTmpFiles：崩溃残留清扫', () => {
  it('只删超龄且名称与类型都匹配的 CLI 产物，保留新鲜条目和用户文件', async () => {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-tmpsweep-'));
    try {
      const script = [
        `import assert from 'node:assert/strict';`,
        `import fs from 'node:fs';`,
        `import { cleanupStaleTmpFiles, DIRS, USER_DATA_DIR, ensureDirs } from ${JSON.stringify(path.resolve('src/paths.ts'))};`,
        `ensureDirs();`,
        `const root = USER_DATA_DIR;`,
        `const oldT = Date.now() - 2 * 60 * 60 * 1000;`,
        `const oldFile = p => { fs.writeFileSync(p, 'x'); fs.utimesSync(p, new Date(oldT), new Date(oldT)); };`,
        `const oldDir = p => { fs.mkdirSync(p, { recursive: true }); fs.writeFileSync(p + '/payload', 'x'); fs.utimesSync(p, new Date(oldT), new Date(oldT)); };`,
        // 真实原子写形态删；新鲜文件、泛 .tmp 文件与名称匹配但类型不符的目录都保留。
        `oldFile(root + '/settings.123.0.tmp');`,
        `fs.writeFileSync(root + '/settings.124.0.tmp', 'y');`,
        `oldFile(root + '/notes.tmp');`,
        `oldDir(root + '/manual.123.0.tmp');`,
        `fs.writeFileSync(root + '/settings.json', '{}');`,
        // mkdtemp 的六位后缀目录删；旧式宽匹配、新鲜目录与错误位置都保留。
        `oldDir(DIRS.kernel + '/.tmp-Ab12Cd');`,
        `fs.mkdirSync(DIRS.kernel + '/.tmp-Ne12Ww', { recursive: true });`,
        `oldDir(DIRS.kernel + '/.tmp-old');`,
        `oldDir(DIRS.kernel + '/.tmp-backup');`,
        `oldDir(root + '/.tmp-Ab12Cd');`,
        `fs.writeFileSync(DIRS.kernel + '/mihomo', 'bin');`,
        // config check 只认根目录下的 check-XXXXXX 目录。
        `oldDir(root + '/check-Ab12Cd');`,
        `fs.mkdirSync(root + '/check-Ne12Ww', { recursive: true });`,
        `oldDir(root + '/check-backup');`,
        `oldFile(root + '/check-Fi12Le');`,
        `oldDir(DIRS.runtime + '/check-Ab12Cd');`,
        `oldFile(root + '/service.plist.stage');`,
        `cleanupStaleTmpFiles();`,
        `assert.equal(fs.existsSync(root + '/settings.123.0.tmp'), false, '超龄原子写临时文件应删');`,
        `assert.equal(fs.existsSync(root + '/settings.124.0.tmp'), true, '新鲜临时文件必须保留');`,
        `assert.equal(fs.existsSync(root + '/notes.tmp'), true, '无关 .tmp 文件不得误删');`,
        `assert.equal(fs.existsSync(root + '/manual.123.0.tmp'), true, '名称匹配但为目录的原子写近失项不得误删');`,
        `assert.equal(fs.existsSync(root + '/settings.json'), true, '无关文件不得误删');`,
        `assert.equal(fs.existsSync(DIRS.kernel + '/.tmp-Ab12Cd'), false, '超龄内核下载临时目录应递归删除');`,
        `assert.equal(fs.existsSync(DIRS.kernel + '/.tmp-Ne12Ww'), true, '新鲜下载目录必须保留');`,
        `assert.equal(fs.existsSync(DIRS.kernel + '/.tmp-old'), true, '不符合 mkdtemp 六位后缀的目录不得误删');`,
        `assert.equal(fs.existsSync(DIRS.kernel + '/.tmp-backup'), true, '全小写 backup 目录不得误删');`,
        `assert.equal(fs.existsSync(root + '/.tmp-Ab12Cd'), true, '非 kernel 目录的下载 stage 近失项不得误扫');`,
        `assert.equal(fs.existsSync(DIRS.kernel + '/mihomo'), true, '现有内核不得误删');`,
        `assert.equal(fs.existsSync(root + '/check-Ab12Cd'), false, '超龄 config 校验临时目录应删');`,
        `assert.equal(fs.existsSync(root + '/check-Ne12Ww'), true, '新鲜 config 校验目录必须保留');`,
        `assert.equal(fs.existsSync(root + '/check-backup'), true, 'check-backup 等用户目录不得误删');`,
        `assert.equal(fs.existsSync(root + '/check-Fi12Le'), true, 'check-XXXXXX 文件不是 CLI stage 目录，不得误删');`,
        `assert.equal(fs.existsSync(DIRS.runtime + '/check-Ab12Cd'), true, 'runtime 里的同名目录不归根目录 check 规则管');`,
        `assert.equal(fs.existsSync(root + '/service.plist.stage'), false, '超龄 install stage 残留应删');`,
      ].join('\n');
      const { child, done } = spawnEval(script, { env: { MIHOMO_CLI_DIR: dataDir }, stdio: 'inherit' });
      try {
        const code = await done;
        assert.equal(code, 0, '子进程退出码非 0 表示清扫断言失败');
      } finally {
        child.kill('SIGKILL');
      }
    } finally {
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  });

  it('runSudoScript 崩溃遗留的临时提权脚本落入 cleanupStaleTmpFiles 按龄清扫', () => {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-sudo-tmpsweep-'));
    const fakeBin = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-sudo-bin-'));
    try {
      writeStubExecutable(path.join(fakeBin, 'sudo'), 'printf "%s" "$1" > "$MIHOMO_CLI_DIR/seen-script-path"\nexit 0\n');
      const code = `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { cleanupStaleTmpFiles } from ${JSON.stringify(moduleUrl('src/paths.ts'))};
import { runSudoScript } from ${JSON.stringify(moduleUrl('src/sudo.ts'))};

Object.defineProperty(process.stdin, 'isTTY', { value: true, configurable: true });
runSudoScript('#!/bin/bash\\nexit 0\\n', { action: '测试', file: 'launch-tun.sh' });
const scriptPath = fs.readFileSync(process.env.MIHOMO_CLI_DIR + '/seen-script-path', 'utf8');
// 模拟进程在 unlink 之前被 kill -9 留下的同名崩溃残留（超龄 2 小时）
fs.writeFileSync(scriptPath, '#!/bin/bash\\nexit 0\\n', { mode: 0o700 });
const oldT = new Date(Date.now() - 2 * 60 * 60 * 1000);
fs.utimesSync(scriptPath, oldT, oldT);
cleanupStaleTmpFiles();
assert.equal(fs.existsSync(scriptPath), false, '超龄 sudo 临时脚本残留应被清扫: ' + scriptPath);
`;
      const r = runModule(code, dataDir, { env: { PATH: `${fakeBin}:${process.env.PATH}` }, timeout: 30_000 });
      assert.equal(r.status, 0, `${r.stdout}\n${r.stderr}`);
    } finally {
      fs.rmSync(dataDir, { recursive: true, force: true });
      fs.rmSync(fakeBin, { recursive: true, force: true });
    }
  });
});

describe('atomicWriteFileSync：mode 经 fchmod 落定，不受 umask 掩蔽', () => {
  /**
   * 回归背景：open(2) 的 mode 会被 umask 掩蔽（mode 0644 在 umask 077 下实际 0600），
   * mode 是调用方契约（如 LaunchAgent plist 的 0644），不能随用户 shell 的 umask 漂移；
   * fchmod 作用于 fd、不受掩蔽。umask 是进程级状态，用子进程设掩蔽环境跑真实模块。
   */
  it('umask 077 下 0644 恒定落位、默认（0600）不受影响', () => {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-atomic-mode-'));
    try {
      const code = `
process.umask(0o077);
const fs = await import('node:fs');
const { atomicWriteFileSync } = await import(${JSON.stringify(moduleUrl('src/paths.ts'))});
atomicWriteFileSync(${JSON.stringify(path.join(dataDir, 'plist-like'))}, 'x', { mode: 0o644 });
atomicWriteFileSync(${JSON.stringify(path.join(dataDir, 'secret-like'))}, 'y');
const mode = p => (fs.statSync(p).mode & 0o777).toString(8);
console.log('PLIST_MODE:' + mode(${JSON.stringify(path.join(dataDir, 'plist-like'))}));
console.log('SECRET_MODE:' + mode(${JSON.stringify(path.join(dataDir, 'secret-like'))}));
`;
      const r = runModule(code, dataDir, { timeout: 30_000 });
      assert.equal(r.status, 0, r.stderr);
      assert.match(r.stdout, /PLIST_MODE:644/, 'umask 077 下 0644 不得被掩蔽成 0600');
      assert.match(r.stdout, /SECRET_MODE:600/);
    } finally {
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  });
});

describe('withCommandLock：写命令全局互斥与死进程自动回收', () => {
  const pathsMod = JSON.stringify(moduleUrl('src/paths.ts'));

  function spawnCommandLockHolder(dataDir: string) {
    const ready = path.join(dataDir, 'holder.ready');
    const holder = spawnEval(
      `import fs from 'node:fs';
       import { withCommandLock } from ${pathsMod};
       await withCommandLock(async () => {
         fs.writeFileSync(${JSON.stringify(ready)}, '1');
         await new Promise(r => setTimeout(r, 20_000));
       });`,
      { env: { MIHOMO_CLI_DIR: dataDir } },
    );
    assert.ok(
      pollUntil(() => fs.existsSync(ready), 5_000),
      '持锁子进程应就绪',
    );
    return holder;
  }

  it('同进程内可重入，外层结束后释放 command.lock', () => {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-cmdlock-reentrant-'));
    try {
      const code = `
const assert = (await import('node:assert/strict')).default;
const fs = await import('node:fs');
const { PATHS, withCommandLock } = await import(${pathsMod});
const out = await withCommandLock(async () => {
  assert.equal(fs.existsSync(PATHS.commandLock), true);
  const inner = await withCommandLock(async () => 'inner-ok');
  assert.equal(fs.existsSync(PATHS.commandLock), true, '内层重入返回不应提前删锁');
  return inner;
});
assert.equal(out, 'inner-ok');
assert.equal(fs.existsSync(PATHS.commandLock), false, '外层结束后应释放锁');
`;
      const r = runModule(code, dataDir);
      assert.equal(r.status, 0, `${r.stdout}\n${r.stderr}`);
    } finally {
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  });

  it('持锁进程被 SIGKILL 后，后续写命令按 ESRCH 立即自动回收残留锁', async () => {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-cmdlock-dead-'));
    let holder: ReturnType<typeof spawnCommandLockHolder> | undefined;
    try {
      holder = spawnCommandLockHolder(dataDir);
      holder.child.kill('SIGKILL');
      await holder.done;
      assert.equal(fs.existsSync(path.join(dataDir, 'command.lock')), true, 'SIGKILL 后残留锁仍在');

      const started = Date.now();
      const r = runModule(
        `const { withCommandLock } = await import(${pathsMod});
         const v = await withCommandLock(async () => 'recovered');
         console.log('OUT:' + v);`,
        dataDir,
      );
      assert.equal(r.status, 0, r.stderr);
      assert.match(r.stdout, /OUT:recovered/);
      assert.ok(Date.now() - started < 2_000, '死进程残留锁应立即回收，无需等待超时');
    } finally {
      holder?.child.kill('SIGKILL');
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  });

  it('另一活跃进程持锁未释放时，等待期满报「操作冲突」并指明持锁 PID', async () => {
    const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'mihomo-cmdlock-busy-'));
    let holder: ReturnType<typeof spawnCommandLockHolder> | undefined;
    try {
      holder = spawnCommandLockHolder(dataDir);
      const r = runModule(
        `const { withCommandLock } = await import(${pathsMod});
         try {
           await withCommandLock(async () => {}, { waitMs: 150 });
           process.exit(2);
         } catch (e) {
           console.log('ERR:' + e.label + ':' + e.message);
         }`,
        dataDir,
      );
      assert.equal(r.status, 0, r.stderr);
      assert.match(r.stdout, new RegExp(`ERR:操作冲突:另一 mihomo-cli 进程 \\(PID ${holder.child.pid}\\) 正在执行操作`));
    } finally {
      holder?.child.kill('SIGKILL');
      fs.rmSync(dataDir, { recursive: true, force: true });
    }
  });
});
