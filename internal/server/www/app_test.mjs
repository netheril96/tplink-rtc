import test from 'node:test';
import assert from 'node:assert/strict';
import { parseRoute, sanitizeSavedHash, createAppController } from './app.js';
import { mountLiveView } from './live_view.js';

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flushMicrotasks(turns = 8) {
  for (let i = 0; i < turns; i++) {
    await Promise.resolve();
  }
}

function makeMemoryStorage(initial = {}) {
  const map = new Map(Object.entries(initial));
  return {
    getItem(k) {
      return map.has(k) ? map.get(k) : null;
    },
    setItem(k, v) {
      map.set(k, String(v));
    },
    removeItem(k) {
      map.delete(k);
    },
    snapshot() {
      return Object.fromEntries(map.entries());
    },
  };
}

function makeThrowingStorage() {
  return {
    getItem() {
      throw new Error('QuotaExceededError');
    },
    setItem() {
      throw new Error('QuotaExceededError');
    },
    removeItem() {
      throw new Error('QuotaExceededError');
    },
  };
}

function makeHarness(overrides = {}) {
  const listeners = new Map();
  const loc = { hash: overrides.initialHash ?? '', href: 'https://cam.example/' };
  const historyCalls = [];
  const hist = {
    pushState(_state, _title, url) {
      historyCalls.push({ op: 'push', url });
      loc.hash = url;
    },
    replaceState(_state, _title, url) {
      historyCalls.push({ op: 'replace', url });
      loc.hash = url;
    },
  };
  let scrollCalls = 0;
  const win = {
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, new Set());
      listeners.get(type).add(fn);
    },
    removeEventListener(type, fn) {
      if (listeners.has(type)) listeners.get(type).delete(fn);
    },
    dispatch(type) {
      for (const fn of listeners.get(type) || []) fn();
    },
    scrollTo() {
      scrollCalls += 1;
    },
  };
  const doc = { title: '', body: { dataset: {} } };
  const storage = 'storage' in overrides ? overrides.storage : makeMemoryStorage();

  const homeRenders = [];
  const errorRenders = [];
  const defaultStreams = overrides.streamsData ?? {
    auth_enabled: true,
    username: 'admin',
    permissions: { live: true, talk: true, ptz: true, playback: true },
    cameras: {
      cam1: { talk: true, ptz: true, playback: true },
      cam2: { talk: false, ptz: false, playback: true },
    },
  };

  let fetchStreamsCalls = 0;
  const fetchStreams =
    overrides.fetchStreams ||
    (async () => {
      fetchStreamsCalls += 1;
      return { status: 200, ok: true, data: structuredClone(defaultStreams) };
    });

  let fetchIceCalls = 0;
  const fetchIce =
    overrides.fetchIce ||
    (async () => {
      fetchIceCalls += 1;
      return { status: 200, ok: true, data: [{ urls: ['stun:stun.example:3478'] }] };
    });

  let importLiveCalls = 0;
  let importPlaybackCalls = 0;
  const liveMounts = [];
  const playbackMounts = [];

  const importLive =
    overrides.importLive ||
    (async () => {
      importLiveCalls += 1;
      return {
        mountLiveView(_rootEl, params, appCtx) {
          let unmountCount = 0;
          const rec = { params, appCtx, get unmountCount() { return unmountCount; } };
          liveMounts.push(rec);
          return {
            unmount() {
              unmountCount += 1;
            },
          };
        },
      };
    });

  const importPlayback =
    overrides.importPlayback ||
    (async () => {
      importPlaybackCalls += 1;
      return {
        mountPlaybackView(_rootEl, params, appCtx) {
          let unmountCount = 0;
          const rec = { params, appCtx, get unmountCount() { return unmountCount; } };
          playbackMounts.push(rec);
          return {
            unmount() {
              unmountCount += 1;
            },
          };
        },
      };
    });

  let rootClearCount = 0;
  const rootEl = {
    replaceChildren() {
      rootClearCount += 1;
    },
  };

  const controller = createAppController({
    rootEl,
    fetchStreams,
    fetchIce,
    importLive,
    importPlayback,
    renderHome(_rootEl, state, appCtx, handlers) {
      homeRenders.push({ state, appCtx, handlers });
    },
    renderError(_rootEl, opts, appCtx) {
      errorRenders.push({ opts, appCtx });
    },
    storage,
    location: loc,
    history: hist,
    window: win,
    document: doc,
  });

  return {
    controller,
    loc,
    hist,
    historyCalls,
    win,
    doc,
    storage,
    homeRenders,
    errorRenders,
    liveMounts,
    playbackMounts,
    get fetchStreamsCalls() { return fetchStreamsCalls; },
    get fetchIceCalls() { return fetchIceCalls; },
    get importLiveCalls() { return importLiveCalls; },
    get importPlaybackCalls() { return importPlaybackCalls; },
    get scrollCalls() { return scrollCalls; },
    get rootClearCount() { return rootClearCount; },
  };
}

// --- 1. parseRoute ---

test('parseRoute handles home, live, playback, unicode/spaces, missing src, and adversarial hashes', () => {
  assert.deepEqual(parseRoute(''), { kind: 'home', canonicalHash: '#/' });
  assert.deepEqual(parseRoute('#'), { kind: 'home', canonicalHash: '#/' });
  assert.deepEqual(parseRoute('#/'), { kind: 'home', canonicalHash: '#/' });
  assert.deepEqual(parseRoute(null), { kind: 'home', canonicalHash: '#/' });
  assert.deepEqual(parseRoute(undefined), { kind: 'home', canonicalHash: '#/' });

  assert.deepEqual(parseRoute('#/live?src=cam1'), {
    kind: 'live',
    src: 'cam1',
    microphone: false,
    canonicalHash: '#/live?src=cam1',
  });

  assert.deepEqual(parseRoute('#/live?src=cam1&microphone=true'), {
    kind: 'live',
    src: 'cam1',
    microphone: true,
    canonicalHash: '#/live?src=cam1&microphone=true',
  });

  assert.deepEqual(parseRoute('#/live?src=cam1&microphone=false&extra=1'), {
    kind: 'live',
    src: 'cam1',
    microphone: false,
    canonicalHash: '#/live?src=cam1',
  });

  assert.deepEqual(parseRoute('#/live?src=%E5%AE%A2%E5%8E%85%201&microphone=true'), {
    kind: 'live',
    src: '客厅 1',
    microphone: true,
    canonicalHash: '#/live?src=%E5%AE%A2%E5%8E%85%201&microphone=true',
  });

  assert.deepEqual(parseRoute('#/playback?src=front%20door'), {
    kind: 'playback',
    src: 'front door',
    canonicalHash: '#/playback?src=front%20door',
  });

  // Missing / empty src still parses as live/playback with src === '' so UI shows 缺少摄像头参数
  assert.deepEqual(parseRoute('#/live'), {
    kind: 'live',
    src: '',
    microphone: false,
    canonicalHash: '#/live',
  });
  assert.deepEqual(parseRoute('#/live?src='), {
    kind: 'live',
    src: '',
    microphone: false,
    canonicalHash: '#/live',
  });
  assert.deepEqual(parseRoute('#/playback'), {
    kind: 'playback',
    src: '',
    canonicalHash: '#/playback',
  });

  // Unknown, extra '#', and control characters must fail as not_found
  for (const bad of [
    '#/bogus',
    '#/live/extra?src=cam1',
    '#/?foo=bar',
    'live?src=cam1',
    '#/live?src=cam1#extra',
    '#/playback?src=cam1#extra',
    '#/live?src=cam1\r\n',
    '#/live?src=cam1\x00',
    '#/live?src=cam%0a1',
    '#/playback?src=cam%7f1',
  ]) {
    const parsed = parseRoute(bad);
    assert.equal(parsed.kind, 'not_found', `expected not_found for ${JSON.stringify(bad)}`);
  }
});

