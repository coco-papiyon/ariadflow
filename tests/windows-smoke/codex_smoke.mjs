// Probe the installed App Server protocol and optionally read the current profile's limits.
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { createInterface } from 'node:readline';
import { parseArgs } from 'node:util';

const { values: options } = parseArgs({
  options: {
    codex: { type: 'string', default: 'codex.exe' },
    live: { type: 'boolean' },
    'mock-failure': { type: 'boolean' },
  },
});

function checkSchemas() {
  const directory = mkdtempSync(join(tmpdir(), 'ariadflow-codex-schema-'));
  try {
    const result = spawnSync(options.codex, ['app-server', 'generate-json-schema', '--out', directory],
      { timeout: 15_000, windowsHide: true });
    assert.equal(result.status, 0, 'generate-json-schema failed');
    const schema = name => JSON.parse(readFileSync(join(directory, 'v2', name + '.json'), 'utf8'));
    const completed = schema('TurnCompletedNotification');
    assert.ok(completed.definitions.TurnStatus.enum.includes('failed'));
    function hasUsageLimit(value) {
      return Array.isArray(value.enum) && value.enum.includes('usageLimitExceeded');
    }
    for (const value of [completed, schema('ErrorNotification')]) {
      const error = value.definitions.CodexErrorInfo;
      assert.ok((error.oneOf ?? error.anyOf).some(hasUsageLimit));
    }
    const rateLimits = schema('GetAccountRateLimitsResponse');
    assert.ok(rateLimits.properties.rateLimitsByLimitId);
    assert.ok(rateLimits.definitions.RateLimitSnapshot.properties.rateLimitReachedType);
    assert.ok(rateLimits.definitions.RateLimitReachedType.enum.includes('rate_limit_reached'));
    console.log('PASS installed schemas: terminal failure, usage-limit error, bucket IDs and limit types');
  } finally {
    assert.equal(dirname(resolve(directory)), resolve(tmpdir()));
    rmSync(directory, { recursive: true });
  }
}

// The terminal turn is authoritative. A profile and an unambiguous resettable bucket are
// additionally required before an actual workflow could report an automatically resumable wait.
function identifyBucket(event, expectedTurn, limits, now) {
  if (event.method !== 'turn/completed') return undefined;
  const { turn } = event.params;
  if (turn.id !== expectedTurn || turn.status !== 'failed'
      || turn.error?.codexErrorInfo !== 'usageLimitExceeded') return undefined;

  const snapshots = limits.rateLimitsByLimitId
    ? Object.entries(limits.rateLimitsByLimitId)
    : [[limits.rateLimits?.limitId, limits.rateLimits]];
  const candidates = snapshots.filter(([id, bucket]) =>
    id && bucket?.limitId === id && bucket.rateLimitReachedType === 'rate_limit_reached'
    && [bucket.primary, bucket.secondary].some(window =>
      window?.usedPercent >= 100 && Number.isFinite(window.resetsAt) && window.resetsAt > now));

  return candidates.length === 1 ? candidates[0][0] : undefined;
}

function checkFixtures() {
  const now = 1800000000;
  const bucket = (limitId, rateLimitReachedType = 'rate_limit_reached') => ({
    limitId, rateLimitReachedType, primary: { usedPercent: 100, resetsAt: now + 300 },
  });
  const failed = codexErrorInfo => ({
    method: 'turn/completed',
    params: { turn: { id: 'expected', status: 'failed', error: { codexErrorInfo } } },
  });
  const usage = failed('usageLimitExceeded');
  const limits = { rateLimitsByLimitId: { codex: bucket('codex') } };
  assert.equal(identifyBucket(usage, 'expected', limits, now), 'codex');
  assert.equal(identifyBucket(usage, 'expected', { rateLimits: bucket('codex') }, now), 'codex');
  assert.equal(identifyBucket({ ...usage, method: 'error' }, 'expected', limits, now), undefined);
  assert.equal(identifyBucket(usage, 'other-turn', limits, now), undefined);
  for (const error of [
    'unauthorized', 'contextWindowExceeded', 'serverOverloaded',
    { httpConnectionFailed: { httpStatusCode: 429 } },
  ]) {
    assert.equal(identifyBucket(failed(error), 'expected', limits, now), undefined);
  }
  for (const type of ['workspace_owner_credits_depleted', 'workspace_member_usage_limit_reached']) {
    assert.equal(identifyBucket(usage, 'expected', { rateLimits: bucket('codex', type) }, now), undefined);
  }
  assert.equal(identifyBucket(usage, 'expected', {}, now), undefined);
  assert.equal(identifyBucket(usage, 'expected', limits, now + 301), undefined);
  assert.equal(identifyBucket(usage, 'expected', {
    rateLimitsByLimitId: { codex: bucket('codex'), other: bucket('other') },
  }, now), undefined);
  console.log('PASS fixtures: terminal error, exact bucket, ambiguous/missing bucket and other errors');
}

