const NEXT_HASH_STORAGE_KEY = 'tplink_rtc_next_hash';
const CONTROL_CHAR_RE = /[\u0000-\u001F\u007F]/;

export function parseRoute(rawHash) {
  if (rawHash === undefined || rawHash === null || rawHash === '' || rawHash === '#' || rawHash === '#/') {
    return { kind: 'home', canonicalHash: '#/' };
  }
  if (typeof rawHash !== 'string') {
    return { kind: 'not_found', raw: String(rawHash) };
  }
  if (CONTROL_CHAR_RE.test(rawHash) || !rawHash.startsWith('#/')) {
    return { kind: 'not_found', raw: rawHash };
  }

  const rest = rawHash.slice(1); // starts with '/'
  if (rest.includes('#')) {
    return { kind: 'not_found', raw: rawHash };
  }

  const qIdx = rest.indexOf('?');
  const path = qIdx === -1 ? rest : rest.slice(0, qIdx);
  const query = qIdx === -1 ? '' : rest.slice(qIdx + 1);

  if (path === '/') {
    if (qIdx === -1) {
      return { kind: 'home', canonicalHash: '#/' };
    }
    return { kind: 'not_found', raw: rawHash };
  }

  if (path === '/live') {
    const sp = new URLSearchParams(query);
    const src = sp.get('src') || '';
    if (CONTROL_CHAR_RE.test(src)) {
      return { kind: 'not_found', raw: rawHash };
    }
    const microphone = sp.get('microphone') === 'true';
    const canonicalHash = src
      ? '#/live?src=' + encodeURIComponent(src) + (microphone ? '&microphone=true' : '')
      : '#/live';
    return { kind: 'live', src, microphone, canonicalHash };
  }

  if (path === '/playback') {
    const sp = new URLSearchParams(query);
    const src = sp.get('src') || '';
    if (CONTROL_CHAR_RE.test(src)) {
      return { kind: 'not_found', raw: rawHash };
    }
    const canonicalHash = src
      ? '#/playback?src=' + encodeURIComponent(src)
      : '#/playback';
    return { kind: 'playback', src, canonicalHash };
  }

  return { kind: 'not_found', raw: rawHash };
}

export function sanitizeSavedHash(raw) {
  if (typeof raw !== 'string' || raw === '') return null;
  const route = parseRoute(raw);
  if ((route.kind === 'live' || route.kind === 'playback') && route.src !== '') {
    return route.canonicalHash;
  }
  return null;
}

function defaultRenderHome(rootEl, state, appCtx, handlers) {
  rootEl.replaceChildren();

  const viewEl = document.createElement('div');
  viewEl.className = 'view-home';

  const wrapEl = document.createElement('div');
  wrapEl.className = 'wrap';

  const headerEl = document.createElement('header');
  const h1El = document.createElement('h1');
  h1El.textContent = '摄像头列表';

  const headerRightEl = document.createElement('div');
  headerRightEl.className = 'header-right';

  const userBadgeEl = document.createElement('span');
  userBadgeEl.className = 'user-badge';
  userBadgeEl.hidden = true;

  const logoutFormEl = document.createElement('form');
  logoutFormEl.method = 'post';
  logoutFormEl.action = 'logout';
  logoutFormEl.hidden = true;

  const logoutBtnEl = document.createElement('button');
  logoutBtnEl.type = 'submit';
  logoutBtnEl.className = 'logout-btn';
  logoutBtnEl.textContent = '退出登录';
  logoutFormEl.appendChild(logoutBtnEl);

  logoutFormEl.addEventListener('submit', () => {
    if (handlers && typeof handlers.onLogoutSubmit === 'function') {
      handlers.onLogoutSubmit();
    }
  });

  headerRightEl.appendChild(userBadgeEl);
  headerRightEl.appendChild(logoutFormEl);
  headerEl.appendChild(h1El);
  headerEl.appendChild(headerRightEl);

  const listEl = document.createElement('div');
  listEl.className = 'list';

  const showStatus = text => {
    listEl.replaceChildren();
    const p = document.createElement('p');
    p.className = 'status';
    p.textContent = text;
    listEl.appendChild(p);
  };

  if (state.loading) {
    showStatus('加载中…');
  } else if (state.error) {
    showStatus('加载列表失败：' + state.error);
  } else if (state.data) {
    const data = state.data;
    if (data.auth_enabled) {
      logoutFormEl.hidden = false;
      if (data.username) {
        userBadgeEl.textContent = data.username;
        userBadgeEl.hidden = false;
      }
    }
    const perms = data.permissions || {};
    const cameras = data.cameras || {};
    const names = Object.keys(cameras).sort();
    if (names.length === 0) {
      showStatus('未配置摄像头。');
    } else if (!perms.live && !perms.playback) {
      showStatus('无权限访问');
    } else {
      for (const name of names) {
        const info = cameras[name] || {};
        const card = document.createElement('div');
        card.className = 'card';

        const title = document.createElement('div');
        title.className = 'cam-name';
        title.textContent = name;

        const actions = document.createElement('div');
        actions.className = 'actions';

        if (perms.live) {
          const viewLink = document.createElement('a');
          viewLink.className = 'btn';
          viewLink.textContent = '查看';
          appCtx.bindSpaLink(viewLink, '#/live?src=' + encodeURIComponent(name));
          actions.appendChild(viewLink);

          if (info.talk) {
            const talkLink = document.createElement('a');
            talkLink.className = 'btn btn-talk';
            talkLink.textContent = '对讲';
            appCtx.bindSpaLink(talkLink, '#/live?src=' + encodeURIComponent(name) + '&microphone=true');
            actions.appendChild(talkLink);
          }
        }

        if (perms.playback) {
          const pbLink = document.createElement('a');
          pbLink.className = 'btn btn-playback';
          pbLink.textContent = '回放';
          appCtx.bindSpaLink(pbLink, '#/playback?src=' + encodeURIComponent(name));
          actions.appendChild(pbLink);
        }

        card.appendChild(title);
        card.appendChild(actions);
        listEl.appendChild(card);
      }
    }
  }

  wrapEl.appendChild(headerEl);
  wrapEl.appendChild(listEl);
  viewEl.appendChild(wrapEl);
  rootEl.appendChild(viewEl);
}