// --- 2. sanitizeSavedHash ---

test('sanitizeSavedHash validates and reconstructs canonical hashes while rejecting invalid inputs', () => {
  assert.equal(sanitizeSavedHash('#/live?src=cam1&foo=bar'), '#/live?src=cam1');
  assert.equal(sanitizeSavedHash('#/live?src=cam1&microphone=true&foo=bar'), '#/live?src=cam1&microphone=true');
  assert.equal(sanitizeSavedHash('#/playback?src=%E5%AE%A2%E5%8E%85%201'), '#/playback?src=%E5%AE%A2%E5%8E%85%201');

  for (const bad of [
    '',
    null,
    undefined,
    '#',
    '#/',
    '#/live',
    '#/live?src=',
    '#/playback',
    '#/playback?src=',
    '#/bogus',
    'javascript:alert(1)',
    '//evil.example/foo',
    '#/live?src=cam1#extra',
    '#/live?src=cam1\n',
    '#/live?src=cam%001',
  ]) {
    assert.equal(sanitizeSavedHash(bad), null, `expected null for ${JSON.stringify(bad)}`);
  }
});

// --- 3. Rapid A -> B navSeq race & single-unmount guarantee ---

test('rapid A -> B navigation cancels stale async mount and unmounts active view at most once', async () => {
  const modA = deferred();
  const pbDeferred = deferred();
  let mountACount = 0;
  let mountedPB = 0;
  let unmountPB = 0;

  const h = makeHarness({
    importLive() {
      return modA.promise;
    },
    importPlayback() {
      return pbDeferred.promise;
    },
  });
  h.controller.start();
  await flushMicrotasks();

  // Navigate to Live cam1 (awaits modA)
  h.controller.navigate('#/live?src=cam1');
  // Rapidly navigate to Playback cam2 (awaits pbDeferred)
  h.controller.navigate('#/playback?src=cam2');

  // Resolve Playback first
  pbDeferred.resolve({
    mountPlaybackView() {
      mountedPB += 1;
      return {
        unmount() {
          unmountPB += 1;
          throw new Error('unmount boom'); // verify errors are swallowed and unmount still runs once
        },
      };
    },
  });
  await flushMicrotasks();
  assert.equal(mountedPB, 1);

  // Now resolve stale Live modA — must NOT mount!
  modA.resolve({
    mountLiveView() {
      mountACount += 1;
      return { unmount() {} };
    },
  });
  await flushMicrotasks();
  assert.equal(mountACount, 0, 'stale A mount must be cancelled by navSeq');

  // Navigate away to Home — Playback unmount runs once (even if destroy() is called again)
  h.controller.navigate('#/');
  h.controller.destroy();
  assert.equal(unmountPB, 1, 'unmount must run at most once');
});

// --- 4. Synchronous mount when live_view.js is preloaded ---

test('mountLiveView executes synchronously inside navigate() when live_view.js is preloaded', async () => {
  let syncMounted = false;
  let mountedParams = null;

  const h = makeHarness({
    importLive: async () => ({
      mountLiveView(_rootEl, params) {
        syncMounted = true;
        mountedParams = params;
        return { unmount() {} };
      },
    }),
  });

  h.controller.start();
  await flushMicrotasks();
  assert.equal(h.controller.getState().livePreloaded, true);

  // Navigate WITHOUT awaiting — must mount synchronously in this stack frame!
  h.controller.navigate('#/live?src=cam1&microphone=true');
  assert.equal(syncMounted, true, 'expected synchronous mountLiveView on preloaded module');
  assert.equal(mountedParams.src, 'cam1');
  assert.equal(mountedParams.microphone, true);
  assert.equal(h.doc.body.dataset.view, 'live');
  h.controller.destroy();
});

// --- 5. Preload failure clears cache without redirecting and succeeds on retry ---

test('preload failure silently clears cache and later click retries importLive cleanly', async () => {
  let attempts = 0;
  let mounted = 0;
  const h = makeHarness({
    importLive: async () => {
      attempts += 1;
      if (attempts === 1) {
        throw new Error('network hiccup during preload');
      }
      return {
        mountLiveView() {
          mounted += 1;
          return { unmount() {} };
        },
      };
    },
  });

  h.controller.start();
  await flushMicrotasks();

  assert.equal(attempts, 1);
  assert.equal(h.loc.href, 'https://cam.example/', 'preload failure must not redirect');
  assert.equal(h.errorRenders.length, 0, 'preload failure must not show error page');
  assert.equal(h.controller.getState().livePreloaded, false);

  h.controller.navigate('#/live?src=cam1');
  await flushMicrotasks();

  assert.equal(attempts, 2);
  assert.equal(mounted, 1);
  assert.equal(h.controller.getState().livePreloaded, true);
  h.controller.destroy();
});

// --- 6. Opaque import() error probes api/streams (401 / 403 / revoked / offline) ---

test('active import() failure probes api/streams for 401, 403, revoked perm, and network error', async () => {
  // Case A: 401 -> redirects to login & saves canonical hash
  {
    let streamsCall = 0;
    const h = makeHarness({
      importLive: async () => {
        throw new Error('Failed to fetch dynamically imported module');
      },
      fetchStreams: async () => {
        streamsCall += 1;
        if (streamsCall === 1) {
          return {
            status: 200,
            ok: true,
            data: {
              auth_enabled: true,
              username: 'u',
              permissions: { live: true, talk: false, ptz: false, playback: false },
              cameras: { cam1: { talk: false, ptz: false, playback: false } },
            },
          };
        }
        return { status: 401, ok: false, data: null };
      },
    });
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/live?src=cam1');
    await flushMicrotasks();
    assert.equal(h.loc.href, 'login');
    assert.equal(h.storage.getItem('tplink_rtc_next_hash'), '#/live?src=cam1');
    h.controller.destroy();
  }

  // Case B: 403 -> markForbidden & clears caches
  {
    let streamsCall = 0;
    const h = makeHarness({
      importLive: async () => {
        throw new Error('module 403');
      },
      fetchStreams: async () => {
        streamsCall += 1;
        if (streamsCall === 1) {
          return {
            status: 200,
            ok: true,
            data: {
              auth_enabled: true,
              username: 'u',
              permissions: { live: true, talk: false, ptz: false, playback: false },
              cameras: { cam1: { talk: false, ptz: false, playback: false } },
            },
          };
        }
        return { status: 403, ok: false, data: null };
      },
    });
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/live?src=cam1');
    await flushMicrotasks();
    assert.equal(h.errorRenders.at(-1).opts.title, '无权限访问');
    assert.equal(h.controller.getState().streamsData, null);
    h.controller.destroy();
  }

  // Case C: 200 with revoked permissions.live === false -> markForbidden
  {
    let streamsCall = 0;
    const h = makeHarness({
      importLive: async () => {
        throw new Error('module 403');
      },
      fetchStreams: async () => {
        streamsCall += 1;
        return {
          status: 200,
          ok: true,
          data: {
            auth_enabled: true,
            username: 'u',
            permissions: { live: streamsCall === 1, talk: false, ptz: false, playback: true },
            cameras: { cam1: { talk: false, ptz: false, playback: true } },
          },
        };
      },
    });
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/live?src=cam1');
    await flushMicrotasks();
    assert.equal(h.errorRenders.at(-1).opts.title, '无权限访问');
    h.controller.destroy();
  }

  // Case D: Offline / transient error -> recoverable 加载界面失败 with Retry button that succeeds
  {
    let streamsCall = 0;
    let importAttempts = 0;
    let mounted = 0;
    const h = makeHarness({
      importLive: async () => {
        importAttempts += 1;
        if (importAttempts <= 2) {
          throw new Error('offline');
        }
        return {
          mountLiveView() {
            mounted += 1;
            return { unmount() {} };
          },
        };
      },
      fetchStreams: async () => {
        streamsCall += 1;
        if (streamsCall === 1) {
          return {
            status: 200,
            ok: true,
            data: {
              auth_enabled: true,
              username: 'u',
              permissions: { live: true, talk: false, ptz: false, playback: false },
              cameras: { cam1: { talk: false, ptz: false, playback: false } },
            },
          };
        }
        throw new Error('network down');
      },
    });
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/live?src=cam1');
    await flushMicrotasks();

    const lastErr = h.errorRenders.at(-1);
    assert.equal(lastErr.opts.title, '加载界面失败');
    assert.equal(lastErr.opts.showRetry, true);

    lastErr.opts.onRetry();
    await flushMicrotasks();
    assert.equal(mounted, 1);
    h.controller.destroy();
  }
});