async function withAppServer(probe, { args = [], env = process.env, onNotice = () => {} } = {}) {
  const server = spawn(options.codex, [...args, 'app-server', '--listen', 'stdio://'], {
    stdio: ['pipe', 'pipe', 'ignore'], windowsHide: true, env,
  });
  const pending = new Map();
  const lines = createInterface({ input: server.stdout });
  function failPending(error) {
    for (const call of pending.values()) call.reject(error);
    pending.clear();
  }
  server.on('error', () => failPending(new Error('Could not start the installed App Server')));
  server.on('exit', code => failPending(new Error('App Server exited with code ' + code)));
  lines.on('line', line => {
    let reply;
    try {
      reply = JSON.parse(line);
    } catch {
      failPending(new Error('Invalid JSON on App Server stdout'));
      return;
    }
    const call = pending.get(reply.id);
    if (!call) {
      onNotice(reply);
      return;
    }
    pending.delete(reply.id);
    if (reply.error) {
      // Report an allowlisted classification instead of raw account or provider output.
      const status = String(reply.error.message ?? '').match(/\b(401|403|407|429|500|502|503)\b/)?.[1];
      call.reject(new Error(`${call.method} failed (RPC ${reply.error.code}${status ? ', HTTP ' + status : ''})`));
    } else {
      call.resolve(reply.result);
    }
  });
  function send(method, params, id) {
    return new Promise((resolve, reject) => {
      if (id !== undefined) pending.set(id, { resolve, reject, method });
      server.stdin.write(JSON.stringify({ method, params, id }) + '\n', error => {
        if (error) reject(new Error('Could not write to App Server stdin'));
        else if (id === undefined) resolve();
      });
    });
  }
  server.stdin.on('error', () => failPending(new Error('App Server stdin closed')));
  let timer;
  try {
    await Promise.race([
      (async () => {
        await send('initialize', { clientInfo: { name: 'ariadflow-smoke', version: '0.1.0' } }, 1);
        await send('initialized');
        await probe(send);
      })(),
      new Promise((_, reject) => {
        timer = setTimeout(() => reject(new Error('App Server probe deadline exceeded')), 20_000);
      }),
    ]);
  } finally {
    clearTimeout(timer);
    lines.close();
    server.stdin.end();
    server.kill();
  }
}

async function checkLive() {
  await withAppServer(async send => {
    const account = await send('account/read', { refreshToken: false }, 2);
    const type = account.account?.type;
    assert.ok(type === 'chatgpt' || type === 'chatgptAuthTokens',
      'The current local profile did not report a ChatGPT account');
    console.log('PASS App Server initialized with a ChatGPT profile');
    const reply = await send('account/rateLimits/read', undefined, 3);
    const buckets = Object.values(reply.rateLimitsByLimitId ?? { default: reply.rateLimits });
    const readable = buckets.filter(bucket => bucket?.limitId && [bucket.primary, bucket.secondary]
      .some(window => Number.isFinite(window?.usedPercent) && Number.isFinite(window?.windowDurationMins)
        && Number.isFinite(window?.resetsAt)));
    assert.ok(readable.length, 'No bucket had an ID and a complete quota window');
    console.log(`PASS live quota read: ${readable.length} bucket(s) with usage, window and reset fields`);
  });
}

async function checkMockFailure() {
  const testKey = 'ariadflow-dummy-key';
  let requests = 0;
  const service = createServer((request, reply) => {
    request.resume();
    if (request.method !== 'POST' || request.url !== '/v1/responses'
        || request.headers.authorization !== 'Bearer ' + testKey) {
      reply.writeHead(400).end();
      return;
    }
    requests++;
    reply.writeHead(429, { 'Content-Type': 'application/json' }).end(JSON.stringify({
      error: { type: 'usage_limit_reached', message: 'Synthetic usage-limit failure', plan_type: 'pro' },
    }));
  });
  service.listen(0, '127.0.0.1');
  try {
    await once(service, 'listening');
    const baseUrl = `http://127.0.0.1:${service.address().port}/v1`;
    const config = [
      'model="gpt-5.1-codex"',
      'model_provider="ariadflow_smoke"',
      'model_providers.ariadflow_smoke.name="Ariadflow local smoke"',
      `model_providers.ariadflow_smoke.base_url="${baseUrl}"`,
      'model_providers.ariadflow_smoke.env_key="ARIADFLOW_SMOKE_API_KEY"',
      'model_providers.ariadflow_smoke.wire_api="responses"',
      'model_providers.ariadflow_smoke.supports_websockets=false',
    ];
    let completeTurn;
    const terminal = new Promise(resolve => { completeTurn = resolve; });
    await withAppServer(async send => {
      const { thread } = await send('thread/start', {
        cwd: tmpdir(), sandbox: 'read-only', approvalPolicy: 'never', ephemeral: true,
      }, 2);
      const { turn } = await send('turn/start', {
        threadId: thread.id, input: [{ type: 'text', text: 'Ariadflow smoke test' }],
      }, 3);
      const observed = await terminal;
      assert.equal(observed.threadId, thread.id);
      assert.equal(observed.turn.id, turn.id);
      assert.equal(observed.turn.status, 'failed');
      assert.equal(observed.turn.error?.codexErrorInfo, 'usageLimitExceeded');
      assert.equal(requests, 1);
      console.log('PASS installed App Server: local HTTP 429 usage error ended in failed turn');
    }, {
      args: config.flatMap(setting => ['-c', setting]),
      env: { ...process.env, ARIADFLOW_SMOKE_API_KEY: testKey },
      onNotice: event => {
        if (event.method === 'turn/completed') completeTurn(event.params);
      },
    });
  } finally {
    service.close();
  }
}

checkSchemas();
checkFixtures();
if (options.live) await checkLive();
if (options['mock-failure']) await checkMockFailure();