function defaultRenderError(rootEl, opts, appCtx) {
  rootEl.replaceChildren();

  const viewEl = document.createElement('div');
  viewEl.className = 'view-message';

  const cardEl = document.createElement('div');
  cardEl.className = 'message-card';

  const titleEl = document.createElement('h1');
  titleEl.className = 'message-title';
  titleEl.textContent = opts.title || '出错了';
  cardEl.appendChild(titleEl);

  if (opts.detail) {
    const detailEl = document.createElement('p');
    detailEl.className = 'message-detail';
    detailEl.textContent = opts.detail;
    cardEl.appendChild(detailEl);
  }

  const actionsEl = document.createElement('div');
  actionsEl.className = 'message-actions';

  if (opts.showRetry && typeof opts.onRetry === 'function') {
    const retryBtn = document.createElement('button');
    retryBtn.type = 'button';
    retryBtn.className = 'message-btn message-btn-primary';
    retryBtn.textContent = '重试';
    retryBtn.addEventListener('click', () => {
      opts.onRetry();
    });
    actionsEl.appendChild(retryBtn);
  }

  if (opts.showHome !== false) {
    const homeLink = document.createElement('a');
    homeLink.className = opts.showRetry ? 'message-btn' : 'message-btn message-btn-primary';
    homeLink.textContent = '返回首页';
    appCtx.bindSpaLink(homeLink, '#/');
    actionsEl.appendChild(homeLink);
  }

  if (actionsEl.childNodes.length > 0) {
    cardEl.appendChild(actionsEl);
  }

  viewEl.appendChild(cardEl);
  rootEl.appendChild(viewEl);
}

async function defaultFetchStreams() {
  const resp = await fetch('api/streams', { cache: 'no-store' });
  let data = null;
  if (resp.ok) {
    data = await resp.json();
  }
  return { status: resp.status, ok: resp.ok, data };
}

async function defaultFetchIce() {
  const resp = await fetch('api/webrtc/ice');
  let data = null;
  if (resp.ok) {
    data = await resp.json();
  }
  return { status: resp.status, ok: resp.ok, data };
}

