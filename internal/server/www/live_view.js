import {
  captureVideoSnapshot,
  createMediaSaveBanner,
  formatElapsedMMSS,
  localizeRecordError,
} from './capture.js';

const SVG_NS = 'http://www.w3.org/2000/svg';

function createSvgEl(tag, attrs) {
  const el = document.createElementNS(SVG_NS, tag);
  for (const [key, value] of Object.entries(attrs)) {
    el.setAttribute(key, value);
  }
  return el;
}

function buildMicOffIcon() {
  const svg = createSvgEl('svg', {
    class: 'icon-off',
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    'stroke-width': '2',
    'stroke-linecap': 'round',
    'stroke-linejoin': 'round',
    'aria-hidden': 'true',
  });
  svg.appendChild(createSvgEl('line', { x1: '2', y1: '2', x2: '22', y2: '22' }));
  svg.appendChild(createSvgEl('path', { d: 'M18.89 13.23A7.12 7.12 0 0 0 19 12v-2' }));
  svg.appendChild(createSvgEl('path', { d: 'M5 10v2a7 7 0 0 0 12 5' }));
  svg.appendChild(createSvgEl('path', { d: 'M15 9.34V5a3 3 0 0 0-5.68-1.33' }));
  svg.appendChild(createSvgEl('path', { d: 'M9 9v3a3 3 0 0 0 5.12 2.12' }));
  svg.appendChild(createSvgEl('line', { x1: '12', y1: '19', x2: '12', y2: '22' }));
  return svg;
}

function buildMicOnIcon() {
  const svg = createSvgEl('svg', {
    class: 'icon-on',
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    'stroke-width': '2',
    'stroke-linecap': 'round',
    'stroke-linejoin': 'round',
    'aria-hidden': 'true',
  });
  svg.appendChild(createSvgEl('path', { d: 'M12 2a3 3 0 0 0-3 3v7a3 3 0 0 0 6 0V5a3 3 0 0 0-3-3z' }));
  svg.appendChild(createSvgEl('path', { d: 'M19 10v2a7 7 0 0 1-14 0v-2' }));
  svg.appendChild(createSvgEl('line', { x1: '12', y1: '19', x2: '12', y2: '22' }));
  return svg;
}

function stopStreamTracks(stream) {
  if (!stream) return;
  for (const track of stream.getTracks()) {
    try {
      track.stop();
    } catch (_) {}
  }
}

function clamp01(v) {
  if (v < 0) return 0;
  if (v > 1) return 1;
  return v;
}

function parseZoomPayload(data) {
  if (!data || typeof data !== 'object') return null;
  const { zoom, level, max_level: maxLevel } = data;
  if (
    !Number.isFinite(zoom) ||
    !Number.isInteger(level) ||
    !Number.isInteger(maxLevel) ||
    maxLevel < 0 ||
    level < 0 ||
    level > maxLevel
  ) {
    return null;
  }
  return { zoom: clamp01(zoom), level, max_level: maxLevel };
}

function parseMaskPayload(data) {
  if (!data || typeof data !== 'object' || typeof data.enabled !== 'boolean') {
    return null;
  }
  return { enabled: data.enabled };
}

function localizeServerMessage(raw, fallback) {
  if (!raw) return fallback;
  const lower = String(raw).toLowerCase();
  if (lower.includes('viewer too slow')) return '网络较慢，连接已断开';
  if (lower.includes('talk not allowed')) return '无对讲权限';
  if (lower.includes('forbidden')) return '无权限访问';
  if (lower.includes('talk disabled')) return '该摄像头未开启对讲';
  if (lower.includes('camera not found')) return '未找到该摄像头';
  if (lower.includes('unsupported codec')) return '浏览器不支持所需音视频编码';
  if (lower.includes('permission') || lower.includes('notallowed')) return '未获得麦克风权限';
  if (lower.includes('notfound')) return '未检测到麦克风设备';
  return fallback;
}

