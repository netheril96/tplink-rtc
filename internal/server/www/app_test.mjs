import test from 'node:test';
import assert from 'node:assert/strict';
import { parseRoute, sanitizeSavedHash, createAppController } from './app.js';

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
