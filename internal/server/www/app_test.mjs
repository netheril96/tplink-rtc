import test from 'node:test';
import assert from 'node:assert/strict';
import { parseRoute, sanitizeSavedHash, parseMaskPayload, createAppController } from './app.js';
import {
  formatCaptureTimestamp,
  buildCaptureFilename,
  formatElapsedMMSS,
  formatFileSize,
  formatExpiryClock,
  localizeRecordError,
  captureVideoSnapshot,
  canShareFile,
  canShareMime,
  triggerDownload,
  createMediaSaveBanner,
} from './capture.js';
import { mountLiveView } from './live_view.js';
import { mountPlaybackView } from './playback_view.js';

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
    this.value = '';
    this.style = {};
    this.dataset = {};
    this.parentElement = null;
    this.children = [];
    this.attrs = new Map();
    this.listeners = new Map();

    const self = this;
    this.classList = {
      add(...names) {
        const set = new Set(String(self.className || '').split(/\s+/).filter(Boolean));
        for (const n of names) {
          if (n) set.add(n);
        }
        self.className = [...set].join(' ');
      },
      remove(...names) {
        const set = new Set(String(self.className || '').split(/\s+/).filter(Boolean));
        for (const n of names) {
          set.delete(n);
        }
        self.className = [...set].join(' ');
      },
      toggle(name, force) {
        const set = new Set(String(self.className || '').split(/\s+/).filter(Boolean));
        const shouldHave = force === undefined ? !set.has(name) : Boolean(force);
        if (shouldHave) {
          set.add(name);
        } else {
          set.delete(name);
        }
        self.className = [...set].join(' ');
        return shouldHave;
      },
      contains(name) {
        return String(self.className || '').split(/\s+/).filter(Boolean).includes(name);
      },
    };

    if (this.tagName === 'VIDEO') {
      this.muted = false;
      this.autoplay = false;
      this.playsInline = false;
      this.srcObject = null;
      this.readyState = 0;
      this.videoWidth = 0;
      this.videoHeight = 0;
      this.play = () => Promise.resolve();
      this.pause = () => {};
    }

    if (this.tagName === 'CANVAS') {
      this.width = 0;
      this.height = 0;
      this.drawImageCalls = [];
      this.toBlobCalls = [];
      this._ctx2d = {
        save() {},
        restore() {},
        scale() {},
        fillRect() {},
        beginPath() {},
        moveTo() {},
        lineTo() {},
        closePath() {},
        stroke() {},
        fill() {},
        fillText() {},
        drawImage(...args) {
          self.drawImageCalls.push(args);
        },
      };
      this.getContext = kind => (kind === '2d' ? this._ctx2d : null);
      this.toBlob = (cb, type = 'image/png', quality) => {
        this.toBlobCalls.push({ type, quality, width: this.width, height: this.height });
        cb(new Blob([new Uint8Array([0xff, 0xd8, 0xff, 0xd9])], { type }));
      };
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

  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx >= 0) {
      this.children.splice(idx, 1);
      child.parentElement = null;
    }
    return child;
  }

  remove() {
    if (this.parentElement) {
      this.parentElement.removeChild(this);
    }
  }

  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentElement;
    }
    return false;
  }

  getBoundingClientRect() {
    return { width: 600, height: 74, left: 0, top: 0, right: 600, bottom: 74 };
  }

  focus() {}

  select() {}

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
  const canvasInstances = [];
  const downloadClicks = [];
  const createdBlobUrls = [];
  const revokedBlobUrls = [];
  const windowListeners = new Map();
  const docListeners = new Map();

  const fakeBody = new FakeElement('body');

  const fakeDoc = {
    title: '',
    body: fakeBody,
    activeElement: null,
    createElement(tag) {
      const el = new FakeElement(tag);
      if (el.tagName === 'CANVAS') {
        if (opts.onCanvasToBlob) {
          el.toBlob = (cb, type, quality) => {
            el.toBlobCalls.push({ type, quality, width: el.width, height: el.height });
            opts.onCanvasToBlob(cb, type, quality, el);
          };
        }
        canvasInstances.push(el);
      }
      if (el.tagName === 'A') {
        const origClick = el.click.bind(el);
        el.click = () => {
          downloadClicks.push({
            href: el.href || el.getAttribute('href') || '',
            download: el.download || el.getAttribute('download') || '',
          });
          origClick();
        };
      }
      return el;
    },
    createElementNS(_ns, tag) {
      return new FakeElement(tag);
    },
    createTextNode(text) {
      const node = new FakeElement('#text');
      node.textContent = String(text);
      return node;
    },
    addEventListener(type, fn, listenerOpts) {
      if (listenerOpts && listenerOpts.signal && listenerOpts.signal.aborted) return;
      if (!docListeners.has(type)) docListeners.set(type, new Set());
      docListeners.get(type).add(fn);
      if (listenerOpts && listenerOpts.signal) {
        listenerOpts.signal.addEventListener('abort', () => {
          docListeners.get(type)?.delete(fn);
        });
      }
    },
    removeEventListener(type, fn) {
      docListeners.get(type)?.delete(fn);
    },
  };

  const fakeWin = {
    devicePixelRatio: 1,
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
  if ('share' in opts) {
    fakeNavigator.share = opts.share;
  }
  if ('canShare' in opts) {
    fakeNavigator.canShare = opts.canShare;
  }

  let blobSeq = 0;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = blob => {
    blobSeq += 1;
    const url = 'blob:https://cam.example/test-' + blobSeq;
    createdBlobUrls.push({ url, blob });
    return url;
  };
  URL.revokeObjectURL = url => {
    revokedBlobUrls.push(url);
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
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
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
    doc: fakeDoc,
    navigator: fakeNavigator,
    fetchCalls,
    wsInstances,
    pcInstances,
    canvasInstances,
    downloadClicks,
    createdBlobUrls,
    revokedBlobUrls,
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
    const ptzCalls = () => env.fetchCalls.filter(c => c.url.startsWith('api/ptz'));
    assert.equal(env.wsInstances.length, 1, 'WebSocket must connect without waiting for GET api/ptz/zoom');
    assert.equal(ptzCalls().length, 1);
    assert.equal(ptzCalls()[0].url, 'api/ptz/zoom?src=' + encodeURIComponent('客厅'));
    assert.equal(ptzCalls()[0].init.cache, 'no-store');
    assert.ok(ptzCalls()[0].init.signal instanceof AbortSignal);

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
    assert.equal(ptzCalls().length, 1);

    // Click '+' via nested child span -> POST api/ptz/zoom { name, direction: 'in' }.
    const nestedSpan = new FakeElement('span');
    zoomInBtn.appendChild(nestedSpan);
    nestedSpan.click();
    await flushMicrotasks();

    assert.equal(ptzCalls().length, 2);
    assert.equal(ptzCalls()[1].url, 'api/ptz/zoom');
    assert.equal(ptzCalls()[1].init.method, 'POST');
    assert.equal(ptzCalls()[1].init.headers['Content-Type'], 'application/json');
    assert.deepEqual(JSON.parse(ptzCalls()[1].init.body), { name: '客厅', direction: 'in' });
    // Both buttons disabled while POST is in flight; overlapping click is ignored.
    assert.equal(zoomInBtn.disabled, true);
    assert.equal(zoomOutBtn.disabled, true);
    zoomInBtn.dispatchEvent({ type: 'click', target: zoomInBtn });
    await flushMicrotasks();
    assert.equal(ptzCalls().length, 2);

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
    assert.equal(ptzCalls().length, 4);
    assert.equal(ptzCalls()[3].url, 'api/ptz/zoom');
    assert.deepEqual(JSON.parse(ptzCalls()[3].init.body), { name: '客厅', direction: 'out' });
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
    assert.equal(ptzCalls().length, 5);
    assert.equal(ptzCalls()[4].url, 'api/ptz');
    assert.equal(ptzCalls()[4].init.method, 'POST');
    assert.deepEqual(JSON.parse(ptzCalls()[4].init.body), { name: '客厅', p: 0, t: 0.1, z: 0 });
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
    assert.equal(
      env.fetchCalls.filter(c => c.url.startsWith('api/ptz')).length,
      0,
      'must not call GET api/ptz/zoom when camInfo.ptz is false'
    );
    assert.equal(
      env.fetchCalls.filter(c => c.url.startsWith('api/lens-mask?')).length,
      1,
      'non-blocking GET api/lens-mask runs for all Live View users'
    );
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

      const ptzCalls = () => env.fetchCalls.filter(c => c.url.startsWith('api/ptz'));
      const zoomInBtn = env.rootEl.querySelector('button[data-zoom="in"]');
      zoomInBtn.click();
      await flushMicrotasks();
      assert.equal(ptzCalls().length, 2); // 1 GET + 1 POST
      const viewSignal = ptzCalls()[1].init.signal;
      assert.equal(viewSignal.aborted, false);

      view.unmount();
      assert.equal(viewSignal.aborted, true);

      zoomInBtn.click();
      env.rootEl.querySelector('button[data-zoom="out"]').click();
      await flushMicrotasks();
      assert.equal(ptzCalls().length, 2, 'zoom clicks after unmount must be ignored');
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


// --- 15. capture.js: Snapshot, Formatting, Share Sheet & Media Save Banner Tests ---

test('capture.js formatting and error localization helpers cover boundaries and edge cases', () => {
  const fixedDate = new Date(2026, 11, 29, 9, 5, 3);
  assert.equal(formatCaptureTimestamp(fixedDate), '20261229_090503');

  const fixedEpoch = Math.floor(fixedDate.getTime() / 1000);
  assert.equal(
    buildCaptureFilename('客厅 1', 'live', 'jpg', fixedEpoch),
    '客厅_1_live_20261229_090503.jpg'
  );
  assert.equal(
    buildCaptureFilename('front/door:cam', 'playback', '.mp4', fixedEpoch),
    'front_door_cam_playback_20261229_090503.mp4'
  );
  assert.equal(
    buildCaptureFilename('  ../..  ', 'live', 'jpg', fixedEpoch),
    'camera_live_20261229_090503.jpg'
  );

  assert.equal(formatElapsedMMSS(-100), '00:00');
  assert.equal(formatElapsedMMSS(0), '00:00');
  assert.equal(formatElapsedMMSS(18_900), '00:18');
  assert.equal(formatElapsedMMSS(3599_000), '59:59');
  assert.equal(formatElapsedMMSS(3600_000), '1:00:00');
  assert.equal(formatElapsedMMSS(3723_000), '1:02:03');

  assert.equal(formatFileSize(0), '0 B');
  assert.equal(formatFileSize(512), '512 B');
  assert.equal(formatFileSize(1536), '1.5 KB');
  assert.equal(formatFileSize(144 * 1024), '144 KB');
  assert.equal(formatFileSize(4.2 * 1024 * 1024), '4.2 MB');
  assert.equal(formatFileSize(1.25 * 1024 * 1024 * 1024), '1.25 GB');

  const expDate = new Date(2026, 11, 29, 18, 30, 0);
  assert.equal(formatExpiryClock(Math.floor(expDate.getTime() / 1000)), '有效期至 18:30');
  assert.equal(formatExpiryClock(0), '');

  assert.equal(localizeRecordError('recording already in progress', 'fallback'), '已有录制正在进行');
  assert.equal(localizeRecordError('playback must be playing to start recording', 'fallback'), '请先开始回放再录制');
  assert.equal(localizeRecordError('audio-only recording is unavailable at fast playback speeds', 'fallback'), '倍速播放无声音，无法仅录制音频');
  assert.equal(localizeRecordError('recording writer too slow', 'fallback'), '磁盘写入较慢，录制已中止');
  assert.equal(localizeRecordError('timed out waiting for media', 'fallback'), '等待视频流超时');
  assert.equal(localizeRecordError('ffmpeg not found', 'fallback'), '录制服务暂不可用');
  assert.equal(localizeRecordError('recording unavailable', 'fallback'), '录制服务暂不可用');
  assert.equal(localizeRecordError('playback speed changed while starting recording', 'fallback'), '播放倍速已切换，请重新录制');
  assert.equal(localizeRecordError('max concurrent recordings reached', 'fallback'), '当前录制任务过多，请稍后再试');
  assert.equal(localizeRecordError('something unexpected', '自定义兜底'), '自定义兜底');
});

test('captureVideoSnapshot captures native videoWidth x videoHeight JPEG and fails fast when unready', async t => {
  const env = installScopedBrowserEnv(t);

  // Unready cases fail fast with 画面尚未就绪.
  await assert.rejects(() => captureVideoSnapshot(null, { cameraName: 'cam1', kind: 'live' }), /画面尚未就绪/);

  const unreadyVideo = env.doc.createElement('video');
  unreadyVideo.readyState = 1;
  unreadyVideo.videoWidth = 2880;
  unreadyVideo.videoHeight = 1620;
  await assert.rejects(() => captureVideoSnapshot(unreadyVideo, { cameraName: 'cam1', kind: 'live' }), /画面尚未就绪/);

  const zeroDimVideo = env.doc.createElement('video');
  zeroDimVideo.readyState = 4;
  zeroDimVideo.videoWidth = 0;
  zeroDimVideo.videoHeight = 1620;
  await assert.rejects(() => captureVideoSnapshot(zeroDimVideo, { cameraName: 'cam1', kind: 'live' }), /画面尚未就绪/);

  // Ready native 2880x1620 frame draws at exact native dimensions and exports image/jpeg (0.92).
  const readyVideo = env.doc.createElement('video');
  readyVideo.readyState = 2;
  readyVideo.videoWidth = 2880;
  readyVideo.videoHeight = 1620;

  const fixedEpoch = Math.floor(new Date(2026, 11, 29, 12, 34, 56).getTime() / 1000);
  const snap = await captureVideoSnapshot(readyVideo, {
    cameraName: '客厅',
    kind: 'playback',
    epochSec: fixedEpoch,
  });

  assert.equal(env.canvasInstances.length, 1);
  const canvas = env.canvasInstances[0];
  assert.equal(canvas.width, 2880);
  assert.equal(canvas.height, 1620);
  assert.deepEqual(canvas.drawImageCalls, [[readyVideo, 0, 0, 2880, 1620]]);
  assert.deepEqual(canvas.toBlobCalls, [{ type: 'image/jpeg', quality: 0.92, width: 2880, height: 1620 }]);

  assert.equal(snap.width, 2880);
  assert.equal(snap.height, 1620);
  assert.equal(snap.filename, '客厅_playback_20261229_123456.jpg');
  assert.equal(snap.file.name, snap.filename);
  assert.equal(snap.file.type, 'image/jpeg');
  assert.equal(snap.bytes, 4);
  assert.equal(snap.blobUrl, env.createdBlobUrls[0].url);
});

test('createMediaSaveBanner supports synchronous snapshot Share Sheet, download, and blob URL revocation', async t => {
  const shareCalls = [];
  const env = installScopedBrowserEnv(t, {
    canShare: data => Array.isArray(data?.files) && data.files[0]?.type === 'image/jpeg',
    share: data => {
      shareCalls.push(data);
      return Promise.resolve();
    },
  });

  const banner = createMediaSaveBanner();
  assert.equal(banner.el.hidden, true);

  const file1 = new File([new Uint8Array([1, 2, 3])], 'cam1_live_20261229_100000.jpg', { type: 'image/jpeg' });
  const blobUrl1 = URL.createObjectURL(file1);
  banner.showSnapshot({
    file: file1,
    blobUrl: blobUrl1,
    filename: file1.name,
    width: 2880,
    height: 1620,
    bytes: 3,
  });

  assert.equal(banner.el.hidden, false);
  assert.equal(banner.el.querySelector('.media-save-summary').textContent, '截图已就绪 · 2880×1620');

  const shareBtn = banner.el.querySelector('.media-save-btn-primary');
  const downloadBtn = banner.el.querySelectorAll('.media-save-btn')[1];
  const closeBtn = banner.el.querySelector('.media-save-close');
  assert.equal(shareBtn.hidden, false);
  assert.equal(shareBtn.textContent, '分享 / 保存');

  // Snapshot share MUST invoke navigator.share synchronously inside click handler.
  shareBtn.click();
  assert.equal(shareCalls.length, 1, 'navigator.share must be invoked synchronously on tap');
  assert.equal(shareCalls[0].files[0], file1);

  // Download triggers <a download> pointing at blobUrl1.
  downloadBtn.click();
  assert.equal(env.downloadClicks.length, 1);
  assert.deepEqual(env.downloadClicks[0], { href: blobUrl1, download: file1.name });
  assert.equal(env.doc.body.children.length, 0, 'temporary anchor must be removed after click');

  // Replacing with a second snapshot revokes the first blob URL immediately.
  const file2 = new File([new Uint8Array([4, 5])], 'cam1_live_20261229_100005.jpg', { type: 'image/jpeg' });
  const blobUrl2 = URL.createObjectURL(file2);
  banner.showSnapshot({
    file: file2,
    blobUrl: blobUrl2,
    filename: file2.name,
    width: 1920,
    height: 1080,
    bytes: 2,
  });
  assert.deepEqual(env.revokedBlobUrls, [blobUrl1]);

  // Close revokes blobUrl2 and hides banner.
  closeBtn.click();
  assert.equal(banner.el.hidden, true);
  assert.deepEqual(env.revokedBlobUrls, [blobUrl1, blobUrl2]);

  // destroy() is idempotent.
  banner.destroy();
  assert.deepEqual(env.revokedBlobUrls, [blobUrl1, blobUrl2]);
});

test('createMediaSaveBanner handles recording MIME canShare probe, double-tap lock, iOS NotAllowedError 2-tap retry, AbortError, HTTP 401/403/404, and streaming download', async t => {
  const probedTypes = [];
  const shareCalls = [];
  let shareBehavior = 'ok';
  let fetchResponder = null;

  const env = installScopedBrowserEnv(t, {
    canShare: data => {
      const f = data?.files?.[0];
      if (f) probedTypes.push(f.type);
      return Boolean(f && (f.type === 'video/mp4' || f.type === 'audio/aac'));
    },
    share: data => {
      shareCalls.push(data);
      if (shareBehavior === 'not_allowed') {
        const err = new Error('not allowed');
        err.name = 'NotAllowedError';
        return Promise.reject(err);
      }
      if (shareBehavior === 'abort') {
        const err = new Error('aborted');
        err.name = 'AbortError';
        return Promise.reject(err);
      }
      return Promise.resolve();
    },
    onFetch: (url, init) => fetchResponder(url, init),
  });

  let unauthorizedCount = 0;
  let forbiddenCount = 0;
  const banner = createMediaSaveBanner({
    onUnauthorized: () => {
      unauthorizedCount += 1;
    },
    onForbidden: () => {
      forbiddenCount += 1;
    },
  });

  const expSec = Math.floor(new Date(2026, 11, 29, 18, 30, 0).getTime() / 1000);
  banner.showRecording({
    id: '0123456789abcdef0123456789abcdef',
    filename: '客厅_live_20261229_180000.mp4',
    mimeType: 'video/mp4',
    mode: 'both',
    durationMs: 18_000,
    bytes: Math.round(4.2 * 1024 * 1024),
    expiresAt: expSec,
  });

  assert.equal(banner.el.hidden, false);
  assert.equal(
    banner.el.querySelector('.media-save-summary').textContent,
    '录像已就绪 · 00:18 · 4.2 MB · 有效期至 18:30'
  );
  assert.deepEqual(probedTypes, ['video/mp4']);

  const shareBtn = banner.el.querySelector('.media-save-btn-primary');
  const downloadBtn = banner.el.querySelectorAll('.media-save-btn')[1];
  const hintEl = banner.el.querySelector('.media-save-hint');
  assert.equal(shareBtn.hidden, false);

  // Streaming download uses direct relative URL with zero fetch() calls.
  downloadBtn.click();
  assert.equal(env.fetchCalls.length, 0);
  assert.deepEqual(env.downloadClicks[0], {
    href: 'api/recordings/0123456789abcdef0123456789abcdef',
    download: '客厅_live_20261229_180000.mp4',
  });

  // First Share tap: locks button with 准备分享中… (blocks double-tap), then hits iOS NotAllowedError.
  const fetchDef = deferred();
  fetchResponder = () => fetchDef.promise;
  shareBehavior = 'not_allowed';

  shareBtn.click();
  assert.equal(shareBtn.disabled, true);
  assert.equal(shareBtn.textContent, '准备分享中…');
  assert.equal(env.fetchCalls.length, 1);
  assert.equal(env.fetchCalls[0].url, 'api/recordings/0123456789abcdef0123456789abcdef');

  // Double-tap while in flight is ignored.
  shareBtn.dispatchEvent({ type: 'click', target: shareBtn });
  assert.equal(env.fetchCalls.length, 1);

  fetchDef.resolve({
    status: 200,
    ok: true,
    blob: async () => new Blob([new Uint8Array([0, 0, 0, 24])], { type: 'video/mp4' }),
  });
  await flushMicrotasks();

  assert.equal(shareCalls.length, 1);
  assert.equal(shareBtn.disabled, false);
  assert.equal(shareBtn.textContent, '点此弹出分享');
  assert.equal(hintEl.hidden, true);

  // Second tap invokes navigator.share SYNCHRONOUSLY from cachedFile without re-fetching!
  shareBehavior = 'ok';
  shareBtn.click();
  assert.equal(env.fetchCalls.length, 1, 'second tap must reuse cachedFile without re-fetching');
  assert.equal(shareCalls.length, 2, 'second tap must invoke navigator.share synchronously');
  assert.equal(shareCalls[1].files[0].type, 'video/mp4');
  await flushMicrotasks();
  assert.equal(shareBtn.textContent, '分享 / 保存');

  // Audio-only recording probes audio/aac and shows 录音已就绪.
  banner.showRecording({
    id: 'fedcba9876543210fedcba9876543210',
    filename: 'cam1_live_20261229_180500.aac',
    mimeType: 'audio/aac',
    mode: 'audio_only',
    durationMs: 12_000,
    bytes: 144 * 1024,
    expiresAt: expSec,
  });
  assert.equal(
    banner.el.querySelector('.media-save-summary').textContent,
    '录音已就绪 · 00:12 · 144 KB · 有效期至 18:30'
  );
  assert.equal(probedTypes[probedTypes.length - 1], 'audio/aac');

  // AbortError during share is silently ignored.
  shareBehavior = 'abort';
  fetchResponder = async () => ({
    status: 200,
    ok: true,
    blob: async () => new Blob([new Uint8Array([0xff, 0xf1])], { type: 'audio/aac' }),
  });
  shareBtn.click();
  await flushMicrotasks();
  assert.equal(hintEl.hidden, true);
  assert.equal(shareBtn.textContent, '分享 / 保存');

  // 404 shows 文件已过期或不存在.
  banner.showRecording({
    id: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
    filename: 'expired.mp4',
    mimeType: 'video/mp4',
    mode: 'both',
    durationMs: 5000,
    bytes: 1024,
  });
  fetchResponder = async () => ({ status: 404, ok: false });
  shareBtn.click();
  await flushMicrotasks();
  assert.equal(hintEl.hidden, false);
  assert.equal(hintEl.textContent, '文件已过期或不存在');

  // 401 calls onUnauthorized; 403 calls onForbidden.
  fetchResponder = async () => ({ status: 401, ok: false });
  shareBtn.click();
  await flushMicrotasks();
  assert.equal(unauthorizedCount, 1);

  fetchResponder = async () => ({ status: 403, ok: false });
  shareBtn.click();
  await flushMicrotasks();
  assert.equal(forbiddenCount, 1);

  // Close aborts in-flight share fetch.
  const hangingDef = deferred();
  let capturedSignal = null;
  fetchResponder = (_url, init) => {
    capturedSignal = init.signal;
    return hangingDef.promise;
  };
  shareBtn.click();
  assert.equal(capturedSignal.aborted, false);
  banner.el.querySelector('.media-save-close').click();
  assert.equal(capturedSignal.aborted, true);
  assert.equal(banner.el.hidden, true);

  // canShareFile / canShareMime return false safely when navigator.canShare is unavailable.
  delete env.navigator.canShare;
  assert.equal(canShareFile(new File([new Uint8Array([1])], 'a.jpg', { type: 'image/jpeg' })), false);
  assert.equal(canShareMime('video/mp4', 'a.mp4'), false);
});

// --- 16. Live View Snapshot & Server-Side Recording Tests ---

test('mountLiveView shows capture controls when PTZ/talk are hidden, captures native snapshots, and drives full WS recording lifecycle', async t => {
  const env = installScopedBrowserEnv(t, {
    canShare: () => true,
    share: async () => {},
  });
  const appCtx = makeLiveAppCtx({ ptz: false, talk: false, playback: false });

  const view = mountLiveView(env.rootEl, { src: 'porch', microphone: false }, appCtx);
  try {
    await flushMicrotasks();

    assert.equal(env.rootEl.querySelector('.ptz-controls').hidden, true);
    assert.equal(env.rootEl.querySelector('.talk-wrap').hidden, true);

    const captureControlsEl = env.rootEl.querySelector('.capture-controls');
    const captureHintEl = env.rootEl.querySelector('.capture-hint');
    const snapshotBtn = env.rootEl.querySelector('button[data-capture="snapshot"]');
    const recordModeEl = env.rootEl.querySelector('.record-mode-select');
    const recordBtn = env.rootEl.querySelector('button[data-capture="record"]');
    const bannerEl = env.rootEl.querySelector('.media-save-banner');
    const videoEl = env.rootEl.querySelector('video');

    assert.ok(captureControlsEl && captureHintEl && snapshotBtn && recordModeEl && recordBtn && bannerEl);
    assert.equal(captureControlsEl.hidden, false);
    assert.equal(recordModeEl.value, 'both');
    assert.equal(recordBtn.dataset.state, 'idle');

    // Snapshot fails fast when video not ready.
    snapshotBtn.click();
    await flushMicrotasks();
    assert.equal(captureHintEl.hidden, false);
    assert.equal(captureHintEl.textContent, '画面尚未就绪');
    assert.equal(bannerEl.hidden, true);

    // Clicking record while WS is not open shows 视频尚未连接.
    recordBtn.click();
    assert.equal(captureHintEl.textContent, '视频尚未连接');

    // Ready video -> snapshot succeeds and displays save banner.
    videoEl.readyState = 4;
    videoEl.videoWidth = 2880;
    videoEl.videoHeight = 1620;
    snapshotBtn.click();
    await flushMicrotasks();
    assert.equal(captureHintEl.hidden, true);
    assert.equal(bannerEl.hidden, false);
    assert.equal(bannerEl.querySelector('.media-save-summary').textContent, '截图已就绪 · 2880×1620');

    // Open WS and test recording lifecycle with mode='audio_only'.
    const ws = env.wsInstances[0];
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();

    recordModeEl.value = 'audio_only';
    recordBtn.click();
    const startMsg = JSON.parse(ws.sent[ws.sent.length - 1]);
    assert.deepEqual(startMsg, { type: 'record/start', mode: 'audio_only' });

    // waiting_keyframe (audio_only -> 等待音频…, mode select disabled).
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'waiting_keyframe', mode: 'audio_only' }),
    });
    assert.equal(recordBtn.dataset.state, 'waiting_keyframe');
    assert.equal(recordBtn.textContent, '等待音频…');
    assert.equal(recordModeEl.disabled, true);

    // recording state starts timer and displays MM:SS.
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'audio_only', duration_ms: 5000 }),
    });
    assert.equal(recordBtn.dataset.state, 'recording');
    assert.match(recordBtn.textContent, /^停止 00:0[56]$/);
    assert.equal(recordModeEl.disabled, true);

    // Clicking Stop sends record/stop.
    recordBtn.click();
    assert.deepEqual(JSON.parse(ws.sent[ws.sent.length - 1]), { type: 'record/stop' });

    // finalizing disables button and shows 合成中….
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'finalizing', mode: 'audio_only' }),
    });
    assert.equal(recordBtn.dataset.state, 'finalizing');
    assert.equal(recordBtn.disabled, true);
    assert.equal(recordBtn.textContent, '合成中…');
    assert.equal(recordModeEl.disabled, true);

    // ready resets controls and shows audio recording banner (and revokes old snapshot blob URL!).
    const prevSnapshotUrl = env.createdBlobUrls[0].url;
    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'ready',
        mode: 'audio_only',
        id: '11111111111111111111111111111111',
        filename: 'porch_live_20261229_100000.aac',
        mime_type: 'audio/aac',
        duration_ms: 12_000,
        bytes: 96 * 1024,
        expires_at: Math.floor(new Date(2026, 11, 29, 10, 30, 0).getTime() / 1000),
      }),
    });
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(recordBtn.disabled, false);
    assert.equal(recordModeEl.disabled, false);
    assert.equal(bannerEl.hidden, false);
    assert.equal(
      bannerEl.querySelector('.media-save-summary').textContent,
      '录音已就绪 · 00:12 · 96 KB · 有效期至 10:30'
    );
    assert.ok(env.revokedBlobUrls.includes(prevSnapshotUrl));

    // cancelled and error transitions.
    recordModeEl.value = 'video_only';
    recordBtn.click();
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'waiting_keyframe', mode: 'video_only' }),
    });
    assert.equal(recordBtn.textContent, '等待关键帧…');
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'cancelled', mode: 'video_only' }),
    });
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(captureHintEl.hidden, true);

    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'error',
        mode: 'video_only',
        error: 'recording writer too slow',
      }),
    });
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(captureHintEl.hidden, false);
    assert.equal(captureHintEl.textContent, '磁盘写入较慢，录制已中止');

    // WS disconnect mid-recording resets UI and shows 连接中断，录制已取消 while preserving existing ready banner!
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'both' }),
    });
    assert.equal(recordBtn.dataset.state, 'recording');
    assert.equal(bannerEl.hidden, false);

    ws.readyState = env.FakeWebSocket.CLOSED;
    ws.emit('close');
    await flushMicrotasks();
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(recordModeEl.disabled, false);
    assert.equal(captureHintEl.textContent, '连接中断，录制已取消');
    assert.equal(bannerEl.hidden, false, 'previously ready saveBanner must stay visible on WS disconnect');
  } finally {
    view.unmount();
  }
});

