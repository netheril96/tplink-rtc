const params = new URLSearchParams(location.search);
const src = params.get('src') || '';

const ZOOM_PRESETS = [86400, 21600, 3600, 600]; // 24h, 6h, 1h, 10m
const EVENT_CONTINUOUS = 1;
const EVENT_MOTION = 2;
const EVENT_PERSON = 26;
const DATE_LOOKBACK_DAYS = 60;
const EVENT_PREROLL_SEC = 2;

const camTitleEl = document.getElementById('cam-title');
const statusPillEl = document.getElementById('status-pill');
const refreshBtnEl = document.getElementById('refresh-btn');
const stageEl = document.getElementById('stage');
const videoEl = document.getElementById('video');
const clockBtnEl = document.getElementById('clock-btn');
const clockTextEl = document.getElementById('clock-text');
const speedMuteBadgeEl = document.getElementById('speed-mute-badge');
const centerPlayBtnEl = document.getElementById('center-play-btn');
const unmuteBannerEl = document.getElementById('unmute-banner');
const jumpPopoverEl = document.getElementById('jump-popover');
const jumpDateLabelEl = document.getElementById('jump-date-label');
const jumpHHEl = document.getElementById('jump-hh');
const jumpMMEl = document.getElementById('jump-mm');
const jumpSSEl = document.getElementById('jump-ss');
const jumpCancelEl = document.getElementById('jump-cancel');
const jumpGoEl = document.getElementById('jump-go');

const playPauseBtnEl = document.getElementById('play-pause-btn');
const prevEventBtnEl = document.getElementById('prev-event-btn');
const nextEventBtnEl = document.getElementById('next-event-btn');
const canvasWrapEl = document.getElementById('canvas-wrap');
const canvasEl = document.getElementById('timeline-canvas');
const dragBadgeEl = document.getElementById('drag-badge');
const hoverBadgeEl = document.getElementById('hover-badge');

const tabEventsEl = document.getElementById('tab-events');
const tabDatesEl = document.getElementById('tab-dates');
const datePanelEl = document.getElementById('date-panel');
const eventsPanelEl = document.getElementById('events-panel');
const dateChipsEl = document.getElementById('date-chips');
const calPrevEl = document.getElementById('cal-prev');
const calNextEl = document.getElementById('cal-next');
const calMonthLabelEl = document.getElementById('cal-month-label');
const calGridEl = document.getElementById('cal-grid');
const eventCountEl = document.getElementById('event-count');
const eventListEl = document.getElementById('event-list');

camTitleEl.textContent = src ? src + ' · 历史回放' : '历史回放';
document.title = (src ? src + ' — ' : '') + '历史回放';

// --- Application State ---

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
let pendingRemoteCandidates = [];
let hasAudioUnlockFailure = false;

// --- Formatting & Time Helpers ---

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

function setStatus(text, tone = '') {
  statusPillEl.textContent = text;
  statusPillEl.dataset.tone = tone;
}

function redirectToLogin() {
  location.href = 'login?next=' + encodeURIComponent('playback.html' + location.search);
}

function markForbidden() {
  forbidden = true;
  teardownSignaling(true);
  setStatus('无权限访问', 'error');
  centerPlayBtnEl.hidden = true;
  playPauseBtnEl.disabled = true;
  prevEventBtnEl.disabled = true;
  nextEventBtnEl.disabled = true;
  refreshBtnEl.disabled = true;
}

// --- Video Audio Unlock & Play Controls ---

function updateTransportUI() {
  const isPlaying = playbackState === 'playing';
  playPauseBtnEl.textContent = isPlaying ? '暂停' : '播放';
  centerPlayBtnEl.hidden = isPlaying || forbidden;
  speedMuteBadgeEl.hidden = currentScale === '1/1';

  for (const btn of document.querySelectorAll('button[data-scale]')) {
    btn.classList.toggle('active', btn.dataset.scale === currentScale);
  }
  for (const btn of document.querySelectorAll('button[data-zoom]')) {
    btn.classList.toggle('active', Number(btn.dataset.zoom) === ZOOM_PRESETS[zoomIndex]);
  }
  updateClockDisplay();
}

function updateClockDisplay() {
  const sec = isDragging ? dragPreviewSec : playheadSec;
  clockTextEl.textContent = sec > 0 ? formatFullDateTime(sec) : (formatYYYYMMDDDashed(selectedDate) || '--:--:--');
}