// --- 7. Zero import() when permission missing & Object.hasOwn prototype-key rejection ---

test('unauthorized routes never call import() and prototype-polluting camera names are rejected via Object.hasOwn', async () => {
  // playback_only user visiting #/live?src=cam1 -> zero importLive calls
  {
    let importLiveCalled = 0;
    const h = makeHarness({
      streamsData: {
        auth_enabled: true,
        username: 'pb',
        permissions: { live: false, talk: false, ptz: false, playback: true },
        cameras: { cam1: { talk: false, ptz: false, playback: true } },
      },
      importLive: async () => {
        importLiveCalled += 1;
        return { mountLiveView() { return { unmount() {} }; } };
      },
    });
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/live?src=cam1');
    await flushMicrotasks();

    assert.equal(importLiveCalled, 0, 'importLive must not be called without permissions.live');
    assert.equal(h.errorRenders.at(-1).opts.title, '无权限访问');
    h.controller.destroy();
  }

  // live_only user visiting #/playback?src=cam1 -> zero importPlayback calls
  {
    let importPlaybackCalled = 0;
    const h = makeHarness({
      streamsData: {
        auth_enabled: true,
        username: 'lv',
        permissions: { live: true, talk: false, ptz: false, playback: false },
        cameras: { cam1: { talk: false, ptz: false, playback: false } },
      },
      importPlayback: async () => {
        importPlaybackCalled += 1;
        return { mountPlaybackView() { return { unmount() {} }; } };
      },
    });
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/playback?src=cam1');
    await flushMicrotasks();

    assert.equal(importPlaybackCalled, 0, 'importPlayback must not be called without permissions.playback');
    assert.equal(h.errorRenders.at(-1).opts.title, '无权限访问');
    h.controller.destroy();
  }

  // Object.prototype keys must be rejected without calling importPlayback
  {
    let importPlaybackCalled = 0;
    const h = makeHarness({
      importPlayback: async () => {
        importPlaybackCalled += 1;
        return { mountPlaybackView() { return { unmount() {} }; } };
      },
    });
    h.controller.start();
    await flushMicrotasks();

    for (const protoKey of ['__proto__', 'constructor', 'toString', 'hasOwnProperty']) {
      h.controller.navigate('#/playback?src=' + encodeURIComponent(protoKey));
      await flushMicrotasks();
      assert.equal(h.errorRenders.at(-1).opts.title, '未找到该摄像头', `expected not found for ${protoKey}`);
      assert.equal(h.errorRenders.at(-1).appCtx.getCameraInfo(protoKey), null);
    }
    assert.equal(importPlaybackCalled, 0);

    // Unknown route and missing src
    h.controller.navigate('#/bogus');
    assert.equal(h.errorRenders.at(-1).opts.title, '页面不存在');

    h.controller.navigate('#/live');
    assert.equal(h.errorRenders.at(-1).opts.title, '缺少摄像头参数');
    h.controller.destroy();
  }
});

// --- 8. Stale appCtx callbacks are strict no-ops ---

test('stale appCtx callbacks (markForbidden, redirectToLogin, navigate, goHome) are no-ops after navigating away', async () => {
  const h = makeHarness();
  h.controller.start();
  await flushMicrotasks();

  h.controller.navigate('#/live?src=cam1');
  await flushMicrotasks();
  assert.equal(h.liveMounts.length, 1);
  const staleCtx = h.liveMounts[0].appCtx;
  assert.equal(staleCtx.isStale(), false);

  // Navigate to cam2
  h.controller.navigate('#/live?src=cam2');
  await flushMicrotasks();
  assert.equal(staleCtx.isStale(), true);
  assert.equal(h.liveMounts[0].unmountCount, 1);
  assert.equal(h.liveMounts.length, 2);

  const errBefore = h.errorRenders.length;
  staleCtx.markForbidden('stale forbidden');
  staleCtx.redirectToLogin();
  staleCtx.navigate('#/playback?src=cam1');
  staleCtx.goHome();

  assert.equal(h.errorRenders.length, errBefore, 'stale markForbidden must be ignored');
  assert.equal(h.loc.href, 'https://cam.example/', 'stale redirectToLogin must be ignored');
  assert.equal(h.loc.hash, '#/live?src=cam2', 'stale navigate/goHome must be ignored');
  assert.equal(h.liveMounts[1].unmountCount, 0, 'active cam2 must stay mounted');
  h.controller.destroy();
});

// --- 9. sessionStorage save / restore / logout-clear / throwing storage ---

test('sessionStorage saves on 401, restores once via replaceState on Home boot, clears on Home 401 & logout, and tolerates throwing storage', async () => {
  // Restore valid saved hash on Home boot & immediately delete key
  {
    const storage = makeMemoryStorage({
      tplink_rtc_next_hash: '#/live?src=cam1&microphone=true&extra=drop',
    });
    const h = makeHarness({ initialHash: '#/', storage });
    h.controller.start();
    await flushMicrotasks();

    assert.equal(storage.getItem('tplink_rtc_next_hash'), null, 'saved hash must be deleted immediately on read');
    assert.equal(h.loc.hash, '#/live?src=cam1&microphone=true');
    assert.equal(h.historyCalls[0].op, 'replace');
    assert.equal(h.liveMounts.length, 1);
    assert.equal(h.liveMounts[0].params.microphone, true);
    h.controller.destroy();
  }

  // Invalid saved hash is discarded and stays on Home
  {
    const storage = makeMemoryStorage({ tplink_rtc_next_hash: 'javascript:alert(1)' });
    const h = makeHarness({ initialHash: '', storage });
    h.controller.start();
    await flushMicrotasks();

    assert.equal(storage.getItem('tplink_rtc_next_hash'), null);
    assert.equal(h.loc.hash, '');
    assert.equal(h.homeRenders.length > 0, true);
    h.controller.destroy();
  }

  // 401 while on Home clears any pre-existing saved hash; logout submit also clears it
  {
    const storage = makeMemoryStorage({ tplink_rtc_next_hash: '#/live?src=old' });
    const h = makeHarness({ initialHash: '#/', storage });
    h.controller.start();
    await flushMicrotasks();
    // Re-seed storage to test logout submit clearing
    storage.setItem('tplink_rtc_next_hash', '#/playback?src=cam1');
    h.controller.navigate('#/');
    await flushMicrotasks();
    h.homeRenders.at(-1).handlers.onLogoutSubmit();
    assert.equal(storage.getItem('tplink_rtc_next_hash'), null);

    // Re-seed storage and trigger redirectToLogin on Home
    storage.setItem('tplink_rtc_next_hash', '#/playback?src=cam1');
    h.homeRenders.at(-1).appCtx.redirectToLogin();
    assert.equal(h.loc.href, 'login');
    assert.equal(storage.getItem('tplink_rtc_next_hash'), null, 'Home redirectToLogin must clear saved hash');
    h.controller.destroy();
  }

  // Throwing storage (Safari private/restricted mode) must never throw
  {
    const h = makeHarness({
      initialHash: '#/live?src=cam1',
      storage: makeThrowingStorage(),
      fetchStreams: async () => ({ status: 401, ok: false, data: null }),
    });
    assert.doesNotThrow(() => h.controller.start());
    await flushMicrotasks();
    assert.equal(h.loc.href, 'login');
    h.controller.destroy();
  }
});