test('mountLiveView forbidden and unmount destroy saveBanner and revoke snapshot blob URL', async t => {
  const env = installScopedBrowserEnv(t);
  const appCtx = makeLiveAppCtx({ ptz: false, talk: false });
  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();
    const videoEl = env.rootEl.querySelector('video');
    videoEl.readyState = 4;
    videoEl.videoWidth = 1280;
    videoEl.videoHeight = 720;

    env.rootEl.querySelector('button[data-capture="snapshot"]').click();
    await flushMicrotasks();
    const snapUrl = env.createdBlobUrls[0].url;
    assert.equal(env.rootEl.querySelector('.media-save-banner').hidden, false);

    // Forbidden WS message hides capture controls and destroys banner (revoking blob URL).
    const ws = env.wsInstances[0];
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();
    ws.emit('message', { data: JSON.stringify({ type: 'error', message: 'forbidden' }) });
    await flushMicrotasks();

    assert.equal(env.rootEl.querySelector('.capture-controls').hidden, true);
    assert.equal(env.rootEl.querySelector('.media-save-banner').hidden, true);
    assert.ok(env.revokedBlobUrls.includes(snapUrl));
  } finally {
    view.unmount();
  }
});

// --- 17. Playback View Snapshot & Server-Side Recording Tests ---

