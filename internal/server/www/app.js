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

export function parseMaskPayload(data) {
  if (!data || typeof data !== 'object' || typeof data.enabled !== 'boolean') {
    return null;
  }
  return { enabled: data.enabled };
}

function defaultRenderHome(rootEl, state, appCtx, handlers) {
  rootEl.replaceChildren();

  let unmounted = false;
  let reqAbortCtrl = new AbortController();
  const win = (handlers && handlers.window) || (typeof window !== 'undefined' ? window : null);
  const doFetch = (handlers && handlers.fetch) || ((url, init) => fetch(url, init));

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

  let batchBarEl = null;
  let onPageHide = null;
  let onPageShow = null;
  let batchSeq = 0;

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
    } else if (!perms.live && !perms.playback && !perms.mask) {
      showStatus('无权限访问');
    } else {
      let canMutateMask = Boolean(perms.mask);
      let batchBusy = false;
      let pendingBatchTarget = null; // null | boolean
      let batchStatusText = '';
      let streamsRefreshRequested = false;

      const cardEntries = [];
      let batchOnBtn = null;
      let batchOffBtn = null;
      let batchConfirmEl = null;
      let batchConfirmTextEl = null;
      let batchConfirmYesBtn = null;
      let batchConfirmNoBtn = null;
      let batchStatusEl = null;

      const anyPostInFlight = () => cardEntries.some(entry => entry.state.postInFlight);

      const renderCardMask = entry => {
        const st = entry.state;
        if (entry.toggleBtn) {
          if (!canMutateMask) {
            entry.toggleBtn.hidden = true;
            entry.toggleBtn.disabled = true;
            if (entry.errorEl) {
              entry.errorEl.textContent = '';
              entry.errorEl.hidden = true;
            }
            return;
          }
          entry.toggleBtn.hidden = false;
          if (st.enabled === null && st.busy) {
            entry.toggleBtn.dataset.state = 'loading';
            entry.toggleBtn.textContent = '…';
            entry.toggleBtn.disabled = true;
            entry.toggleBtn.setAttribute('aria-label', entry.name + ' 正在获取镜头遮蔽状态');
          } else if (st.enabled === false) {
            entry.toggleBtn.dataset.state = 'off';
            entry.toggleBtn.textContent = '镜头已开';
            entry.toggleBtn.setAttribute('aria-pressed', 'false');
            entry.toggleBtn.setAttribute('aria-label', '遮蔽 ' + entry.name + ' 镜头');
            entry.toggleBtn.disabled = batchBusy || st.busy;
          } else if (st.enabled === true) {
            entry.toggleBtn.dataset.state = 'on';
            entry.toggleBtn.textContent = '已遮蔽';
            entry.toggleBtn.setAttribute('aria-pressed', 'true');
            entry.toggleBtn.setAttribute('aria-label', '取消遮蔽 ' + entry.name + ' 镜头');
            entry.toggleBtn.disabled = batchBusy || st.busy;
          } else {
            entry.toggleBtn.dataset.state = 'error';
            entry.toggleBtn.textContent = '重试状态';
            entry.toggleBtn.setAttribute('aria-label', '重试获取 ' + entry.name + ' 镜头遮蔽状态');
            entry.toggleBtn.disabled = batchBusy;
          }
          if (entry.errorEl) {
            entry.errorEl.textContent = st.errorText || '';
            entry.errorEl.hidden = !st.errorText;
          }
        } else if (entry.badgeEl) {
          entry.badgeEl.hidden = st.enabled !== true;
        }
      };

      const renderBatchBar = () => {
        if (!batchBarEl) return;
        if (!canMutateMask) {
          batchBarEl.hidden = true;
          if (batchOnBtn) batchOnBtn.disabled = true;
          if (batchOffBtn) batchOffBtn.disabled = true;
          if (batchConfirmEl) batchConfirmEl.hidden = true;
          if (batchConfirmYesBtn) batchConfirmYesBtn.disabled = true;
          if (batchConfirmNoBtn) batchConfirmNoBtn.disabled = true;
          if (batchStatusEl) {
            batchStatusEl.textContent = '';
            batchStatusEl.hidden = true;
          }
          return;
        }
        batchBarEl.hidden = false;
        const postLocked = anyPostInFlight();
        const actionsDisabled = batchBusy || postLocked;
        if (batchOnBtn) batchOnBtn.disabled = actionsDisabled;
        if (batchOffBtn) batchOffBtn.disabled = actionsDisabled;

        if (batchConfirmEl) {
          const showConfirm = pendingBatchTarget !== null && !batchBusy;
          batchConfirmEl.hidden = !showConfirm;
          if (showConfirm && batchConfirmTextEl) {
            batchConfirmTextEl.textContent = pendingBatchTarget
              ? '确认遮蔽全部 ' + cardEntries.length + ' 台摄像头？'
              : '确认开启全部 ' + cardEntries.length + ' 台摄像头？';
          }
          if (batchConfirmYesBtn) batchConfirmYesBtn.disabled = !showConfirm || postLocked;
          if (batchConfirmNoBtn) batchConfirmNoBtn.disabled = !showConfirm;
        }

        if (batchStatusEl) {
          batchStatusEl.textContent = batchStatusText || '';
          batchStatusEl.hidden = !batchStatusText;
        }
      };

      const handleMaskForbidden = () => {
        canMutateMask = false;
        batchSeq += 1;
        batchBusy = false;
        pendingBatchTarget = null;
        batchStatusText = '';
        for (const entry of cardEntries) {
          entry.state.seq += 1;
          entry.state.busy = false;
          entry.state.postInFlight = false;
          entry.state.errorText = '';
          renderCardMask(entry);
        }
        renderBatchBar();
        if (!streamsRefreshRequested) {
          streamsRefreshRequested = true;
          if (handlers && typeof handlers.onRefreshStreams === 'function') {
            handlers.onRefreshStreams();
          }
        }
      };

      const fetchCameraMask = async entry => {
        if (unmounted || appCtx.isStale()) return;
        const st = entry.state;
        if (st.postInFlight || batchBusy) return;
        const reqSeq = ++st.seq;
        const wasUnknown = st.enabled === null;
        if (wasUnknown) {
          st.busy = true;
          st.errorText = '';
          renderCardMask(entry);
        }
        const sig = reqAbortCtrl.signal;
        try {
          const resp = await doFetch('api/lens-mask?src=' + encodeURIComponent(entry.name), {
            cache: 'no-store',
            signal: sig,
          });
          if (unmounted || appCtx.isStale()) return;
          if (resp.status === 401) {
            appCtx.redirectToLogin();
            return;
          }
          if (resp.status === 403) {
            handleMaskForbidden();
            return;
          }
          if (reqSeq !== st.seq) return;
          if (!resp.ok) return;
          const payload = parseMaskPayload(await resp.json());
          if (unmounted || appCtx.isStale() || reqSeq !== st.seq) return;
          if (!payload) return;
          st.enabled = payload.enabled;
          st.errorText = '';
        } catch (_) {
        } finally {
          if (!unmounted && !appCtx.isStale() && reqSeq === st.seq) {
            if (wasUnknown) {
              st.busy = false;
            }
            renderCardMask(entry);
          }
        }
      };

      const toggleCameraMask = async entry => {
        if (unmounted || appCtx.isStale() || !canMutateMask || batchBusy) return;
        const st = entry.state;
        if (st.busy || st.postInFlight) return;
        if (st.enabled === null) {
          void fetchCameraMask(entry);
          return;
        }
        const targetEnabled = !st.enabled;
        const reqSeq = ++st.seq;
        st.busy = true;
        st.postInFlight = true;
        st.errorText = '';
        renderCardMask(entry);
        renderBatchBar();
        const sig = reqAbortCtrl.signal;
        try {
          const resp = await doFetch('api/lens-mask', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ name: entry.name, enabled: targetEnabled }),
            signal: sig,
          });
          if (unmounted || appCtx.isStale()) return;
          if (resp.status === 401) {
            appCtx.redirectToLogin();
            return;
          }
          if (resp.status === 403) {
            handleMaskForbidden();
            return;
          }
          if (reqSeq !== st.seq) return;
          if (!resp.ok) {
            st.errorText = '切换失败，请重试';
            return;
          }
          const payload = parseMaskPayload(await resp.json());
          if (unmounted || appCtx.isStale() || reqSeq !== st.seq) return;
          if (!payload) {
            st.errorText = '切换失败，请重试';
            return;
          }
          st.enabled = payload.enabled;
          st.errorText = '';
        } catch (_) {
          if (unmounted || appCtx.isStale() || reqSeq !== st.seq) return;
          st.errorText = '切换失败，请重试';
        } finally {
          if (!unmounted && !appCtx.isStale() && reqSeq === st.seq) {
            st.busy = false;
            st.postInFlight = false;
            renderCardMask(entry);
            renderBatchBar();
          }
        }
      };

      const executeBatchMask = async targetEnabled => {
        if (unmounted || appCtx.isStale() || !canMutateMask || batchBusy || anyPostInFlight()) return;
        const batchToken = ++batchSeq;
        pendingBatchTarget = null;
        batchBusy = true;
        batchStatusText = targetEnabled ? '正在遮蔽全部摄像头…' : '正在开启全部摄像头…';

        const camReqSeqs = cardEntries.map(entry => {
          const camReqSeq = ++entry.state.seq;
          entry.state.busy = true;
          entry.state.errorText = '';
          renderCardMask(entry);
          return camReqSeq;
        });
        renderBatchBar();

        const sig = reqAbortCtrl.signal;
        let unauthorized = false;
        let forbiddenHit = false;
        let okCount = 0;

        await Promise.allSettled(
          cardEntries.map(async (entry, idx) => {
            const camReqSeq = camReqSeqs[idx];
            const st = entry.state;
            try {
              const resp = await doFetch('api/lens-mask', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ name: entry.name, enabled: targetEnabled }),
                signal: sig,
              });
              if (unmounted || appCtx.isStale()) return;
              if (resp.status === 401) {
                unauthorized = true;
                appCtx.redirectToLogin();
                return;
              }
              if (resp.status === 403) {
                forbiddenHit = true;
                handleMaskForbidden();
                return;
              }
              if (batchToken !== batchSeq || camReqSeq !== st.seq) return;
              if (!resp.ok) {
                st.errorText = '切换失败，请重试';
                return;
              }
              const payload = parseMaskPayload(await resp.json());
              if (unmounted || appCtx.isStale() || batchToken !== batchSeq || camReqSeq !== st.seq) return;
              if (!payload) {
                st.errorText = '切换失败，请重试';
                return;
              }
              st.enabled = payload.enabled;
              st.errorText = '';
              okCount += 1;
            } catch (_) {
              if (unmounted || appCtx.isStale() || batchToken !== batchSeq || camReqSeq !== st.seq) return;
              st.errorText = '切换失败，请重试';
            } finally {
              if (!unmounted && !appCtx.isStale() && batchToken === batchSeq && camReqSeq === st.seq) {
                st.busy = false;
                renderCardMask(entry);
              }
            }
          })
        );

        if (unmounted || appCtx.isStale() || batchToken !== batchSeq || unauthorized || forbiddenHit || !canMutateMask) {
          return;
        }
        batchBusy = false;
        const total = cardEntries.length;
        if (okCount === total) {
          batchStatusText = targetEnabled
            ? '已遮蔽全部 ' + total + ' 台摄像头'
            : '已开启全部 ' + total + ' 台摄像头';
        } else {
          batchStatusText = '部分切换失败（' + okCount + '/' + total + ' 成功）';
        }
        for (const entry of cardEntries) {
          renderCardMask(entry);
        }
        renderBatchBar();
      };

      for (const name of names) {
        const info = cameras[name] || {};
        const card = document.createElement('div');
        card.className = 'card';

        const cardHeader = document.createElement('div');
        cardHeader.className = 'card-header';

        const title = document.createElement('div');
        title.className = 'cam-name';
        title.textContent = name;
        cardHeader.appendChild(title);

        const camState = {
          enabled: null,
          busy: false,
          postInFlight: false,
          seq: 0,
          errorText: '',
        };
        const entry = {
          name,
          state: camState,
          toggleBtn: null,
          badgeEl: null,
          errorEl: null,
        };

        if (perms.mask) {
          const toggleBtn = document.createElement('button');
          toggleBtn.type = 'button';
          toggleBtn.className = 'mask-toggle-btn';
          toggleBtn.dataset.maskCam = name;
          toggleBtn.dataset.state = 'loading';
          toggleBtn.textContent = '…';
          toggleBtn.disabled = true;
          toggleBtn.addEventListener('click', () => {
            void toggleCameraMask(entry);
          });
          cardHeader.appendChild(toggleBtn);
          entry.toggleBtn = toggleBtn;

          const errorEl = document.createElement('div');
          errorEl.className = 'card-mask-error';
          errorEl.hidden = true;
          entry.errorEl = errorEl;
        } else {
          const badgeEl = document.createElement('span');
          badgeEl.className = 'mask-status-badge';
          badgeEl.dataset.state = 'on';
          badgeEl.textContent = '已遮蔽';
          badgeEl.hidden = true;
          cardHeader.appendChild(badgeEl);
          entry.badgeEl = badgeEl;
        }

        card.appendChild(cardHeader);
        if (entry.errorEl) {
          card.appendChild(entry.errorEl);
        }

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

        if (actions.children.length > 0) {
          card.appendChild(actions);
        }

        listEl.appendChild(card);
        cardEntries.push(entry);
        renderCardMask(entry);
      }

      if (perms.mask && names.length > 0) {
        batchBarEl = document.createElement('div');
        batchBarEl.className = 'mask-batch-bar';

        const batchActionsEl = document.createElement('div');
        batchActionsEl.className = 'mask-batch-actions';

        batchOnBtn = document.createElement('button');
        batchOnBtn.type = 'button';
        batchOnBtn.className = 'mask-batch-btn mask-batch-btn-on';
        batchOnBtn.dataset.maskBatch = 'on';
        batchOnBtn.textContent = '全部遮蔽';
        batchOnBtn.addEventListener('click', () => {
          if (unmounted || appCtx.isStale() || !canMutateMask || batchBusy || anyPostInFlight()) return;
          pendingBatchTarget = true;
          batchStatusText = '';
          renderBatchBar();
        });

        batchOffBtn = document.createElement('button');
        batchOffBtn.type = 'button';
        batchOffBtn.className = 'mask-batch-btn mask-batch-btn-off';
        batchOffBtn.dataset.maskBatch = 'off';
        batchOffBtn.textContent = '全部开启';
        batchOffBtn.addEventListener('click', () => {
          if (unmounted || appCtx.isStale() || !canMutateMask || batchBusy || anyPostInFlight()) return;
          pendingBatchTarget = false;
          batchStatusText = '';
          renderBatchBar();
        });

        batchActionsEl.appendChild(batchOnBtn);
        batchActionsEl.appendChild(batchOffBtn);

        batchConfirmEl = document.createElement('div');
        batchConfirmEl.className = 'mask-batch-confirm';
        batchConfirmEl.hidden = true;

        batchConfirmTextEl = document.createElement('span');
        batchConfirmTextEl.className = 'mask-batch-confirm-text';

        const confirmActionsEl = document.createElement('div');
        confirmActionsEl.className = 'mask-batch-confirm-actions';

        batchConfirmYesBtn = document.createElement('button');
        batchConfirmYesBtn.type = 'button';
        batchConfirmYesBtn.className = 'mask-batch-confirm-btn';
        batchConfirmYesBtn.dataset.maskConfirm = 'yes';
        batchConfirmYesBtn.textContent = '确认';
        batchConfirmYesBtn.addEventListener('click', () => {
          if (pendingBatchTarget === null) return;
          void executeBatchMask(pendingBatchTarget);
        });

        batchConfirmNoBtn = document.createElement('button');
        batchConfirmNoBtn.type = 'button';
        batchConfirmNoBtn.className = 'mask-batch-cancel-btn';
        batchConfirmNoBtn.dataset.maskConfirm = 'no';
        batchConfirmNoBtn.textContent = '取消';
        batchConfirmNoBtn.addEventListener('click', () => {
          if (unmounted || appCtx.isStale()) return;
          pendingBatchTarget = null;
          renderBatchBar();
        });

        confirmActionsEl.appendChild(batchConfirmYesBtn);
        confirmActionsEl.appendChild(batchConfirmNoBtn);
        batchConfirmEl.appendChild(batchConfirmTextEl);
        batchConfirmEl.appendChild(confirmActionsEl);

        batchStatusEl = document.createElement('div');
        batchStatusEl.className = 'mask-batch-status';
        batchStatusEl.setAttribute('aria-live', 'polite');
        batchStatusEl.hidden = true;

        batchBarEl.appendChild(batchActionsEl);
        batchBarEl.appendChild(batchConfirmEl);
        batchBarEl.appendChild(batchStatusEl);
        renderBatchBar();
      }

      onPageHide = () => {
        if (unmounted) return;
        reqAbortCtrl.abort();
        reqAbortCtrl = new AbortController();
        batchSeq += 1;
        batchBusy = false;
        pendingBatchTarget = null;
        batchStatusText = '';
        for (const entry of cardEntries) {
          entry.state.seq += 1;
          entry.state.busy = false;
          entry.state.postInFlight = false;
          renderCardMask(entry);
        }
        renderBatchBar();
      };

      onPageShow = ev => {
        if (unmounted || appCtx.isStale()) return;
        if (ev && ev.persisted && cardEntries.length > 0) {
          for (const entry of cardEntries) {
            void fetchCameraMask(entry);
          }
        }
      };

      if (win && typeof win.addEventListener === 'function') {
        win.addEventListener('pagehide', onPageHide);
        win.addEventListener('pageshow', onPageShow);
      }

      // Non-blocking initial mask status hydration for all cameras.
      for (const entry of cardEntries) {
        void fetchCameraMask(entry);
      }
    }
  }

  wrapEl.appendChild(headerEl);
  wrapEl.appendChild(listEl);
  if (batchBarEl) {
    wrapEl.appendChild(batchBarEl);
  }
  viewEl.appendChild(wrapEl);
  rootEl.appendChild(viewEl);

  return {
    unmount() {
      if (unmounted) return;
      unmounted = true;
      batchSeq += 1;
      reqAbortCtrl.abort();
      if (win && typeof win.removeEventListener === 'function') {
        if (onPageHide) win.removeEventListener('pagehide', onPageHide);
        if (onPageShow) win.removeEventListener('pageshow', onPageShow);
      }
    },
  };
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
  let homeStreamsRefreshInFlight = null;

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
    homeStreamsRefreshInFlight = null;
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
    if (!Object.hasOwn(streamsData.cameras, src)) {
      return null;
    }
    return {
      ...streamsData.cameras[src],
      mask: Boolean(streamsData.permissions && streamsData.permissions.mask),
    };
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

  function makeHomeHandlers(mySeq, appCtx) {
    const h = {
      onLogoutSubmit: clearSavedHash,
      onRefreshStreams: () => {
        if (mySeq !== navSeq) return;
        if (homeStreamsRefreshInFlight) return;
        const p = loadHomeStreams(mySeq, appCtx, true).finally(() => {
          if (homeStreamsRefreshInFlight === p) {
            homeStreamsRefreshInFlight = null;
          }
        });
        homeStreamsRefreshInFlight = p;
      },
      window: win,
    };
    if (deps.fetch) {
      h.fetch = deps.fetch;
    }
    return h;
  }

  function mountHome(mySeq, state, appCtx) {
    if (mySeq !== navSeq) return;
    unmountActiveView();
    const res = renderHome(rootEl, state, appCtx, makeHomeHandlers(mySeq, appCtx));
    if (mySeq !== navSeq) {
      if (res && typeof res.unmount === 'function') {
        try {
          res.unmount();
        } catch (_) {}
      }
      return;
    }
    activeController = res && typeof res.unmount === 'function' ? res : null;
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
        mountHome(mySeq, { loading: false, error: null, data: streamsData }, appCtx);
      }
    } catch (err) {
      if (mySeq !== navSeq) return;
      if (background) return;
      mountHome(
        mySeq,
        { loading: false, error: err && err.message ? err.message : String(err), data: null },
        appCtx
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
    homeStreamsRefreshInFlight = null;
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
        mountHome(mySeq, { loading: false, error: null, data: streamsData }, appCtx);
        void loadHomeStreams(mySeq, appCtx, true);
      } else {
        mountHome(mySeq, { loading: true, error: null, data: null }, appCtx);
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
    homeStreamsRefreshInFlight = null;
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