// --- 10. bindSpaLink modifier filtering & popstate/hashchange deduplication ---

test('bindSpaLink intercepts only unmodified primary clicks and popstate/hashchange deduplicates identical hashes', async () => {
  const h = makeHarness();
  h.controller.start();
  await flushMicrotasks();

  const homeCtx = h.homeRenders.at(-1).appCtx;
  let clickListener = null;
  const fakeAnchor = {
    attrs: {},
    setAttribute(k, v) { this.attrs[k] = v; },
    addEventListener(type, fn) { if (type === 'click') clickListener = fn; },
  };
  homeCtx.bindSpaLink(fakeAnchor, '#/live?src=cam1');
  assert.equal(fakeAnchor.attrs.href, '#/live?src=cam1');

  // Ctrl+click, Meta+click, middle-click, and defaultPrevented must NOT be intercepted
  for (const modEv of [
    { button: 0, ctrlKey: true },
    { button: 0, metaKey: true },
    { button: 0, shiftKey: true },
    { button: 0, altKey: true },
    { button: 1 },
    { button: 0, defaultPrevented: true },
  ]) {
    let prevented = false;
    clickListener({
      defaultPrevented: false,
      button: 0,
      metaKey: false,
      ctrlKey: false,
      shiftKey: false,
      altKey: false,
      ...modEv,
      preventDefault() { prevented = true; },
    });
    assert.equal(prevented, false);
  }
  assert.equal(h.liveMounts.length, 0);

  // Unmodified primary click IS intercepted and mounts synchronously
  let prevented = false;
  clickListener({
    defaultPrevented: false,
    button: 0,
    metaKey: false,
    ctrlKey: false,
    shiftKey: false,
    altKey: false,
    preventDefault() { prevented = true; },
  });
  assert.equal(prevented, true);
  assert.equal(h.liveMounts.length, 1);

  // Redundant popstate + hashchange for the same hash does NOT re-mount
  const seqBefore = h.controller.getState().navSeq;
  h.win.dispatch('popstate');
  h.win.dispatch('hashchange');
  assert.equal(h.controller.getState().navSeq, seqBefore);
  assert.equal(h.liveMounts.length, 1);
  h.controller.destroy();
});

// --- 11. Returning to Home renders cached data immediately & revalidates quietly ---

test('returning to Home renders cached streams immediately and updates only when background revalidation changes', async () => {
  let version = 1;
  const h = makeHarness({
    fetchStreams: async () => ({
      status: 200,
      ok: true,
      data: {
        auth_enabled: true,
        username: version === 1 ? 'alice' : 'alice_updated',
        permissions: { live: true, talk: true, ptz: true, playback: true },
        cameras: { cam1: { talk: true, ptz: true, playback: true } },
      },
    }),
  });

  h.controller.start();
  await flushMicrotasks();

  h.controller.navigate('#/live?src=cam1');
  await flushMicrotasks();

  const rendersBeforeReturn = h.homeRenders.length;
  // Navigate back to Home — immediate cached render happens synchronously
  h.controller.navigate('#/');
  assert.equal(h.homeRenders.length, rendersBeforeReturn + 1);
  assert.equal(h.homeRenders.at(-1).state.data.username, 'alice');

  // Unchanged background response does NOT trigger redundant Home re-render
  await flushMicrotasks();
  assert.equal(h.homeRenders.length, rendersBeforeReturn + 1);

  // Navigate to Live and back again with updated server data -> triggers re-render
  version = 2;
  h.controller.navigate('#/live?src=cam1');
  h.controller.navigate('#/');
  assert.equal(h.homeRenders.at(-1).state.data.username, 'alice');
  await flushMicrotasks();
  assert.equal(h.homeRenders.at(-1).state.data.username, 'alice_updated');
  h.controller.destroy();
});

// --- 12. rootEl is cleared synchronously before async import() resolves ---

test('route transition clears rootEl immediately before async import() resolves', async () => {
  const pbDeferred = deferred();
  const h = makeHarness({
    importPlayback() {
      return pbDeferred.promise;
    },
  });

  h.controller.start();
  await flushMicrotasks();

  const clearsBefore = h.rootClearCount;
  // Navigate to Playback while importPlayback() is still pending
  h.controller.navigate('#/playback?src=cam1');
  assert.equal(h.rootClearCount, clearsBefore + 1, 'rootEl.replaceChildren() must run synchronously before import() resolves');
  assert.equal(h.playbackMounts.length, 0);

  pbDeferred.resolve({
    mountPlaybackView() {
      return { unmount() {} };
    },
  });
  await flushMicrotasks();
  h.controller.destroy();
});

// --- 13. Active-view markForbidden & redirectToLogin teardown + cache clearing ---

test('active view markForbidden and redirectToLogin unmount active view once and clear caches', async () => {
  // Case A: active markForbidden unmounts once and clears streamsData, iceServers, and module caches
  {
    const h = makeHarness();
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/playback?src=cam1');
    await flushMicrotasks();
    assert.equal(h.playbackMounts.length, 1);

    const stateBefore = h.controller.getState();
    assert.ok(stateBefore.streamsData !== null);
    assert.ok(stateBefore.iceServers !== null);
    assert.equal(stateBefore.livePreloaded, true);
    assert.equal(stateBefore.playbackPreloaded, true);

    const activeCtx = h.playbackMounts[0].appCtx;
    activeCtx.markForbidden('无权限访问');

    assert.equal(h.playbackMounts[0].unmountCount, 1, 'markForbidden must unmount active view');
    assert.equal(activeCtx.isStale(), true, 'activeCtx must become stale after markForbidden');
    assert.equal(h.errorRenders.at(-1).opts.title, '无权限访问');

    const stateAfter = h.controller.getState();
    assert.equal(stateAfter.streamsData, null);
    assert.equal(stateAfter.iceServers, null);
    assert.equal(stateAfter.livePreloaded, false);
    assert.equal(stateAfter.playbackPreloaded, false);

    // Calling markForbidden again or destroy() must not re-invoke unmount()
    activeCtx.markForbidden('duplicate');
    h.controller.destroy();
    assert.equal(h.playbackMounts[0].unmountCount, 1);
  }

  // Case B: active redirectToLogin unmounts active view once and saves canonical hash
  {
    const h = makeHarness();
    h.controller.start();
    await flushMicrotasks();

    h.controller.navigate('#/live?src=cam1&microphone=true');
    await flushMicrotasks();
    assert.equal(h.liveMounts.length, 1);

    const activeCtx = h.liveMounts[0].appCtx;
    activeCtx.redirectToLogin();

    assert.equal(h.liveMounts[0].unmountCount, 1, 'redirectToLogin must unmount active view');
    assert.equal(activeCtx.isStale(), true, 'activeCtx must become stale after redirectToLogin');
    assert.equal(h.loc.href, 'login');
    assert.equal(h.storage.getItem('tplink_rtc_next_hash'), '#/live?src=cam1&microphone=true');

    // Calling destroy() after redirectToLogin must not re-invoke unmount()
    h.controller.destroy();
    assert.equal(h.liveMounts[0].unmountCount, 1);
  }
});