test('mountPlaybackView supports paused snapshot, speed-coupled mode selector, playing-only record button, auto-finalize, WS disconnect hint, and teardown', async t => {
  const fixedDayStart = Math.floor(new Date(2026, 11, 29, 0, 0, 0).getTime() / 1000);
  const eventStart = fixedDayStart + 3600; // 01:00:00
  const eventEnd = fixedDayStart + 3900; // 01:05:00

  const env = installScopedBrowserEnv(t, {
    canShare: () => true,
    share: async () => {},
    onFetch: async url => {
      if (url.startsWith('api/playback/dates?')) {
        return { status: 200, ok: true, json: async () => ({ dates: ['20261229'] }) };
      }
      if (url.startsWith('api/playback/events?')) {
        return {
          status: 200,
          ok: true,
          json: async () => ({ events: [{ start: eventStart, end: eventEnd, type: 26 }] }),
        };
      }
      return { status: 200, ok: true, json: async () => ({}) };
    },
  });

  const appCtx = makeLiveAppCtx({ ptz: false, talk: false, playback: true });
  const view = mountPlaybackView(env.rootEl, { src: 'front', microphone: false }, appCtx);
  try {
    await flushMicrotasks(12);

    const snapshotBtn = env.rootEl.querySelector('button[data-capture="snapshot"]');
    const recordModeEl = env.rootEl.querySelector('.record-mode-select');
    const audioOnlyOpt = recordModeEl.children.find(opt => opt.value === 'audio_only');
    const recordBtn = env.rootEl.querySelector('button[data-capture="record"]');
    const captureHintEl = env.rootEl.querySelector('.capture-hint');
    const bannerEl = env.rootEl.querySelector('.media-save-banner');
    const videoEl = env.rootEl.querySelector('video');
    const playPauseBtn = env.rootEl.querySelector('.ctrl-btn-play');
    const scale2xBtn = env.rootEl.querySelector('button[data-scale="2/1"]');
    const scale1xBtn = env.rootEl.querySelector('button[data-scale="1/1"]');

    assert.ok(snapshotBtn && recordModeEl && audioOnlyOpt && recordBtn && captureHintEl && bannerEl);

    // Record button is disabled while idle.
    assert.equal(recordBtn.disabled, true);
    assert.equal(audioOnlyOpt.disabled, false);

    // Switching speed to 2x disables 仅音频 and auto-switches audio_only -> video_only.
    recordModeEl.value = 'audio_only';
    scale2xBtn.click();
    assert.equal(audioOnlyOpt.disabled, true);
    assert.equal(recordModeEl.value, 'video_only');

    // Switching back to 1x re-enables 仅音频.
    scale1xBtn.click();
    assert.equal(audioOnlyOpt.disabled, false);

    // Start playback -> connect WS -> negotiate WebRTC answer -> playback/state: playing.
    playPauseBtn.click();
    await flushMicrotasks();
    const ws = env.wsInstances[0];
    assert.ok(ws);
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();
    ws.emit('message', { data: JSON.stringify({ type: 'webrtc/answer', sdp: 'v=0\r\n' }) });
    await flushMicrotasks();

    const playSent = JSON.parse(ws.sent[ws.sent.length - 1]);
    assert.equal(playSent.type, 'playback/play');

    ws.emit('message', {
      data: JSON.stringify({
        type: 'playback/state',
        state: 'playing',
        scale: '1/1',
        time: eventStart + 30,
        gen: playSent.gen,
      }),
    });
    assert.equal(recordBtn.disabled, false, 'record button must be enabled while playing');

    // Start recording while playing.
    recordModeEl.value = 'both';
    recordBtn.click();
    assert.deepEqual(JSON.parse(ws.sent[ws.sent.length - 1]), { type: 'record/start', mode: 'both' });

    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'waiting_keyframe', mode: 'both' }),
    });
    assert.equal(recordBtn.dataset.state, 'waiting_keyframe');
    assert.equal(recordModeEl.disabled, true);

    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'both' }),
    });
    assert.equal(recordBtn.dataset.state, 'recording');

    // Pause playback -> server auto-finalizes over still-open WS (finalizing -> ready).
    playPauseBtn.click();
    assert.equal(recordBtn.dataset.state, 'recording', 'local pause must let server record/state drive finalize');
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'finalizing', mode: 'both' }),
    });
    assert.equal(recordBtn.dataset.state, 'finalizing');
    assert.equal(recordBtn.disabled, true);

    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'ready',
        mode: 'both',
        id: '22222222222222222222222222222222',
        filename: 'front_playback_20261229_010030.mp4',
        mime_type: 'video/mp4',
        duration_ms: 9000,
        bytes: 2 * 1024 * 1024,
        expires_at: fixedDayStart + 5400,
      }),
    });
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(recordBtn.disabled, true, 'record button returns to disabled while paused');
    assert.equal(bannerEl.hidden, false);
    assert.match(bannerEl.querySelector('.media-save-summary').textContent, /^录像已就绪 · 00:09 · 2\.0 MB/);

    // Snapshot while paused on a decoded frame uses playheadSec for filename!
    videoEl.readyState = 4;
    videoEl.videoWidth = 2880;
    videoEl.videoHeight = 1620;
    snapshotBtn.click();
    await flushMicrotasks();
    assert.equal(bannerEl.hidden, false);
    assert.equal(bannerEl.querySelector('.media-save-summary').textContent, '截图已就绪 · 2880×1620');
    const snapDownloadBtn = bannerEl.querySelectorAll('.media-save-btn')[1];
    snapDownloadBtn.click();
    assert.equal(env.downloadClicks[0].download, 'front_playback_20261229_010030.jpg');

    // Resume playing, start a recording, then drop WS -> 连接中断，录制已取消 hint while keeping banner intact.
    ws.emit('message', {
      data: JSON.stringify({
        type: 'playback/state',
        state: 'playing',
        scale: '1/1',
        time: eventStart + 40,
        gen: playSent.gen + 1,
      }),
    });
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'video_only' }),
    });
    ws.readyState = env.FakeWebSocket.CLOSED;
    ws.emit('close');
    await flushMicrotasks();
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(captureHintEl.textContent, '连接中断，录制已取消');
    assert.equal(bannerEl.hidden, false, 'ready banner stays visible after WS disconnect');

    // Unmount destroys banner and revokes snapshot blob URL.
    const snapBlobUrl = env.createdBlobUrls[0].url;
    view.unmount();
    assert.equal(bannerEl.hidden, true);
    assert.ok(env.revokedBlobUrls.includes(snapBlobUrl));
  } finally {
    view.unmount();
  }
});