function unlockVideoAudioOnGesture() {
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
  if (!videoEl.srcObject) return;
  if (!hasAudioUnlockFailure) {
    videoEl.muted = false;
  }
  const p = videoEl.play();
  if (p && typeof p.catch === 'function') {
    p.catch(err => {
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
  connectPromise = null;
  pendingRemoteCandidates = [];
  if (pc) {
    try { pc.close(); } catch (_) {}
    pc = null;
  }
  if (ws) {
    try { ws.close(); } catch (_) {}
    ws = null;
  }
  if (clearVideo) {
    remoteStream = null;
    videoEl.srcObject = null;
  }
}

async function checkAccessAfterWSFailure() {
  try {
    const resp = await fetch('api/streams', { cache: 'no-store' });
    if (resp.status === 401) {
      redirectToLogin();
      return true;
    }
    if (resp.status === 403) {
      markForbidden();
      return true;
    }
    if (resp.ok) {
      const data = await resp.json();
      if (data.permissions && !data.permissions.playback) {
        markForbidden();
        return true;
      }
    }
  } catch (_) {}
  return false;
}

function ensureSignalingReady() {
  if (forbidden) {
    return Promise.reject(new Error('forbidden'));
  }
  if (ws && ws.readyState === WebSocket.OPEN && wsReady && pc && pc.connectionState !== 'failed' && pc.connectionState !== 'closed') {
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
        connectPromise = null;
        resolve();
      }
    };
    const finishReject = err => {
      if (!settled) {
        settled = true;
        connectPromise = null;
        reject(err);
      }
    };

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
      if (pc !== peer) return;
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
      if (pc !== peer || !ev.candidate || !ev.candidate.candidate) return;
      sendWS({
        type: 'webrtc/candidate',
        candidate: ev.candidate.candidate,
        sdpMid: ev.candidate.sdpMid,
        sdpMLineIndex: ev.candidate.sdpMLineIndex,
      });
    });

    peer.addEventListener('connectionstatechange', () => {
      if (pc !== peer) return;
      if (peer.connectionState === 'failed' || peer.connectionState === 'closed') {
        teardownSignaling(false);
        if (playbackState === 'playing') {
          playbackState = 'paused';
          setStatus('连接已断开，点击播放重连', 'error');
          updateTransportUI();
        }
        finishReject(new Error('webrtc disconnected'));
      }
    });

    socket.addEventListener('open', async () => {
      if (ws !== socket || pc !== peer) return;
      wsOpened = true;
      try {
        peer.addTransceiver('video', { direction: 'recvonly' });
        peer.addTransceiver('audio', { direction: 'recvonly' });
        const offer = await peer.createOffer();
        await peer.setLocalDescription(offer);
        const sdp = peer.localDescription ? peer.localDescription.sdp : offer.sdp;
        sendWS({ type: 'webrtc/offer', sdp });
      } catch (err) {
        teardownSignaling(false);
        finishReject(err);
      }
    });

    socket.addEventListener('message', async ev => {
      if (ws !== socket || pc !== peer) return;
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
            const queued = pendingRemoteCandidates;
            pendingRemoteCandidates = [];
            for (const cand of queued) {
              peer.addIceCandidate(cand).catch(() => {});
            }
            wsReady = true;
            finishResolve();
          } catch (err) {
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

        case 'error': {
          const lower = String(msg.message || '').toLowerCase();
          if (lower.includes('forbidden')) {
            markForbidden();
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
      teardownSignaling(false);
      if (forbidden) {
        finishReject(new Error('forbidden'));
        return;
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
  if (forbidden || !src || dayEnd <= dayStart) return;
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
    if (cmdGen !== currentGen || forbidden) return;
    sendWS({
      type: 'playback/play',
      start,
      end,
      scale: currentScale,
      gen: cmdGen,
    });
  } catch (_) {
    if (cmdGen !== currentGen || forbidden) return;
    if (playbackState !== 'error') {
      playbackState = 'paused';
      setStatus('连接失败，请重试', 'error');
      updateTransportUI();
    }
  }
}

function pausePlayback() {
  if (forbidden) return;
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

function eventTypeLabel(type) {
  if (type === EVENT_PERSON) return '人形';
  if (type === EVENT_MOTION) return '移动';
  return '录像';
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
  eventListEl.textContent = '';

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
  dateChipsEl.textContent = '';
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
  calGridEl.textContent = '';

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

  const resp = await fetch(url, { cache: 'no-store' });
  if (resp.status === 401) {
    redirectToLogin();
    return null;
  }
  if (resp.status === 403) {
    markForbidden();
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
  const dates = Array.isArray(data.dates) ? data.dates.slice().sort() : [];
  recordedDates = dates;
  recordedDateSet = new Set(dates);
  return dates;
}

async function selectDate(yyyymmdd, bypassCache) {
  if (forbidden || !yyyymmdd) return;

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
    const resp = await fetch(url, { cache: 'no-store' });
    if (loadSeq !== dateLoadSeq || forbidden) return;
    if (resp.status === 401) {
      redirectToLogin();
      return;
    }
    if (resp.status === 403) {
      markForbidden();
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
    if (loadSeq !== dateLoadSeq || forbidden) return;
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
    if (loadSeq !== dateLoadSeq || forbidden) return;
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

function tickStepForSpan(spanSec) {
  if (spanSec >= 86400) return { major: 7200, minor: 1800 };
  if (spanSec >= 21600) return { major: 3600, minor: 600 };
  if (spanSec >= 3600) return { major: 600, minor: 120 };
  return { major: 120, minor: 30 };
}

function drawTimeline() {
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
  ctx.fillRect(Math.max(0, dayStartX), trackTop, Math.max(0, Math.min(width, dayEndX) - Math.max(0, dayStartX)), trackHeight);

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

function pointerDistance(p1, p2) {
  return Math.hypot(p1.x - p2.x, p1.y - p2.y);
}

canvasEl.addEventListener('pointerdown', ev => {
  if (dayEnd <= dayStart || forbidden) return;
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

canvasEl.addEventListener('wheel', ev => {
  if (dayEnd <= dayStart) return;
  ev.preventDefault();
  const dir = ev.deltaY < 0 ? 1 : -1;
  const nextZoom = clamp(zoomIndex + dir, 0, ZOOM_PRESETS.length - 1);
  if (nextZoom !== zoomIndex) {
    zoomIndex = nextZoom;
    updateTransportUI();
    drawTimeline();
  }
}, { passive: false });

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

for (const btn of document.querySelectorAll('button[data-nudge]')) {
  btn.addEventListener('click', () => {
    const delta = Number(btn.dataset.nudge);
    if (!Number.isNaN(delta)) {
      nudgePlayhead(delta);
    }
  });
}

for (const btn of document.querySelectorAll('button[data-scale]')) {
  btn.addEventListener('click', () => {
    setPlaybackScale(btn.dataset.scale);
  });
}

for (const btn of document.querySelectorAll('button[data-zoom]')) {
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

for (const btn of document.querySelectorAll('button[data-filter]')) {
  btn.addEventListener('click', () => {
    eventFilter = btn.dataset.filter || 'all';
    for (const b of document.querySelectorAll('button[data-filter]')) {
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
  if (forbidden || !src) return;
  refreshBtnEl.disabled = true;
  try {
    await fetchDates(true);
    if (selectedDate) {
      await selectDate(selectedDate, true);
    }
  } finally {
    if (!forbidden) {
      refreshBtnEl.disabled = false;
    }
  }
});

// Desktop keyboard shortcuts (ignored when focus is inside an input/editable field)
window.addEventListener('keydown', ev => {
  if (forbidden) return;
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
});

// Smooth 200ms playhead interpolation clamped within ±3s of last authoritative server epoch
setInterval(() => {
  if (playbackState !== 'playing' || isDragging || authoritativeEpochSec <= 0) return;
  const elapsed = ((performance.now() - authoritativePerfMs) / 1000) * scaleMultiplier(currentScale);
  const clampedElapsed = clamp(elapsed, 0, 3);
  playheadSec = clamp(authoritativeEpochSec + clampedElapsed, dayStart, dayEnd);
  updateClockDisplay();
  drawTimeline();
}, 200);

window.addEventListener('pagehide', () => {
  if (playbackState === 'playing') {
    playbackState = 'paused';
    setStatus('已暂停');
    updateTransportUI();
  }
  teardownSignaling(true);
});

const resizeObserver = new ResizeObserver(() => resizeCanvas());
resizeObserver.observe(canvasWrapEl);

// --- Initial Page Load (NO auto-play) ---

(async function init() {
  if (!src) {
    setStatus('缺少摄像头参数', 'error');
    centerPlayBtnEl.hidden = true;
    return;
  }

  try {
    const [streamsResp, iceResp] = await Promise.all([
      fetch('api/streams', { cache: 'no-store' }),
      fetch('api/webrtc/ice'),
    ]);

    if (streamsResp.status === 401 || iceResp.status === 401) {
      redirectToLogin();
      return;
    }
    if (streamsResp.status === 403 || iceResp.status === 403) {
      markForbidden();
      return;
    }
    if (!streamsResp.ok) {
      throw new Error('HTTP ' + streamsResp.status);
    }

    const streamsData = await streamsResp.json();
    if (streamsData.permissions && !streamsData.permissions.playback) {
      markForbidden();
      return;
    }
    if (!(streamsData.cameras || {})[src]) {
      setStatus('未找到该摄像头', 'error');
      centerPlayBtnEl.hidden = true;
      return;
    }

    if (iceResp.ok) {
      const iceData = await iceResp.json();
      if (Array.isArray(iceData)) {
        iceServers = iceData;
      }
    }

    const dates = await fetchDates(false);
    if (dates === null) return;

    const initialDate = dates.length > 0 ? dates[dates.length - 1] : toYYYYMMDD(new Date());
    await selectDate(initialDate, false);
  } catch (err) {
    setStatus('初始化失败：' + (err && err.message ? err.message : String(err)), 'error');
  }
})();