// --- 14. Live View Runtime DOM Harness & PTZ Zoom / Talk-Hint Tests ---

function dataAttrToKey(attrName) {
  return attrName
    .slice(5)
    .replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
}

function matchesSimpleSelector(el, selector) {
  let rest = selector.trim();
  if (!rest) return false;

  const tagMatch = /^[a-zA-Z][a-zA-Z0-9_-]*/.exec(rest);
  if (tagMatch) {
    if (el.tagName !== tagMatch[0].toUpperCase()) return false;
    rest = rest.slice(tagMatch[0].length);
  }

  while (rest.length > 0) {
    if (rest[0] === '.') {
      const clsMatch = /^\.([a-zA-Z0-9_-]+)/.exec(rest);
      if (!clsMatch) return false;
      const classes = String(el.className || '').split(/\s+/).filter(Boolean);
      if (!classes.includes(clsMatch[1])) return false;
      rest = rest.slice(clsMatch[0].length);
    } else if (rest[0] === '[') {
      const attrMatch = /^\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]/.exec(rest);
      if (!attrMatch) return false;
      const [, attrName, attrVal] = attrMatch;
      const actual = el.getAttribute(attrName);
      if (actual === null) return false;
      if (attrVal !== undefined && actual !== attrVal) return false;
      rest = rest.slice(attrMatch[0].length);
    } else {
      return false;
    }
  }
  return true;
}

class FakeElement {
  constructor(tag) {
    this.tagName = String(tag).toUpperCase();
    this.className = '';
    this.hidden = false;
    this.disabled = false;
    this.textContent = '';
    this.type = '';
    this.title = '';
    this.style = {};
    this.dataset = {};
    this.parentElement = null;
    this.children = [];
    this.attrs = new Map();
    this.listeners = new Map();

    if (this.tagName === 'VIDEO') {
      this.muted = false;
      this.autoplay = false;
      this.playsInline = false;
      this.srcObject = null;
      this.play = () => Promise.resolve();
      this.pause = () => {};
    }
  }

  setAttribute(name, value) {
    const str = String(value);
    if (name === 'class') {
      this.className = str;
    }
    this.attrs.set(name, str);
  }

  getAttribute(name) {
    if (name === 'class') {
      return this.className || null;
    }
    if (this.attrs.has(name)) {
      return this.attrs.get(name);
    }
    if (name.startsWith('data-')) {
      const key = dataAttrToKey(name);
      if (Object.hasOwn(this.dataset, key)) {
        return String(this.dataset[key]);
      }
    }
    return null;
  }

  hasAttribute(name) {
    return this.getAttribute(name) !== null;
  }

  appendChild(child) {
    child.parentElement = this;
    this.children.push(child);
    return child;
  }

  replaceChildren(...nodes) {
    for (const child of this.children) {
      child.parentElement = null;
    }
    this.children = [];
    for (const node of nodes) {
      this.appendChild(node);
    }
  }

  addEventListener(type, fn, opts) {
    if (opts && opts.signal && opts.signal.aborted) return;
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(fn);
    if (opts && opts.signal) {
      opts.signal.addEventListener('abort', () => {
        this.removeEventListener(type, fn);
      });
    }
  }

  removeEventListener(type, fn) {
    if (this.listeners.has(type)) {
      this.listeners.get(type).delete(fn);
    }
  }

  dispatchEvent(ev) {
    let stopped = false;
    const eventObj = {
      ...ev,
      target: ev.target || this,
      stopPropagation() {
        stopped = true;
      },
      preventDefault() {
        eventObj.defaultPrevented = true;
      },
    };
    let cur = this;
    while (cur && !stopped) {
      eventObj.currentTarget = cur;
      const set = cur.listeners.get(eventObj.type);
      if (set) {
        for (const fn of [...set]) {
          fn(eventObj);
        }
      }
      cur = cur.parentElement;
    }
  }

  click() {
    if (this.disabled) return;
    this.dispatchEvent({ type: 'click', target: this });
  }

  matches(selector) {
    return matchesSimpleSelector(this, selector);
  }

  closest(selector) {
    let cur = this;
    while (cur) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentElement;
    }
    return null;
  }

  querySelectorAll(selector) {
    const out = [];
    const visit = node => {
      for (const child of node.children) {
        if (child.matches(selector)) out.push(child);
        visit(child);
      }
    };
    visit(this);
    return out;
  }

  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }
}

function installScopedBrowserEnv(t, opts = {}) {
  const fetchCalls = [];
  const wsInstances = [];
  const pcInstances = [];
  const windowListeners = new Map();

  const fakeDoc = {
    title: '',
    createElement(tag) {
      return new FakeElement(tag);
    },
    createElementNS(_ns, tag) {
      return new FakeElement(tag);
    },
  };

  const fakeWin = {
    addEventListener(type, fn, listenerOpts) {
      if (listenerOpts && listenerOpts.signal && listenerOpts.signal.aborted) return;
      if (!windowListeners.has(type)) windowListeners.set(type, new Set());
      windowListeners.get(type).add(fn);
      if (listenerOpts && listenerOpts.signal) {
        listenerOpts.signal.addEventListener('abort', () => {
          windowListeners.get(type)?.delete(fn);
        });
      }
    },
    removeEventListener(type, fn) {
      windowListeners.get(type)?.delete(fn);
    },
    dispatch(type, ev = {}) {
      for (const fn of [...(windowListeners.get(type) || [])]) {
        fn(ev);
      }
    },
  };

  class FakeMediaStream {
    constructor(tracks = []) {
      this._tracks = [...tracks];
    }
    getTracks() {
      return [...this._tracks];
    }
    getAudioTracks() {
      return this._tracks.filter(tr => tr.kind === 'audio');
    }
    addTrack(track) {
      this._tracks.push(track);
    }
  }

  class FakeWebSocket {
    static CONNECTING = 0;
    static OPEN = 1;
    static CLOSED = 3;

    constructor(url) {
      this.url = url;
      this.readyState = FakeWebSocket.CONNECTING;
      this.sent = [];
      this.listeners = new Map();
      wsInstances.push(this);
    }

    addEventListener(type, fn) {
      if (!this.listeners.has(type)) this.listeners.set(type, new Set());
      this.listeners.get(type).add(fn);
    }

    send(data) {
      this.sent.push(data);
    }

    close() {
      this.readyState = FakeWebSocket.CLOSED;
    }

    emit(type, ev = {}) {
      for (const fn of [...(this.listeners.get(type) || [])]) {
        fn(ev);
      }
    }
  }

  class FakeRTCPeerConnection {
    constructor(config) {
      this.config = config;
      this.signalingState = 'stable';
      this.connectionState = 'new';
      this.localDescription = null;
      this.remoteDescription = null;
      this.transceivers = [];
      this.listeners = new Map();
      pcInstances.push(this);
    }

    addEventListener(type, fn) {
      if (!this.listeners.has(type)) this.listeners.set(type, new Set());
      this.listeners.get(type).add(fn);
    }

    addTransceiver(trackOrKind, init) {
      const tr = {
        trackOrKind,
        direction: init?.direction || 'sendrecv',
        sender: {
          replaceTrack: async () => {},
        },
      };
      this.transceivers.push(tr);
      return tr;
    }

    async createOffer() {
      return { type: 'offer', sdp: 'v=0\r\n' };
    }

    async setLocalDescription(desc) {
      this.localDescription = desc;
    }

    async setRemoteDescription(desc) {
      this.remoteDescription = desc;
    }

    async addIceCandidate() {}

    close() {
      this.connectionState = 'closed';
    }
  }

  const fakeFetch = async (url, init) => {
    fetchCalls.push({ url, init });
    if (opts.onFetch) {
      return opts.onFetch(url, init);
    }
    return { status: 204, ok: true, json: async () => ({}) };
  };

  const fakeNavigator = {
    mediaDevices: opts.mediaDevices ?? {
      getUserMedia: async () => new FakeMediaStream([{ kind: 'audio', stop() {} }]),
    },
  };

  const replacements = {
    document: fakeDoc,
    window: fakeWin,
    location: { href: 'https://cam.example/' },
    navigator: fakeNavigator,
    MediaStream: FakeMediaStream,
    WebSocket: FakeWebSocket,
    RTCPeerConnection: FakeRTCPeerConnection,
    fetch: fakeFetch,
  };

  const saved = new Map();
  for (const [key, value] of Object.entries(replacements)) {
    saved.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
    Object.defineProperty(globalThis, key, {
      value,
      configurable: true,
      writable: true,
      enumerable: true,
    });
  }

  t.after(() => {
    for (const [key, desc] of saved.entries()) {
      if (desc === undefined) {
        delete globalThis[key];
      } else {
        Object.defineProperty(globalThis, key, desc);
      }
    }
  });

  return {
    rootEl: new FakeElement('div'),
    win: fakeWin,
    fetchCalls,
    wsInstances,
    pcInstances,
    windowListeners,
    FakeMediaStream,
    FakeWebSocket,
  };
}