test('mountLiveView recording elapsed timer ticks MM:SS and cleans up on ready and unmount', async t => {
  t.mock.timers.enable({ apis: ['setInterval', 'Date'], now: 1_700_000_000_000 });
  const env = installScopedBrowserEnv(t);
  const appCtx = makeLiveAppCtx({ ptz: false, talk: false });

  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();
    const ws = env.wsInstances[0];
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();

    const recordBtn = env.rootEl.querySelector('button[data-capture="record"]');
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'both', duration_ms: 0 }),
    });
    assert.equal(recordBtn.textContent, '停止 00:00');

    t.mock.timers.tick(1000);
    assert.equal(recordBtn.textContent, '停止 00:01');

    t.mock.timers.tick(2000);
    assert.equal(recordBtn.textContent, '停止 00:03');

    // Transition to ready clears interval cleanly (further ticks do not revert button label).
    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'ready',
        mode: 'both',
        id: '33333333333333333333333333333333',
        filename: 'cam1_live_20261229_100000.mp4',
        mime_type: 'video/mp4',
        duration_ms: 3000,
        bytes: 65536,
      }),
    });
    assert.equal(recordBtn.textContent, '录像');
    t.mock.timers.tick(5000);
    assert.equal(recordBtn.textContent, '录像');
  } finally {
    view.unmount();
  }
});

test('mountPlaybackView handles 4x audio_only auto-switch, finished auto-finalize, and forbidden teardown', async t => {
  const fixedDayStart = Math.floor(new Date(2026, 11, 29, 0, 0, 0).getTime() / 1000);
  const eventStart = fixedDayStart + 7200;
  const eventEnd = fixedDayStart + 7500;

  const env = installScopedBrowserEnv(t, {
    onFetch: async url => {
      if (url.startsWith('api/playback/dates?')) {
        return { status: 200, ok: true, json: async () => ({ dates: ['20261229'] }) };
      }
      if (url.startsWith('api/playback/events?')) {
        return {
          status: 200,
          ok: true,
          json: async () => ({ events: [{ start: eventStart, end: eventEnd, type: 1 }] }),
        };
      }
      return { status: 200, ok: true, json: async () => ({}) };
    },
  });

  const appCtx = makeLiveAppCtx({ ptz: false, talk: false, playback: true });
  const view = mountPlaybackView(env.rootEl, { src: 'yard', microphone: false }, appCtx);
  try {
    await flushMicrotasks(12);

    const recordModeEl = env.rootEl.querySelector('.record-mode-select');
    const audioOnlyOpt = recordModeEl.children.find(opt => opt.value === 'audio_only');
    const recordBtn = env.rootEl.querySelector('button[data-capture="record"]');
    const snapshotBtn = env.rootEl.querySelector('button[data-capture="snapshot"]');
    const bannerEl = env.rootEl.querySelector('.media-save-banner');
    const scale4xBtn = env.rootEl.querySelector('button[data-scale="4/1"]');
    const playPauseBtn = env.rootEl.querySelector('.ctrl-btn-play');
    const videoEl = env.rootEl.querySelector('video');

    // 4x speed disables 仅音频 and switches audio_only -> video_only.
    recordModeEl.value = 'audio_only';
    scale4xBtn.click();
    assert.equal(audioOnlyOpt.disabled, true);
    assert.equal(recordModeEl.value, 'video_only');

    // Start playback & connect WS.
    playPauseBtn.click();
    await flushMicrotasks();
    const ws = env.wsInstances[0];
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();
    ws.emit('message', { data: JSON.stringify({ type: 'webrtc/answer', sdp: 'v=0\r\n' }) });
    await flushMicrotasks();
    const playSent = JSON.parse(ws.sent[ws.sent.length - 1]);

    ws.emit('message', {
      data: JSON.stringify({ type: 'playback/state', state: 'playing', scale: '4/1', time: eventStart, gen: playSent.gen }),
    });
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'video_only' }),
    });
    // Server emits finished + finalizing + ready -> banner shown, record button disabled.
    ws.emit('message', {
      data: JSON.stringify({ type: 'playback/state', state: 'finished', scale: '4/1', time: eventEnd, gen: playSent.gen }),
    });
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'finalizing', mode: 'video_only' }),
    });
    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'ready',
        mode: 'video_only',
        id: '44444444444444444444444444444444',
        filename: 'yard_playback_20261229_020000.mp4',
        mime_type: 'video/mp4',
        duration_ms: 4000,
        bytes: 512 * 1024,
      }),
    });
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(recordBtn.disabled, true);
    assert.equal(bannerEl.hidden, false);

    // Take a snapshot so we also verify forbidden revokes blobUrl and disables all capture controls.
    videoEl.readyState = 4;
    videoEl.videoWidth = 1920;
    videoEl.videoHeight = 1080;
    snapshotBtn.click();
    await flushMicrotasks();
    const snapUrl = env.createdBlobUrls[0].url;
    assert.equal(bannerEl.hidden, false);

    ws.emit('message', { data: JSON.stringify({ type: 'error', message: 'forbidden' }) });
    await flushMicrotasks();
    assert.equal(bannerEl.hidden, true);
    assert.equal(snapshotBtn.disabled, true);
    assert.equal(recordBtn.disabled, true);
    assert.equal(recordModeEl.disabled, true);
    assert.ok(env.revokedBlobUrls.includes(snapUrl));
    assert.equal(appCtx.forbiddenReasons.length, 1);
  } finally {
    view.unmount();
  }
});


// --- 18. Review Regression Tests: Double-Tap Guards, Already-Active Error, & pagehide Cleanup ---

test('createMediaSaveBanner guards synchronous Share against rapid double-tap and supports abortShare()', async t => {
  const shareDefs = [];
  let fetchResponder = null;
  const env = installScopedBrowserEnv(t, {
    canShare: () => true,
    share: () => {
      const d = deferred();
      shareDefs.push(d);
      return d.promise;
    },
    onFetch: (url, init) => fetchResponder(url, init),
  });

  const banner = createMediaSaveBanner();
  const snapFile = new File([new Uint8Array([1, 2])], 'cam1_live_20261229_100000.jpg', { type: 'image/jpeg' });
  const snapUrl = URL.createObjectURL(snapFile);
  banner.showSnapshot({
    file: snapFile,
    blobUrl: snapUrl,
    filename: snapFile.name,
    width: 1920,
    height: 1080,
    bytes: 2,
  });

  const shareBtn = banner.el.querySelector('.media-save-btn-primary');

  // First tap calls navigator.share synchronously and locks shareBtn against rapid double-tap.
  shareBtn.click();
  assert.equal(shareDefs.length, 1);
  assert.equal(shareBtn.disabled, true);
  shareBtn.click();
  shareBtn.dispatchEvent({ type: 'click', target: shareBtn });
  assert.equal(shareDefs.length, 1, 'rapid double-tap while share promise is pending must not re-invoke navigator.share');

  shareDefs[0].resolve();
  await flushMicrotasks();
  assert.equal(shareBtn.disabled, false);

  // Subsequent tap after completion succeeds.
  shareBtn.click();
  assert.equal(shareDefs.length, 2);
  shareDefs[1].resolve();
  await flushMicrotasks();
  assert.equal(shareBtn.disabled, false);

  // abortShare() aborts in-flight recording fetch and restores 分享 / 保存 while keeping banner visible.
  banner.showRecording({
    id: '55555555555555555555555555555555',
    filename: 'cam1_live_20261229_100100.mp4',
    mimeType: 'video/mp4',
    mode: 'both',
    durationMs: 6000,
    bytes: 1024 * 1024,
  });
  const hangingFetch = deferred();
  let fetchSignal = null;
  fetchResponder = (_url, init) => {
    fetchSignal = init.signal;
    return hangingFetch.promise;
  };
  shareBtn.click();
  assert.equal(shareBtn.disabled, true);
  assert.equal(shareBtn.textContent, '准备分享中…');
  assert.equal(fetchSignal.aborted, false);

  banner.abortShare();
  assert.equal(fetchSignal.aborted, true);
  assert.equal(shareBtn.disabled, false);
  assert.equal(shareBtn.textContent, '分享 / 保存');
  assert.equal(banner.el.hidden, false, 'abortShare must keep ready banner intact');

  // If cachedFile is already set (after NotAllowedError), abortShare() restores 点此弹出分享.
  fetchResponder = async () => ({
    status: 200,
    ok: true,
    blob: async () => new Blob([new Uint8Array([1, 2, 3])], { type: 'video/mp4' }),
  });
  shareBtn.click();
  await flushMicrotasks();
  const notAllowed = new Error('not allowed');
  notAllowed.name = 'NotAllowedError';
  shareDefs[2].reject(notAllowed);
  await flushMicrotasks();
  assert.equal(shareBtn.textContent, '点此弹出分享');

  // Start cached retry share, then call abortShare() while share promise is pending.
  shareBtn.click();
  assert.equal(shareBtn.disabled, true);
  banner.abortShare();
  assert.equal(shareBtn.disabled, false);
  assert.equal(shareBtn.textContent, '点此弹出分享');
  assert.equal(banner.el.hidden, false);

  banner.destroy();
  assert.ok(env.revokedBlobUrls.includes(snapUrl));
});

test('mountLiveView prevents duplicate record/start double-tap, preserves active recording on already-in-progress error, and cleans up on pagehide', async t => {
  t.mock.timers.enable({ apis: ['setInterval', 'Date'], now: 1_700_000_000_000 });
  let fetchSignal = null;
  const env = installScopedBrowserEnv(t, {
    canShare: () => true,
    share: async () => {},
    onFetch: (_url, init) => {
      fetchSignal = init?.signal || null;
      return deferred().promise;
    },
  });
  const appCtx = makeLiveAppCtx({ ptz: false, talk: false });

  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();
    const ws = env.wsInstances[0];
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();

    const recordBtn = env.rootEl.querySelector('button[data-capture="record"]');
    const recordModeEl = env.rootEl.querySelector('.record-mode-select');
    const captureHintEl = env.rootEl.querySelector('.capture-hint');
    const bannerEl = env.rootEl.querySelector('.media-save-banner');
    const videoEl = env.rootEl.querySelector('video');

    // Rapid double-tap sends only ONE record/start and synchronously locks UI in 'starting'.
    const sentBefore = ws.sent.length;
    recordBtn.click();
    assert.equal(recordBtn.dataset.state, 'starting');
    assert.equal(recordBtn.disabled, true);
    assert.equal(recordBtn.textContent, '请求录制…');
    assert.equal(recordModeEl.disabled, true);
    recordBtn.click();
    recordBtn.dispatchEvent({ type: 'click', target: recordBtn });
    const startFrames = ws.sent.slice(sentBefore).map(s => JSON.parse(s)).filter(m => m.type === 'record/start');
    assert.equal(startFrames.length, 1, 'rapid double-tap must emit only one record/start');

    // Enter recording state -> timer runs.
    ws.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'both', duration_ms: 0 }),
    });
    assert.equal(recordBtn.dataset.state, 'recording');
    assert.equal(recordBtn.textContent, '停止 00:00');

    // Receiving 'already in progress' error while recording shows hint WITHOUT resetting state or stopping timer!
    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'error',
        mode: 'audio_only',
        error: 'recording already in progress',
      }),
    });
    assert.equal(captureHintEl.textContent, '已有录制正在进行');
    assert.equal(recordBtn.dataset.state, 'recording');
    assert.equal(recordModeEl.disabled, true);
    t.mock.timers.tick(2000);
    assert.equal(recordBtn.textContent, '停止 00:02', 'timer must continue ticking after already-in-progress error');

    // Finish recording -> banner visible -> trigger share fetch -> persisted pagehide aborts share but preserves banner.
    ws.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'ready',
        mode: 'both',
        id: '66666666666666666666666666666666',
        filename: 'cam1_live_20261229_100200.mp4',
        mime_type: 'video/mp4',
        duration_ms: 2000,
        bytes: 204800,
      }),
    });
    const shareBtn = bannerEl.querySelector('.media-save-btn-primary');
    shareBtn.click();
    assert.equal(fetchSignal.aborted, false);

    env.win.dispatch('pagehide', { persisted: true });
    assert.equal(fetchSignal.aborted, true, 'persisted pagehide must abort in-flight share');
    assert.equal(bannerEl.hidden, false, 'persisted pagehide must keep ready banner intact');
    assert.equal(shareBtn.disabled, false);
    assert.equal(shareBtn.textContent, '分享 / 保存');

    // Take a snapshot, then non-persisted pagehide destroys banner and revokes blob URL.
    videoEl.readyState = 4;
    videoEl.videoWidth = 1280;
    videoEl.videoHeight = 720;
    env.rootEl.querySelector('button[data-capture="snapshot"]').click();
    await flushMicrotasks();
    const snapUrl = env.createdBlobUrls[0].url;
    assert.equal(bannerEl.hidden, false);

    env.win.dispatch('pagehide', { persisted: false });
    assert.equal(bannerEl.hidden, true, 'non-persisted pagehide must destroy banner');
    assert.ok(env.revokedBlobUrls.includes(snapUrl), 'non-persisted pagehide must revoke snapshot blobUrl');
  } finally {
    view.unmount();
  }
});