export function createAppController(deps = {}) {
  const rootEl = deps.rootEl || null;
  const fetchStreams = deps.fetchStreams || defaultFetchStreams;
  const fetchIce = deps.fetchIce || defaultFetchIce;
  const importLive = deps.importLive || (() => import('./live_view.js'));
  const importPlayback = deps.importPlayback || (() => import('./playback_view.js'));
  const renderHome = deps.renderHome || defaultRenderHome;
  const renderError = deps.renderError || defaultRenderError;
  const storage = 'storage' in deps ? deps.storage : (typeof sessionStorage !== 'undefined' ? sessionStorage : null);
  const loc = deps.location || (typeof location !== 'undefined' ? location : { hash: '', href: '' });
  const hist = deps.history || (typeof history !== 'undefined' ? history : null);
  const win = deps.window || (typeof window !== 'undefined' ? window : null);
  const doc = deps.document || (typeof document !== 'undefined' ? document : { title: '', body: { dataset: {} } });

  let navSeq = 0;
  let cacheEpoch = 0;
  let activeController = null;
  let hasRoutedOnce = false;
  let lastHandledHash = '';
  let started = false;

  let streamsData = null;
  let iceServers = null;
  let iceInFlight = null;
  let liveModule = null;
  let liveModulePromise = null;
  let playbackModule = null;
  let playbackModulePromise = null;

  function setBodyView(viewName) {
    if (doc && doc.body && doc.body.dataset) {
      doc.body.dataset.view = viewName;
    }
  }

  function scrollTop() {
    if (win && typeof win.scrollTo === 'function') {
      try {
        win.scrollTo(0, 0);
      } catch (_) {}
    }
  }

  function unmountActiveView() {
    const ctrl = activeController;
    activeController = null;
    if (ctrl && typeof ctrl.unmount === 'function') {
      try {
        ctrl.unmount();
      } catch (_) {}
    }
  }

  function clearRootEl() {
    if (!rootEl) return;
    if (typeof rootEl.replaceChildren === 'function') {
      rootEl.replaceChildren();
    } else if ('textContent' in rootEl) {
      rootEl.textContent = '';
    }
  }

  function clearAllCaches() {
    cacheEpoch += 1;
    streamsData = null;
    iceServers = null;
    iceInFlight = null;
    liveModule = null;
    liveModulePromise = null;
    playbackModule = null;
    playbackModulePromise = null;
  }

  function readAndRemoveSavedHash() {
    if (!storage) return null;
    let raw = null;
    try {
      raw = storage.getItem(NEXT_HASH_STORAGE_KEY);
    } catch (_) {
      return null;
    }
    try {
      storage.removeItem(NEXT_HASH_STORAGE_KEY);
    } catch (_) {}
    return sanitizeSavedHash(raw);
  }

  function saveNextHash(rawHash) {
    if (!storage) return;
    const safe = sanitizeSavedHash(rawHash);
    try {
      if (safe) {
        storage.setItem(NEXT_HASH_STORAGE_KEY, safe);
      } else {
        storage.removeItem(NEXT_HASH_STORAGE_KEY);
      }
    } catch (_) {}
  }

  function clearSavedHash() {
    if (!storage) return;
    try {
      storage.removeItem(NEXT_HASH_STORAGE_KEY);
    } catch (_) {}
  }

  function ensureIceServers() {
    if (iceServers !== null) {
      return Promise.resolve(iceServers);
    }
    if (iceInFlight) {
      return iceInFlight;
    }
    const epoch = cacheEpoch;
    const p = Promise.resolve()
      .then(() => fetchIce())
      .then(res => {
        if (epoch === cacheEpoch && iceInFlight === p) {
          iceInFlight = null;
        }
        if (!res || !res.ok) {
          const err = new Error('HTTP ' + (res ? res.status : 'error'));
          if (res && typeof res.status === 'number') {
            err.status = res.status;
          }
          throw err;
        }
        const list = Array.isArray(res.data) ? res.data : [];
        if (epoch === cacheEpoch) {
          iceServers = list;
        }
        return list;
      })
      .catch(err => {
        if (epoch === cacheEpoch && iceInFlight === p) {
          iceInFlight = null;
        }
        throw err;
      });
    iceInFlight = p;
    return p;
  }

  function loadLiveModule() {
    if (liveModule !== null) {
      return Promise.resolve(liveModule);
    }
    if (liveModulePromise) {
      return liveModulePromise;
    }
    const epoch = cacheEpoch;
    const p = Promise.resolve()
      .then(() => importLive())
      .then(mod => {
        if (epoch === cacheEpoch) {
          liveModule = mod;
          if (liveModulePromise === p) {
            liveModulePromise = null;
          }
        }
        return mod;
      })
      .catch(err => {
        if (epoch === cacheEpoch && liveModulePromise === p) {
          liveModulePromise = null;
        }
        throw err;
      });
    liveModulePromise = p;
    return p;
  }

  function loadPlaybackModule() {
    if (playbackModule !== null) {
      return Promise.resolve(playbackModule);
    }
    if (playbackModulePromise) {
      return playbackModulePromise;
    }
    const epoch = cacheEpoch;
    const p = Promise.resolve()
      .then(() => importPlayback())
      .then(mod => {
        if (epoch === cacheEpoch) {
          playbackModule = mod;
          if (playbackModulePromise === p) {
            playbackModulePromise = null;
          }
        }
        return mod;
      })
      .catch(err => {
        if (epoch === cacheEpoch && playbackModulePromise === p) {
          playbackModulePromise = null;
        }
        throw err;
      });
    playbackModulePromise = p;
    return p;
  }

  function preloadAfterStreams(data) {
    const perms = (data && data.permissions) || {};
    if (perms.live) {
      void loadLiveModule().catch(() => {});
    }
    if (perms.live || perms.playback) {
      void ensureIceServers().catch(() => {});
    }
  }

  function getCameraInfo(src) {
    if (!streamsData || !streamsData.cameras || typeof src !== 'string' || src === '') {
      return null;
    }
    return Object.hasOwn(streamsData.cameras, src) ? streamsData.cameras[src] : null;
  }

  function updateHash(hash, replace) {
    if (hist) {
      if (replace && typeof hist.replaceState === 'function') {
        hist.replaceState(null, '', hash);
        return;
      }
      if (!replace && typeof hist.pushState === 'function') {
        if ((loc.hash || '') !== hash) {
          hist.pushState(null, '', hash);
        }
        return;
      }
    }
    loc.hash = hash;
  }

  function makeAppCtx(mySeq) {
    const isStale = () => mySeq !== navSeq;

    const appCtx = {
      getStreamsData() {
        return streamsData;
      },
      getCameraInfo(src) {
        return getCameraInfo(src);
      },
      ensureIceServers() {
        return ensureIceServers();
      },
      isStale,
      navigate(hash, opts = {}) {
        if (isStale()) return;
        const target = typeof hash === 'string' && hash !== '' ? hash : '#/';
        updateHash(target, Boolean(opts.replace));
        routeCurrentLocation({ force: opts.force !== false });
      },
      goHome() {
        if (isStale()) return;
        updateHash('#/', false);
        routeCurrentLocation({ force: true });
      },
      redirectToLogin() {
        if (isStale()) return;
        navSeq += 1;
        unmountActiveView();
        saveNextHash(loc.hash || '');
        loc.href = 'login';
      },
      markForbidden(reason) {
        if (isStale()) return;
        navSeq += 1;
        const errSeq = navSeq;
        unmountActiveView();
        clearAllCaches();
        doc.title = '无权限访问';
        setBodyView('message');
        scrollTop();
        const errCtx = makeAppCtx(errSeq);
        renderError(
          rootEl,
          {
            title: reason || '无权限访问',
            showHome: true,
            showRetry: false,
          },
          errCtx
        );
      },
      bindSpaLink(anchorEl, hash) {
        if (!anchorEl) return;
        if (typeof anchorEl.setAttribute === 'function') {
          anchorEl.setAttribute('href', hash);
        } else {
          anchorEl.href = hash;
        }
        if (typeof anchorEl.addEventListener === 'function') {
          anchorEl.addEventListener('click', ev => {
            if (
              ev.defaultPrevented ||
              ev.button !== 0 ||
              ev.metaKey ||
              ev.ctrlKey ||
              ev.shiftKey ||
              ev.altKey
            ) {
              return;
            }
            ev.preventDefault();
            appCtx.navigate(hash, { force: true });
          });
        }
      },
    };

    return appCtx;
  }

  function showErrorPage(mySeq, appCtx, opts) {
    if (mySeq !== navSeq) return;
    doc.title = opts.title || '出错了';
    setBodyView('message');
    renderError(rootEl, opts, appCtx);
  }

  function mountViewSync(mountFn, route, mySeq, appCtx) {
    if (mySeq !== navSeq) return;
    setBodyView(route.kind);
    const ctrl = mountFn(rootEl, route, appCtx);
    if (mySeq !== navSeq) {
      if (ctrl && typeof ctrl.unmount === 'function') {
        try {
          ctrl.unmount();
        } catch (_) {}
      }
      return;
    }
    activeController = ctrl || null;
  }

  async function loadAndMountView(route, mySeq, appCtx) {
    const loader = route.kind === 'live' ? loadLiveModule : loadPlaybackModule;
    try {
      const mod = await loader();
      if (mySeq !== navSeq) return;
      const mountFn = route.kind === 'live' ? mod && mod.mountLiveView : mod && mod.mountPlaybackView;
      if (typeof mountFn !== 'function') {
        throw new Error('invalid view module');
      }
      mountViewSync(mountFn, route, mySeq, appCtx);
    } catch (_) {
      if (mySeq !== navSeq) return;
      if (route.kind === 'live') {
        liveModule = null;
        liveModulePromise = null;
      } else {
        playbackModule = null;
        playbackModulePromise = null;
      }

      // Probe api/streams to distinguish 401/403/revoked permission from transient network failure.
      const epoch = cacheEpoch;
      try {
        const res = await fetchStreams();
        if (mySeq !== navSeq) return;
        if (res.status === 401) {
          appCtx.redirectToLogin();
          return;
        }
        if (res.status === 403) {
          appCtx.markForbidden('无权限访问');
          return;
        }
        if (res.ok && res.data) {
          if (epoch === cacheEpoch) {
            streamsData = res.data;
          }
          const perms = res.data.permissions || {};
          const allowed = route.kind === 'live' ? Boolean(perms.live) : Boolean(perms.playback);
          if (!allowed) {
            appCtx.markForbidden('无权限访问');
            return;
          }
        }
      } catch (_) {
        if (mySeq !== navSeq) return;
      }

      showErrorPage(mySeq, appCtx, {
        title: '加载界面失败',
        detail: '请检查网络连接后重试。',
        showRetry: true,
        showHome: true,
        onRetry: () => {
          if (mySeq !== navSeq) return;
          routeCurrentLocation({ force: true });
        },
      });
    }
  }

  function validateAndOpenCameraView(route, mySeq, appCtx) {
    if (mySeq !== navSeq) return;
    const perms = (streamsData && streamsData.permissions) || {};
    const cameras = (streamsData && streamsData.cameras) || {};

    if (route.kind === 'live' && !perms.live) {
      showErrorPage(mySeq, appCtx, {
        title: '无权限访问',
        showHome: true,
        showRetry: false,
      });
      return;
    }
    if (route.kind === 'playback' && !perms.playback) {
      showErrorPage(mySeq, appCtx, {
        title: '无权限访问',
        showHome: true,
        showRetry: false,
      });
      return;
    }
    if (!Object.hasOwn(cameras, route.src)) {
      showErrorPage(mySeq, appCtx, {
        title: '未找到该摄像头',
        showHome: true,
        showRetry: false,
      });
      return;
    }

    if (route.kind === 'live') {
      if (liveModule && typeof liveModule.mountLiveView === 'function') {
        // Synchronous mount inside click gesture preserves iOS Safari audio/mic unlock.
        mountViewSync(liveModule.mountLiveView, route, mySeq, appCtx);
        return;
      }
      void loadAndMountView(route, mySeq, appCtx);
      return;
    }

    if (playbackModule && typeof playbackModule.mountPlaybackView === 'function') {
      mountViewSync(playbackModule.mountPlaybackView, route, mySeq, appCtx);
      return;
    }
    void loadAndMountView(route, mySeq, appCtx);
  }

  async function loadStreamsForCameraView(route, mySeq, appCtx) {
    const epoch = cacheEpoch;
    try {
      const res = await fetchStreams();
      if (mySeq !== navSeq) return;
      if (res.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (res.status === 403) {
        appCtx.markForbidden('无权限访问');
        return;
      }
      if (!res.ok || !res.data) {
        throw new Error('HTTP ' + res.status);
      }
      if (epoch === cacheEpoch) {
        streamsData = res.data;
        preloadAfterStreams(streamsData);
      }
      validateAndOpenCameraView(route, mySeq, appCtx);
    } catch (err) {
      if (mySeq !== navSeq) return;
      showErrorPage(mySeq, appCtx, {
        title: '加载列表失败',
        detail: err && err.message ? err.message : String(err),
        showRetry: true,
        showHome: true,
        onRetry: () => {
          if (mySeq !== navSeq) return;
          routeCurrentLocation({ force: true });
        },
      });
    }
  }

  async function loadHomeStreams(mySeq, appCtx, background) {
    const epoch = cacheEpoch;
    try {
      const res = await fetchStreams();
      if (mySeq !== navSeq) return;
      if (res.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (res.status === 403) {
        appCtx.markForbidden('无权限访问');
        return;
      }
      if (!res.ok || !res.data) {
        throw new Error('HTTP ' + res.status);
      }
      if (epoch !== cacheEpoch) return;
      const prevJSON = streamsData ? JSON.stringify(streamsData) : null;
      const nextJSON = JSON.stringify(res.data);
      streamsData = res.data;
      preloadAfterStreams(streamsData);
      if (!background || prevJSON !== nextJSON) {
        renderHome(rootEl, { loading: false, error: null, data: streamsData }, appCtx, {
          onLogoutSubmit: clearSavedHash,
        });
      }
    } catch (err) {
      if (mySeq !== navSeq) return;
      if (background) return;
      renderHome(
        rootEl,
        { loading: false, error: err && err.message ? err.message : String(err), data: null },
        appCtx,
        { onLogoutSubmit: clearSavedHash }
      );
    }
  }

  function routeCurrentLocation(opts = {}) {
    const force = Boolean(opts.force);
    const currentHash = loc.hash || '';
    if (!force && hasRoutedOnce && lastHandledHash === currentHash) {
      return;
    }
    hasRoutedOnce = true;
    lastHandledHash = currentHash;

    navSeq += 1;
    const mySeq = navSeq;
    unmountActiveView();
    clearRootEl();
    doc.title = '摄像头列表';
    scrollTop();

    const appCtx = makeAppCtx(mySeq);
    const route = parseRoute(currentHash);

    if (route.kind === 'not_found') {
      showErrorPage(mySeq, appCtx, {
        title: '页面不存在',
        showHome: true,
        showRetry: false,
      });
      return;
    }

    if (route.kind === 'home') {
      setBodyView('home');
      if (streamsData !== null) {
        renderHome(rootEl, { loading: false, error: null, data: streamsData }, appCtx, {
          onLogoutSubmit: clearSavedHash,
        });
        void loadHomeStreams(mySeq, appCtx, true);
      } else {
        renderHome(rootEl, { loading: true, error: null, data: null }, appCtx, {
          onLogoutSubmit: clearSavedHash,
        });
        void loadHomeStreams(mySeq, appCtx, false);
      }
      return;
    }

    // route.kind === 'live' || route.kind === 'playback'
    if (!route.src) {
      showErrorPage(mySeq, appCtx, {
        title: '缺少摄像头参数',
        showHome: true,
        showRetry: false,
      });
      return;
    }

    if (streamsData !== null) {
      validateAndOpenCameraView(route, mySeq, appCtx);
      return;
    }

    setBodyView(route.kind);
    void loadStreamsForCameraView(route, mySeq, appCtx);
  }

  const onLocationChange = () => {
    routeCurrentLocation({ force: false });
  };

  function start() {
    if (started) return;
    started = true;
    if (win && typeof win.addEventListener === 'function') {
      win.addEventListener('popstate', onLocationChange);
      win.addEventListener('hashchange', onLocationChange);
    }
    const restored = readAndRemoveSavedHash();
    const initialRoute = parseRoute(loc.hash || '');
    if (initialRoute.kind === 'home' && restored !== null) {
      updateHash(restored, true);
    }
    routeCurrentLocation({ force: true });
  }

  function destroy() {
    if (win && typeof win.removeEventListener === 'function') {
      win.removeEventListener('popstate', onLocationChange);
      win.removeEventListener('hashchange', onLocationChange);
    }
    navSeq += 1;
    unmountActiveView();
    started = false;
  }

  return {
    start,
    destroy,
    navigate(hash, opts = {}) {
      const target = typeof hash === 'string' && hash !== '' ? hash : '#/';
      updateHash(target, Boolean(opts.replace));
      routeCurrentLocation({ force: opts.force !== false });
    },
    routeCurrentLocation,
    clearSavedHash,
    getState() {
      return {
        navSeq,
        hasActiveController: activeController !== null,
        streamsData,
        iceServers,
        livePreloaded: liveModule !== null,
        playbackPreloaded: playbackModule !== null,
      };
    },
  };
}

function bootApp() {
  const rootEl = document.getElementById('app-root');
  if (!rootEl) return;
  const controller = createAppController({ rootEl });
  controller.start();
}

if (typeof window !== 'undefined' && typeof document !== 'undefined') {
  bootApp();
}
