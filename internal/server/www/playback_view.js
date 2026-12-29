import {
  captureVideoSnapshot,
  createMediaSaveBanner,
  formatElapsedMMSS,
  localizeRecordError,
} from './capture.js';

const ZOOM_PRESETS = [86400, 21600, 3600, 600]; // 24h, 6h, 1h, 10m
const EVENT_CONTINUOUS = 1;
const EVENT_MOTION = 2;
const EVENT_PERSON = 26;
const DATE_LOOKBACK_DAYS = 60;
const EVENT_PREROLL_SEC = 2;

function pad2(n) {
  return String(Math.floor(n)).padStart(2, '0');
}

function toYYYYMMDD(date) {
  return (
    String(date.getFullYear()) +
    pad2(date.getMonth() + 1) +
    pad2(date.getDate())
  );
}

function formatYYYYMMDDDashed(yyyymmdd) {
  if (!yyyymmdd || yyyymmdd.length !== 8) return '';
  return yyyymmdd.slice(0, 4) + '-' + yyyymmdd.slice(4, 6) + '-' + yyyymmdd.slice(6, 8);
}

function formatLocalTimezoneOffset(date = new Date()) {
  const offsetMin = -date.getTimezoneOffset(); // +480 for GMT+08:00
  const sign = offsetMin >= 0 ? '+' : '-';
  const abs = Math.abs(offsetMin);
  return 'GMT' + sign + pad2(Math.floor(abs / 60)) + ':' + pad2(abs % 60);
}

function dayBoundsFromYYYYMMDD(yyyymmdd) {
  const y = Number(yyyymmdd.slice(0, 4));
  const m = Number(yyyymmdd.slice(4, 6));
  const d = Number(yyyymmdd.slice(6, 8));
  const start = Math.floor(new Date(y, m - 1, d, 0, 0, 0, 0).getTime() / 1000);
  const end = Math.floor(new Date(y, m - 1, d + 1, 0, 0, 0, 0).getTime() / 1000) - 1;
  return { dayStart: start, dayEnd: end };
}

function formatHHMMSS(epochSec) {
  if (!epochSec || !Number.isFinite(epochSec)) return '--:--:--';
  const d = new Date(epochSec * 1000);
  return pad2(d.getHours()) + ':' + pad2(d.getMinutes()) + ':' + pad2(d.getSeconds());
}

function formatHHMM(epochSec) {
  const d = new Date(epochSec * 1000);
  return pad2(d.getHours()) + ':' + pad2(d.getMinutes());
}

function formatFullDateTime(epochSec) {
  if (!epochSec || !Number.isFinite(epochSec)) return '--:--:--';
  const d = new Date(epochSec * 1000);
  return (
    d.getFullYear() + '-' + pad2(d.getMonth() + 1) + '-' + pad2(d.getDate()) +
    ' ' + pad2(d.getHours()) + ':' + pad2(d.getMinutes()) + ':' + pad2(d.getSeconds())
  );
}

function formatDuration(sec) {
  const s = Math.max(1, Math.round(sec));
  if (s < 60) return s + '秒';
  const m = Math.floor(s / 60);
  const rem = s % 60;
  if (m < 60) return rem > 0 ? m + '分' + rem + '秒' : m + '分钟';
  const h = Math.floor(m / 60);
  const remM = m % 60;
  return remM > 0 ? h + '小时' + remM + '分' : h + '小时';
}

function clamp(v, lo, hi) {
  return Math.max(lo, Math.min(hi, v));
}

function scaleMultiplier(scale) {
  if (scale === '2/1') return 2;
  if (scale === '4/1') return 4;
  return 1;
}

function localizePlaybackError(raw, fallback) {
  if (!raw) return fallback;
  const lower = String(raw).toLowerCase();
  if (lower.includes('too many playback sessions')) return '该摄像头回放连接数已达上限，请稍后再试';
  if (lower.includes('forbidden')) return '无权限访问';
  if (lower.includes('playback unavailable')) return '回放服务暂不可用';
  if (lower.includes('pause failed')) return '暂停失败';
  if (lower.includes('invalid range')) return '时间范围无效';
  if (lower.includes('invalid scale')) return '不支持的播放倍速';
  if (lower.includes('offer must be negotiated')) return '连接尚未建立，请重试';
  if (lower.includes('playback failed')) return '回放播放失败，请稍后重试';
  return fallback;
}

function eventTypeLabel(type) {
  if (type === EVENT_PERSON) return '人形';
  if (type === EVENT_MOTION) return '移动';
  return '录像';
}

function tickStepForSpan(spanSec) {
  if (spanSec >= 86400) return { major: 7200, minor: 1800 };
  if (spanSec >= 21600) return { major: 3600, minor: 600 };
  if (spanSec >= 3600) return { major: 600, minor: 120 };
  return { major: 120, minor: 30 };
}

function pointerDistance(p1, p2) {
  return Math.hypot(p1.x - p2.x, p1.y - p2.y);
}

function makeButton(className, text, attrs) {
  const btn = document.createElement('button');
  btn.type = 'button';
  if (className) btn.className = className;
  if (text !== undefined) btn.textContent = text;
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      btn.setAttribute(k, v);
    }
  }
  return btn;
}