test('mountPlaybackView prevents duplicate record/start double-tap, preserves active recording on already-in-progress error, and cleans up on pagehide', async t => {
  const fixedDayStart = Math.floor(new Date(2026, 11, 29, 0, 0, 0).getTime() / 1000);
  const eventStart = fixedDayStart + 3600;
  const eventEnd = fixedDayStart + 3900;
  let shareFetchSignal = null;

  const env = installScopedBrowserEnv(t, {
    canShare: () => true,
    share: async () => {},
    onFetch: (url, init) => {
      if (url.startsWith('api/playback/dates?')) {
        return Promise.resolve({ status: 200, ok: true, json: async () => ({ dates: ['20261229'] }) });
      }
      if (url.startsWith('api/playback/events?')) {
        return Promise.resolve({
          status: 200,
          ok: true,
          json: async () => ({ events: [{ start: eventStart, end: eventEnd, type: 26 }] }),
        });
      }
      if (url.startsWith('api/recordings/')) {
        shareFetchSignal = init?.signal || null;
        return deferred().promise;
      }
      return Promise.resolve({ status: 200, ok: true, json: async () => ({}) });
    },
  });

  const appCtx = makeLiveAppCtx({ ptz: false, talk: false, playback: true });
  const view = mountPlaybackView(env.rootEl, { src: 'front', microphone: false }, appCtx);
  try {
    await flushMicrotasks(12);
    const playPauseBtn = env.rootEl.querySelector('.ctrl-btn-play');
    const recordBtn = env.rootEl.querySelector('button[data-capture="record"]');
    const recordModeEl = env.rootEl.querySelector('.record-mode-select');
    const captureHintEl = env.rootEl.querySelector('.capture-hint');
    const bannerEl = env.rootEl.querySelector('.media-save-banner');
    const videoEl = env.rootEl.querySelector('video');

    playPauseBtn.click();
    await flushMicrotasks();
    const ws = env.wsInstances[0];
    ws.readyState = env.FakeWebSocket.OPEN;
    ws.emit('open');
    await flushMicrotasks();
    ws.emit('message', { data: JSON.stringify({ type: 'webrtc/answer', sdp: 'v=0\r\n' }) });
    await flushMicrotasks();
    const playSent = JSON.parse(ws.sent[ws.sent.length - 1]);
    ws.emit('message', {
      data: JSON.stringify({ type: 'playback/state', state: 'playing', scale: '1/1', time: eventStart, gen: playSent.gen }),
    });

    // Rapid double-tap on recordBtn sends only one record/start and enters 'starting'.
    const sentBefore = ws.sent.length;
    recordBtn.click();
    assert.equal(recordBtn.dataset.state, 'starting');
    assert.equal(recordBtn.disabled, true);
    assert.equal(recordModeEl.disabled, true);
    recordBtn.click();
    recordBtn.dispatchEvent({ type: 'click', target: recordBtn });
    const startFrames = ws.sent.slice(sentBefore).map(s => JSON.parse(s)).filter(m => m.type === 'record/start');
    assert.equal(startFrames.length, 1);

    // WS disconnect while in 'starting' resets to idle and displays 连接中断，录制已取消.
    ws.readyState = env.FakeWebSocket.CLOSED;
    ws.emit('close');
    await flushMicrotasks();
    assert.equal(recordBtn.dataset.state, 'idle');
    assert.equal(captureHintEl.textContent, '连接中断，录制已取消');

    // Reconnect and start playing again, verify already-in-progress error preserves active state.
    playPauseBtn.click();
    await flushMicrotasks();
    const ws2 = env.wsInstances[1];
    ws2.readyState = env.FakeWebSocket.OPEN;
    ws2.emit('open');
    await flushMicrotasks();
    ws2.emit('message', { data: JSON.stringify({ type: 'webrtc/answer', sdp: 'v=0\r\n' }) });
    await flushMicrotasks();
    const playSent2 = JSON.parse(ws2.sent[ws2.sent.length - 1]);
    ws2.emit('message', {
      data: JSON.stringify({ type: 'playback/state', state: 'playing', scale: '1/1', time: eventStart + 10, gen: playSent2.gen }),
    });
    ws2.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'recording', mode: 'both' }),
    });
    ws2.emit('message', {
      data: JSON.stringify({ type: 'record/state', state: 'error', error: 'recording already in progress' }),
    });
    assert.equal(recordBtn.dataset.state, 'recording');
    assert.equal(captureHintEl.textContent, '已有录制正在进行');

    // Ready banner -> share fetch -> persisted pagehide aborts share and keeps banner.
    ws2.emit('message', {
      data: JSON.stringify({
        type: 'record/state',
        state: 'ready',
        mode: 'both',
        id: '77777777777777777777777777777777',
        filename: 'front_playback_20261229_010010.mp4',
        mime_type: 'video/mp4',
        duration_ms: 4000,
        bytes: 512000,
      }),
    });
    const shareBtn = bannerEl.querySelector('.media-save-btn-primary');
    shareBtn.click();
    assert.equal(shareFetchSignal.aborted, false);
    env.win.dispatch('pagehide', { persisted: true });
    assert.equal(shareFetchSignal.aborted, true);
    assert.equal(bannerEl.hidden, false);
    assert.equal(shareBtn.disabled, false);
    assert.equal(shareBtn.textContent, '分享 / 保存');

    // Non-persisted pagehide destroys snapshot banner and revokes blob URL.
    videoEl.readyState = 4;
    videoEl.videoWidth = 1280;
    videoEl.videoHeight = 720;
    env.rootEl.querySelector('button[data-capture="snapshot"]').click();
    await flushMicrotasks();
    const snapUrl = env.createdBlobUrls[0].url;
    env.win.dispatch('pagehide', { persisted: false });
    assert.equal(bannerEl.hidden, true);
    assert.ok(env.revokedBlobUrls.includes(snapUrl));
  } finally {
    view.unmount();
  }
});


// --- 19. Lens Mask: parseMaskPayload, Home Page, Bottom Batch Bar, & Live View ---

test('parseMaskPayload strictly requires boolean enabled and never coerces truthy/falsy values', () => {
  assert.deepEqual(parseMaskPayload({ enabled: true }), { enabled: true });
  assert.deepEqual(parseMaskPayload({ enabled: false }), { enabled: false });
  assert.deepEqual(parseMaskPayload({ enabled: true, extra: 'ignored' }), { enabled: true });

  for (const bad of [
    null,
    undefined,
    true,
    false,
    'true',
    123,
    {},
    { enabled: null },
    { enabled: undefined },
    { enabled: 'true' },
    { enabled: 'false' },
    { enabled: 'on' },
    { enabled: 'off' },
    { enabled: 1 },
    { enabled: 0 },
  ]) {
    assert.equal(parseMaskPayload(bad), null, `expected null for ${JSON.stringify(bad)}`);
  }
});

function makeDefaultHomeApp(t, opts = {}) {
  const env = installScopedBrowserEnv(t, { onFetch: opts.onFetch });
  const loc = { hash: opts.initialHash ?? '#/', href: 'https://cam.example/' };
  const hist = {
    pushState(_s, _t, url) {
      loc.hash = url;
    },
    replaceState(_s, _t, url) {
      loc.hash = url;
    },
  };
  let fetchStreamsCalls = 0;
  let fetchIceCalls = 0;
  let importLiveCalls = 0;
  let importPlaybackCalls = 0;

  const defaultStreams = opts.streamsData ?? {
    auth_enabled: true,
    username: 'admin',
    permissions: { live: true, talk: true, ptz: true, playback: true, mask: true },
    cameras: {
      cam1: { talk: true, ptz: true, playback: true },
      cam2: { talk: false, ptz: false, playback: true },
    },
  };

  const fetchStreams =
    opts.fetchStreams ||
    (async () => {
      fetchStreamsCalls += 1;
      return { status: 200, ok: true, data: structuredClone(defaultStreams) };
    });

  const fetchIce =
    opts.fetchIce ||
    (async () => {
      fetchIceCalls += 1;
      return { status: 200, ok: true, data: [] };
    });

  const importLive =
    opts.importLive ||
    (async () => {
      importLiveCalls += 1;
      return { mountLiveView() { return { unmount() {} }; } };
    });

  const importPlayback =
    opts.importPlayback ||
    (async () => {
      importPlaybackCalls += 1;
      return { mountPlaybackView() { return { unmount() {} }; } };
    });

  const controller = createAppController({
    rootEl: env.rootEl,
    fetchStreams,
    fetchIce,
    importLive,
    importPlayback,
    storage: makeMemoryStorage(),
    location: loc,
    history: hist,
    window: env.win,
    document: env.doc,
  });

  t.after(() => {
    controller.destroy();
  });

  return {
    env,
    loc,
    controller,
    get fetchStreamsCalls() { return fetchStreamsCalls; },
    get fetchIceCalls() { return fetchIceCalls; },
    get importLiveCalls() { return importLiveCalls; },
    get importPlaybackCalls() { return importPlaybackCalls; },
  };
}

test('Home Page renders camera cards and bottom batch bar for mask-only user with zero live/playback/ICE loads', async t => {
  const h = makeDefaultHomeApp(t, {
    streamsData: {
      auth_enabled: true,
      username: 'masker',
      permissions: { live: false, talk: false, ptz: false, playback: false, mask: true },
      cameras: {
        '客厅': { talk: false, ptz: false, playback: false },
        '玄关': { talk: false, ptz: false, playback: false },
      },
    },
    onFetch: async url => {
      if (url === 'api/lens-mask?src=' + encodeURIComponent('客厅')) {
        return { status: 200, ok: true, json: async () => ({ enabled: false }) };
      }
      if (url === 'api/lens-mask?src=' + encodeURIComponent('玄关')) {
        return { status: 200, ok: true, json: async () => ({ enabled: true }) };
      }
      return { status: 404, ok: false };
    },
  });

  h.controller.start();
  await flushMicrotasks(12);

  assert.equal(h.importLiveCalls, 0, 'mask-only user must not import live_view.js');
  assert.equal(h.importPlaybackCalls, 0, 'mask-only user must not import playback_view.js');
  assert.equal(h.fetchIceCalls, 0, 'mask-only user must not fetch ICE servers');

  const wrapEl = h.env.rootEl.querySelector('.wrap');
  const listEl = h.env.rootEl.querySelector('.list');
  const batchBarEl = h.env.rootEl.querySelector('.mask-batch-bar');
  assert.ok(wrapEl && listEl && batchBarEl);
  assert.equal(wrapEl.children[wrapEl.children.length - 1], batchBarEl, 'batch bar must be strictly last child of .wrap');
  assert.equal(wrapEl.children[wrapEl.children.length - 2], listEl, 'batch bar must sit immediately after .list');

  const cards = h.env.rootEl.querySelectorAll('.card');
  assert.equal(cards.length, 2);
  assert.equal(h.env.rootEl.querySelectorAll('.actions').length, 0, 'mask-only cards must omit empty .actions');
  assert.equal(h.env.rootEl.querySelectorAll('.btn').length, 0, 'mask-only cards must have zero 查看/对讲/回放 buttons');
  assert.equal(h.env.rootEl.querySelector('.status'), null, 'must not show 无权限访问');

  const btn1 = h.env.rootEl.querySelector('button[data-mask-cam="客厅"]');
  const btn2 = h.env.rootEl.querySelector('button[data-mask-cam="玄关"]');
  assert.equal(btn1.dataset.state, 'off');
  assert.equal(btn1.textContent, '镜头已开');
  assert.equal(btn1.getAttribute('aria-pressed'), 'false');
  assert.equal(btn2.dataset.state, 'on');
  assert.equal(btn2.textContent, '已遮蔽');
  assert.equal(btn2.getAttribute('aria-pressed'), 'true');
});