function makeLiveAppCtx(camInfo, overrides = {}) {
  let stale = false;
  let redirectCount = 0;
  const forbiddenReasons = [];
  const ctx = {
    bindSpaLink(anchorEl, hash) {
      anchorEl.setAttribute('href', hash);
    },
    getCameraInfo() {
      return camInfo;
    },
    ensureIceServers: overrides.ensureIceServers || (async () => []),
    isStale() {
      return stale;
    },
    redirectToLogin() {
      redirectCount += 1;
      stale = true;
    },
    markForbidden(reason) {
      forbiddenReasons.push(reason);
      stale = true;
    },
    setStale(v) {
      stale = Boolean(v);
    },
    get redirectCount() {
      return redirectCount;
    },
    forbiddenReasons,
  };
  return ctx;
}

test('mountLiveView hydrates zoom non-blockingly via GET api/ptz/zoom, steps via POST, and keeps Pan/Tilt on api/ptz', async t => {
  const initialGetDef = deferred();
  const step1Def = deferred();
  const step2Def = deferred();
  const step3Def = deferred();
  let postIndex = 0;

  const env = installScopedBrowserEnv(t, {
    onFetch: async (url, init) => {
      if (url.startsWith('api/ptz/zoom?')) {
        return initialGetDef.promise;
      }
      if (url === 'api/ptz/zoom' && init && init.method === 'POST') {
        postIndex += 1;
        if (postIndex === 1) return step1Def.promise;
        if (postIndex === 2) return step2Def.promise;
        return step3Def.promise;
      }
      return { status: 204, ok: true, json: async () => ({}) };
    },
  });
  const appCtx = makeLiveAppCtx({ ptz: true, talk: true, playback: true });

  const view = mountLiveView(env.rootEl, { src: '客厅', microphone: false }, appCtx);
  try {
    const controlsEl = env.rootEl.querySelector('.controls');
    const talkHintEl = env.rootEl.querySelector('.talk-hint');
    const controlsRowEl = env.rootEl.querySelector('.controls-row');
    const ptzEl = env.rootEl.querySelector('.ptz-controls');
    const ptzPadEl = env.rootEl.querySelector('.ptz');
    const ptzZoomEl = env.rootEl.querySelector('.ptz-zoom');
    const zoomValueEl = ptzZoomEl.querySelector('.ptz-zoom-value');

    assert.ok(controlsEl && talkHintEl && controlsRowEl && ptzEl && ptzPadEl && ptzZoomEl && zoomValueEl);
    assert.equal(controlsEl.children[0], talkHintEl, 'talk-hint must appear above controls-row');
    assert.equal(controlsEl.children[1], controlsRowEl);
    assert.equal(talkHintEl.hidden, true);
    assert.equal(ptzEl.hidden, false);

    assert.equal(ptzPadEl.getAttribute('role'), 'group');
    assert.equal(ptzPadEl.getAttribute('aria-label'), '云台方向');
    assert.equal(ptzPadEl.querySelectorAll('button[data-ptz]').length, 4);

    assert.equal(ptzZoomEl.getAttribute('role'), 'group');
    assert.equal(ptzZoomEl.getAttribute('aria-label'), '画面缩放');
    assert.equal(ptzZoomEl.querySelectorAll('button[data-ptz]').length, 0, 'zoom buttons must not have data-ptz');

    const zoomBtns = ptzZoomEl.querySelectorAll('button[data-zoom]');
    assert.equal(zoomBtns.length, 2);
    const [zoomInBtn, zoomOutBtn] = zoomBtns;
    assert.equal(ptzZoomEl.children[0], zoomInBtn);
    assert.equal(ptzZoomEl.children[1], zoomValueEl);
    assert.equal(ptzZoomEl.children[2], zoomOutBtn);

    assert.equal(zoomInBtn.dataset.zoom, 'in');
    assert.equal(zoomInBtn.getAttribute('aria-label'), '放大');
    assert.equal(zoomInBtn.title, '放大');
    assert.equal(zoomInBtn.textContent, '+');
    assert.equal(zoomInBtn.disabled, false);

    assert.equal(zoomValueEl.getAttribute('aria-live'), 'polite');
    assert.equal(zoomValueEl.textContent, '—');

    assert.equal(zoomOutBtn.dataset.zoom, 'out');
    assert.equal(zoomOutBtn.getAttribute('aria-label'), '缩小');
    assert.equal(zoomOutBtn.title, '缩小');
    assert.equal(zoomOutBtn.textContent, '\u2212');
    assert.equal(zoomOutBtn.disabled, false);

    // WebSocket/WebRTC starts without waiting for GET api/ptz/zoom to finish.
    await flushMicrotasks();
    assert.equal(env.wsInstances.length, 1, 'WebSocket must connect without waiting for GET api/ptz/zoom');
    assert.equal(env.fetchCalls.length, 1);
    assert.equal(env.fetchCalls[0].url, 'api/ptz/zoom?src=' + encodeURIComponent('客厅'));
    assert.equal(env.fetchCalls[0].init.cache, 'no-store');
    assert.ok(env.fetchCalls[0].init.signal instanceof AbortSignal);

    // Resolve initial GET at level 0 -> readout '0%', '-' disabled, '+' enabled.
    initialGetDef.resolve({
      status: 200,
      ok: true,
      json: async () => ({ zoom: 0, level: 0, max_level: 11 }),
    });
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '0%');
    assert.equal(zoomOutBtn.disabled, true);
    assert.equal(zoomInBtn.disabled, false);

    // Clicking disabled '-' (and even synthetic click event) must NOT send a POST.
    zoomOutBtn.click();
    zoomOutBtn.dispatchEvent({ type: 'click', target: zoomOutBtn });
    await flushMicrotasks();
    assert.equal(env.fetchCalls.length, 1);

    // Click '+' via nested child span -> POST api/ptz/zoom { name, direction: 'in' }.
    const nestedSpan = new FakeElement('span');
    zoomInBtn.appendChild(nestedSpan);
    nestedSpan.click();
    await flushMicrotasks();

    assert.equal(env.fetchCalls.length, 2);
    assert.equal(env.fetchCalls[1].url, 'api/ptz/zoom');
    assert.equal(env.fetchCalls[1].init.method, 'POST');
    assert.equal(env.fetchCalls[1].init.headers['Content-Type'], 'application/json');
    assert.deepEqual(JSON.parse(env.fetchCalls[1].init.body), { name: '客厅', direction: 'in' });
    // Both buttons disabled while POST is in flight; overlapping click is ignored.
    assert.equal(zoomInBtn.disabled, true);
    assert.equal(zoomOutBtn.disabled, true);
    zoomInBtn.dispatchEvent({ type: 'click', target: zoomInBtn });
    await flushMicrotasks();
    assert.equal(env.fetchCalls.length, 2);

    // Resolve step 1 -> '8%' (level 1), both buttons enabled.
    step1Def.resolve({
      status: 200,
      ok: true,
      json: async () => ({ zoom: 0.0775, level: 1, max_level: 11 }),
    });
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '8%');
    assert.equal(zoomInBtn.disabled, false);
    assert.equal(zoomOutBtn.disabled, false);

    // Step to max level (11, zoom: 1.0) -> '100%', '+' disabled, '-' enabled.
    zoomInBtn.click();
    step2Def.resolve({
      status: 200,
      ok: true,
      json: async () => ({ zoom: 1.0, level: 11, max_level: 11 }),
    });
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '100%');
    assert.equal(zoomInBtn.disabled, true);
    assert.equal(zoomOutBtn.disabled, false);

    // Step out via '-' -> POST { name, direction: 'out' }, readout '89%', both enabled.
    zoomOutBtn.click();
    assert.equal(env.fetchCalls.length, 4);
    assert.equal(env.fetchCalls[3].url, 'api/ptz/zoom');
    assert.deepEqual(JSON.parse(env.fetchCalls[3].init.body), { name: '客厅', direction: 'out' });
    step3Def.resolve({
      status: 200,
      ok: true,
      json: async () => ({ zoom: 0.8925, level: 10, max_level: 11 }),
    });
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '89%');
    assert.equal(zoomInBtn.disabled, false);
    assert.equal(zoomOutBtn.disabled, false);

    // Pan/Tilt button still posts to api/ptz unchanged.
    env.rootEl.querySelector('button[aria-label="向上转动"]').click();
    await flushMicrotasks();
    assert.equal(env.fetchCalls.length, 5);
    assert.equal(env.fetchCalls[4].url, 'api/ptz');
    assert.equal(env.fetchCalls[4].init.method, 'POST');
    assert.deepEqual(JSON.parse(env.fetchCalls[4].init.body), { name: '客厅', p: 0, t: 0.1, z: 0 });
  } finally {
    view.unmount();
  }
});