export function mountPlaybackView(rootEl, params, appCtx) {
  const src = params && typeof params.src === 'string' ? params.src : '';

  const abortCtrl = new AbortController();
  const { signal } = abortCtrl;

  // --- Construct DOM strictly via safe DOM APIs (zero innerHTML) ---
  rootEl.replaceChildren();

  const viewEl = document.createElement('div');
  viewEl.className = 'view-playback';

  // Topbar
  const topbarEl = document.createElement('header');
  topbarEl.className = 'topbar';

  const topbarLeftEl = document.createElement('div');
  topbarLeftEl.className = 'topbar-left';

  const backBtn = document.createElement('a');
  backBtn.className = 'back-btn';
  backBtn.setAttribute('aria-label', '返回摄像头列表');
  backBtn.textContent = '←';
  appCtx.bindSpaLink(backBtn, '#/');

  const camTitleEl = document.createElement('span');
  camTitleEl.className = 'cam-title';
  camTitleEl.textContent = src ? src + ' · 历史回放' : '历史回放';

  topbarLeftEl.appendChild(backBtn);
  topbarLeftEl.appendChild(camTitleEl);

  const topbarRightEl = document.createElement('div');
  topbarRightEl.className = 'topbar-right';

  const statusPillEl = document.createElement('span');
  statusPillEl.className = 'status-pill';
  statusPillEl.textContent = '加载中…';

  const refreshBtnEl = makeButton('icon-btn', '刷新', { title: '刷新录像列表' });

  topbarRightEl.appendChild(statusPillEl);
  topbarRightEl.appendChild(refreshBtnEl);

  topbarEl.appendChild(topbarLeftEl);
  topbarEl.appendChild(topbarRightEl);

  // Workspace
  const workspaceEl = document.createElement('main');
  workspaceEl.className = 'workspace';

  const playerColEl = document.createElement('section');
  playerColEl.className = 'player-column';
  playerColEl.setAttribute('aria-label', '回放播放器');

  // Stage
  const stageWrapEl = document.createElement('div');
  stageWrapEl.className = 'stage-wrap';

  const stageEl = document.createElement('div');
  stageEl.className = 'stage';

  const videoEl = document.createElement('video');
  videoEl.playsInline = true;
  videoEl.setAttribute('playsinline', '');

  const overlayTopEl = document.createElement('div');
  overlayTopEl.className = 'stage-overlay-top';

  const clockBtnEl = makeButton('clock-btn', undefined, {
    title: '点击跳转到指定时间',
    'aria-label': '跳转到指定时间',
  });
  const clockTextEl = document.createElement('span');
  clockTextEl.textContent = '--:--:--';
  clockBtnEl.appendChild(clockTextEl);

  const speedMuteBadgeEl = document.createElement('span');
  speedMuteBadgeEl.className = 'speed-mute-badge';
  speedMuteBadgeEl.hidden = true;
  speedMuteBadgeEl.textContent = '倍速播放无声音';

  overlayTopEl.appendChild(clockBtnEl);
  overlayTopEl.appendChild(speedMuteBadgeEl);

  const centerPlayBtnEl = makeButton('center-play-btn', '▶', { 'aria-label': '播放' });

  const unmuteBannerEl = makeButton('unmute-banner', '点击开启声音');
  unmuteBannerEl.hidden = true;

  // Direct time jump popover
  const jumpPopoverEl = document.createElement('div');
  jumpPopoverEl.className = 'jump-popover';
  jumpPopoverEl.hidden = true;

  const jumpTitleEl = document.createElement('div');
  jumpTitleEl.className = 'jump-title';
  const jumpTitleTextEl = document.createElement('span');
  jumpTitleTextEl.textContent = '跳转到时间';
  const jumpDateLabelEl = document.createElement('span');
  jumpTitleEl.appendChild(jumpTitleTextEl);
  jumpTitleEl.appendChild(jumpDateLabelEl);

  const jumpInputsEl = document.createElement('div');
  jumpInputsEl.className = 'jump-inputs';

  const makeTimeInput = (ariaLabel, placeholder) => {
    const inp = document.createElement('input');
    inp.type = 'text';
    inp.inputMode = 'numeric';
    inp.maxLength = 2;
    inp.setAttribute('aria-label', ariaLabel);
    inp.placeholder = placeholder;
    return inp;
  };
  const makeColon = () => {
    const s = document.createElement('span');
    s.textContent = ':';
    return s;
  };

  const jumpHHEl = makeTimeInput('小时', '时');
  const jumpMMEl = makeTimeInput('分钟', '分');
  const jumpSSEl = makeTimeInput('秒', '秒');
  jumpInputsEl.appendChild(jumpHHEl);
  jumpInputsEl.appendChild(makeColon());
  jumpInputsEl.appendChild(jumpMMEl);
  jumpInputsEl.appendChild(makeColon());
  jumpInputsEl.appendChild(jumpSSEl);

  const jumpActionsEl = document.createElement('div');
  jumpActionsEl.className = 'jump-actions';
  const jumpCancelEl = makeButton('btn-sm', '取消');
  const jumpGoEl = makeButton('btn-sm btn-primary', '跳转');
  jumpActionsEl.appendChild(jumpCancelEl);
  jumpActionsEl.appendChild(jumpGoEl);

  jumpPopoverEl.appendChild(jumpTitleEl);
  jumpPopoverEl.appendChild(jumpInputsEl);
  jumpPopoverEl.appendChild(jumpActionsEl);

  stageEl.appendChild(videoEl);
  stageEl.appendChild(overlayTopEl);
  stageEl.appendChild(centerPlayBtnEl);
  stageEl.appendChild(unmuteBannerEl);
  stageEl.appendChild(jumpPopoverEl);
  stageWrapEl.appendChild(stageEl);

  // Transport controls
  const transportEl = document.createElement('div');
  transportEl.className = 'transport';

  const transportLeftEl = document.createElement('div');
  transportLeftEl.className = 'transport-group';

  const playPauseBtnEl = makeButton('ctrl-btn ctrl-btn-play', '播放');
  transportLeftEl.appendChild(playPauseBtnEl);

  const nudgeButtons = [];
  for (const [delta, label] of [
    ['-30', '-30s'],
    ['-10', '-10s'],
    ['10', '+10s'],
    ['30', '+30s'],
  ]) {
    const btn = makeButton('ctrl-btn', label);
    btn.dataset.nudge = delta;
    nudgeButtons.push(btn);
    transportLeftEl.appendChild(btn);
  }

  const transportRightEl = document.createElement('div');
  transportRightEl.className = 'transport-group';

  const prevEventBtnEl = makeButton('ctrl-btn', '上一个事件', { title: '上一个事件 (J)' });
  const nextEventBtnEl = makeButton('ctrl-btn', '下一个事件', { title: '下一个事件 (K)' });

  const scaleGroupEl = document.createElement('div');
  scaleGroupEl.className = 'pill-group';
  scaleGroupEl.setAttribute('role', 'group');
  scaleGroupEl.setAttribute('aria-label', '倍速');

  const scaleButtons = [];
  for (const [scale, label, active] of [
    ['1/1', '1×', true],
    ['2/1', '2×', false],
    ['4/1', '4×', false],
  ]) {
    const btn = makeButton(active ? 'pill-btn active' : 'pill-btn', label);
    btn.dataset.scale = scale;
    scaleButtons.push(btn);
    scaleGroupEl.appendChild(btn);
  }

  transportRightEl.appendChild(prevEventBtnEl);
  transportRightEl.appendChild(nextEventBtnEl);
  transportRightEl.appendChild(scaleGroupEl);

  const captureControlsEl = document.createElement('div');
  captureControlsEl.className = 'transport-group capture-controls';
  captureControlsEl.setAttribute('role', 'group');
  captureControlsEl.setAttribute('aria-label', '截图与录制');

  const snapshotBtnEl = makeButton('ctrl-btn capture-btn', '截图', {
    'aria-label': '截图',
  });
  snapshotBtnEl.dataset.capture = 'snapshot';

  const recordModeEl = document.createElement('select');
  recordModeEl.className = 'record-mode-select';
  recordModeEl.setAttribute('aria-label', '录制模式');
  let audioOnlyOptEl = null;
  for (const [val, label] of [
    ['both', '音视频'],
    ['video_only', '仅视频'],
    ['audio_only', '仅音频'],
  ]) {
    const opt = document.createElement('option');
    opt.value = val;
    opt.textContent = label;
    if (val === 'audio_only') {
      audioOnlyOptEl = opt;
    }
    recordModeEl.appendChild(opt);
  }
  recordModeEl.value = 'both';

  const recordBtnEl = makeButton('ctrl-btn capture-btn capture-btn-record', '录像', {
    'aria-label': '开始录制',
    'aria-pressed': 'false',
  });
  recordBtnEl.dataset.capture = 'record';
  recordBtnEl.dataset.state = 'idle';
  recordBtnEl.disabled = true;

  captureControlsEl.appendChild(snapshotBtnEl);
  captureControlsEl.appendChild(recordModeEl);
  captureControlsEl.appendChild(recordBtnEl);

  transportEl.appendChild(transportLeftEl);
  transportEl.appendChild(transportRightEl);
  transportEl.appendChild(captureControlsEl);

  const captureHintEl = document.createElement('div');
  captureHintEl.className = 'capture-hint';
  captureHintEl.hidden = true;

  const saveBanner = createMediaSaveBanner({
    onUnauthorized: () => appCtx.redirectToLogin(),
    onForbidden: () => handleForbidden(),
  });

  // Timeline
  const timelineBoxEl = document.createElement('div');
  timelineBoxEl.className = 'timeline-box';

  const timelineHeaderEl = document.createElement('div');
  timelineHeaderEl.className = 'timeline-header';

  const zoomGroupEl = document.createElement('div');
  zoomGroupEl.className = 'pill-group';
  zoomGroupEl.setAttribute('role', 'group');
  zoomGroupEl.setAttribute('aria-label', '时间轴缩放');

  const zoomButtons = [];
  for (const [sec, label, active] of [
    ['86400', '24小时', false],
    ['21600', '6小时', true],
    ['3600', '1小时', false],
    ['600', '10分钟', false],
  ]) {
    const btn = makeButton(active ? 'pill-btn active' : 'pill-btn', label);
    btn.dataset.zoom = sec;
    zoomButtons.push(btn);
    zoomGroupEl.appendChild(btn);
  }

  const legendEl = document.createElement('div');
  legendEl.className = 'legend';
  legendEl.setAttribute('aria-label', '图例');

  for (const [dotCls, label] of [
    ['legend-dot legend-dot-continuous', '录像'],
    ['legend-dot legend-dot-motion', '移动'],
    ['legend-dot legend-dot-person', '人形'],
  ]) {
    const item = document.createElement('span');
    item.className = 'legend-item';
    const dot = document.createElement('span');
    dot.className = dotCls;
    item.appendChild(dot);
    item.appendChild(document.createTextNode(label));
    legendEl.appendChild(item);
  }

  timelineHeaderEl.appendChild(zoomGroupEl);
  timelineHeaderEl.appendChild(legendEl);

  const canvasWrapEl = document.createElement('div');
  canvasWrapEl.className = 'canvas-wrap';

  const canvasEl = document.createElement('canvas');
  canvasEl.className = 'timeline-canvas';

  const dragBadgeEl = document.createElement('div');
  dragBadgeEl.className = 'drag-badge';
  dragBadgeEl.hidden = true;
  dragBadgeEl.textContent = '00:00:00';

  const hoverBadgeEl = document.createElement('div');
  hoverBadgeEl.className = 'hover-badge';
  hoverBadgeEl.hidden = true;
  hoverBadgeEl.textContent = '00:00:00';

  canvasWrapEl.appendChild(canvasEl);
  canvasWrapEl.appendChild(dragBadgeEl);
  canvasWrapEl.appendChild(hoverBadgeEl);

  timelineBoxEl.appendChild(timelineHeaderEl);
  timelineBoxEl.appendChild(canvasWrapEl);

  playerColEl.appendChild(stageWrapEl);
  playerColEl.appendChild(transportEl);
  playerColEl.appendChild(captureHintEl);
  playerColEl.appendChild(saveBanner.el);
  playerColEl.appendChild(timelineBoxEl);

  // Sidebar (Dates & Events)
  const sidebarEl = document.createElement('aside');
  sidebarEl.className = 'sidebar';
  sidebarEl.setAttribute('aria-label', '日期与事件');

  const mobileTabsEl = document.createElement('div');
  mobileTabsEl.className = 'mobile-tabs';
  mobileTabsEl.setAttribute('role', 'tablist');

  const tabEventsEl = makeButton('tab-btn active', '事件列表', {
    role: 'tab',
    'aria-selected': 'true',
  });
  const tabDatesEl = makeButton('tab-btn', '日期', {
    role: 'tab',
    'aria-selected': 'false',
  });
  mobileTabsEl.appendChild(tabEventsEl);
  mobileTabsEl.appendChild(tabDatesEl);

  const datePanelEl = document.createElement('div');
  datePanelEl.className = 'panel date-panel panel-mobile-hidden';

  const dateChipsEl = document.createElement('div');
  dateChipsEl.className = 'date-chips';

  const calBoxEl = document.createElement('div');
  calBoxEl.className = 'cal-box';

  const calHeaderEl = document.createElement('div');
  calHeaderEl.className = 'cal-header';
  const calPrevEl = makeButton('cal-nav-btn', '‹', { 'aria-label': '上个月' });
  const calMonthLabelEl = document.createElement('span');
  const calNextEl = makeButton('cal-nav-btn', '›', { 'aria-label': '下个月' });
  calHeaderEl.appendChild(calPrevEl);
  calHeaderEl.appendChild(calMonthLabelEl);
  calHeaderEl.appendChild(calNextEl);

  const calWeekdaysEl = document.createElement('div');
  calWeekdaysEl.className = 'cal-weekdays';
  for (const w of ['日', '一', '二', '三', '四', '五', '六']) {
    const sp = document.createElement('span');
    sp.textContent = w;
    calWeekdaysEl.appendChild(sp);
  }

  const calGridEl = document.createElement('div');
  calGridEl.className = 'cal-grid';

  calBoxEl.appendChild(calHeaderEl);
  calBoxEl.appendChild(calWeekdaysEl);
  calBoxEl.appendChild(calGridEl);

  datePanelEl.appendChild(dateChipsEl);
  datePanelEl.appendChild(calBoxEl);

  const eventsPanelEl = document.createElement('div');
  eventsPanelEl.className = 'panel events-panel';

  const eventsToolbarEl = document.createElement('div');
  eventsToolbarEl.className = 'events-toolbar';

  const filterGroupEl = document.createElement('div');
  filterGroupEl.className = 'pill-group';
  filterGroupEl.setAttribute('role', 'group');
  filterGroupEl.setAttribute('aria-label', '事件筛选');

  const filterButtons = [];
  for (const [flt, label, active] of [
    ['person', '仅人形', false],
    ['motion', '移动', false],
    ['all', '全部', true],
  ]) {
    const btn = makeButton(active ? 'pill-btn active' : 'pill-btn', label);
    btn.dataset.filter = flt;
    filterButtons.push(btn);
    filterGroupEl.appendChild(btn);
  }

  const eventCountEl = document.createElement('span');
  eventCountEl.className = 'event-count';
  eventCountEl.textContent = '0 条记录';

  eventsToolbarEl.appendChild(filterGroupEl);
  eventsToolbarEl.appendChild(eventCountEl);

  const eventListEl = document.createElement('div');
  eventListEl.className = 'event-list';
  const loadingMsgEl = document.createElement('p');
  loadingMsgEl.className = 'empty-msg';
  loadingMsgEl.textContent = '加载中…';
  eventListEl.appendChild(loadingMsgEl);

  eventsPanelEl.appendChild(eventsToolbarEl);
  eventsPanelEl.appendChild(eventListEl);

  sidebarEl.appendChild(mobileTabsEl);
  sidebarEl.appendChild(datePanelEl);
  sidebarEl.appendChild(eventsPanelEl);

  workspaceEl.appendChild(playerColEl);
  workspaceEl.appendChild(sidebarEl);

  viewEl.appendChild(topbarEl);
  viewEl.appendChild(workspaceEl);
  rootEl.appendChild(viewEl);

  document.title = (src ? src + ' — ' : '') + '历史回放';

  // --- Per-Mount Application State ---
  let unmounted = false;
  let forbidden = false;
  let iceServers = [];

  let recordedDates = []; // sorted YYYYMMDD strings
  let recordedDateSet = new Set();
  let selectedDate = ''; // YYYYMMDD
  let calYear = new Date().getFullYear();
  let calMonth = new Date().getMonth(); // 0-indexed
  let dayStart = 0;
  let dayEnd = 0;

  let allEvents = [];
  let eventFilter = 'all'; // 'all' | 'motion' | 'person'
  let selectedEventIndex = -1;

  let zoomIndex = 1; // default 6小时 (21600s)
  let playheadSec = 0;
  let currentScale = '1/1';
  let playbackState = 'idle'; // 'idle' | 'playing' | 'paused' | 'finished' | 'error'
  let currentGen = 0;
  let dateLoadSeq = 0;

  // Smooth 200ms interpolation between 2s server VPS wall-clock ticks.
  let authoritativeEpochSec = 0;
  let authoritativePerfMs = 0;

  // Timeline pointer interaction state.
  const activePointers = new Map();
  let isDragging = false;
  let isPinching = false;
  let dragStartX = 0;
  let dragStartSec = 0;
  let dragPreviewSec = 0;
  let pinchStartDist = 0;
  let pinchStartZoomIndex = 1;
  let hoverX = null;
  let hoverSec = null;

  // WebSocket + WebRTC signaling state (lazily established on Play/seek).
  let ws = null;
  let pc = null;
  let remoteStream = null;
  let wsReady = false;
  let connectPromise = null;
  let rejectPendingConnect = null;
  let pendingRemoteCandidates = [];
  let hasAudioUnlockFailure = false;

  // Capture / recording state.
  let recordState = 'idle'; // 'idle' | 'starting' | 'waiting_keyframe' | 'recording' | 'finalizing'
  let recordMode = 'both';
  let recordStartMs = 0;
  let recordTimer = null;
  let snapshotBusy = false;

  function setStatus(text, tone = '') {
    statusPillEl.textContent = text;
    statusPillEl.dataset.tone = tone;
  }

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

  function updateRecordUI() {
    const fastSpeed = currentScale !== '1/1';
    if (audioOnlyOptEl) {
      audioOnlyOptEl.disabled = fastSpeed;
    }
    if (fastSpeed && recordModeEl.value === 'audio_only') {
      recordModeEl.value = 'video_only';
    }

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
        recordBtnEl.disabled = forbidden || playbackState !== 'playing';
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
    updateRecordUI();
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
        updateRecordUI();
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
        updateRecordUI();
        recordTimer = setInterval(() => {
          if (unmounted || appCtx.isStale() || recordState !== 'recording') {
            stopRecordTimer();
            return;
          }
          updateRecordUI();
        }, 1000);
        break;
      }
      case 'finalizing':
        stopRecordTimer();
        recordState = 'finalizing';
        setCaptureHint('');
        updateRecordUI();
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

  function handleForbidden() {
    if (forbidden) return;
    forbidden = true;
    setCaptureHint('');
    resetRecordingState('');
    saveBanner.destroy();
    teardownSignaling(true);
    setStatus('无权限访问', 'error');
    centerPlayBtnEl.hidden = true;
    playPauseBtnEl.disabled = true;
    prevEventBtnEl.disabled = true;
    nextEventBtnEl.disabled = true;
    refreshBtnEl.disabled = true;
    updateRecordUI();
    if (!unmounted && !appCtx.isStale()) {
      appCtx.markForbidden('无权限访问');
    }
  }

  // --- Video Audio Unlock & Play Controls ---

  function updateClockDisplay() {
    const sec = isDragging ? dragPreviewSec : playheadSec;
    clockTextEl.textContent = sec > 0 ? formatFullDateTime(sec) : (formatYYYYMMDDDashed(selectedDate) || '--:--:--');
  }

  function updateTransportUI() {
    const isPlaying = playbackState === 'playing';
    playPauseBtnEl.textContent = isPlaying ? '暂停' : '播放';
    centerPlayBtnEl.hidden = isPlaying || forbidden;
    speedMuteBadgeEl.hidden = currentScale === '1/1';

    for (const btn of scaleButtons) {
      btn.classList.toggle('active', btn.dataset.scale === currentScale);
    }
    for (const btn of zoomButtons) {
      btn.classList.toggle('active', Number(btn.dataset.zoom) === ZOOM_PRESETS[zoomIndex]);
    }
    updateClockDisplay();
    updateRecordUI();
  }

  function unlockVideoAudioOnGesture() {
    if (unmounted) return;
    hasAudioUnlockFailure = false;
    unmuteBannerEl.hidden = true;
    if (!remoteStream) {
      remoteStream = new MediaStream();
    }
    if (videoEl.srcObject !== remoteStream) {
      videoEl.srcObject = remoteStream;
    }
    videoEl.muted = false;
    const p = videoEl.play();
    if (p && typeof p.catch === 'function') {
      p.catch(err => {
        if (unmounted) return;
        if (err && err.name === 'NotAllowedError') {
          hasAudioUnlockFailure = true;
          videoEl.muted = true;
          unmuteBannerEl.hidden = false;
          const fallback = videoEl.play();
          if (fallback && typeof fallback.catch === 'function') {
            fallback.catch(() => {});
          }
        }
      });
    }
  }

  function tryPlayVideo() {
    if (unmounted || !videoEl.srcObject) return;
    if (!hasAudioUnlockFailure) {
      videoEl.muted = false;
    }
    const p = videoEl.play();
    if (p && typeof p.catch === 'function') {
      p.catch(err => {
        if (unmounted) return;
        if (err && err.name === 'NotAllowedError') {
          hasAudioUnlockFailure = true;
          videoEl.muted = true;
          unmuteBannerEl.hidden = false;
          const fallback = videoEl.play();
          if (fallback && typeof fallback.catch === 'function') {
            fallback.catch(() => {});
          }
        }
      });
    }
  }

  // --- WebSocket & WebRTC Playback Signaling ---

  function sendWS(msg) {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(msg));
      return true;
    }
    return false;
  }

  function teardownSignaling(clearVideo) {
    wsReady = false;
    const rejectFn = rejectPendingConnect;
    rejectPendingConnect = null;
    connectPromise = null;
    pendingRemoteCandidates = [];
    stopRecordTimer();
    if (recordState !== 'idle') {
      recordState = 'idle';
      recordStartMs = 0;
      updateRecordUI();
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
    if (clearVideo) {
      remoteStream = null;
      try {
        videoEl.pause();
      } catch (_) {}
      videoEl.srcObject = null;
    }
    if (rejectFn) {
      rejectFn(new Error('signaling torn down'));
    }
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
        if (data.permissions && !data.permissions.playback) {
          handleForbidden();
          return true;
        }
      }
    } catch (_) {}
    return unmounted || appCtx.isStale();
  }

  function ensureSignalingReady() {
    if (unmounted || appCtx.isStale()) {
      return Promise.reject(new Error('unmounted'));
    }
    if (forbidden) {
      return Promise.reject(new Error('forbidden'));
    }
    if (
      ws &&
      ws.readyState === WebSocket.OPEN &&
      wsReady &&
      pc &&
      pc.connectionState !== 'failed' &&
      pc.connectionState !== 'closed'
    ) {
      return Promise.resolve();
    }
    if (connectPromise) {
      return connectPromise;
    }

    teardownSignaling(false);
    setStatus('正在连接…');

    connectPromise = new Promise((resolve, reject) => {
      let settled = false;
      let wsOpened = false;
      const finishResolve = () => {
        if (!settled) {
          settled = true;
          if (rejectPendingConnect === finishReject) {
            rejectPendingConnect = null;
          }
          connectPromise = null;
          resolve();
        }
      };
      const finishReject = err => {
        if (!settled) {
          settled = true;
          if (rejectPendingConnect === finishReject) {
            rejectPendingConnect = null;
          }
          connectPromise = null;
          reject(err);
        }
      };
      rejectPendingConnect = finishReject;

      const wsURL = new URL('api/playback/ws?src=' + encodeURIComponent(src), location.href);
      wsURL.protocol = wsURL.protocol === 'https:' ? 'wss:' : 'ws:';

      const socket = new WebSocket(wsURL.toString());
      ws = socket;

      const peer = new RTCPeerConnection({ iceServers });
      pc = peer;

      if (!remoteStream) {
        remoteStream = new MediaStream();
      }
      if (videoEl.srcObject !== remoteStream) {
        videoEl.srcObject = remoteStream;
      }

      peer.addEventListener('track', ev => {
        if (unmounted || pc !== peer || !remoteStream) return;
        for (const old of remoteStream.getTracks()) {
          if (old.kind === ev.track.kind && old.id !== ev.track.id) {
            remoteStream.removeTrack(old);
          }
        }
        remoteStream.addTrack(ev.track);
        if (videoEl.srcObject !== remoteStream) {
          videoEl.srcObject = remoteStream;
        }
        tryPlayVideo();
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
        if (peer.connectionState === 'failed' || peer.connectionState === 'closed') {
          const wasRecording = recordState !== 'idle';
          teardownSignaling(false);
          if (wasRecording && !forbidden) {
            setCaptureHint('连接中断，录制已取消', 'error');
          }
          if (playbackState === 'playing') {
            playbackState = 'paused';
            setStatus('连接已断开，点击播放重连', 'error');
            updateTransportUI();
          }
          finishReject(new Error('webrtc disconnected'));
        }
      });

      socket.addEventListener('open', async () => {
        if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
        wsOpened = true;
        try {
          peer.addTransceiver('video', { direction: 'recvonly' });
          peer.addTransceiver('audio', { direction: 'recvonly' });
          const offer = await peer.createOffer();
          if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
          await peer.setLocalDescription(offer);
          if (unmounted || appCtx.isStale() || ws !== socket || pc !== peer) return;
          const sdp = peer.localDescription ? peer.localDescription.sdp : offer.sdp;
          sendWS({ type: 'webrtc/offer', sdp });
        } catch (err) {
          if (unmounted || appCtx.isStale()) return;
          teardownSignaling(false);
          finishReject(err);
        }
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
              wsReady = true;
              finishResolve();
            } catch (err) {
              if (unmounted || appCtx.isStale()) return;
              teardownSignaling(false);
              finishReject(err);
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

          case 'playback/state':
            handlePlaybackState(msg);
            break;

          case 'record/state':
            handleRecordStateMessage(msg);
            break;

          case 'error': {
            const lower = String(msg.message || '').toLowerCase();
            if (lower.includes('forbidden')) {
              handleForbidden();
              finishReject(new Error('forbidden'));
              return;
            }
            setStatus(localizePlaybackError(msg.message, '回放出错'), 'error');
            if (!wsReady) {
              finishReject(new Error(msg.message || 'signaling error'));
            }
            break;
          }

          default:
            break;
        }
      });

      socket.addEventListener('close', () => {
        if (ws !== socket) return;
        const wasPlaying = playbackState === 'playing';
        const wasRecording = recordState !== 'idle';
        teardownSignaling(false);
        if (unmounted || appCtx.isStale()) {
          finishReject(new Error('unmounted'));
          return;
        }
        if (forbidden) {
          finishReject(new Error('forbidden'));
          return;
        }
        if (wasRecording) {
          setCaptureHint('连接中断，录制已取消', 'error');
        }
        if (!wsOpened) {
          void checkAccessAfterWSFailure();
        }
        if (wasPlaying) {
          playbackState = 'paused';
          setStatus('连接已断开，点击播放重连', 'error');
          updateTransportUI();
        } else if (playbackState !== 'error') {
          setStatus('已空闲断开，点击播放继续');
        }
        finishReject(new Error('websocket closed'));
      });

      socket.addEventListener('error', () => {
        if (ws !== socket) return;
        if (!wsReady) {
          finishReject(new Error('websocket error'));
        }
      });
    });

    return connectPromise;
  }

  function handlePlaybackState(msg) {
    if (unmounted || appCtx.isStale()) return;
    const msgGen = typeof msg.gen === 'number' ? msg.gen : 0;
    if (msgGen < currentGen) {
      return;
    }

    if (msg.scale && (msg.scale === '1/1' || msg.scale === '2/1' || msg.scale === '4/1')) {
      currentScale = msg.scale;
    }

    switch (msg.state) {
      case 'playing':
        playbackState = 'playing';
        if (typeof msg.time === 'number' && msg.time > 0) {
          authoritativeEpochSec = clamp(msg.time, dayStart, dayEnd);
          authoritativePerfMs = performance.now();
          if (!isDragging) {
            playheadSec = authoritativeEpochSec;
          }
        }
        setStatus(currentScale === '1/1' ? '播放中' : '播放中 (' + currentScale.replace('/1', '×') + ')', 'playing');
        tryPlayVideo();
        break;

      case 'paused':
        playbackState = 'paused';
        if (typeof msg.time === 'number' && msg.time > 0 && !isDragging) {
          playheadSec = clamp(msg.time, dayStart, dayEnd);
          authoritativeEpochSec = playheadSec;
        }
        setStatus('已暂停');
        break;

      case 'finished':
        playbackState = 'finished';
        if (typeof msg.time === 'number' && msg.time > 0 && !isDragging) {
          playheadSec = clamp(msg.time, dayStart, dayEnd);
          authoritativeEpochSec = playheadSec;
        }
        setStatus('已播放至末尾');
        break;

      case 'error':
        playbackState = 'error';
        setStatus(localizePlaybackError(msg.error, '回放播放失败'), 'error');
        break;

      default:
        playbackState = 'idle';
        setStatus('就绪');
        break;
    }

    updateTransportUI();
    highlightActiveEvent();
    drawTimeline();
  }

  function resolveStartTimestampForPlay(requestedStart, allowFinishedRestart = false) {
    if (dayEnd <= dayStart) return 0;
    let start = Math.floor(requestedStart);
    if ((allowFinishedRestart && playbackState === 'finished') || start >= dayEnd) {
      const filtered = getFilteredEvents();
      if (selectedEventIndex >= 0 && selectedEventIndex < filtered.length) {
        start = Math.max(dayStart, filtered[selectedEventIndex].start - EVENT_PREROLL_SEC);
      } else if (filtered.length > 0) {
        start = Math.max(dayStart, filtered[0].start - EVENT_PREROLL_SEC);
      } else {
        start = dayStart;
      }
    }
    return clamp(start, dayStart, dayEnd - 1);
  }

  async function playAt(targetSec, fromUserGesture = false, allowFinishedRestart = false) {
    if (unmounted || appCtx.isStale() || forbidden || !src || dayEnd <= dayStart) return;
    if (fromUserGesture) {
      unlockVideoAudioOnGesture();
    }

    const start = resolveStartTimestampForPlay(targetSec, allowFinishedRestart);
    const end = dayEnd;
    if (start >= end) {
      setStatus('当日无可播放区间');
      return;
    }

    playheadSec = start;
    authoritativeEpochSec = start;
    authoritativePerfMs = performance.now();
    const cmdGen = ++currentGen;
    setStatus('正在缓冲…');
    updateTransportUI();
    highlightActiveEvent();
    drawTimeline();

    try {
      await ensureSignalingReady();
      if (unmounted || appCtx.isStale() || cmdGen !== currentGen || forbidden) return;
      sendWS({
        type: 'playback/play',
        start,
        end,
        scale: currentScale,
        gen: cmdGen,
      });
    } catch (_) {
      if (unmounted || appCtx.isStale() || cmdGen !== currentGen || forbidden) return;
      if (playbackState !== 'error') {
        playbackState = 'paused';
        setStatus('连接失败，请重试', 'error');
        updateTransportUI();
      }
    }
  }

  function pausePlayback() {
    if (unmounted || forbidden) return;
    const cmdGen = ++currentGen;
    playbackState = 'paused';
    authoritativeEpochSec = playheadSec;
    setStatus('已暂停');
    updateTransportUI();
    if (ws && ws.readyState === WebSocket.OPEN && wsReady) {
      sendWS({ type: 'playback/pause', gen: cmdGen });
    }
  }

  function togglePlayPause() {
    if (playbackState === 'playing') {
      pausePlayback();
    } else {
      void playAt(playheadSec, true, true);
    }
  }

  function nudgePlayhead(deltaSec) {
    if (dayEnd <= dayStart) return;
    const target = clamp(Math.round(playheadSec + deltaSec), dayStart, dayEnd - 1);
    void playAt(target, true);
  }

  function setPlaybackScale(scale) {
    if (scale !== '1/1' && scale !== '2/1' && scale !== '4/1') return;
    if (currentScale === scale) return;
    currentScale = scale;
    updateTransportUI();
    if (playbackState === 'playing') {
      void playAt(playheadSec, true);
    }
  }

  // --- Event Filtering & Navigation ---

  function getFilteredEvents() {
    if (eventFilter === 'person') {
      return allEvents.filter(ev => ev.type === EVENT_PERSON);
    }
    if (eventFilter === 'motion') {
      return allEvents.filter(ev => ev.type === EVENT_MOTION || ev.type === EVENT_PERSON);
    }
    return allEvents;
  }

  function pickInitialPlayhead(events) {
    if (!events || events.length === 0) return dayStart;
    for (let i = events.length - 1; i >= 0; i--) {
      if (events[i].type === EVENT_PERSON) {
        return clamp(events[i].start - EVENT_PREROLL_SEC, dayStart, dayEnd - 1);
      }
    }
    for (let i = events.length - 1; i >= 0; i--) {
      if (events[i].type === EVENT_MOTION) {
        return clamp(events[i].start - EVENT_PREROLL_SEC, dayStart, dayEnd - 1);
      }
    }
    return clamp(events[events.length - 1].start, dayStart, dayEnd - 1);
  }

  function renderEventList() {
    const filtered = getFilteredEvents();
    eventCountEl.textContent = filtered.length + ' 条记录';
    eventListEl.replaceChildren();

    if (filtered.length === 0) {
      const p = document.createElement('p');
      p.className = 'empty-msg';
      p.textContent = allEvents.length === 0 ? '当日无录像记录' : '当前筛选下无事件';
      eventListEl.appendChild(p);
      selectedEventIndex = -1;
      return;
    }

    for (let i = 0; i < filtered.length; i++) {
      const ev = filtered[i];
      const row = document.createElement('button');
      row.type = 'button';
      row.className = 'event-row';
      row.dataset.index = String(i);

      const main = document.createElement('div');
      main.className = 'event-main';

      const tag = document.createElement('span');
      tag.className = 'event-tag';
      tag.dataset.type = String(ev.type);
      tag.textContent = eventTypeLabel(ev.type);

      const timeSpan = document.createElement('span');
      timeSpan.className = 'event-time';
      timeSpan.textContent = formatHHMMSS(clamp(ev.start, dayStart, dayEnd));

      main.appendChild(tag);
      main.appendChild(timeSpan);

      const dur = document.createElement('span');
      dur.className = 'event-dur';
      dur.textContent = formatDuration(ev.end - ev.start);

      row.appendChild(main);
      row.appendChild(dur);

      row.addEventListener('click', () => {
        selectedEventIndex = i;
        const target = clamp(ev.start - EVENT_PREROLL_SEC, dayStart, dayEnd - 1);
        void playAt(target, true);
      });

      eventListEl.appendChild(row);
    }
    highlightActiveEvent();
  }

  function highlightActiveEvent() {
    const filtered = getFilteredEvents();
    let activeIdx = -1;
    for (let i = 0; i < filtered.length; i++) {
      const ev = filtered[i];
      if (playheadSec >= ev.start - EVENT_PREROLL_SEC && playheadSec <= ev.end) {
        activeIdx = i;
      }
    }
    selectedEventIndex = activeIdx;
    for (const row of eventListEl.querySelectorAll('.event-row')) {
      row.classList.toggle('active', Number(row.dataset.index) === activeIdx);
    }
  }

  function jumpRelativeEvent(dir) {
    const filtered = getFilteredEvents();
    if (filtered.length === 0) return;

    let targetIdx = -1;
    if (dir < 0) {
      for (let i = filtered.length - 1; i >= 0; i--) {
        if (filtered[i].start < playheadSec - 3) {
          targetIdx = i;
          break;
        }
      }
      if (targetIdx === -1) targetIdx = 0;
    } else {
      for (let i = 0; i < filtered.length; i++) {
        if (filtered[i].start > playheadSec + 2) {
          targetIdx = i;
          break;
        }
      }
      if (targetIdx === -1) targetIdx = filtered.length - 1;
    }

    selectedEventIndex = targetIdx;
    const ev = filtered[targetIdx];
    const target = clamp(ev.start - EVENT_PREROLL_SEC, dayStart, dayEnd - 1);
    void playAt(target, true);
  }

  // --- Date Chips & Monthly Calendar ---

  function renderDateChips() {
    dateChipsEl.replaceChildren();
    const today = new Date();
    const todayStr = toYYYYMMDD(today);
    const yesterday = new Date(today.getFullYear(), today.getMonth(), today.getDate() - 1);
    const yesterdayStr = toYYYYMMDD(yesterday);

    const chipList = [];
    const seen = new Set();
    const pushChip = (yyyymmdd, label) => {
      if (seen.has(yyyymmdd)) return;
      seen.add(yyyymmdd);
      chipList.push({ yyyymmdd, label });
    };

    pushChip(todayStr, '今天');
    pushChip(yesterdayStr, '昨天');
    for (let i = recordedDates.length - 1; i >= 0 && chipList.length < 8; i--) {
      const d = recordedDates[i];
      pushChip(d, d.slice(4, 6) + '-' + d.slice(6, 8));
    }

    for (const item of chipList) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'chip-btn' + (item.yyyymmdd === selectedDate ? ' active' : '');
      btn.textContent = item.label;
      btn.addEventListener('click', () => {
        void selectDate(item.yyyymmdd, false);
      });
      dateChipsEl.appendChild(btn);
    }
  }

  function renderCalendar() {
    calMonthLabelEl.textContent = calYear + '年' + (calMonth + 1) + '月';
    calGridEl.replaceChildren();

    const firstDayOfWeek = new Date(calYear, calMonth, 1).getDay();
    const daysInMonth = new Date(calYear, calMonth + 1, 0).getDate();

    for (let i = 0; i < firstDayOfWeek; i++) {
      const empty = document.createElement('span');
      empty.className = 'cal-day empty';
      calGridEl.appendChild(empty);
    }

    for (let day = 1; day <= daysInMonth; day++) {
      const yyyymmdd = String(calYear) + pad2(calMonth + 1) + pad2(day);
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'cal-day';
      if (recordedDateSet.has(yyyymmdd)) {
        btn.classList.add('has-rec');
      }
      if (yyyymmdd === selectedDate) {
        btn.classList.add('selected');
      }
      btn.textContent = String(day);
      btn.addEventListener('click', () => {
        void selectDate(yyyymmdd, false);
      });
      calGridEl.appendChild(btn);
    }
  }

  // --- Discovery API Calls ---

  async function fetchDates(bypassCache) {
    const today = new Date();
    const startDate = new Date(today.getFullYear(), today.getMonth(), today.getDate() - DATE_LOOKBACK_DAYS);
    const startStr = toYYYYMMDD(startDate);
    const endStr = toYYYYMMDD(today);
    const tz = formatLocalTimezoneOffset(today);

    const url =
      'api/playback/dates?src=' + encodeURIComponent(src) +
      '&start=' + encodeURIComponent(startStr) +
      '&end=' + encodeURIComponent(endStr) +
      '&tz=' + encodeURIComponent(tz) +
      (bypassCache ? '&refresh=1' : '');

    let resp;
    try {
      resp = await fetch(url, { cache: 'no-store', signal });
    } catch (err) {
      if (unmounted || appCtx.isStale() || (err && err.name === 'AbortError')) return null;
      throw err;
    }
    if (unmounted || appCtx.isStale()) return null;
    if (resp.status === 401) {
      appCtx.redirectToLogin();
      return null;
    }
    if (resp.status === 403) {
      handleForbidden();
      return null;
    }
    if (resp.status === 503) {
      setStatus('摄像头认证冷却中，请稍后再试', 'error');
      return null;
    }
    if (!resp.ok) {
      setStatus('无法获取录像日期 (HTTP ' + resp.status + ')', 'error');
      return null;
    }
    const data = await resp.json();
    if (unmounted || appCtx.isStale()) return null;
    const dates = Array.isArray(data.dates) ? data.dates.slice().sort() : [];
    recordedDates = dates;
    recordedDateSet = new Set(dates);
    return dates;
  }

  async function selectDate(yyyymmdd, bypassCache) {
    if (unmounted || appCtx.isStale() || forbidden || !yyyymmdd) return;

    const loadSeq = ++dateLoadSeq;
    closeJumpPopover();

    // Cancel any active or in-flight playback from the previous day so an
    // awaiting playAt() cannot issue playback/play after switching dates.
    const cancelGen = ++currentGen;
    if (ws && ws.readyState === WebSocket.OPEN && wsReady) {
      sendWS({ type: 'playback/pause', gen: cancelGen });
    }
    if (playbackState === 'playing') {
      playbackState = 'paused';
      updateTransportUI();
    }

    selectedDate = yyyymmdd;
    calYear = Number(yyyymmdd.slice(0, 4));
    calMonth = Number(yyyymmdd.slice(4, 6)) - 1;
    const bounds = dayBoundsFromYYYYMMDD(yyyymmdd);
    dayStart = bounds.dayStart;
    dayEnd = bounds.dayEnd;

    renderDateChips();
    renderCalendar();
    setStatus('正在加载当日录像…');

    const url =
      'api/playback/events?src=' + encodeURIComponent(src) +
      '&start=' + String(dayStart) +
      '&end=' + String(dayEnd) +
      (bypassCache ? '&refresh=1' : '');

    try {
      const resp = await fetch(url, { cache: 'no-store', signal });
      if (unmounted || appCtx.isStale() || loadSeq !== dateLoadSeq || forbidden) return;
      if (resp.status === 401) {
        appCtx.redirectToLogin();
        return;
      }
      if (resp.status === 403) {
        handleForbidden();
        return;
      }
      if (resp.status === 503) {
        setStatus('摄像头认证冷却中，请稍后再试', 'error');
        return;
      }
      if (!resp.ok) {
        setStatus('获取事件列表失败 (HTTP ' + resp.status + ')', 'error');
        return;
      }
      const data = await resp.json();
      if (unmounted || appCtx.isStale() || loadSeq !== dateLoadSeq || forbidden) return;
      allEvents = Array.isArray(data.events) ? data.events : [];
      playbackState = 'idle';
      playheadSec = pickInitialPlayhead(allEvents);
      authoritativeEpochSec = playheadSec;
      authoritativePerfMs = performance.now();

      renderEventList();
      updateTransportUI();
      drawTimeline();
      setStatus(allEvents.length > 0 ? '就绪，点击播放或选择事件' : '当日无录像');
    } catch (_) {
      if (unmounted || appCtx.isStale() || loadSeq !== dateLoadSeq || forbidden) return;
      setStatus('加载事件列表失败', 'error');
    }
  }

  // --- Center-Playhead Zoomable Timeline Canvas ---

  function getCanvasSize() {
    const rect = canvasWrapEl.getBoundingClientRect();
    return {
      width: Math.max(1, rect.width),
      height: Math.max(1, rect.height),
    };
  }

  function resizeCanvas() {
    if (unmounted) return;
    const dpr = window.devicePixelRatio || 1;
    const { width, height } = getCanvasSize();
    const targetW = Math.round(width * dpr);
    const targetH = Math.round(height * dpr);
    if (canvasEl.width !== targetW || canvasEl.height !== targetH) {
      canvasEl.width = targetW;
      canvasEl.height = targetH;
    }
    drawTimeline();
  }

  function drawTimeline() {
    if (unmounted) return;
    const ctx = canvasEl.getContext('2d');
    if (!ctx) return;

    const dpr = window.devicePixelRatio || 1;
    const width = canvasEl.width / dpr;
    const height = canvasEl.height / dpr;

    ctx.save();
    ctx.scale(dpr, dpr);

    // Base background
    ctx.fillStyle = '#090b10';
    ctx.fillRect(0, 0, width, height);

    if (dayEnd <= dayStart) {
      ctx.restore();
      return;
    }

    const centerSec = isDragging ? dragPreviewSec : playheadSec;
    const spanSec = ZOOM_PRESETS[zoomIndex];
    const leftSec = centerSec - spanSec / 2;
    const rightSec = centerSec + spanSec / 2;
    const pxPerSec = width / spanSec;
    const secToX = s => (s - leftSec) * pxPerSec;

    // Dim regions outside the selected day [dayStart, dayEnd]
    const dayStartX = secToX(dayStart);
    const dayEndX = secToX(dayEnd);
    ctx.fillStyle = 'rgba(255, 255, 255, 0.03)';
    if (dayStartX > 0) {
      ctx.fillRect(0, 0, Math.min(width, dayStartX), height);
    }
    if (dayEndX < width) {
      ctx.fillRect(Math.max(0, dayEndX), 0, width - Math.max(0, dayEndX), height);
    }

    // Track area (lower portion below time labels)
    const trackTop = 24;
    const trackBottom = height - 8;
    const trackHeight = Math.max(12, trackBottom - trackTop);

    ctx.fillStyle = '#111520';
    ctx.fillRect(
      Math.max(0, dayStartX),
      trackTop,
      Math.max(0, Math.min(width, dayEndX) - Math.max(0, dayStartX)),
      trackHeight
    );

    // Draw event intervals clamped to [dayStart, dayEnd], bottom-to-top:
    // 1) Continuous (#1d4ed8), 2) Motion (#d97706), 3) Person (#10b981)
    const drawLayer = (type, color, y, h) => {
      ctx.fillStyle = color;
      for (let i = 0; i < allEvents.length; i++) {
        const ev = allEvents[i];
        if (ev.type !== type) continue;
        const s = Math.max(dayStart, ev.start);
        const e = Math.min(dayEnd, ev.end);
        if (e <= s || e < leftSec || s > rightSec) continue;
        const x1 = Math.max(0, secToX(s));
        const x2 = Math.min(width, secToX(e));
        ctx.fillRect(x1, y, Math.max(2, x2 - x1), h);
      }
    };

    drawLayer(EVENT_CONTINUOUS, '#1d4ed8', trackTop + trackHeight * 0.35, trackHeight * 0.65);
    drawLayer(EVENT_MOTION, '#d97706', trackTop + trackHeight * 0.14, trackHeight * 0.32);
    drawLayer(EVENT_PERSON, '#10b981', trackTop, trackHeight * 0.24);

    // Adaptive ticks and HH:MM labels aligned to local dayStart
    const { major, minor } = tickStepForSpan(spanSec);
    const firstMinorOffset = Math.floor((Math.max(dayStart, leftSec) - dayStart) / minor) * minor;
    const lastSec = Math.min(dayEnd, rightSec);

    ctx.font = '11px -apple-system, BlinkMacSystemFont, sans-serif';
    ctx.textAlign = 'center';
    ctx.textBaseline = 'top';

    for (let offset = Math.max(0, firstMinorOffset); dayStart + offset <= lastSec; offset += minor) {
      const t = dayStart + offset;
      const x = secToX(t);
      if (x < -20 || x > width + 20) continue;
      const isMajor = offset % major === 0;
      ctx.strokeStyle = isMajor ? 'rgba(255, 255, 255, 0.28)' : 'rgba(255, 255, 255, 0.11)';
      ctx.lineWidth = 1;
      ctx.beginPath();
      ctx.moveTo(x, isMajor ? 16 : 20);
      ctx.lineTo(x, trackTop);
      ctx.stroke();

      if (isMajor) {
        ctx.fillStyle = '#9ca3af';
        ctx.fillText(formatHHMM(t), x, 3);
      }
    }

    // Desktop hover crosshair (does not seek)
    if (!isDragging && hoverX !== null && hoverSec !== null) {
      ctx.strokeStyle = 'rgba(229, 231, 235, 0.45)';
      ctx.lineWidth = 1;
      ctx.beginPath();
      ctx.moveTo(hoverX, 0);
      ctx.lineTo(hoverX, height);
      ctx.stroke();
    }

    // Fixed center playhead needle
    const cx = width / 2;
    ctx.strokeStyle = '#ef4444';
    ctx.lineWidth = 2;
    ctx.beginPath();
    ctx.moveTo(cx, 0);
    ctx.lineTo(cx, height);
    ctx.stroke();

    ctx.fillStyle = '#ef4444';
    ctx.beginPath();
    ctx.moveTo(cx - 5, 0);
    ctx.lineTo(cx + 5, 0);
    ctx.lineTo(cx, 7);
    ctx.closePath();
    ctx.fill();

    ctx.restore();
  }

  // --- Timeline Pointer & Wheel Listeners ---

  canvasEl.addEventListener('pointerdown', ev => {
    if (dayEnd <= dayStart || forbidden || unmounted) return;
    try {
      canvasEl.setPointerCapture(ev.pointerId);
    } catch (_) {}
    activePointers.set(ev.pointerId, { x: ev.clientX, y: ev.clientY });
    hoverX = null;
    hoverSec = null;
    hoverBadgeEl.hidden = true;

    if (activePointers.size === 1) {
      isDragging = true;
      isPinching = false;
      dragStartX = ev.clientX;
      dragStartSec = playheadSec;
      dragPreviewSec = playheadSec;
      dragBadgeEl.textContent = formatHHMMSS(dragPreviewSec);
      dragBadgeEl.hidden = false;
      updateClockDisplay();
      drawTimeline();
    } else if (activePointers.size === 2) {
      isDragging = false;
      isPinching = true;
      dragBadgeEl.hidden = true;
      const pts = Array.from(activePointers.values());
      pinchStartDist = Math.max(10, pointerDistance(pts[0], pts[1]));
      pinchStartZoomIndex = zoomIndex;
      drawTimeline();
    }
  });

  canvasEl.addEventListener('pointermove', ev => {
    if (unmounted) return;
    const rect = canvasEl.getBoundingClientRect();
    if (activePointers.has(ev.pointerId)) {
      activePointers.set(ev.pointerId, { x: ev.clientX, y: ev.clientY });

      if (isPinching && activePointers.size >= 2) {
        const pts = Array.from(activePointers.values());
        const dist = Math.max(10, pointerDistance(pts[0], pts[1]));
        const ratio = dist / pinchStartDist;
        const stepDelta = Math.round(Math.log2(ratio) * 1.4);
        const nextZoom = clamp(pinchStartZoomIndex + stepDelta, 0, ZOOM_PRESETS.length - 1);
        if (nextZoom !== zoomIndex) {
          zoomIndex = nextZoom;
          updateTransportUI();
          drawTimeline();
        }
        return;
      }

      if (isDragging && activePointers.size === 1) {
        const dx = ev.clientX - dragStartX;
        const spanSec = ZOOM_PRESETS[zoomIndex];
        const deltaSec = -(dx / Math.max(1, rect.width)) * spanSec;
        dragPreviewSec = clamp(dragStartSec + deltaSec, dayStart, dayEnd - 1);
        dragBadgeEl.textContent = formatHHMMSS(dragPreviewSec);
        updateClockDisplay();
        drawTimeline();
      }
      return;
    }

    // Desktop hover preview tooltip (pointer not pressed)
    if (ev.pointerType === 'mouse' && dayEnd > dayStart) {
      const relX = clamp(ev.clientX - rect.left, 0, rect.width);
      const spanSec = ZOOM_PRESETS[zoomIndex];
      const leftSec = playheadSec - spanSec / 2;
      const sec = clamp(leftSec + (relX / Math.max(1, rect.width)) * spanSec, dayStart, dayEnd);
      hoverX = relX;
      hoverSec = sec;
      hoverBadgeEl.textContent = formatHHMMSS(sec);
      hoverBadgeEl.style.left = clamp(relX, 34, rect.width - 34) + 'px';
      hoverBadgeEl.hidden = false;
      drawTimeline();
    }
  });

  function handlePointerEnd(ev, commit) {
    activePointers.delete(ev.pointerId);
    if (activePointers.size === 0) {
      const shouldCommit = commit && isDragging && !isPinching;
      const targetSec = Math.round(dragPreviewSec);
      isDragging = false;
      isPinching = false;
      dragBadgeEl.hidden = true;
      if (shouldCommit) {
        void playAt(targetSec, true);
      } else {
        updateClockDisplay();
        drawTimeline();
      }
    }
  }

  canvasEl.addEventListener('pointerup', ev => handlePointerEnd(ev, true));
  canvasEl.addEventListener('pointercancel', ev => handlePointerEnd(ev, false));
  canvasEl.addEventListener('pointerleave', () => {
    if (!isDragging) {
      hoverX = null;
      hoverSec = null;
      hoverBadgeEl.hidden = true;
      drawTimeline();
    }
  });

  canvasEl.addEventListener(
    'wheel',
    ev => {
      if (dayEnd <= dayStart || unmounted) return;
      ev.preventDefault();
      const dir = ev.deltaY < 0 ? 1 : -1;
      const nextZoom = clamp(zoomIndex + dir, 0, ZOOM_PRESETS.length - 1);
      if (nextZoom !== zoomIndex) {
        zoomIndex = nextZoom;
        updateTransportUI();
        drawTimeline();
      }
    },
    { passive: false }
  );

  // --- Direct Time-Jump Popover ---

  function openJumpPopover() {
    if (dayEnd <= dayStart) return;
    const d = new Date((playheadSec || dayStart) * 1000);
    jumpDateLabelEl.textContent = formatYYYYMMDDDashed(selectedDate);
    jumpHHEl.value = pad2(d.getHours());
    jumpMMEl.value = pad2(d.getMinutes());
    jumpSSEl.value = pad2(d.getSeconds());
    jumpPopoverEl.hidden = false;
    jumpHHEl.focus();
    jumpHHEl.select();
  }

  function closeJumpPopover() {
    jumpPopoverEl.hidden = true;
  }

  clockBtnEl.addEventListener('click', () => {
    if (jumpPopoverEl.hidden) {
      openJumpPopover();
    } else {
      closeJumpPopover();
    }
  });

  jumpCancelEl.addEventListener('click', closeJumpPopover);

  for (const inp of [jumpHHEl, jumpMMEl, jumpSSEl]) {
    inp.addEventListener('keydown', ev => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        jumpGoEl.click();
      } else if (ev.key === 'Escape') {
        ev.preventDefault();
        closeJumpPopover();
      }
    });
  }

  jumpGoEl.addEventListener('click', () => {
    if (!selectedDate) return;
    const hh = clamp(parseInt(jumpHHEl.value, 10) || 0, 0, 23);
    const mm = clamp(parseInt(jumpMMEl.value, 10) || 0, 0, 59);
    const ss = clamp(parseInt(jumpSSEl.value, 10) || 0, 0, 59);
    const y = Number(selectedDate.slice(0, 4));
    const m = Number(selectedDate.slice(4, 6));
    const d = Number(selectedDate.slice(6, 8));
    const target = clamp(Math.floor(new Date(y, m - 1, d, hh, mm, ss).getTime() / 1000), dayStart, dayEnd - 1);
    closeJumpPopover();
    void playAt(target, true);
  });

  // --- UI Control Event Listeners ---

  playPauseBtnEl.addEventListener('click', togglePlayPause);
  centerPlayBtnEl.addEventListener('click', () => void playAt(playheadSec, true, true));

  stageEl.addEventListener('click', ev => {
    if (ev.target.closest('button') || ev.target.closest('.jump-popover')) return;
    if (!jumpPopoverEl.hidden) {
      closeJumpPopover();
      return;
    }
    if (playbackState === 'playing' && hasAudioUnlockFailure) {
      unlockVideoAudioOnGesture();
    }
  });

  unmuteBannerEl.addEventListener('click', () => {
    unlockVideoAudioOnGesture();
  });

  for (const btn of nudgeButtons) {
    btn.addEventListener('click', () => {
      const delta = Number(btn.dataset.nudge);
      if (!Number.isNaN(delta)) {
        nudgePlayhead(delta);
      }
    });
  }

  for (const btn of scaleButtons) {
    btn.addEventListener('click', () => {
      setPlaybackScale(btn.dataset.scale);
    });
  }

  for (const btn of zoomButtons) {
    btn.addEventListener('click', () => {
      const idx = ZOOM_PRESETS.indexOf(Number(btn.dataset.zoom));
      if (idx >= 0) {
        zoomIndex = idx;
        updateTransportUI();
        drawTimeline();
      }
    });
  }

  prevEventBtnEl.addEventListener('click', () => jumpRelativeEvent(-1));
  nextEventBtnEl.addEventListener('click', () => jumpRelativeEvent(1));

  snapshotBtnEl.addEventListener('click', async () => {
    if (unmounted || appCtx.isStale() || forbidden || snapshotBusy) return;
    snapshotBusy = true;
    updateRecordUI();
    setCaptureHint('');
    try {
      const snap = await captureVideoSnapshot(videoEl, {
        cameraName: src,
        kind: 'playback',
        epochSec: playheadSec,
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
        updateRecordUI();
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
    if (playbackState !== 'playing') {
      setCaptureHint('请先开始回放再录制', 'error');
      return;
    }
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      setCaptureHint('视频尚未连接', 'error');
      return;
    }
    recordMode = recordModeEl.value || 'both';
    setCaptureHint('');
    if (sendWS({ type: 'record/start', mode: recordMode })) {
      recordState = 'starting';
      updateRecordUI();
    }
  });

  for (const btn of filterButtons) {
    btn.addEventListener('click', () => {
      eventFilter = btn.dataset.filter || 'all';
      for (const b of filterButtons) {
        b.classList.toggle('active', b === btn);
      }
      renderEventList();
    });
  }

  tabEventsEl.addEventListener('click', () => {
    tabEventsEl.classList.add('active');
    tabEventsEl.setAttribute('aria-selected', 'true');
    tabDatesEl.classList.remove('active');
    tabDatesEl.setAttribute('aria-selected', 'false');
    eventsPanelEl.classList.remove('panel-mobile-hidden');
    datePanelEl.classList.add('panel-mobile-hidden');
  });

  tabDatesEl.addEventListener('click', () => {
    tabDatesEl.classList.add('active');
    tabDatesEl.setAttribute('aria-selected', 'true');
    tabEventsEl.classList.remove('active');
    tabEventsEl.setAttribute('aria-selected', 'false');
    datePanelEl.classList.remove('panel-mobile-hidden');
    eventsPanelEl.classList.add('panel-mobile-hidden');
  });

  calPrevEl.addEventListener('click', () => {
    calMonth--;
    if (calMonth < 0) {
      calMonth = 11;
      calYear--;
    }
    renderCalendar();
  });

  calNextEl.addEventListener('click', () => {
    calMonth++;
    if (calMonth > 11) {
      calMonth = 0;
      calYear++;
    }
    renderCalendar();
  });

  refreshBtnEl.addEventListener('click', async () => {
    if (unmounted || appCtx.isStale() || forbidden || !src) return;
    refreshBtnEl.disabled = true;
    try {
      const dates = await fetchDates(true);
      if (unmounted || appCtx.isStale() || forbidden || dates === null) return;
      const targetDate = selectedDate || (dates.length > 0 ? dates[dates.length - 1] : toYYYYMMDD(new Date()));
      await selectDate(targetDate, true);
    } catch (_) {
      if (!unmounted && !appCtx.isStale() && !forbidden) {
        setStatus('刷新录像列表失败', 'error');
      }
    } finally {
      if (!unmounted && !appCtx.isStale() && !forbidden) {
        refreshBtnEl.disabled = false;
      }
    }
  });

  // --- Window / Document Listeners (all bound to per-mount AbortSignal) ---

  document.addEventListener(
    'click',
    ev => {
      if (unmounted || jumpPopoverEl.hidden) return;
      if (!jumpPopoverEl.contains(ev.target) && !clockBtnEl.contains(ev.target)) {
        closeJumpPopover();
      }
    },
    { signal }
  );

  // Desktop keyboard shortcuts (ignored when focus is inside an input/editable field)
  window.addEventListener(
    'keydown',
    ev => {
      if (unmounted || appCtx.isStale() || forbidden) return;
      const active = document.activeElement;
      if (
        active &&
        (active.tagName === 'INPUT' ||
          active.tagName === 'TEXTAREA' ||
          active.tagName === 'SELECT' ||
          active.isContentEditable)
      ) {
        return;
      }
      if (ev.metaKey || ev.ctrlKey || ev.altKey) return;

      switch (ev.key) {
        case ' ':
          ev.preventDefault();
          togglePlayPause();
          break;
        case 'ArrowLeft':
          ev.preventDefault();
          nudgePlayhead(ev.shiftKey ? -30 : -10);
          break;
        case 'ArrowRight':
          ev.preventDefault();
          nudgePlayhead(ev.shiftKey ? 30 : 10);
          break;
        case '1':
          setPlaybackScale('1/1');
          break;
        case '2':
          setPlaybackScale('2/1');
          break;
        case '4':
          setPlaybackScale('4/1');
          break;
        case 'j':
        case 'J':
          jumpRelativeEvent(-1);
          break;
        case 'k':
        case 'K':
          jumpRelativeEvent(1);
          break;
        default:
          break;
      }
    },
    { signal }
  );

  window.addEventListener('resize', resizeCanvas, { signal });

  window.addEventListener(
    'pagehide',
    ev => {
      if (unmounted) return;
      if (playbackState === 'playing') {
        playbackState = 'paused';
        setStatus('已暂停');
        updateTransportUI();
      }
      if (ev && ev.persisted) {
        saveBanner.abortShare();
      } else {
        saveBanner.destroy();
      }
      teardownSignaling(true);
    },
    { signal }
  );

  // Smooth 200ms playhead interpolation clamped within ±3s of last authoritative server epoch
  let interpTimer = setInterval(() => {
    if (unmounted || appCtx.isStale()) return;
    if (playbackState !== 'playing' || isDragging || authoritativeEpochSec <= 0) return;
    const elapsed = ((performance.now() - authoritativePerfMs) / 1000) * scaleMultiplier(currentScale);
    const clampedElapsed = clamp(elapsed, 0, 3);
    playheadSec = clamp(authoritativeEpochSec + clampedElapsed, dayStart, dayEnd);
    updateClockDisplay();
    drawTimeline();
  }, 200);

  let resizeObserver = null;
  if (typeof ResizeObserver !== 'undefined') {
    resizeObserver = new ResizeObserver(() => resizeCanvas());
    resizeObserver.observe(canvasWrapEl);
  }
  resizeCanvas();

  // --- Initial Mount Load (NO auto-play) ---

  async function init() {
    if (!src) {
      setStatus('缺少摄像头参数', 'error');
      centerPlayBtnEl.hidden = true;
      return;
    }

    const camInfo = appCtx.getCameraInfo ? appCtx.getCameraInfo(src) : null;
    if (!camInfo) {
      setStatus('未找到该摄像头', 'error');
      centerPlayBtnEl.hidden = true;
      return;
    }

    try {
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

      const dates = await fetchDates(false);
      if (unmounted || appCtx.isStale() || forbidden || dates === null) return;

      const initialDate = dates.length > 0 ? dates[dates.length - 1] : toYYYYMMDD(new Date());
      await selectDate(initialDate, false);
    } catch (err) {
      if (unmounted || appCtx.isStale() || forbidden) return;
      setStatus('初始化失败：' + (err && err.message ? err.message : String(err)), 'error');
    }
  }

  void init();

  return {
    unmount() {
      if (unmounted) return;
      unmounted = true;
      abortCtrl.abort();
      if (interpTimer !== null) {
        clearInterval(interpTimer);
        interpTimer = null;
      }
      stopRecordTimer();
      saveBanner.destroy();
      if (resizeObserver) {
        try {
          resizeObserver.disconnect();
        } catch (_) {}
        resizeObserver = null;
      }
      teardownSignaling(true);
    },
  };
}