test('Home Page shows 无权限访问 when live, playback, and mask are all false, and read-only badge when mask is false', async t => {
  await t.test('no_permissions_shows_forbidden_message', async st => {
    const h = makeDefaultHomeApp(st, {
      streamsData: {
        auth_enabled: true,
        username: 'nobody',
        permissions: { live: false, talk: false, ptz: false, playback: false, mask: false },
        cameras: { cam1: { talk: false, ptz: false, playback: false } },
      },
    });
    h.controller.start();
    await flushMicrotasks();

    assert.equal(h.env.rootEl.querySelector('.status').textContent, '无权限访问');
    assert.equal(h.env.rootEl.querySelectorAll('.card').length, 0);
    assert.equal(h.env.rootEl.querySelector('.mask-batch-bar'), null);
    assert.equal(h.env.fetchCalls.length, 0, 'must not fetch lens-mask when user has no permissions');
  });

  await t.test('non_mask_user_gets_readonly_badge_only_when_masked', async st => {
    const h = makeDefaultHomeApp(st, {
      streamsData: {
        auth_enabled: true,
        username: 'viewer',
        permissions: { live: true, talk: false, ptz: false, playback: true, mask: false },
        cameras: {
          cam1: { talk: false, ptz: false, playback: true },
          cam2: { talk: false, ptz: false, playback: true },
          cam3: { talk: false, ptz: false, playback: true },
        },
      },
      onFetch: async url => {
        if (url === 'api/lens-mask?src=cam1') {
          return { status: 200, ok: true, json: async () => ({ enabled: true }) };
        }
        if (url === 'api/lens-mask?src=cam2') {
          return { status: 200, ok: true, json: async () => ({ enabled: false }) };
        }
        return { status: 502, ok: false };
      },
    });
    h.controller.start();
    await flushMicrotasks(12);

    assert.equal(h.env.rootEl.querySelectorAll('.mask-toggle-btn').length, 0, 'non-mask user must have zero toggle buttons');
    assert.equal(h.env.rootEl.querySelector('.mask-batch-bar'), null, 'non-mask user must have zero batch bar');

    const badges = h.env.rootEl.querySelectorAll('.mask-status-badge');
    assert.equal(badges.length, 3);
    assert.equal(badges[0].hidden, false, 'masked cam1 shows 已遮蔽 badge');
    assert.equal(badges[0].textContent, '已遮蔽');
    assert.equal(badges[1].hidden, true, 'unmasked cam2 keeps badge hidden');
    assert.equal(badges[2].hidden, true, 'unknown/502 cam3 keeps badge hidden');
  });
});

