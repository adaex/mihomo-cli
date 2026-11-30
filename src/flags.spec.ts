import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { assertKnownFlags, extractStartOptions, parseIntArg } from './argv.js';
import { collectFlagValues, FLAGS, matchValueFlagToken, VALUE_FLAGS } from './flags.js';

describe('flags 单一登记表派生', () => {
  it('VALUE_FLAGS 恰好包含全部带值（含可选值）选项的各形式', () => {
    assert.deepEqual([...VALUE_FLAGS].sort(), ['--lines', '--mirror', '--proxy', '--update-timeout', '-n', '-p', '-u']);
  });
});

describe('matchValueFlagToken：带值选项形式的唯一判定入口', () => {
  it('exact：整 token 命中，值在下一个 token', () => {
    const m = matchValueFlagToken('-u');
    assert.ok(m);
    assert.equal(m.form, 'exact');
    assert.equal(m.baseForm, '-u');
    assert.equal(m.inlineValue, null);
    assert.ok(m.spec.forms.includes('--update-timeout'));
  });

  it('attached-short：-u30000 携带内联值 30000', () => {
    const m = matchValueFlagToken('-u30000');
    assert.ok(m);
    assert.equal(m.form, 'attached-short');
    assert.equal(m.baseForm, '-u');
    assert.equal(m.inlineValue, '30000');
  });

  it('long-eq：--lines=200 携带内联值 200', () => {
    const m = matchValueFlagToken('--lines=200');
    assert.ok(m);
    assert.equal(m.form, 'long-eq');
    assert.equal(m.baseForm, '--lines');
    assert.equal(m.inlineValue, '200');
  });

  it('可选值选项 --mirror：exact 与 long-eq 都命中（值归一化由 parseMirrorArg 负责）', () => {
    const exact = matchValueFlagToken('--mirror');
    assert.ok(exact);
    assert.equal(exact?.form, 'exact');
    assert.equal(exact?.baseForm, '--mirror');
    const eq = matchValueFlagToken('--mirror=cdn');
    assert.ok(eq);
    assert.equal(eq?.form, 'long-eq');
    assert.equal(eq?.inlineValue, 'cdn');
    // 长选项不接受紧贴值（与其他长选项同）
    assert.equal(matchValueFlagToken('--mirrorcdn'), null);
  });

  it('布尔选项与未登记选项不匹配任何形式（非 exact 形式只对带值选项合法）', () => {
    for (const token of ['-s', '-sx', '--no-update=1', '-z5', 'foo', '-']) {
      assert.equal(matchValueFlagToken(token), null, `${token} 不应命中`);
    }
  });
});

describe('collectFlagValues：带值选项取值的唯一入口', () => {
  it('必填值选项：exact 无条件吞下一个 token（-n -n 的第二个 -n 是值，不是第二次命中）', () => {
    assert.deepEqual(collectFlagValues(['-n', '-n'], ['-n']), [{ flag: '-n', value: '-n' }]);
    assert.deepEqual(collectFlagValues(['-n', '-n', '200'], ['-n']), [{ flag: '-n', value: '-n' }]);
    assert.deepEqual(collectFlagValues(['-n', '200', '-n'], ['-n']), [
      { flag: '-n', value: '200' },
      { flag: '-n', value: null },
    ]);
  });

  it('必填值选项：末尾裸写 value=null；attached / 等号形式自带值，可为空串', () => {
    assert.deepEqual(collectFlagValues(['-n'], ['-n', '--lines']), [{ flag: '-n', value: null }]);
    assert.deepEqual(collectFlagValues(['-n200', '--lines=', '--lines=5'], ['--lines']), [
      { flag: '-n', value: '200' },
      { flag: '--lines', value: '' },
      { flag: '--lines', value: '5' },
    ]);
  });

  it('可选值选项（--mirror）：下一 token 是 flag 或缺失时 value=null 且不吞该 token', () => {
    assert.deepEqual(collectFlagValues(['--mirror', '--proxy', '7897'], ['--mirror']), [{ flag: '--mirror', value: null }]);
    assert.deepEqual(collectFlagValues(['--mirror'], ['--mirror']), [{ flag: '--mirror', value: null }]);
    assert.deepEqual(collectFlagValues(['--mirror', 'cdn'], ['--mirror']), [{ flag: '--mirror', value: 'cdn' }]);
  });

  it('只收集 forms 所属的登记条目，无关选项与位置参数忽略', () => {
    assert.deepEqual(collectFlagValues(['kernel', '--mirror', 'cdn', '--proxy', '7897', '-s'], ['--proxy']), [{ flag: '--proxy', value: '7897' }]);
    assert.deepEqual(collectFlagValues(['logs', '-u', '5000'], ['-n', '--lines']), []);
  });

  it('前序其他必填带值选项吞掉的 token 不被当成后续选项重复命中', () => {
    // `--proxy` 是必填带值选项，紧随其后的 `--mirror=v6` 被 `--proxy` 作为值吞掉，
    // 查询 `--mirror` 时不得再把它当成独立选项解析出来
    assert.deepEqual(collectFlagValues(['kernel', '--proxy', '--mirror=v6'], ['--mirror']), []);
  });
});

