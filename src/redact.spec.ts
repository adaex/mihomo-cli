import assert from 'node:assert/strict';
import { describe, it } from 'node:test';

import { CliError } from './errors.js';
import { redactConfigSecrets } from './redact.js';

describe('redactConfigSecrets：配置凭据脱敏', () => {
  it('各出站协议的凭据键在任意嵌套层掩码', () => {
    const input = {
      secret: 'controller-secret',
      proxies: [
        { name: 'ss', type: 'ss', password: 'ss-pw' },
        { name: 'vmess', type: 'vmess', uuid: 'uuid-123', cipher: 'auto' },
        { name: 'wg', type: 'wireguard', 'private-key': 'WG-PRIVATE' },
        { name: 'hy2', type: 'hysteria2', 'auth-str': 'hy-pw' },
        { name: 'hy2-obfs', type: 'hysteria2', obfs: 'salamander', 'obfs-password': 'obfs-secret' },
        { name: 'hy1', type: 'hysteria', auth: 'hy1-auth-b64' },
        { name: 'hy2-realm', type: 'hysteria2', 'realm-opts': { enable: true, token: 'realm-token-789' } },
        {
          name: 'nested',
          type: 'whatever',
          'plugin-opts': { password: 'nested-pw', mode: 'tls' },
        },
      ],
    };
    const { config, changed } = redactConfigSecrets(input);
    const c = config as typeof input;
    assert.equal(c.secret, '***');
    assert.equal(c.proxies[0].password, '***');
    assert.equal(c.proxies[1].uuid, '***');
    assert.equal(c.proxies[1].cipher, 'auto', 'cipher 是算法名不是凭据，不能掩码');
    assert.equal(c.proxies[2]['private-key'], '***');
    assert.equal(c.proxies[3]['auth-str'], '***');
    assert.equal(c.proxies[4]['obfs-password'], '***');
    assert.equal(c.proxies[5].auth, '***');
    assert.equal((c.proxies[6]['realm-opts'] as { token: string }).token, '***');
    assert.equal((c.proxies[7]['plugin-opts'] as { password: string }).password, '***');
    assert.equal(changed, true);
    // 输入不被原地修改
    assert.equal(input.proxies[0].password, 'ss-pw');
  });

  it('provider 容器内的订阅/规则集 URL 脱敏 token，容器外的探测 URL 不动', () => {
    const input = {
      'proxy-providers': {
        airport: { type: 'http', url: 'https://sub.example.com/api/v1/client/subscribe?token=abcdef1234567890' },
      },
      'rule-providers': {
        reject: { type: 'http', behavior: 'domain', url: 'https://rules.example.com/rules.txt' },
      },
      'proxy-groups': [{ name: 'auto', type: 'url-test', url: 'https://www.gstatic.com/generate_204' }],
    };
    const { config } = redactConfigSecrets(input);
    const c = config as typeof input;
    assert.match(c['proxy-providers'].airport.url, /\*\*\*/);
    assert.doesNotMatch(c['proxy-providers'].airport.url, /abcdef1234567890/);
    assert.equal(c['rule-providers'].reject.url, 'https://rules.example.com/rules.txt', '无敏感成分的 provider URL 原样返回');
    assert.equal(c['proxy-groups'][0].url, 'https://www.gstatic.com/generate_204', '容器外的 url 不动');
  });

  it('无凭据时 changed 为 false（命令层据此不显示脱敏提示）', () => {
    const input = {
      proxies: [{ name: 'direct-out', type: 'direct' }],
      rules: ['MATCH,DIRECT'],
    };
    const { changed } = redactConfigSecrets(input);
    assert.equal(changed, false);
  });

  it('非对象/数组标量原样返回', () => {
    assert.deepEqual(redactConfigSecrets('str').config, 'str');
    assert.deepEqual(redactConfigSecrets(42).config, 42);
    assert.deepEqual(redactConfigSecrets(null).config, null);
    assert.deepEqual(redactConfigSecrets([{ password: 'x' }, 1]).config, [{ password: '***' }, 1]);
  });

  it('循环引用在递归脱敏前转为可读 CliError', () => {
    const input: Record<string, unknown> = { password: 'x' };
    input.self = input;
    assert.throws(
      () => redactConfigSecrets(input),
      (e: unknown) => e instanceof CliError && /循环引用/.test((e as Error).message),
    );
  });

  it('普通共享子图仍可脱敏展示，输入的共享关系不被改写', () => {
    const shared = { password: 'x', server: '127.0.0.1' };
    const input = { first: shared, second: shared };
    const { config, changed } = redactConfigSecrets(input);
    assert.deepEqual(config, { first: { password: '***', server: '127.0.0.1' }, second: { password: '***', server: '127.0.0.1' } });
    assert.equal(changed, true);
    assert.equal(input.first, input.second, '预检与脱敏都不能修改订阅解析出的图');
    assert.equal(shared.password, 'x');
  });

  it('无循环的超深对象也有深度上界，不依赖调用栈耗尽报错', () => {
    let input: Record<string, unknown> = { value: 'leaf' };
    for (let i = 0; i < 201; i++) input = { child: input };
    assert.throws(
      () => redactConfigSecrets(input),
      (e: unknown) => e instanceof CliError && /嵌套深度/.test((e as Error).message),
    );
  });

  it('共享子图先在浅处缓存、后在深处引用时仍按实际路径拒绝超深配置', () => {
    let shared: Record<string, unknown> = { value: 'leaf' };
    for (let i = 0; i < 150; i++) shared = { child: shared };
    let deep: Record<string, unknown> = shared;
    for (let i = 0; i < 100; i++) deep = { child: deep };

    assert.throws(
      () => redactConfigSecrets({ shallow: shared, deep }),
      (e: unknown) => e instanceof CliError && /嵌套深度/.test((e as Error).message),
    );
  });

  it('own __proto__ 键：统一忽略剥除，原型不被替换且其余键照常脱敏', () => {
    const doc = JSON.parse('{"proxies":[{"name":"a","password":"x"}],"__proto__":{"evil":true}}');
    const { config } = redactConfigSecrets(doc);
    const out = config as Record<string, unknown>;

    assert.equal(Object.hasOwn(out, '__proto__'), false);
    assert.equal(Object.getPrototypeOf(out), Object.prototype);
    assert.equal((out as { evil?: boolean }).evil, undefined);
    assert.equal((out.proxies as [{ password: string }])[0].password, '***');
  });
});