export function mountLiveView(rootEl, params, appCtx) {
  const src = params && typeof params.src === 'string' ? params.src : '';
  const wantInitialMic = Boolean(params && params.microphone);

  const abortCtrl = new AbortController();
  const { signal } = abortCtrl;

  // --- Construct DOM strictly via safe DOM APIs ---
  rootEl.replaceChildren();

  const viewEl = document.createElement('div');
  viewEl.className = 'view-live';

  const topbarEl = document.createElement('div');
  topbarEl.className = 'topbar';

  const backBtn = document.createElement('a');
  backBtn.className = 'back-btn';
  backBtn.setAttribute('aria-label', '返回摄像头列表');
  backBtn.textContent = '←';
  appCtx.bindSpaLink(backBtn, '#/');

  const metaEl = document.createElement('div');
  metaEl.className = 'meta';

  const titleEl = document.createElement('span');
  titleEl.className = 'cam-title';
  titleEl.textContent = src || '未知摄像头';

  const statusEl = document.createElement('span');
  statusEl.className = 'status';
  statusEl.textContent = '连接中…';

  const audioBtnEl = document.createElement('button');
  audioBtnEl.className = 'audio-btn';
  audioBtnEl.type = 'button';
  audioBtnEl.dataset.muted = 'false';
  audioBtnEl.setAttribute('aria-label', '切换声音');
  audioBtnEl.textContent = '声音已开';

  const maskBtnEl = document.createElement('button');
  maskBtnEl.className = 'mask-btn';
  maskBtnEl.type = 'button';
  maskBtnEl.dataset.state = 'loading';
  maskBtnEl.setAttribute('aria-label', '切换镜头遮蔽');
  maskBtnEl.textContent = '…';
  maskBtnEl.hidden = true;

  metaEl.appendChild(titleEl);
  metaEl.appendChild(statusEl);
  metaEl.appendChild(audioBtnEl);
  metaEl.appendChild(maskBtnEl);

  topbarEl.appendChild(backBtn);
  topbarEl.appendChild(metaEl);

  const stageEl = document.createElement('div');
  stageEl.className = 'stage';
  stageEl.title = '点击开启声音';

  const videoEl = document.createElement('video');
  videoEl.autoplay = true;
  videoEl.playsInline = true;
  videoEl.setAttribute('autoplay', '');
  videoEl.setAttribute('playsinline', '');
  stageEl.appendChild(videoEl);

  const maskOverlayEl = document.createElement('div');
  maskOverlayEl.className = 'mask-overlay';
  maskOverlayEl.hidden = true;

  const maskCardEl = document.createElement('div');
  maskCardEl.className = 'mask-overlay-card';

  const maskTitleEl = document.createElement('div');
  maskTitleEl.className = 'mask-overlay-title';
  maskTitleEl.textContent = '镜头已遮蔽';

  const maskOverlayErrorEl = document.createElement('div');
  maskOverlayErrorEl.className = 'mask-overlay-error';
  maskOverlayErrorEl.hidden = true;

  const maskUnmaskBtnEl = document.createElement('button');
  maskUnmaskBtnEl.type = 'button';
  maskUnmaskBtnEl.className = 'mask-unmask-btn';
  maskUnmaskBtnEl.textContent = '取消遮蔽';
  maskUnmaskBtnEl.hidden = true;

  maskCardEl.appendChild(maskTitleEl);
  maskCardEl.appendChild(maskOverlayErrorEl);
  maskCardEl.appendChild(maskUnmaskBtnEl);
  maskOverlayEl.appendChild(maskCardEl);
  stageEl.appendChild(maskOverlayEl);

  const controlsEl = document.createElement('div');
  controlsEl.className = 'controls';

  const talkHintEl = document.createElement('div');
  talkHintEl.className = 'talk-hint';
  talkHintEl.hidden = true;

  const controlsRowEl = document.createElement('div');
  controlsRowEl.className = 'controls-row';

  const ptzEl = document.createElement('div');
  ptzEl.className = 'ptz-controls';
  ptzEl.hidden = true;

  const ptzPadEl = document.createElement('div');
  ptzPadEl.className = 'ptz';
  ptzPadEl.setAttribute('role', 'group');
  ptzPadEl.setAttribute('aria-label', '云台方向');

  const ptzButtons = [
    { col: '2', row: '1', ptz: '0,0.1,0', label: '向上转动', text: '▲' },
    { col: '1', row: '2', ptz: '-0.05,0,0', label: '向左转动', text: '◀' },
    { col: '2', row: '2', ptz: '0,-0.1,0', label: '向下转动', text: '▼' },
    { col: '3', row: '2', ptz: '0.05,0,0', label: '向右转动', text: '▶' },
  ];
  for (const spec of ptzButtons) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.style.gridColumn = spec.col;
    btn.style.gridRow = spec.row;
    btn.dataset.ptz = spec.ptz;
    btn.setAttribute('aria-label', spec.label);
    btn.textContent = spec.text;
    ptzPadEl.appendChild(btn);
  }

  const ptzZoomEl = document.createElement('div');
  ptzZoomEl.className = 'ptz-zoom';
  ptzZoomEl.setAttribute('role', 'group');
  ptzZoomEl.setAttribute('aria-label', '画面缩放');

  const zoomInBtn = document.createElement('button');
  zoomInBtn.type = 'button';
  zoomInBtn.dataset.zoom = 'in';
  zoomInBtn.setAttribute('aria-label', '放大');
  zoomInBtn.title = '放大';
  zoomInBtn.textContent = '+';

  const zoomValueEl = document.createElement('span');
  zoomValueEl.className = 'ptz-zoom-value';
  zoomValueEl.setAttribute('aria-live', 'polite');
  zoomValueEl.textContent = '—';

  const zoomOutBtn = document.createElement('button');
  zoomOutBtn.type = 'button';
  zoomOutBtn.dataset.zoom = 'out';
  zoomOutBtn.setAttribute('aria-label', '缩小');
  zoomOutBtn.title = '缩小';
  zoomOutBtn.textContent = '\u2212';

  ptzZoomEl.appendChild(zoomInBtn);
  ptzZoomEl.appendChild(zoomValueEl);
  ptzZoomEl.appendChild(zoomOutBtn);

  ptzEl.appendChild(ptzPadEl);
  ptzEl.appendChild(ptzZoomEl);

  const talkWrapEl = document.createElement('div');
  talkWrapEl.className = 'talk-wrap';
  talkWrapEl.hidden = true;

  const talkBtnEl = document.createElement('button');
  talkBtnEl.className = 'talk-btn';
  talkBtnEl.type = 'button';
  talkBtnEl.dataset.state = 'idle';
  talkBtnEl.setAttribute('aria-label', '开启对讲');
  talkBtnEl.title = '开启对讲';
  talkBtnEl.setAttribute('aria-pressed', 'false');
  talkBtnEl.appendChild(buildMicOffIcon());
  talkBtnEl.appendChild(buildMicOnIcon());

  talkWrapEl.appendChild(talkBtnEl);

  controlsRowEl.appendChild(ptzEl);
  controlsRowEl.appendChild(talkWrapEl);

  const captureHintEl = document.createElement('div');
  captureHintEl.className = 'capture-hint';
  captureHintEl.hidden = true;

  const captureControlsEl = document.createElement('div');
  captureControlsEl.className = 'capture-controls';
  captureControlsEl.setAttribute('role', 'group');
  captureControlsEl.setAttribute('aria-label', '截图与录制');

  const snapshotBtnEl = document.createElement('button');
  snapshotBtnEl.type = 'button';
  snapshotBtnEl.className = 'capture-btn';
  snapshotBtnEl.dataset.capture = 'snapshot';
  snapshotBtnEl.setAttribute('aria-label', '截图');
  snapshotBtnEl.textContent = '截图';

  const recordModeEl = document.createElement('select');
  recordModeEl.className = 'record-mode-select';
  recordModeEl.setAttribute('aria-label', '录制模式');
  for (const [val, label] of [
    ['both', '音视频'],
    ['video_only', '仅视频'],
    ['audio_only', '仅音频'],
  ]) {
    const opt = document.createElement('option');
    opt.value = val;
    opt.textContent = label;
    recordModeEl.appendChild(opt);
  }
  recordModeEl.value = 'both';

  const recordBtnEl = document.createElement('button');
  recordBtnEl.type = 'button';
  recordBtnEl.className = 'capture-btn capture-btn-record';
  recordBtnEl.dataset.capture = 'record';
  recordBtnEl.dataset.state = 'idle';
  recordBtnEl.setAttribute('aria-label', '开始录制');
  recordBtnEl.setAttribute('aria-pressed', 'false');
  recordBtnEl.textContent = '录像';

  captureControlsEl.appendChild(snapshotBtnEl);
  captureControlsEl.appendChild(recordModeEl);
  captureControlsEl.appendChild(recordBtnEl);

  controlsEl.appendChild(talkHintEl);
  controlsEl.appendChild(controlsRowEl);
  const maskHintEl = document.createElement('div');
  maskHintEl.className = 'mask-hint';
  maskHintEl.hidden = true;

  controlsEl.appendChild(captureHintEl);
  controlsEl.appendChild(captureControlsEl);
  controlsEl.appendChild(maskHintEl);

  const saveBanner = createMediaSaveBanner({
    onUnauthorized: () => appCtx.redirectToLogin(),
    onForbidden: () => handleForbidden(),
  });

  viewEl.appendChild(topbarEl);
  viewEl.appendChild(stageEl);
  viewEl.appendChild(saveBanner.el);
  viewEl.appendChild(controlsEl);
  rootEl.appendChild(viewEl);

  document.title = (src ? src + ' — ' : '') + '实时画面';

  // --- Per-Mount State ---
  let unmounted = false;
  let talkEnabled = false;
  let userMuted = false;
  let iceServers = [];
  let ws = null;
  let pc = null;
  let micTransceiver = null;
  let micStream = null;
  let pendingInitialMicStream = null;
  let initialMicPromise = null;
  let initialMicConsumed = false;
  let pendingInitialMic = wantInitialMic;
  let pendingRemoteCandidates = [];
  let talkDesired = false;
  let talkState = 'idle';
  let negotiating = false;
  let pendingRenegotiate = false;
  let closedByUser = false;
  let forbidden = false;
  let reconnectTimer = null;
  let reconnectDelayMs = 1000;
  let zoomState = null;
  let zoomBusy = false;
  let zoomSeq = 0;
  let maskCanMutate = false;
  let maskState = null;
  let maskBusy = false;
  let maskSeq = 0;
  let maskErrorText = '';
  let recordState = 'idle'; // 'idle' | 'starting' | 'waiting_keyframe' | 'recording' | 'finalizing'
  let recordMode = 'both';
  let recordStartMs = 0;
  let recordTimer = null;
  let snapshotBusy = false;

  function setCaptureHint(text, tone = '') {
    captureHintEl.textContent = text || '';
    captureHintEl.dataset.tone = tone;
    captureHintEl.hidden = !text;
  }

  function stopRecordTimer() {
    if (recordTimer !== null) {
      clearInterval(recordTimer);
      recordTimer = null;
    }
  }

  function renderRecordUI() {
    const active =
      recordState === 'starting' ||
      recordState === 'waiting_keyframe' ||
      recordState === 'recording' ||
      recordState === 'finalizing';
    recordBtnEl.dataset.state = recordState;
    recordModeEl.disabled = forbidden || active;
    snapshotBtnEl.disabled = forbidden || snapshotBusy;

    switch (recordState) {
      case 'starting':
        recordBtnEl.disabled = true;
        recordBtnEl.textContent = '请求录制…';
        recordBtnEl.setAttribute('aria-label', '正在请求录制');
        recordBtnEl.setAttribute('aria-pressed', 'true');
        break;
      case 'waiting_keyframe':
        recordBtnEl.disabled = forbidden;
        recordBtnEl.textContent = recordMode === 'audio_only' ? '等待音频…' : '等待关键帧…';
        recordBtnEl.setAttribute('aria-label', '取消录制');
        recordBtnEl.setAttribute('aria-pressed', 'true');
        break;
      case 'recording': {
        recordBtnEl.disabled = forbidden;
        const elapsed = Math.max(0, Date.now() - recordStartMs);
        recordBtnEl.textContent = '停止 ' + formatElapsedMMSS(elapsed);
        recordBtnEl.setAttribute('aria-label', '停止录制');
        recordBtnEl.setAttribute('aria-pressed', 'true');
        break;
      }
      case 'finalizing':
        recordBtnEl.disabled = true;
        recordBtnEl.textContent = '合成中…';
        recordBtnEl.setAttribute('aria-label', '正在合成录制文件');
        recordBtnEl.setAttribute('aria-pressed', 'true');
        break;
      default:
        recordBtnEl.disabled = forbidden;
        recordBtnEl.textContent = '录像';
        recordBtnEl.setAttribute('aria-label', '开始录制');
        recordBtnEl.setAttribute('aria-pressed', 'false');
        break;
    }
  }

  function resetRecordingState(hint = '', tone = '') {
    stopRecordTimer();
    recordState = 'idle';
    recordStartMs = 0;
    renderRecordUI();
    if (hint) {
      setCaptureHint(hint, tone);
    }
  }

  function handleRecordStateMessage(msg) {
    if (unmounted || appCtx.isStale() || forbidden) return;
    if (
      msg.state === 'error' &&
      typeof msg.error === 'string' &&
      msg.error.toLowerCase().includes('already in progress') &&
      (recordState === 'waiting_keyframe' ||
        recordState === 'recording' ||
        recordState === 'finalizing')
    ) {
      setCaptureHint(localizeRecordError(msg.error, '录制失败'), 'error');
      return;
    }
    if (msg.mode) {
      recordMode = msg.mode;
    }
    switch (msg.state) {
      case 'waiting_keyframe':
        stopRecordTimer();
        recordState = 'waiting_keyframe';
        setCaptureHint('');
        renderRecordUI();
        break;
      case 'recording': {
        stopRecordTimer();
        recordState = 'recording';
        const baseMs =
          typeof msg.duration_ms === 'number' && Number.isFinite(msg.duration_ms) && msg.duration_ms > 0
            ? msg.duration_ms
            : 0;
        recordStartMs = Date.now() - baseMs;
        setCaptureHint('');
        renderRecordUI();
        recordTimer = setInterval(() => {
          if (unmounted || appCtx.isStale() || recordState !== 'recording') {
            stopRecordTimer();
            return;
          }
          renderRecordUI();
        }, 1000);
        break;
      }
      case 'finalizing':
        stopRecordTimer();
        recordState = 'finalizing';
        setCaptureHint('');
        renderRecordUI();
        break;
      case 'ready':
        resetRecordingState('');
        setCaptureHint('');
        saveBanner.showRecording({
          id: msg.id,
          filename: msg.filename,
          mimeType: msg.mime_type,
          mode: msg.mode || recordMode,
          durationMs: msg.duration_ms || 0,
          bytes: msg.bytes || 0,
          expiresAt: msg.expires_at || 0,
        });
        break;
      case 'cancelled':
        resetRecordingState('');
        setCaptureHint('');
        break;
      case 'error':
        resetRecordingState(localizeRecordError(msg.error, '录制失败'), 'error');
        break;
      default:
        resetRecordingState('');
        break;
    }
  }

  function renderZoomState() {
    if (zoomState !== null) {
      zoomValueEl.textContent = Math.round(clamp01(zoomState.zoom) * 100) + '%';
    } else {
      zoomValueEl.textContent = '—';
    }
    zoomInBtn.disabled = zoomBusy || (zoomState !== null && zoomState.level >= zoomState.max_level);
    zoomOutBtn.disabled = zoomBusy || (zoomState !== null && zoomState.level <= 0);
  }

  function renderMaskUI() {
    const showBtn = maskCanMutate && !forbidden;
    maskBtnEl.hidden = !showBtn;
    if (showBtn) {
      if (maskState === null && maskBusy) {
        maskBtnEl.dataset.state = 'loading';
        maskBtnEl.textContent = '…';
        maskBtnEl.disabled = true;
        maskBtnEl.setAttribute('aria-label', '正在获取镜头遮蔽状态');
      } else if (maskState === false) {
        maskBtnEl.dataset.state = 'off';
        maskBtnEl.textContent = '遮蔽镜头';
        maskBtnEl.setAttribute('aria-pressed', 'false');
        maskBtnEl.setAttribute('aria-label', '遮蔽镜头');
        maskBtnEl.disabled = maskBusy;
      } else if (maskState === true) {
        maskBtnEl.dataset.state = 'on';
        maskBtnEl.textContent = '已遮蔽';
        maskBtnEl.setAttribute('aria-pressed', 'true');
        maskBtnEl.setAttribute('aria-label', '取消遮蔽镜头');
        maskBtnEl.disabled = maskBusy;
      } else {
        maskBtnEl.dataset.state = 'error';
        maskBtnEl.textContent = '遮蔽状态';
        maskBtnEl.setAttribute('aria-label', '重试获取镜头遮蔽状态');
        maskBtnEl.disabled = false;
      }
    } else {
      maskBtnEl.disabled = true;
    }

    const showOverlay = !forbidden && maskState === true;
    maskOverlayEl.hidden = !showOverlay;

    const showUnmask = showOverlay && maskCanMutate;
    maskUnmaskBtnEl.hidden = !showUnmask;
    maskUnmaskBtnEl.disabled = !showUnmask || maskBusy;
    maskUnmaskBtnEl.textContent = maskBusy ? '正在开启…' : '取消遮蔽';

    if (showOverlay && maskErrorText) {
      maskOverlayErrorEl.textContent = maskErrorText;
      maskOverlayErrorEl.hidden = false;
      maskHintEl.textContent = '';
      maskHintEl.hidden = true;
    } else if (!showOverlay && !forbidden && maskErrorText) {
      maskOverlayErrorEl.textContent = '';
      maskOverlayErrorEl.hidden = true;
      maskHintEl.textContent = maskErrorText;
      maskHintEl.hidden = false;
    } else {
      maskOverlayErrorEl.textContent = '';
      maskOverlayErrorEl.hidden = true;
      maskHintEl.textContent = '';
      maskHintEl.hidden = true;
    }
  }

  function setStatus(text) {
    statusEl.textContent = text;
  }

  function setTalkUI(state, hint) {
    talkState = state;
    talkBtnEl.dataset.state = state;
    switch (state) {
      case 'connecting':
        talkBtnEl.setAttribute('aria-label', '正在连接对讲');
        talkBtnEl.title = '正在连接对讲';
        talkBtnEl.setAttribute('aria-pressed', 'true');
        talkHintEl.dataset.tone = 'connecting';
        talkHintEl.textContent = hint || '正在连接…';
        break;
      case 'active':
        talkBtnEl.setAttribute('aria-label', '关闭对讲');
        talkBtnEl.title = '关闭对讲';
        talkBtnEl.setAttribute('aria-pressed', 'true');
        talkHintEl.dataset.tone = 'active';
        talkHintEl.textContent = hint || '正在对讲';
        break;
      case 'preempted':
      case 'error':
        talkBtnEl.setAttribute('aria-label', '开启对讲');
        talkBtnEl.title = '开启对讲';
        talkBtnEl.setAttribute('aria-pressed', 'false');
        talkHintEl.dataset.tone = 'error';
        talkHintEl.textContent = hint || '';
        break;
      default:
        talkBtnEl.setAttribute('aria-label', '开启对讲');
        talkBtnEl.title = '开启对讲';
        talkBtnEl.setAttribute('aria-pressed', 'false');
        talkHintEl.dataset.tone = '';
        talkHintEl.textContent = hint || '';
        break;
    }
    talkHintEl.hidden = !talkHintEl.textContent;
  }

  function stopLocalMic() {
    if (micStream) {
      stopStreamTracks(micStream);
      micStream = null;
    }
    if (pendingInitialMicStream) {
      stopStreamTracks(pendingInitialMicStream);
      pendingInitialMicStream = null;
    }
  }

  function updateAudioUI() {
    const muted = Boolean(videoEl.muted);
    audioBtnEl.dataset.muted = muted ? 'true' : 'false';
    audioBtnEl.textContent = muted ? '已静音 · 点此开启' : '声音已开';
    audioBtnEl.setAttribute('aria-pressed', muted ? 'false' : 'true');
  }

  function tryPlay(unmute) {
    if (unmounted) return;
    if (unmute && !userMuted) {
      videoEl.muted = false;
    }
    updateAudioUI();
    const p = videoEl.play();
    if (p && typeof p.catch === 'function') {
      p.catch(err => {
        if (unmounted) return;
        if (!videoEl.muted && err && err.name === 'NotAllowedError') {
          videoEl.muted = true;
          updateAudioUI();
          const fallback = videoEl.play();
          if (fallback && typeof fallback.catch === 'function') {
            fallback.catch(() => {});
          }
        }
      });
    }
  }

  function cleanupSession() {
    talkDesired = false;
    initialMicPromise = null;
    stopLocalMic();
    micTransceiver = null;
    pendingRemoteCandidates = [];
    negotiating = false;
    pendingRenegotiate = false;
    stopRecordTimer();
    if (recordState !== 'idle') {
      recordState = 'idle';
      recordStartMs = 0;
      renderRecordUI();
    }
    if (pc) {
      try {
        pc.close();
      } catch (_) {}
      pc = null;
    }
    if (ws) {
      try {
        ws.close();
      } catch (_) {}
      ws = null;
    }
    try {
      videoEl.pause();
    } catch (_) {}
    videoEl.srcObject = null;
  }

  function handleForbidden() {
    if (forbidden) return;
    forbidden = true;
    closedByUser = true;
    zoomSeq += 1;
    zoomBusy = false;
    zoomState = null;
    renderZoomState();
    zoomInBtn.disabled = true;
    zoomOutBtn.disabled = true;
    maskCanMutate = false;
    maskSeq += 1;
    maskBusy = false;
    maskState = null;
    maskErrorText = '';
    renderMaskUI();
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    ptzEl.hidden = true;
    talkEnabled = false;
    talkWrapEl.hidden = true;
    talkHintEl.dataset.tone = '';
    talkHintEl.textContent = '';
    talkHintEl.hidden = true;
    captureControlsEl.hidden = true;
    setCaptureHint('');
    resetRecordingState('');
    saveBanner.destroy();
    cleanupSession();
    setStatus('无权限访问');
    if (!unmounted && !appCtx.isStale()) {
      appCtx.markForbidden('无权限访问');
    }
  }

  function sendWS(msg) {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(msg));
      return true;
    }
    return false;
  }

  async function sendOffer() {
    const peer = pc;
    const socket = ws;
    if (unmounted || appCtx.isStale() || !peer || !socket || socket.readyState !== WebSocket.OPEN) return;
    if (negotiating) {
      pendingRenegotiate = true;
      return;
    }
    negotiating = true;
    try {
      const offer = await peer.createOffer();
      if (unmounted || appCtx.isStale() || pc !== peer || ws !== socket) {
        if (pc === peer) {
          negotiating = false;
        }
        return;
      }
      await peer.setLocalDescription(offer);
      if (unmounted || appCtx.isStale() || pc !== peer || ws !== socket) {
        if (pc === peer) {
          negotiating = false;
        }
        return;
      }
      const sdp = peer.localDescription ? peer.localDescription.sdp : offer.sdp;
      sendWS({ type: 'webrtc/offer', sdp });
    } catch (_) {
      if (pc === peer) {
        negotiating = false;
      }
      if (unmounted || appCtx.isStale() || pc !== peer) return;
      setStatus('建立连接失败');
    }
  }

  async function attachMicStreamAndOffer(stream, peer, socket) {
    if (unmounted || appCtx.isStale() || !talkDesired || pc !== peer || ws !== socket) {
      stopStreamTracks(stream);
      return;
    }
    stopLocalMic();
    micStream = stream;
    const track = stream.getAudioTracks()[0];
    if (!track) {
      throw new Error('NotFound');
    }
    if (micTransceiver) {
      await micTransceiver.sender.replaceTrack(track);
      if (unmounted || appCtx.isStale() || !talkDesired || pc !== peer || ws !== socket) {
        stopLocalMic();
        return;
      }
      micTransceiver.direction = 'sendonly';
    } else {
      micTransceiver = peer.addTransceiver(track, { direction: 'sendonly', streams: [stream] });
    }
    // Re-trigger playback after getUserMedia in case iOS Safari paused/muted
    // <video> when switching AVAudioSession to PlayAndRecord.
    tryPlay(!userMuted);
    await sendOffer();
  }

  async function enableTalk() {
    if (unmounted || appCtx.isStale()) return;
    const peer = pc;
    const socket = ws;
    if (!peer || !socket || socket.readyState !== WebSocket.OPEN) {
      setTalkUI('error', '视频尚未连接');
      return;
    }
    if (!navigator.mediaDevices || typeof navigator.mediaDevices.getUserMedia !== 'function') {
      setTalkUI('error', '对讲需要 HTTPS');
      return;
    }
    talkDesired = true;
    setTalkUI('connecting', '');
    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        audio: {
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
        },
      });
      await attachMicStreamAndOffer(stream, peer, socket);
    } catch (err) {
      if (unmounted || appCtx.isStale()) return;
      talkDesired = false;
      stopLocalMic();
      const raw = err && (err.name || err.message) ? (err.name + ' ' + (err.message || '')) : '';
      setTalkUI('error', localizeServerMessage(raw, '麦克风不可用'));
    }
  }

  async function disableTalk() {
    talkDesired = false;
    pendingInitialMic = false;
    initialMicPromise = null;
    stopLocalMic();
    sendWS({ type: 'talk/stop' });
    const peer = pc;
    if (micTransceiver && peer) {
      try {
        await micTransceiver.sender.replaceTrack(null);
        if (unmounted || appCtx.isStale() || pc !== peer) return;
        micTransceiver.direction = 'inactive';
        await sendOffer();
      } catch (_) {}
    }
    if (!unmounted && !appCtx.isStale() && talkState === 'connecting') {
      setTalkUI('idle', '');
    }
  }

  async function handleTalkStateMessage(msg) {
    if (unmounted || appCtx.isStale()) return;
    if (msg.active) {
      talkDesired = true;
      setTalkUI('active', '');
      tryPlay(!userMuted);
      return;
    }
    talkDesired = false;
    stopLocalMic();
    const peer = pc;
    if (micTransceiver && micTransceiver.direction !== 'inactive' && peer) {
      try {
        await micTransceiver.sender.replaceTrack(null);
        if (unmounted || appCtx.isStale() || pc !== peer) return;
        micTransceiver.direction = 'inactive';
        await sendOffer();
        if (unmounted || appCtx.isStale()) return;
      } catch (_) {}
    }
    if (msg.reason === 'preempted') {
      setTalkUI('preempted', '已被其他设备接管');
    } else if (msg.reason === 'error') {
      setTalkUI('error', localizeServerMessage(msg.error, '对讲失败'));
    } else {
      setTalkUI('idle', '');
    }
  }

  function scheduleReconnect() {
    if (unmounted || appCtx.isStale() || closedByUser || forbidden || reconnectTimer) return;
    const delay = reconnectDelayMs;
    reconnectDelayMs = Math.min(reconnectDelayMs * 2, 5000);
    setStatus('重新连接中…');
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      if (unmounted || appCtx.isStale()) return;
      void connect(false);
    }, delay);
  }

  async function checkAccessAfterWSFailure() {
    try {
      const resp = await fetch('api/streams', { cache: 'no-store', signal });
      if (unmounted || appCtx.isStale()) return true;
      if (resp.status === 401) {
        appCtx.redirectToLogin();
        return true;
      }
      if (resp.status === 403) {
        handleForbidden();
        return true;
      }
      if (resp.ok) {
        const data = await resp.json();
        if (unmounted || appCtx.isStale()) return true;
        if (data.permissions && !data.permissions.live) {
          handleForbidden();
          return true;
        }
      }
    } catch (_) {}
    return unmounted || appCtx.isStale();
  }

  // --- Synchronous Gesture Contract: MediaStream unlock + optional getUserMedia ---
  const camInfo = appCtx.getCameraInfo ? appCtx.getCameraInfo(src) : null;
  maskCanMutate = Boolean(camInfo && camInfo.mask);
  renderMaskUI();
  if (camInfo) {
    if (camInfo.ptz) {
      ptzEl.hidden = false;
    }
    if (camInfo.talk) {
      talkEnabled = true;
      talkWrapEl.hidden = false;
    }
  }

  let initialRemoteStream = new MediaStream();
  videoEl.srcObject = initialRemoteStream;
  videoEl.muted = false;
  tryPlay(true);

  if (
    wantInitialMic &&
    camInfo &&
    Boolean(camInfo.talk) &&
    navigator.mediaDevices &&
    typeof navigator.mediaDevices.getUserMedia === 'function'
  ) {
    talkDesired = true;
    setTalkUI('connecting', '');
    initialMicPromise = navigator.mediaDevices.getUserMedia({
      audio: {
        echoCancellation: true,
        noiseSuppression: true,
        autoGainControl: true,
      },
    });
    initialMicPromise.then(
      stream => {
        if (unmounted || appCtx.isStale() || !talkDesired) {
          stopStreamTracks(stream);
          return;
        }
        if (!initialMicConsumed) {
          pendingInitialMicStream = stream;
        }
      },
      () => {}
    );
  }

  // --- Local DOM & Window Event Listeners ---
  videoEl.addEventListener('volumechange', updateAudioUI);
  updateAudioUI();

  audioBtnEl.addEventListener('click', ev => {
    ev.stopPropagation();
    if (videoEl.muted) {
      userMuted = false;
      tryPlay(true);
    } else {
      userMuted = true;
      videoEl.muted = true;
      updateAudioUI();
    }
  });

  stageEl.addEventListener('click', () => {
    userMuted = false;
    tryPlay(true);
  });

  maskOverlayEl.addEventListener('click', ev => {
    ev.stopPropagation();
  });

  maskUnmaskBtnEl.addEventListener('click', ev => {
    ev.stopPropagation();
    if (!maskCanMutate || maskBusy || unmounted || forbidden) return;
    void setMask(false);
  });

  maskBtnEl.addEventListener('click', ev => {
    ev.stopPropagation();
    if (!maskCanMutate || maskBusy || unmounted || forbidden) return;
    if (maskState === null) {
      void refreshMask();
      return;
    }
    void setMask(!maskState);
  });

  async function refreshMask() {
    if (unmounted || appCtx.isStale() || forbidden || !src || !camInfo) return;
    const reqSeq = ++maskSeq;
    const wasUnknown = maskState === null;
    if (wasUnknown) {
      maskBusy = true;
      renderMaskUI();
    }
    try {
      const resp = await fetch('api/lens-mask?src=' + encodeURIComponent(src), {
        cache: 'no-store',
        signal,
      });
      if (unmounted || appCtx.isStale() || forbidden) return;
      if (resp.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (resp.status === 403) {
        handleForbidden();
        return;
      }
      if (reqSeq !== maskSeq) return;
      if (!resp.ok) return;
      const data = await resp.json();
      if (unmounted || appCtx.isStale() || forbidden || reqSeq !== maskSeq) return;
      const parsed = parseMaskPayload(data);
      if (!parsed) return;
      maskState = parsed.enabled;
      maskErrorText = '';
    } catch (_) {
    } finally {
      if (!unmounted && !appCtx.isStale() && !forbidden && reqSeq === maskSeq) {
        if (wasUnknown) {
          maskBusy = false;
        }
        renderMaskUI();
      }
    }
  }

  async function setMask(targetEnabled) {
    if (unmounted || appCtx.isStale() || forbidden || !src || !maskCanMutate || maskBusy) return;
    const reqSeq = ++maskSeq;
    maskBusy = true;
    maskErrorText = '';
    renderMaskUI();
    try {
      const resp = await fetch('api/lens-mask', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: src, enabled: Boolean(targetEnabled) }),
        signal,
      });
      if (unmounted || appCtx.isStale() || forbidden) return;
      if (resp.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (resp.status === 403) {
        maskCanMutate = false;
        maskSeq += 1;
        maskBusy = false;
        maskErrorText = '无镜头遮蔽权限';
        renderMaskUI();
        return;
      }
      if (reqSeq !== maskSeq) return;
      if (!resp.ok) {
        maskErrorText = '遮蔽切换失败，请重试';
        return;
      }
      const data = await resp.json();
      if (unmounted || appCtx.isStale() || forbidden || reqSeq !== maskSeq) return;
      const parsed = parseMaskPayload(data);
      if (!parsed) {
        maskErrorText = '遮蔽切换失败，请重试';
        return;
      }
      maskState = parsed.enabled;
      maskErrorText = '';
    } catch (_) {
      if (unmounted || appCtx.isStale() || forbidden || reqSeq !== maskSeq) return;
      maskErrorText = '遮蔽切换失败，请重试';
    } finally {
      if (!unmounted && !appCtx.isStale() && !forbidden && reqSeq === maskSeq) {
        maskBusy = false;
        renderMaskUI();
      }
    }
  }

  async function refreshZoom() {
    if (unmounted || appCtx.isStale() || forbidden || !src || !camInfo || !camInfo.ptz) return;
    const reqSeq = ++zoomSeq;
    try {
      const resp = await fetch('api/ptz/zoom?src=' + encodeURIComponent(src), {
        cache: 'no-store',
        signal,
      });
      if (unmounted || appCtx.isStale() || forbidden) return;
      if (resp.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (resp.status === 403) {
        handleForbidden();
        return;
      }
      if (!resp.ok) return;
      const data = await resp.json();
      if (unmounted || appCtx.isStale() || forbidden || reqSeq !== zoomSeq) return;
      const parsed = parseZoomPayload(data);
      if (!parsed) return;
      zoomState = parsed;
      renderZoomState();
    } catch (_) {}
  }

  async function stepZoom(dir) {
    if (unmounted || appCtx.isStale() || forbidden || !src || zoomBusy) return;
    if (dir !== 'in' && dir !== 'out') return;
    const reqSeq = ++zoomSeq;
    zoomBusy = true;
    renderZoomState();
    try {
      const resp = await fetch('api/ptz/zoom', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: src, direction: dir }),
        signal,
      });
      if (unmounted || appCtx.isStale() || forbidden) return;
      if (resp.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (resp.status === 403) {
        handleForbidden();
        return;
      }
      if (!resp.ok) return;
      const data = await resp.json();
      if (unmounted || appCtx.isStale() || forbidden || reqSeq !== zoomSeq) return;
      const parsed = parseZoomPayload(data);
      if (parsed) {
        zoomState = parsed;
      }
    } catch (_) {
    } finally {
      if (!unmounted && !appCtx.isStale() && !forbidden && reqSeq === zoomSeq) {
        zoomBusy = false;
        renderZoomState();
      }
    }
  }

  ptzEl.addEventListener('click', ev => {
    const zoomBtn = ev.target.closest('button[data-zoom]');
    if (zoomBtn) {
      if (zoomBtn.disabled || zoomBusy || !src || forbidden || unmounted) return;
      const dir = zoomBtn.dataset.zoom;
      if (dir !== 'in' && dir !== 'out') return;
      void stepZoom(dir);
      return;
    }

    const btn = ev.target.closest('button[data-ptz]');
    if (!btn || !src || forbidden || unmounted) return;
    const parts = btn.dataset.ptz.split(',').map(Number);
    if (parts.length !== 3 || parts.some(Number.isNaN)) return;
    fetch('api/ptz', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: src, p: parts[0], t: parts[1], z: parts[2] }),
      signal,
    })
      .then(resp => {
        if (unmounted || appCtx.isStale()) return;
        if (resp.status === 401) {
          appCtx.redirectToLogin();
        } else if (resp.status === 403) {
          handleForbidden();
        }
      })
      .catch(() => {});
  });

  talkBtnEl.addEventListener('click', () => {
    if (!talkEnabled || unmounted) return;
    if (talkState === 'active' || talkState === 'connecting' || talkDesired) {
      void disableTalk();
    } else {
      // Capture user gesture synchronously so iOS Safari/Chrome unmutes camera audio
      // alongside activating two-way talk.
      userMuted = false;
      tryPlay(true);
      void enableTalk();
    }
  });

  snapshotBtnEl.addEventListener('click', async () => {
    if (unmounted || appCtx.isStale() || forbidden || snapshotBusy) return;
    snapshotBusy = true;
    renderRecordUI();
    setCaptureHint('');
    try {
      const snap = await captureVideoSnapshot(videoEl, {
        cameraName: src,
        kind: 'live',
      });
      if (unmounted || appCtx.isStale() || forbidden) {
        if (snap && snap.blobUrl) {
          try {
            URL.revokeObjectURL(snap.blobUrl);
          } catch (_) {}
        }
        return;
      }
      saveBanner.showSnapshot(snap);
    } catch (err) {
      if (unmounted || appCtx.isStale() || forbidden) return;
      setCaptureHint(err && err.message ? err.message : '截图失败', 'error');
    } finally {
      snapshotBusy = false;
      if (!unmounted && !appCtx.isStale() && !forbidden) {
        renderRecordUI();
      }
    }
  });

  recordBtnEl.addEventListener('click', () => {
    if (unmounted || appCtx.isStale() || forbidden) return;
    if (recordState === 'waiting_keyframe' || recordState === 'recording') {
      sendWS({ type: 'record/stop' });
      return;
    }
    if (recordState !== 'idle') return;
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      setCaptureHint('视频尚未连接', 'error');
      return;
    }
    recordMode = recordModeEl.value || 'both';
    setCaptureHint('');
    if (sendWS({ type: 'record/start', mode: recordMode })) {
      recordState = 'starting';
      renderRecordUI();
    }
  });

  window.addEventListener(
    'pagehide',
    ev => {
      if (unmounted) return;
      closedByUser = true;
      zoomSeq += 1;
      zoomBusy = false;
      renderZoomState();
      maskSeq += 1;
      maskBusy = false;
      renderMaskUI();
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      if (ev && ev.persisted) {
        saveBanner.abortShare();
      } else {
        saveBanner.destroy();
      }
      cleanupSession();
    },
    { signal }
  );

  window.addEventListener(
    'pageshow',
    ev => {
      if (unmounted || appCtx.isStale()) return;
      if (ev.persisted && src && !forbidden) {
        closedByUser = false;
        void connect(false);
        if (camInfo && camInfo.ptz) {
          void refreshZoom();
        }
        if (camInfo) {
          void refreshMask();
        }
      }
    },
    { signal }
  );

  async function connect(isInitial) {
    if (unmounted || appCtx.isStale() || closedByUser || forbidden || !src) return;

    let remoteStream;
    if (isInitial && initialRemoteStream) {
      remoteStream = initialRemoteStream;
      initialRemoteStream = null;
    } else {
      cleanupSession();
      setTalkUI('idle', '');
      remoteStream = new MediaStream();
      videoEl.srcObject = remoteStream;
    }

    setStatus('连接中…');

    const wsURL = new URL('api/ws?src=' + encodeURIComponent(src), location.href);
    wsURL.protocol = wsURL.protocol === 'https:' ? 'wss:' : 'ws:';

    const socket = new WebSocket(wsURL.toString());
    ws = socket;
    let wsOpened = false;

    const peer = new RTCPeerConnection({ iceServers });
    pc = peer;

    peer.addEventListener('track', ev => {
      if (unmounted || pc !== peer) return;
      if (!remoteStream.getTracks().includes(ev.track)) {
        remoteStream.addTrack(ev.track);
      }
      if (videoEl.srcObject !== remoteStream) {
        videoEl.srcObject = remoteStream;
      }
      tryPlay(!userMuted);
    });

    peer.addEventListener('icecandidate', ev => {
      if (unmounted || pc !== peer || !ev.candidate || !ev.candidate.candidate) return;
      sendWS({
        type: 'webrtc/candidate',
        candidate: ev.candidate.candidate,
        sdpMid: ev.candidate.sdpMid,
        sdpMLineIndex: ev.candidate.sdpMLineIndex,
      });
    });

    peer.addEventListener('connectionstatechange', () => {
      if (unmounted || appCtx.isStale() || pc !== peer) return;
      switch (peer.connectionState) {
        case 'connected':
          reconnectDelayMs = 1000;
          setStatus('实时');
          break;
        case 'failed':
        case 'closed':
          if (!closedByUser) {
            const wasRecording = recordState !== 'idle';
            cleanupSession();
            if (wasRecording && !forbidden) {
              setCaptureHint('连接中断，录制已取消', 'error');
            }
            scheduleReconnect();
          }
          break;
        default:
          break;
      }
    });

    socket.addEventListener('open', async () => {
      if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
      wsOpened = true;
      peer.addTransceiver('video', { direction: 'recvonly' });
      peer.addTransceiver('audio', { direction: 'recvonly' });

      if (initialMicPromise) {
        const micProm = initialMicPromise;
        initialMicPromise = null;
        pendingInitialMic = false;
        initialMicConsumed = true;
        try {
          const stream = await micProm;
          pendingInitialMicStream = null;
          if (unmounted || appCtx.isStale()) {
            stopStreamTracks(stream);
            return;
          }
          if (ws !== socket || pc !== peer) {
            stopStreamTracks(stream);
            return;
          }
          if (!talkDesired) {
            stopStreamTracks(stream);
            await sendOffer();
            return;
          }
          await attachMicStreamAndOffer(stream, peer, socket);
        } catch (err) {
          pendingInitialMicStream = null;
          if (unmounted || appCtx.isStale()) return;
          talkDesired = false;
          stopLocalMic();
          const raw = err && (err.name || err.message) ? (err.name + ' ' + (err.message || '')) : '';
          setTalkUI('error', localizeServerMessage(raw, '麦克风不可用'));
          if (ws === socket && pc === peer && !negotiating && peer.signalingState === 'stable' && !peer.localDescription) {
            await sendOffer();
          }
        }
        return;
      }

      if (pendingInitialMic && talkEnabled) {
        pendingInitialMic = false;
        await enableTalk();
        if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
        // If mic acquisition failed, still establish downlink stream.
        if (!negotiating && peer.signalingState === 'stable' && !peer.localDescription) {
          await sendOffer();
        }
        return;
      }

      await sendOffer();
    });

    socket.addEventListener('message', async ev => {
      if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
      let msg;
      try {
        msg = JSON.parse(ev.data);
      } catch (_) {
        return;
      }
      switch (msg.type) {
        case 'webrtc/answer':
          try {
            await peer.setRemoteDescription({ type: 'answer', sdp: msg.sdp });
            if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
            const queued = pendingRemoteCandidates;
            pendingRemoteCandidates = [];
            for (const cand of queued) {
              peer.addIceCandidate(cand).catch(() => {});
            }
            tryPlay(!userMuted);
          } catch (_) {
            if (!unmounted && !appCtx.isStale() && pc === peer) {
              setStatus('连接应答失败');
            }
          } finally {
            if (pc === peer) {
              negotiating = false;
              if (!unmounted && !appCtx.isStale() && pendingRenegotiate) {
                pendingRenegotiate = false;
                void sendOffer();
              }
            }
          }
          break;
        case 'webrtc/candidate':
          if (msg.candidate) {
            const cand = {
              candidate: msg.candidate,
              sdpMid: msg.sdpMid,
              sdpMLineIndex: msg.sdpMLineIndex,
            };
            if (!peer.remoteDescription) {
              pendingRemoteCandidates.push(cand);
            } else {
              peer.addIceCandidate(cand).catch(() => {});
            }
          }
          break;
        case 'talk/state':
          void handleTalkStateMessage(msg);
          break;
        case 'record/state':
          handleRecordStateMessage(msg);
          break;
        case 'error': {
          const lowerMsg = String(msg.message || '').toLowerCase();
          if (lowerMsg.includes('forbidden')) {
            handleForbidden();
            return;
          }
          if (lowerMsg.includes('talk not allowed')) {
            talkDesired = false;
            stopLocalMic();
            setTalkUI('error', '无对讲权限');
          }
          setStatus(localizeServerMessage(msg.message, '连接出错'));
          break;
        }
        default:
          break;
      }
    });

    socket.addEventListener('close', () => {
      if (ws !== socket) return;
      const wasRecording = recordState !== 'idle';
      cleanupSession();
      if (unmounted || appCtx.isStale() || closedByUser || forbidden) return;
      if (wasRecording) {
        setCaptureHint('连接中断，录制已取消', 'error');
      }
      if (!wsOpened) {
        void checkAccessAfterWSFailure().then(stopped => {
          if (unmounted || appCtx.isStale() || stopped) return;
          scheduleReconnect();
        });
        return;
      }
      scheduleReconnect();
    });

    socket.addEventListener('error', () => {
      if (unmounted || appCtx.isStale() || ws !== socket) return;
      setStatus('连接出错');
    });
  }

  async function init() {
    if (!src) {
      setStatus('缺少摄像头参数');
      return;
    }
    if (!camInfo) {
      setStatus('未找到该摄像头');
      return;
    }
    try {
      const loadedIce = await appCtx.ensureIceServers();
      if (unmounted || appCtx.isStale() || forbidden) return;
      if (Array.isArray(loadedIce)) {
        iceServers = loadedIce;
      }
    } catch (err) {
      if (unmounted || appCtx.isStale() || forbidden) return;
      if (err && err.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (err && err.status === 403) {
        handleForbidden();
        return;
      }
      iceServers = [];
    }
    if (unmounted || appCtx.isStale() || forbidden) return;
    await connect(true);
  }

  if (camInfo && camInfo.ptz && src) {
    void refreshZoom();
  }
  if (camInfo && src) {
    void refreshMask();
  }
  void init();

  return {
    unmount() {
      if (unmounted) return;
      unmounted = true;
      closedByUser = true;
      talkDesired = false;
      abortCtrl.abort();
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      stopRecordTimer();
      saveBanner.destroy();
      cleanupSession();
    },
  };
}