describe('extractStartOptions：重启透传从登记表派生', () => {
  it('透传 start 的布尔选项', () => {
    assert.deepEqual(extractStartOptions(['sub', 'use', 'foo', '-s']), ['-s']);
    assert.deepEqual(extractStartOptions(['ow', 'on', '--no-update']), ['--no-update']);
  });

  it('透传带值选项及其值', () => {
    assert.deepEqual(extractStartOptions(['start', '-u', '30000', 'tun']), ['-u', '30000']);
    assert.deepEqual(extractStartOptions(['sub', 'use', 'foo', '--update-timeout', '5000']), ['--update-timeout', '5000']);
  });

  it('等号形式整体透传，不再吞掉下一个 token', () => {
    assert.deepEqual(extractStartOptions(['sub', 'use', 'foo', '--update-timeout=30000']), ['--update-timeout=30000']);
  });

  it('attached 短选项整体透传，不吞下一个 token 当值', () => {
    // 此前 `-u30000` 被静默丢弃：`sub use foo -u30000` 白名单放行、重启却走默认超时
    assert.deepEqual(extractStartOptions(['sub', 'use', 'foo', '-u30000']), ['-u30000']);
    assert.deepEqual(extractStartOptions(['sub', 'use', 'foo', '-u30000', 'tun']), ['-u30000']);
  });

  it('布尔 attached 形式不透传（白名单本来就会拒绝）', () => {
    assert.deepEqual(extractStartOptions(['sub', 'use', 'foo', '-sx']), []);
  });

  it('丢弃非 start 选项（含其他命令的布尔/带值选项）', () => {
    assert.deepEqual(extractStartOptions(['logs', '-n', '200', '-f']), []);
    assert.deepEqual(extractStartOptions(['sub', 'remove', 'foo', '-y']), []);
  });

  it('undefined 与空数组返回空', () => {
    assert.deepEqual(extractStartOptions(undefined), []);
    assert.deepEqual(extractStartOptions([]), []);
  });
});

describe('不变量：白名单接受的带值选项形式，下游解析器必可消费', () => {
  // 三套解析（assertKnownFlags 白名单 / parseIntArg 取值 / extractStartOptions 透传）
  // 共用 matchValueFlagToken 判定形式。遍历登记表逐形式锁死「白名单接受 ⟹ 下游可消费」：
  // 任何人改三套解析器之一而破坏一致性，这里当场转红。
  const VALUE = '4321';

  for (const spec of FLAGS) {
    // 本循环锁的是 parseIntArg 消费的必填值选项；可选值选项（--mirror，仅长形式）
    // 的消费契约在 kernel-args.spec 由 parseMirrorArg 锁定
    if (spec.takesValue !== 'required') continue;
    const short = spec.forms.find(f => !f.startsWith('--'));
    const long = spec.forms.find(f => f.startsWith('--'));
    // 登记表调用约定：必填值选项同时具备短/长形式（parseIntArg 的 (short, long) 签名）
    if (!short || !long) {
      it(`${spec.forms.join(' / ')} 缺少短或长形式`, () => {
        assert.fail('带值选项应同时登记短与长形式');
      });
      continue;
    }

    // exact（每个声明形式，值在下一个 token）、attached 短选项、等号长选项
    const cases: [label: string, argv: string[]][] = [
      ...spec.forms.map(f => [f, [f, VALUE]] as [string, string[]]),
      [`${short}${VALUE}`, [`${short}${VALUE}`]],
      [`${long}=${VALUE}`, [`${long}=${VALUE}`]],
    ];

    for (const [label, argv] of cases) {
      it(`${label}：白名单接受且 parseIntArg 解析出 ${VALUE}（不静默回退默认）`, () => {
        assert.doesNotThrow(() => assertKnownFlags(argv, spec.forms, 'invariant'));
        assert.equal(parseIntArg(argv, short, long, 1), 4321);
      });
    }

    if (spec.passthroughToRestart) {
      it(`${short}：三种形式重启透传都不丢，attached 不吞下一个 token`, () => {
        assert.deepEqual(extractStartOptions(['x', short, VALUE]), [short, VALUE]);
        assert.deepEqual(extractStartOptions(['x', `${short}${VALUE}`, 'next']), [`${short}${VALUE}`]);
        assert.deepEqual(extractStartOptions(['x', `${long}=${VALUE}`]), [`${long}=${VALUE}`]);
      });
    }
  }

  // 布尔 start 选项（-s / --no-update）：整 token 精确匹配，透传不丢
  for (const spec of FLAGS) {
    if (spec.takesValue !== false || !spec.passthroughToRestart) continue;
    for (const form of spec.forms) {
      it(`${form}：布尔 start 选项白名单接受且透传不丢`, () => {
        assert.doesNotThrow(() => assertKnownFlags([form], spec.forms, 'invariant'));
        assert.deepEqual(extractStartOptions(['x', form]), [form]);
      });
    }
  }
});