test('mountLiveView zoomSeq prevents stale initial GET from overwriting newer POST state', async t => {
  const initialGetDef = deferred();
  const postDef = deferred();

  const env = installScopedBrowserEnv(t, {
    onFetch: async (url, init) => {
      if (url.startsWith('api/ptz/zoom?')) return initialGetDef.promise;
      if (url === 'api/ptz/zoom' && init && init.method === 'POST') return postDef.promise;
      return { status: 204, ok: true, json: async () => ({}) };
    },
  });
  const appCtx = makeLiveAppCtx({ ptz: true, talk: false });
  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();
    const zoomInBtn = env.rootEl.querySelector('button[data-zoom="in"]');
    const zoomOutBtn = env.rootEl.querySelector('button[data-zoom="out"]');
    const zoomValueEl = env.rootEl.querySelector('.ptz-zoom-value');

    // User clicks '+' before slow initial GET resolves.
    zoomInBtn.click();
    postDef.resolve({
      status: 200,
      ok: true,
      json: async () => ({ zoom: 0.24, level: 3, max_level: 11 }),
    });
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '24%');
    assert.equal(zoomInBtn.disabled, false);
    assert.equal(zoomOutBtn.disabled, false);

    // Now the stale initial GET resolves with level 0 — must be ignored!
    initialGetDef.resolve({
      status: 200,
      ok: true,
      json: async () => ({ zoom: 0, level: 0, max_level: 11 }),
    });
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '24%', 'stale GET must not overwrite newer POST readout');
    assert.equal(zoomOutBtn.disabled, false, 'stale GET must not disable zoom-out button');
  } finally {
    view.unmount();
  }
});

test('mountLiveView transient 502 on initial GET keeps zoom buttons enabled for retry', async t => {
  const env = installScopedBrowserEnv(t, {
    onFetch: async (url, init) => {
      if (url.startsWith('api/ptz/zoom?')) {
        return { status: 502, ok: false, json: async () => ({}) };
      }
      if (url === 'api/ptz/zoom' && init && init.method === 'POST') {
        return { status: 200, ok: true, json: async () => ({ zoom: 0.0775, level: 1, max_level: 11 }) };
      }
      return { status: 204, ok: true, json: async () => ({}) };
    },
  });
  const appCtx = makeLiveAppCtx({ ptz: true, talk: false });
  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();
    const zoomInBtn = env.rootEl.querySelector('button[data-zoom="in"]');
    const zoomOutBtn = env.rootEl.querySelector('button[data-zoom="out"]');
    const zoomValueEl = env.rootEl.querySelector('.ptz-zoom-value');

    assert.equal(zoomValueEl.textContent, '—');
    assert.equal(zoomInBtn.disabled, false);
    assert.equal(zoomOutBtn.disabled, false);

    // User can still tap '+' to step zoom and hydrate state.
    zoomInBtn.click();
    await flushMicrotasks();
    assert.equal(zoomValueEl.textContent, '8%');
  } finally {
    view.unmount();
  }
});

test('mountLiveView hides PTZ controls and issues zero GET api/ptz/zoom calls when camInfo.ptz is false', async t => {
  const env = installScopedBrowserEnv(t);
  const appCtx = makeLiveAppCtx({ ptz: false, talk: false, playback: true });

  const view = mountLiveView(env.rootEl, { src: 'porch', microphone: false }, appCtx);
  try {
    await flushMicrotasks();

    const ptzEl = env.rootEl.querySelector('.ptz-controls');
    const talkWrapEl = env.rootEl.querySelector('.talk-wrap');
    assert.ok(ptzEl && talkWrapEl);
    assert.equal(ptzEl.hidden, true);
    assert.equal(talkWrapEl.hidden, true);
    assert.equal(env.fetchCalls.length, 0, 'must not call GET api/ptz/zoom when camInfo.ptz is false');
  } finally {
    view.unmount();
  }
});