test('Home Page per-camera mask state machine handles loading, retry GET on error without blind POST, POST toggle, POST failure preserving state, and seq guard', async t => {
  const cam1Get1 = deferred();
  const cam2Get1 = deferred();
  let cam2GetCount = 0;
  let cam1PostCount = 0;
  let cam1GetCount = 0;
  const cam1RefreshGet = deferred();
  const cam1PostDef = deferred();

  const h = makeDefaultHomeApp(t, {
    streamsData: {
      auth_enabled: true,
      username: 'admin',
      permissions: { live: true, talk: false, ptz: false, playback: false, mask: true },
      cameras: {
        cam1: { talk: false, ptz: false, playback: false },
        cam2: { talk: false, ptz: false, playback: false },
      },
    },
    onFetch: async (url, init) => {
      if (url === 'api/lens-mask?src=cam1') {
        cam1GetCount += 1;
        return cam1GetCount === 1 ? cam1Get1.promise : cam1RefreshGet.promise;
      }
      if (url === 'api/lens-mask?src=cam2') {
        cam2GetCount += 1;
        if (cam2GetCount === 1) return cam2Get1.promise;
        return { status: 200, ok: true, json: async () => ({ enabled: true }) };
      }
      if (url === 'api/lens-mask' && init && init.method === 'POST') {
        const body = JSON.parse(init.body);
        if (body.name === 'cam1') {
          cam1PostCount += 1;
          if (cam1PostCount === 1) {
            return { status: 502, ok: false };
          }
          if (cam1PostCount === 2) {
            // Malformed non-boolean payload must fail closed and preserve state.
            return { status: 200, ok: true, json: async () => ({ enabled: 'true' }) };
          }
          return cam1PostDef.promise;
        }
      }
      return { status: 404, ok: false };
    },
  });

  h.controller.start();
  await flushMicrotasks();

  const btn1 = h.env.rootEl.querySelector('button[data-mask-cam="cam1"]');
  const btn2 = h.env.rootEl.querySelector('button[data-mask-cam="cam2"]');
  const err1 = h.env.rootEl.querySelectorAll('.card-mask-error')[0];

  // Initial GET in flight -> loading state.
  assert.equal(btn1.dataset.state, 'loading');
  assert.equal(btn1.textContent, '…');
  assert.equal(btn1.disabled, true);
  assert.equal(btn2.dataset.state, 'loading');
  assert.equal(btn2.disabled, true);

  // cam1 loads false; cam2 fails with malformed payload -> error state.
  cam1Get1.resolve({ status: 200, ok: true, json: async () => ({ enabled: false }) });
  cam2Get1.resolve({ status: 200, ok: true, json: async () => ({ enabled: 'on' }) });
  await flushMicrotasks();

  assert.equal(btn1.dataset.state, 'off');
  assert.equal(btn1.textContent, '镜头已开');
  assert.equal(btn1.getAttribute('aria-pressed'), 'false');
  assert.equal(btn1.disabled, false);

  assert.equal(btn2.dataset.state, 'error');
  assert.equal(btn2.textContent, '重试状态');
  assert.equal(btn2.disabled, false);

  // Clicking cam2 in error state MUST retry GET (never send POST!).
  const postsBeforeRetry = h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST').length;
  btn2.click();
  await flushMicrotasks();
  assert.equal(cam2GetCount, 2);
  assert.equal(h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST').length, postsBeforeRetry);
  assert.equal(btn2.dataset.state, 'on');
  assert.equal(btn2.textContent, '已遮蔽');

  // cam1 POST fails with 502 -> preserves prior enabled=false and shows inline error.
  btn1.click();
  await flushMicrotasks();
  assert.equal(btn1.dataset.state, 'off');
  assert.equal(btn1.textContent, '镜头已开');
  assert.equal(err1.hidden, false);
  assert.equal(err1.textContent, '切换失败，请重试');

  // cam1 POST returns malformed JSON { enabled: 'true' } -> preserves enabled=false and shows inline error.
  btn1.click();
  await flushMicrotasks();
  assert.equal(btn1.dataset.state, 'off');
  assert.equal(err1.hidden, false);
  assert.equal(err1.textContent, '切换失败，请重试');

  // Start a slow pageshow GET on cam1, then click cam1 POST -> POST supersedes slow GET via seq!
  h.env.win.dispatch('pageshow', { persisted: true });
  await flushMicrotasks();
  assert.equal(cam1GetCount, 2);

  btn1.click();
  cam1PostDef.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
  await flushMicrotasks();
  assert.equal(btn1.dataset.state, 'on');
  assert.equal(btn1.textContent, '已遮蔽');
  assert.equal(err1.hidden, true);

  // Stale slow GET now resolves with enabled=false -> MUST be ignored!
  cam1RefreshGet.resolve({ status: 200, ok: true, json: async () => ({ enabled: false }) });
  await flushMicrotasks();
  assert.equal(btn1.dataset.state, 'on', 'stale GET must not overwrite newer POST');
  assert.equal(btn1.textContent, '已遮蔽');
});

test('Home Page bottom batch bar enforces inline confirm, mutual exclusion with single-card POST, concurrent allSettled updates, and partial failure summary', async t => {
  const cam1PostDef = deferred();
  const batchCam1Def = deferred();
  const batchCam2Def = deferred();
  const batchCam3Def = deferred();
  let batchPhase = false;

  const h = makeDefaultHomeApp(t, {
    streamsData: {
      auth_enabled: true,
      username: 'admin',
      permissions: { live: true, talk: false, ptz: false, playback: false, mask: true },
      cameras: {
        cam1: { talk: false, ptz: false, playback: false },
        cam2: { talk: false, ptz: false, playback: false },
        cam3: { talk: false, ptz: false, playback: false },
      },
    },
    onFetch: async (url, init) => {
      if (url.startsWith('api/lens-mask?src=')) {
        return { status: 200, ok: true, json: async () => ({ enabled: false }) };
      }
      if (url === 'api/lens-mask' && init && init.method === 'POST') {
        const body = JSON.parse(init.body);
        if (!batchPhase && body.name === 'cam1') {
          return cam1PostDef.promise;
        }
        if (body.name === 'cam1') return batchCam1Def.promise;
        if (body.name === 'cam2') return batchCam2Def.promise;
        if (body.name === 'cam3') return batchCam3Def.promise;
      }
      return { status: 404, ok: false };
    },
  });

  h.controller.start();
  await flushMicrotasks(12);

  const btn1 = h.env.rootEl.querySelector('button[data-mask-cam="cam1"]');
  const btn2 = h.env.rootEl.querySelector('button[data-mask-cam="cam2"]');
  const btn3 = h.env.rootEl.querySelector('button[data-mask-cam="cam3"]');
  const batchOnBtn = h.env.rootEl.querySelector('button[data-mask-batch="on"]');
  const batchOffBtn = h.env.rootEl.querySelector('button[data-mask-batch="off"]');
  const confirmEl = h.env.rootEl.querySelector('.mask-batch-confirm');
  const confirmTextEl = h.env.rootEl.querySelector('.mask-batch-confirm-text');
  const confirmYesBtn = h.env.rootEl.querySelector('button[data-mask-confirm="yes"]');
  const confirmNoBtn = h.env.rootEl.querySelector('button[data-mask-confirm="no"]');
  const statusEl = h.env.rootEl.querySelector('.mask-batch-status');

  // Clicking 全部遮蔽 opens inline confirmation; 取消 closes without sending POST.
  batchOnBtn.click();
  assert.equal(confirmEl.hidden, false);
  assert.equal(confirmTextEl.textContent, '确认遮蔽全部 3 台摄像头？');
  confirmNoBtn.click();
  assert.equal(confirmEl.hidden, true);
  assert.equal(h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST').length, 0);

  // Mutual exclusion: while a single-card POST is in flight, batch buttons & confirm are disabled/blocked!
  batchOnBtn.click();
  assert.equal(confirmEl.hidden, false);
  btn1.click(); // starts single-card POST on cam1
  assert.equal(batchOnBtn.disabled, true);
  assert.equal(batchOffBtn.disabled, true);
  assert.equal(confirmYesBtn.disabled, true);
  // Programmatic dispatch on confirmYesBtn must still be blocked while single-card POST is in flight.
  const postsDuringSingle = h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST').length;
  confirmYesBtn.dispatchEvent({ type: 'click', target: confirmYesBtn });
  await flushMicrotasks();
  assert.equal(h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST').length, postsDuringSingle);

  // Resolve single-card POST -> batch buttons unlock.
  cam1PostDef.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
  await flushMicrotasks();
  assert.equal(btn1.dataset.state, 'on');
  assert.equal(batchOnBtn.disabled, false);
  assert.equal(confirmYesBtn.disabled, false);

  // Confirm batch 全部遮蔽 -> locks individual card buttons & fires all 3 POSTs concurrently.
  batchPhase = true;
  confirmYesBtn.click();
  assert.equal(confirmEl.hidden, true);
  assert.equal(btn1.disabled, true);
  assert.equal(btn2.disabled, true);
  assert.equal(btn3.disabled, true);
  assert.equal(batchOnBtn.disabled, true);
  assert.equal(batchOffBtn.disabled, true);

  // Clicking an individual card button while batchBusy is true is ignored.
  const batchPosts = h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST');
  assert.equal(batchPosts.length, 4); // 1 prior single + 3 concurrent batch POSTs
  btn2.dispatchEvent({ type: 'click', target: btn2 });
  assert.equal(h.env.fetchCalls.filter(c => c.init && c.init.method === 'POST').length, 4);

  // Resolve cam2 first -> cam2 updates immediately before cam1/cam3 finish!
  batchCam2Def.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
  await flushMicrotasks();
  assert.equal(btn2.dataset.state, 'on');
  assert.equal(btn2.disabled, true, 'cam2 stays locked until batch finishes');

  // Resolve cam1 ok, cam3 fails with 502 -> partial failure summary & cam3 preserves prior enabled=false.
  batchCam1Def.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
  batchCam3Def.resolve({ status: 502, ok: false });
  await flushMicrotasks(12);

  assert.equal(btn1.dataset.state, 'on');
  assert.equal(btn2.dataset.state, 'on');
  assert.equal(btn3.dataset.state, 'off', 'failing camera preserves prior state');
  assert.equal(h.env.rootEl.querySelectorAll('.card-mask-error')[2].textContent, '切换失败，请重试');
  assert.equal(statusEl.hidden, false);
  assert.equal(statusEl.textContent, '部分切换失败（2/3 成功）');
  assert.equal(btn1.disabled, false);
  assert.equal(batchOffBtn.disabled, false);
});

test('Home Page batch supersedes in-flight initial GETs via seq and reports full success for 全部开启', async t => {
  const slowGet1 = deferred();
  const slowGet2 = deferred();

  const h = makeDefaultHomeApp(t, {
    streamsData: {
      auth_enabled: true,
      username: 'admin',
      permissions: { live: false, talk: false, ptz: false, playback: false, mask: true },
      cameras: {
        cam1: { talk: false, ptz: false, playback: false },
        cam2: { talk: false, ptz: false, playback: false },
      },
    },
    onFetch: async (url, init) => {
      if (url === 'api/lens-mask?src=cam1') return slowGet1.promise;
      if (url === 'api/lens-mask?src=cam2') return slowGet2.promise;
      if (url === 'api/lens-mask' && init && init.method === 'POST') {
        const body = JSON.parse(init.body);
        return { status: 200, ok: true, json: async () => ({ enabled: body.enabled }) };
      }
      return { status: 404, ok: false };
    },
  });

  h.controller.start();
  await flushMicrotasks();

  // Initial GETs are still pending, yet batch 全部开启 is NOT blocked by read-only GETs.
  const batchOffBtn = h.env.rootEl.querySelector('button[data-mask-batch="off"]');
  assert.equal(batchOffBtn.disabled, false);
  batchOffBtn.click();
  assert.equal(h.env.rootEl.querySelector('.mask-batch-confirm-text').textContent, '确认开启全部 2 台摄像头？');
  h.env.rootEl.querySelector('button[data-mask-confirm="yes"]').click();
  await flushMicrotasks(12);

  assert.equal(h.env.rootEl.querySelector('.mask-batch-status').textContent, '已开启全部 2 台摄像头');
  const btn1 = h.env.rootEl.querySelector('button[data-mask-cam="cam1"]');
  const btn2 = h.env.rootEl.querySelector('button[data-mask-cam="cam2"]');
  assert.equal(btn1.dataset.state, 'off');
  assert.equal(btn2.dataset.state, 'off');

  // Stale initial GETs resolve with enabled=true -> MUST NOT overwrite batch result!
  slowGet1.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
  slowGet2.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
  await flushMicrotasks();
  assert.equal(btn1.dataset.state, 'off');
  assert.equal(btn2.dataset.state, 'off');
});

test('Home Page handles 401 redirect and 403 local hide + single deduplicated api/streams refresh', async t => {
  await t.test('401_redirects_to_login', async st => {
    const h = makeDefaultHomeApp(st, {
      onFetch: async () => ({ status: 401, ok: false }),
    });
    h.controller.start();
    await flushMicrotasks();
    assert.equal(h.loc.href, 'login');
  });

  await t.test('403_batch_hides_mask_controls_and_deduplicates_streams_refresh', async st => {
    const refreshDef = deferred();
    let streamsCall = 0;
    const h = makeDefaultHomeApp(st, {
      fetchStreams: async () => {
        streamsCall += 1;
        if (streamsCall === 1) {
          return {
            status: 200,
            ok: true,
            data: {
              auth_enabled: true,
              username: 'alice',
              permissions: { live: true, talk: false, ptz: false, playback: false, mask: true },
              cameras: {
                cam1: { talk: false, ptz: false, playback: false },
                cam2: { talk: false, ptz: false, playback: false },
              },
            },
          };
        }
        return refreshDef.promise;
      },
      onFetch: async (url, init) => {
        if (url.startsWith('api/lens-mask?src=')) {
          return { status: 200, ok: true, json: async () => ({ enabled: false }) };
        }
        if (url === 'api/lens-mask' && init && init.method === 'POST') {
          return { status: 403, ok: false };
        }
        return { status: 404, ok: false };
      },
    });

    h.controller.start();
    await flushMicrotasks(12);
    assert.equal(streamsCall, 1);

    // Batch POST triggers two concurrent 403 responses.
    h.env.rootEl.querySelector('button[data-mask-batch="on"]').click();
    h.env.rootEl.querySelector('button[data-mask-confirm="yes"]').click();
    await flushMicrotasks(12);

    // Immediately hidden/disabled locally AND only ONE api/streams refresh triggered!
    assert.equal(streamsCall, 2, 'concurrent 403 responses must trigger a single deduplicated api/streams refresh');
    assert.equal(h.env.rootEl.querySelector('.mask-batch-bar').hidden, true);
    for (const btn of h.env.rootEl.querySelectorAll('.mask-toggle-btn')) {
      assert.equal(btn.hidden, true);
      assert.equal(btn.disabled, true);
    }

    // Resolve refreshed api/streams with mask revoked and live remaining -> clean re-render without mask controls.
    refreshDef.resolve({
      status: 200,
      ok: true,
      data: {
        auth_enabled: true,
        username: 'alice',
        permissions: { live: true, talk: false, ptz: false, playback: false, mask: false },
        cameras: {
          cam1: { talk: false, ptz: false, playback: false },
          cam2: { talk: false, ptz: false, playback: false },
        },
      },
    });
    await flushMicrotasks(12);

    assert.equal(h.env.rootEl.querySelectorAll('.mask-toggle-btn').length, 0);
    assert.equal(h.env.rootEl.querySelector('.mask-batch-bar'), null);
    assert.equal(h.env.rootEl.querySelectorAll('.btn').length, 2, 'remaining live buttons preserved');
  });
});

test('Home Page lifecycle unmounts cleanly across background re-render, navigation, pagehide/pageshow, and destroy without leaking listeners', async t => {
  let streamsVersion = 1;
  let maskFetchCount = 0;
  let lastSignal = null;
  let postDef = null;

  const h = makeDefaultHomeApp(t, {
    fetchStreams: async () => ({
      status: 200,
      ok: true,
      data: {
        auth_enabled: true,
        username: streamsVersion === 1 ? 'alice' : 'alice_v2',
        permissions: { live: true, talk: false, ptz: false, playback: false, mask: true },
        cameras: {
          cam1: { talk: false, ptz: false, playback: false },
        },
      },
    }),
    onFetch: async (url, init) => {
      if (url === 'api/lens-mask?src=cam1') {
        maskFetchCount += 1;
        lastSignal = init.signal;
        return { status: 200, ok: true, json: async () => ({ enabled: maskFetchCount >= 2 }) };
      }
      if (url === 'api/lens-mask' && init && init.method === 'POST') {
        lastSignal = init.signal;
        postDef = deferred();
        return postDef.promise;
      }
      return { status: 404, ok: false };
    },
  });

  h.controller.start();
  await flushMicrotasks(12);
  assert.equal(h.env.windowListeners.get('pagehide')?.size, 1);
  assert.equal(h.env.windowListeners.get('pageshow')?.size, 1);
  assert.equal(maskFetchCount, 1);

  // Start an in-flight POST and open batch confirm, then dispatch pagehide -> aborts signal, resets locks, closes confirm!
  h.env.rootEl.querySelector('button[data-mask-batch="on"]').click();
  h.env.rootEl.querySelector('button[data-mask-cam="cam1"]').click();
  const inFlightSignal = lastSignal;
  assert.equal(inFlightSignal.aborted, false);
  assert.equal(h.env.rootEl.querySelector('button[data-mask-cam="cam1"]').disabled, true);

  h.env.win.dispatch('pagehide', { persisted: true });
  assert.equal(inFlightSignal.aborted, true, 'pagehide must abort in-flight mask requests');
  assert.equal(h.env.rootEl.querySelector('button[data-mask-cam="cam1"]').disabled, false, 'pagehide must reset busy locks');
  assert.equal(h.env.rootEl.querySelector('.mask-batch-confirm').hidden, true, 'pagehide must close open batch confirm');

  // Non-persisted pageshow does NOT re-fetch.
  h.env.win.dispatch('pageshow', { persisted: false });
  await flushMicrotasks();
  assert.equal(maskFetchCount, 1);

  // Persisted pageshow triggers fresh non-blocking GET with a fresh non-aborted signal!
  h.env.win.dispatch('pageshow', { persisted: true });
  await flushMicrotasks(12);
  assert.equal(maskFetchCount, 2);
  assert.equal(lastSignal.aborted, false, 'pageshow must use a fresh AbortController signal');
  assert.equal(h.env.rootEl.querySelector('button[data-mask-cam="cam1"]').dataset.state, 'on');

  // Navigate to Live -> Home unmounts (pagehide/pageshow listeners removed!).
  h.controller.navigate('#/live?src=cam1');
  await flushMicrotasks();
  assert.equal(h.env.windowListeners.get('pagehide')?.size || 0, 0);
  assert.equal(h.env.windowListeners.get('pageshow')?.size || 0, 0);

  // Return to Home with UNCHANGED streams -> background revalidation does NOT unmount/re-render Home.
  const countBeforeReturn = maskFetchCount;
  h.controller.navigate('#/');
  await flushMicrotasks(12);
  assert.equal(maskFetchCount, countBeforeReturn + 1, 'unchanged background streams must not trigger second Home mount');
  assert.equal(h.env.windowListeners.get('pagehide')?.size, 1);

  // Navigate to Live, bump streamsVersion, return to Home -> background revalidation unmounts old Home BEFORE rendering new Home!
  streamsVersion = 2;
  h.controller.navigate('#/live?src=cam1');
  await flushMicrotasks();
  h.controller.navigate('#/');
  const firstMountSignal = lastSignal;
  await flushMicrotasks(12);
  assert.equal(firstMountSignal.aborted, true, 'background re-render must unmount previous Home before mounting new Home');
  assert.equal(h.env.windowListeners.get('pagehide')?.size, 1, 'zero leaked pagehide listeners across background re-render');
  assert.equal(h.env.windowListeners.get('pageshow')?.size, 1, 'zero leaked pageshow listeners across background re-render');

  // destroy() unmounts Home cleanly.
  h.controller.destroy();
  assert.equal(h.env.windowListeners.get('pagehide')?.size || 0, 0);
  assert.equal(h.env.windowListeners.get('pageshow')?.size || 0, 0);
});

test('getCameraInfo returns an immutable shallow copy with mask permission without mutating streamsData.cameras', async () => {
  const rawCam = { talk: true, ptz: false, playback: true };
  const h = makeHarness({
    streamsData: {
      auth_enabled: true,
      username: 'u',
      permissions: { live: true, talk: true, ptz: false, playback: true, mask: true },
      cameras: { cam1: rawCam },
    },
  });
  h.controller.start();
  await flushMicrotasks();

  const ctx = h.homeRenders.at(-1).appCtx;
  const info = ctx.getCameraInfo('cam1');
  assert.deepEqual(info, { talk: true, ptz: false, playback: true, mask: true });
  assert.equal(Object.hasOwn(h.controller.getState().streamsData.cameras.cam1, 'mask'), false, 'streamsData.cameras[src] must not be mutated in place');

  info.talk = false;
  info.mask = false;
  assert.equal(h.controller.getState().streamsData.cameras.cam1.talk, true, 'mutating returned copy must not affect streamsData');
  assert.equal(ctx.getCameraInfo('__proto__'), null);
  assert.equal(ctx.getCameraInfo('constructor'), null);
  h.controller.destroy();
});

test('mountLiveView non-mask user hydrates GET api/lens-mask and sees read-only 镜头已遮蔽 overlay without unmuting video on tap', async t => {
  const env = installScopedBrowserEnv(t, {
    onFetch: async url => {
      if (url === 'api/lens-mask?src=cam1') {
        return { status: 200, ok: true, json: async () => ({ enabled: true }) };
      }
      return { status: 204, ok: true };
    },
  });
  const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: false });
  const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
  try {
    await flushMicrotasks();

    const maskBtn = env.rootEl.querySelector('.mask-btn');
    const overlay = env.rootEl.querySelector('.mask-overlay');
    const titleEl = env.rootEl.querySelector('.mask-overlay-title');
    const unmaskBtn = env.rootEl.querySelector('.mask-unmask-btn');
    const videoEl = env.rootEl.querySelector('video');

    assert.ok(maskBtn && overlay && titleEl && unmaskBtn);
    assert.equal(maskBtn.hidden, true, 'non-mask user must not see topbar .mask-btn');
    assert.equal(overlay.hidden, false, 'masked camera must show .mask-overlay for non-mask viewers');
    assert.equal(titleEl.textContent, '镜头已遮蔽');
    assert.equal(unmaskBtn.hidden, true, 'non-mask user must not see 取消遮蔽 button');

    // Tapping overlay must call stopPropagation and NOT unmute video!
    videoEl.muted = true;
    overlay.click();
    assert.equal(videoEl.muted, true, 'clicking .mask-overlay must not bubble to stageEl unmute handler');
  } finally {
    view.unmount();
  }
});

test('mountLiveView mask user toggles mask via topbar and overlay 取消遮蔽, retries failed GET, and handles 401/403/502/bfcache/forbidden/unmount', async t => {
  await t.test('interactive_toggle_overlay_unmask_and_stopPropagation', async st => {
    const initialGetDef = deferred();
    const unmaskPostDef = deferred();
    const env = installScopedBrowserEnv(st, {
      onFetch: async (url, init) => {
        if (url === 'api/lens-mask?src=cam1') {
          return initialGetDef.promise;
        }
        if (url === 'api/lens-mask' && init && init.method === 'POST') {
          const body = JSON.parse(init.body);
          if (body.enabled === true) {
            return { status: 200, ok: true, json: async () => ({ enabled: true }) };
          }
          return unmaskPostDef.promise;
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      const maskBtn = env.rootEl.querySelector('.mask-btn');
      const overlay = env.rootEl.querySelector('.mask-overlay');
      const unmaskBtn = env.rootEl.querySelector('.mask-unmask-btn');
      const videoEl = env.rootEl.querySelector('video');

      // Initial GET loading state.
      assert.equal(maskBtn.hidden, false);
      assert.equal(maskBtn.dataset.state, 'loading');
      assert.equal(maskBtn.textContent, '…');
      assert.equal(maskBtn.disabled, true);
      assert.equal(overlay.hidden, true);

      // Resolve GET -> false (off).
      initialGetDef.resolve({ status: 200, ok: true, json: async () => ({ enabled: false }) });
      await flushMicrotasks();
      assert.equal(maskBtn.dataset.state, 'off');
      assert.equal(maskBtn.textContent, '遮蔽镜头');
      assert.equal(maskBtn.getAttribute('aria-pressed'), 'false');
      assert.equal(maskBtn.disabled, false);
      assert.equal(overlay.hidden, true);

      // Click topbar .mask-btn -> POST enabled: true -> overlay shown with 取消遮蔽.
      maskBtn.click();
      await flushMicrotasks();
      assert.equal(maskBtn.dataset.state, 'on');
      assert.equal(maskBtn.textContent, '已遮蔽');
      assert.equal(maskBtn.getAttribute('aria-pressed'), 'true');
      assert.equal(overlay.hidden, false);
      assert.equal(unmaskBtn.hidden, false);
      assert.equal(unmaskBtn.textContent, '取消遮蔽');

      // Click 取消遮蔽 -> stopPropagation keeps video muted, shows 正在开启… while in flight, then unmasks!
      videoEl.muted = true;
      unmaskBtn.click();
      assert.equal(videoEl.muted, true, 'clicking 取消遮蔽 must not unmute video');
      assert.equal(unmaskBtn.disabled, true);
      assert.equal(unmaskBtn.textContent, '正在开启…');
      assert.equal(maskBtn.disabled, true);

      unmaskPostDef.resolve({ status: 200, ok: true, json: async () => ({ enabled: false }) });
      await flushMicrotasks();
      assert.equal(overlay.hidden, true);
      assert.equal(maskBtn.dataset.state, 'off');
      assert.equal(maskBtn.textContent, '遮蔽镜头');
      assert.equal(maskBtn.disabled, false);
    } finally {
      view.unmount();
    }
  });

  await t.test('initial_get_error_retries_get_and_post_502_preserves_state', async st => {
    let getCalls = 0;
    let postCalls = 0;
    const env = installScopedBrowserEnv(st, {
      onFetch: async (url, init) => {
        if (url === 'api/lens-mask?src=cam1') {
          getCalls += 1;
          if (getCalls === 1) return { status: 502, ok: false };
          return { status: 200, ok: true, json: async () => ({ enabled: true }) };
        }
        if (url === 'api/lens-mask' && init && init.method === 'POST') {
          postCalls += 1;
          if (postCalls === 1) return { status: 502, ok: false };
          return { status: 200, ok: true, json: async () => ({ enabled: false }) };
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();
      const maskBtn = env.rootEl.querySelector('.mask-btn');
      const overlay = env.rootEl.querySelector('.mask-overlay');
      const overlayErr = env.rootEl.querySelector('.mask-overlay-error');
      const unmaskBtn = env.rootEl.querySelector('.mask-unmask-btn');

      assert.equal(maskBtn.dataset.state, 'error');
      assert.equal(maskBtn.textContent, '遮蔽状态');
      assert.equal(maskBtn.disabled, false);

      // Click retries GET (never sends POST!).
      maskBtn.click();
      await flushMicrotasks();
      assert.equal(getCalls, 2);
      assert.equal(postCalls, 0);
      assert.equal(overlay.hidden, false);

      // Unmask POST fails with 502 -> preserves maskState=true and shows non-fatal error in overlay.
      unmaskBtn.click();
      await flushMicrotasks();
      assert.equal(overlay.hidden, false);
      assert.equal(overlayErr.hidden, false);
      assert.equal(overlayErr.textContent, '遮蔽切换失败，请重试');

      // Retry succeeds -> hides overlay and clears error.
      unmaskBtn.click();
      await flushMicrotasks();
      assert.equal(overlay.hidden, true);
      assert.equal(overlayErr.hidden, true);
    } finally {
      view.unmount();
    }
  });

  await t.test('403_on_post_is_non_fatal_keeping_video_and_readonly_overlay_intact', async st => {
    const env = installScopedBrowserEnv(st, {
      onFetch: async (url, init) => {
        if (url === 'api/lens-mask?src=cam1') {
          return { status: 200, ok: true, json: async () => ({ enabled: true }) };
        }
        if (url === 'api/lens-mask' && init && init.method === 'POST') {
          return { status: 403, ok: false };
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();
      const ws = env.wsInstances[0];
      assert.ok(ws);
      ws.readyState = env.FakeWebSocket.OPEN;

      const maskBtn = env.rootEl.querySelector('.mask-btn');
      const overlay = env.rootEl.querySelector('.mask-overlay');
      const unmaskBtn = env.rootEl.querySelector('.mask-unmask-btn');
      const overlayErr = env.rootEl.querySelector('.mask-overlay-error');

      unmaskBtn.click();
      await flushMicrotasks();

      assert.equal(appCtx.forbiddenReasons.length, 0, '403 on POST /api/lens-mask must NOT trigger handleForbidden');
      assert.equal(ws.readyState, env.FakeWebSocket.OPEN, 'live video WebSocket must remain uninterrupted');
      assert.equal(maskBtn.hidden, true, 'topbar .mask-btn must hide on POST 403');
      assert.equal(unmaskBtn.hidden, true, 'overlay 取消遮蔽 must hide on POST 403');
      assert.equal(overlay.hidden, false, 'overlay must stay visible when maskState is true');
      assert.equal(overlayErr.hidden, false);
      assert.equal(overlayErr.textContent, '无镜头遮蔽权限');
    } finally {
      view.unmount();
    }
  });

  await t.test('403_on_get_triggers_handleForbidden_and_401_redirects_to_login', async st => {
    {
      const env = installScopedBrowserEnv(st, {
        onFetch: async () => ({ status: 403, ok: false }),
      });
      const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: true });
      const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
      try {
        await flushMicrotasks();
        assert.equal(appCtx.forbiddenReasons.length, 1);
        assert.equal(env.rootEl.querySelector('.mask-btn').hidden, true);
        assert.equal(env.rootEl.querySelector('.mask-overlay').hidden, true);
      } finally {
        view.unmount();
      }
    }
    {
      const env = installScopedBrowserEnv(st, {
        onFetch: async () => ({ status: 401, ok: false }),
      });
      const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: true });
      const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
      try {
        await flushMicrotasks();
        assert.equal(appCtx.redirectCount, 1);
      } finally {
        view.unmount();
      }
    }
  });

  await t.test('pagehide_resets_maskBusy_and_pageshow_persisted_refreshes_mask', async st => {
    let getCount = 0;
    const postDef = deferred();
    const env = installScopedBrowserEnv(st, {
      onFetch: async (url, init) => {
        if (url === 'api/lens-mask?src=cam1') {
          getCount += 1;
          return { status: 200, ok: true, json: async () => ({ enabled: getCount >= 2 }) };
        }
        if (url === 'api/lens-mask' && init && init.method === 'POST') {
          return postDef.promise;
        }
        return { status: 204, ok: true };
      },
    });
    const appCtx = makeLiveAppCtx({ ptz: false, talk: false, mask: true });
    const view = mountLiveView(env.rootEl, { src: 'cam1', microphone: false }, appCtx);
    try {
      await flushMicrotasks();
      const maskBtn = env.rootEl.querySelector('.mask-btn');
      const overlay = env.rootEl.querySelector('.mask-overlay');
      assert.equal(getCount, 1);
      assert.equal(maskBtn.dataset.state, 'off');

      // Start in-flight POST, then pagehide -> resets maskBusy and invalidates via maskSeq!
      maskBtn.click();
      assert.equal(maskBtn.disabled, true);
      env.win.dispatch('pagehide', { persisted: true });
      assert.equal(maskBtn.disabled, false, 'pagehide must reset maskBusy so button is not stuck disabled');

      // Late resolution of pre-pagehide POST is ignored.
      postDef.resolve({ status: 200, ok: true, json: async () => ({ enabled: true }) });
      await flushMicrotasks();
      assert.equal(maskBtn.dataset.state, 'off');

      // Non-persisted pageshow does NOT re-fetch.
      env.win.dispatch('pageshow', { persisted: false });
      await flushMicrotasks();
      assert.equal(getCount, 1);

      // Persisted pageshow refreshes mask status -> now enabled=true.
      env.win.dispatch('pageshow', { persisted: true });
      await flushMicrotasks();
      assert.equal(getCount, 2);
      assert.equal(maskBtn.dataset.state, 'on');
      assert.equal(overlay.hidden, false);

      // Unmount aborts signal and ignores clicks.
      const callsBeforeUnmount = env.fetchCalls.length;
      view.unmount();
      maskBtn.click();
      await flushMicrotasks();
      assert.equal(env.fetchCalls.length, callsBeforeUnmount);
    } finally {
      view.unmount();
    }
  });
});