test('mountLiveView PTZ zoom handles 401 redirect, 403 forbidden teardown, unmount abort/ignore, and pageshow persisted refresh', async t => {
  await t.test('401_on_post_redirects_to_login', async st => {
    const env = installScopedBrowserEnv(st, {
      onFetch: async (url, init) => {
        if (url.startsWith('api/ptz/zoom?')) {
          return { status: 200, ok: true, json: async () => ({ zoom: 0.24, level: 3, max_level: 11 }) };
        }
        if (url === 'api/ptz/zoom' && init && init.method === 'POST') {
          return { status: 401, ok: false };
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: true, talk: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();

      env.rootEl.querySelector('button[data-zoom="in"]').click();
      await flushMicrotasks();

      assert.equal(appCtx.redirectCount, 1);
    } finally {
      view.unmount();
    }
  });

  await t.test('401_on_initial_get_redirects_to_login', async st => {
    const env = installScopedBrowserEnv(st, {
      onFetch: async () => ({ status: 401, ok: false }),
    });
    const appCtx = makeLiveAppCtx({ ptz: true, talk: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();
      assert.equal(appCtx.redirectCount, 1);
    } finally {
      view.unmount();
    }
  });

  await t.test('403_triggers_forbidden_teardown', async st => {
    const env = installScopedBrowserEnv(st, {
      onFetch: async (url, init) => {
        if (url.startsWith('api/ptz/zoom?')) {
          return { status: 200, ok: true, json: async () => ({ zoom: 0.24, level: 3, max_level: 11 }) };
        }
        if (url === 'api/ptz/zoom' && init && init.method === 'POST') {
          return { status: 403, ok: false };
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: true, talk: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();

      const ptzEl = env.rootEl.querySelector('.ptz-controls');
      const talkWrapEl = env.rootEl.querySelector('.talk-wrap');
      const talkHintEl = env.rootEl.querySelector('.talk-hint');
      const zoomInBtn = env.rootEl.querySelector('button[data-zoom="in"]');
      const zoomOutBtn = env.rootEl.querySelector('button[data-zoom="out"]');

      // Trigger a visible talk hint before the 403 occurs (WS is still CONNECTING -> '视频尚未连接').
      env.rootEl.querySelector('.talk-btn').click();
      assert.equal(talkHintEl.textContent, '视频尚未连接');
      assert.equal(talkHintEl.hidden, false);

      zoomOutBtn.click();
      await flushMicrotasks();

      assert.equal(ptzEl.hidden, true);
      assert.equal(talkWrapEl.hidden, true);
      assert.equal(talkHintEl.textContent, '');
      assert.equal(talkHintEl.hidden, true);
      assert.equal(zoomInBtn.disabled, true);
      assert.equal(zoomOutBtn.disabled, true);
      assert.equal(appCtx.forbiddenReasons.length, 1);

      // Subsequent zoom clicks after forbidden must be ignored.
      const callsAfterForbidden = env.fetchCalls.length;
      zoomInBtn.dispatchEvent({ type: 'click', target: zoomInBtn });
      await flushMicrotasks();
      assert.equal(env.fetchCalls.length, callsAfterForbidden);
    } finally {
      view.unmount();
    }
  });

  await t.test('unmount_aborts_signal_and_ignores_clicks', async st => {
    const env = installScopedBrowserEnv(st, {
      onFetch: async () => ({ status: 200, ok: true, json: async () => ({ zoom: 0.24, level: 3, max_level: 11 }) }),
    });
    const appCtx = makeLiveAppCtx({ ptz: true, talk: false });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();

      const zoomInBtn = env.rootEl.querySelector('button[data-zoom="in"]');
      zoomInBtn.click();
      await flushMicrotasks();
      assert.equal(env.fetchCalls.length, 2); // 1 GET + 1 POST
      const viewSignal = env.fetchCalls[1].init.signal;
      assert.equal(viewSignal.aborted, false);

      view.unmount();
      assert.equal(viewSignal.aborted, true);

      zoomInBtn.click();
      env.rootEl.querySelector('button[data-zoom="out"]').click();
      await flushMicrotasks();
      assert.equal(env.fetchCalls.length, 2, 'zoom clicks after unmount must be ignored');
    } finally {
      view.unmount();
    }
  });

  await t.test('pageshow_persisted_refreshes_zoom', async st => {
    let getCount = 0;
    const env = installScopedBrowserEnv(st, {
      onFetch: async url => {
        if (url.startsWith('api/ptz/zoom?')) {
          getCount += 1;
          if (getCount === 1) {
            return { status: 200, ok: true, json: async () => ({ zoom: 0, level: 0, max_level: 11 }) };
          }
          return { status: 200, ok: true, json: async () => ({ zoom: 0.5025, level: 6, max_level: 11 }) };
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: true, talk: false });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();
      const zoomValueEl = env.rootEl.querySelector('.ptz-zoom-value');
      assert.equal(getCount, 1);
      assert.equal(zoomValueEl.textContent, '0%');

      // Non-persisted pageshow does NOT trigger re-fetch.
      env.win.dispatch('pageshow', { persisted: false });
      await flushMicrotasks();
      assert.equal(getCount, 1);

      // Persisted bfcache restore re-fetches GET api/ptz/zoom.
      env.win.dispatch('pagehide', {});
      env.win.dispatch('pageshow', { persisted: true });
      await flushMicrotasks();
      assert.equal(getCount, 2);
      assert.equal(zoomValueEl.textContent, '50%');
    } finally {
      view.unmount();
    }
  });
});

test('mountLiveView talkHintEl visibility tracks connecting, active, preempted, idle, and forbidden states', async t => {
  const micDeferred = deferred();
  const env = installScopedBrowserEnv(t, {
    mediaDevices: {
      getUserMedia: () => micDeferred.promise,
    },
  });
  const appCtx = makeLiveAppCtx({ ptz: true, talk: true });

  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();

    const talkHintEl = env.rootEl.querySelector('.talk-hint');
    const talkBtnEl = env.rootEl.querySelector('.talk-btn');
    assert.equal(talkHintEl.hidden, true);
    assert.equal(talkHintEl.textContent, '');

    // Open WebSocket so clicking talk enters connecting state with empty hint -> resolves '正在连接…'
    const ws = env.wsInstances[0];
    assert.ok(ws);
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();

    talkBtnEl.click();
    assert.equal(talkHintEl.textContent, '正在连接…');
    assert.equal(talkHintEl.dataset.tone, 'connecting');
    assert.equal(talkHintEl.hidden, false, 'connecting state must unhide talkHintEl');

    // Resolve getUserMedia and transition to active state via WS talk/state -> resolves '正在对讲'
    micDeferred.resolve(new env.FakeMediaStream([{ kind: 'audio', stop() {} }]));
    await flushMicrotasks();

    ws.emit('message', { data: JSON.stringify({ type: 'talk/state', active: true, reason: 'started' }) });
    await flushMicrotasks();
    assert.equal(talkHintEl.textContent, '正在对讲');
    assert.equal(talkHintEl.dataset.tone, 'active');
    assert.equal(talkHintEl.hidden, false, 'active state must keep talkHintEl visible');

    // Preempted state shows localized message and stays visible
    ws.emit('message', { data: JSON.stringify({ type: 'talk/state', active: false, reason: 'preempted' }) });
    await flushMicrotasks();
    assert.equal(talkHintEl.textContent, '已被其他设备接管');
    assert.equal(talkHintEl.dataset.tone, 'error');
    assert.equal(talkHintEl.hidden, false);

    // Stopped/idle state clears text and hides talkHintEl
    ws.emit('message', { data: JSON.stringify({ type: 'talk/state', active: false, reason: 'stopped' }) });
    await flushMicrotasks();
    assert.equal(talkHintEl.textContent, '');
    assert.equal(talkHintEl.hidden, true, 'idle state must hide talkHintEl');

    // Re-show hint via error, then verify forbidden WS error clears & hides talkHintEl
    ws.emit('message', { data: JSON.stringify({ type: 'talk/state', active: false, reason: 'error', error: 'talk disabled' }) });
    await flushMicrotasks();
    assert.equal(talkHintEl.textContent, '该摄像头未开启对讲');
    assert.equal(talkHintEl.hidden, false);

    ws.emit('message', { data: JSON.stringify({ type: 'error', message: 'forbidden' }) });
    await flushMicrotasks();
    assert.equal(talkHintEl.textContent, '');
    assert.equal(talkHintEl.hidden, true, 'forbidden teardown must clear and hide talkHintEl');
    assert.equal(env.rootEl.querySelector('.ptz-controls').hidden, true);
  } finally {
    view.unmount();
  }
});
