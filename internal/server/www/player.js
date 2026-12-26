const params = new URLSearchParams(location.search);
const src = params.get('src') || '';
const wantInitialMic = params.get('microphone') === 'true';

const titleEl = document.getElementById('cam-title');
const statusEl = document.getElementById('status');
const audioBtnEl = document.getElementById('audio-btn');
const stageEl = document.getElementById('stage');
const videoEl = document.getElementById('video');
const ptzEl = document.getElementById('ptz');
const talkWrapEl = document.getElementById('talk-wrap');
const talkBtnEl = document.getElementById('talk-btn');
const talkHintEl = document.getElementById('talk-hint');

titleEl.textContent = src || '未知摄像头';
document.title = (src ? src + ' — ' : '') + '实时画面';

let talkEnabled = false;
let userMuted = false;
let iceServers = [];
let ws = null;
let pc = null;
let micTransceiver = null;
let micStream = null;
let pendingRemoteCandidates = [];
let talkDesired = false;
let talkState = 'idle';
let negotiating = false;
let pendingRenegotiate = false;
let closedByUser = false;
let forbidden = false;
let reconnectTimer = null;
let reconnectDelayMs = 1000;

function setStatus(text) {
  statusEl.textContent = text;
}

function markForbidden() {
  forbidden = true;
  closedByUser = true;
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  ptzEl.hidden = true;
  talkEnabled = false;
  talkWrapEl.hidden = true;
  cleanupSession();
  setStatus('无权限访问');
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
}

function stopLocalMic() {
  if (micStream) {
    for (const track of micStream.getTracks()) {
      try { track.stop(); } catch (_) {}
    }
    micStream = null;
  }
}

function updateAudioUI() {
  if (!audioBtnEl) return;
  const muted = Boolean(videoEl.muted);
  audioBtnEl.dataset.muted = muted ? 'true' : 'false';
  audioBtnEl.textContent = muted ? '已静音 · 点此开启' : '声音已开';
  audioBtnEl.setAttribute('aria-pressed', muted ? 'false' : 'true');
}

function tryPlay(unmute) {
  if (unmute && !userMuted) {
    videoEl.muted = false;
  }
  updateAudioUI();
  const p = videoEl.play();
  if (p && typeof p.catch === 'function') {
    p.catch(err => {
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

videoEl.addEventListener('volumechange', updateAudioUI);
updateAudioUI();

if (audioBtnEl) {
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
}

stageEl.addEventListener('click', () => {
  userMuted = false;
  tryPlay(true);
});

ptzEl.addEventListener('click', ev => {
  const btn = ev.target.closest('button[data-ptz]');
  if (!btn || !src || forbidden) return;
  const parts = btn.dataset.ptz.split(',').map(Number);
  if (parts.length !== 3 || parts.some(Number.isNaN)) return;
  fetch('api/ptz', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: src, p: parts[0], t: parts[1], z: parts[2] }),
  })
    .then(resp => {
      if (resp.status === 401) {
        location.href = 'login?next=' + encodeURIComponent('stream.html' + location.search);
      } else if (resp.status === 403) {
        markForbidden();
      }
    })
    .catch(() => {});
});

talkBtnEl.addEventListener('click', () => {
  if (!talkEnabled) return;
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

function sendWS(msg) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(JSON.stringify(msg));
    return true;
  }
  return false;
}

async function sendOffer() {
  if (!pc || !ws || ws.readyState !== WebSocket.OPEN) return;
  if (negotiating) {
    pendingRenegotiate = true;
    return;
  }
  negotiating = true;
  try {
    const offer = await pc.createOffer();
    await pc.setLocalDescription(offer);
    const sdp = pc.localDescription ? pc.localDescription.sdp : offer.sdp;
    sendWS({ type: 'webrtc/offer', sdp });
  } catch (_) {
    negotiating = false;
    setStatus('建立连接失败');
  }
}

async function enableTalk() {
  if (!pc || !ws || ws.readyState !== WebSocket.OPEN) {
    setTalkUI('error', '视频尚未连接');
    return;
  }
  if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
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
    if (!talkDesired || !pc) {
      for (const t of stream.getTracks()) t.stop();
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
      micTransceiver.direction = 'sendonly';
    } else {
      micTransceiver = pc.addTransceiver(track, { direction: 'sendonly', streams: [stream] });
    }
    // Re-trigger playback after getUserMedia in case iOS Safari paused/muted
    // <video> when switching AVAudioSession to PlayAndRecord.
    tryPlay(!userMuted);
    await sendOffer();
  } catch (err) {
    talkDesired = false;
    stopLocalMic();
    const raw = err && (err.name || err.message) ? (err.name + ' ' + (err.message || '')) : '';
    setTalkUI('error', localizeServerMessage(raw, '麦克风不可用'));
  }
}

async function disableTalk() {
  talkDesired = false;
  stopLocalMic();
  sendWS({ type: 'talk/stop' });
  if (micTransceiver) {
    try {
      await micTransceiver.sender.replaceTrack(null);
      micTransceiver.direction = 'inactive';
      await sendOffer();
    } catch (_) {}
  }
  if (talkState === 'connecting') {
    setTalkUI('idle', '');
  }
}

async function handleTalkStateMessage(msg) {
  if (msg.active) {
    talkDesired = true;
    setTalkUI('active', '');
    tryPlay(!userMuted);
    return;
  }
  talkDesired = false;
  stopLocalMic();
  if (micTransceiver && micTransceiver.direction !== 'inactive') {
    try {
      await micTransceiver.sender.replaceTrack(null);
      micTransceiver.direction = 'inactive';
      await sendOffer();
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

function cleanupSession() {
  stopLocalMic();
  micTransceiver = null;
  pendingRemoteCandidates = [];
  talkDesired = false;
  negotiating = false;
  pendingRenegotiate = false;
  if (pc) {
    try { pc.close(); } catch (_) {}
    pc = null;
  }
  if (ws) {
    try { ws.close(); } catch (_) {}
    ws = null;
  }
  videoEl.srcObject = null;
}

function scheduleReconnect() {
  if (closedByUser || forbidden || reconnectTimer) return;
  const delay = reconnectDelayMs;
  reconnectDelayMs = Math.min(reconnectDelayMs * 2, 5000);
  setStatus('重新连接中…');
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    void connect();
  }, delay);
}

async function checkAccessAfterWSFailure() {
  try {
    const resp = await fetch('api/streams', { cache: 'no-store' });
    if (resp.status === 401) {
      location.href = 'login?next=' + encodeURIComponent('stream.html' + location.search);
      return true;
    }
    if (resp.status === 403) {
      markForbidden();
      return true;
    }
    if (resp.ok) {
      const data = await resp.json();
      if (data.permissions && !data.permissions.live) {
        markForbidden();
        return true;
      }
    }
  } catch (_) {}
  return false;
}

async function connect() {
  if (closedByUser || forbidden || !src) return;
  cleanupSession();
  setStatus('连接中…');
  setTalkUI('idle', '');

  const wsURL = new URL('api/ws?src=' + encodeURIComponent(src), location.href);
  wsURL.protocol = wsURL.protocol === 'https:' ? 'wss:' : 'ws:';

  const socket = new WebSocket(wsURL.toString());
  ws = socket;
  let wsOpened = false;

  const peer = new RTCPeerConnection({ iceServers });
  pc = peer;

  const remoteStream = new MediaStream();
  videoEl.srcObject = remoteStream;

  peer.addEventListener('track', ev => {
    if (!remoteStream.getTracks().includes(ev.track)) {
      remoteStream.addTrack(ev.track);
    }
    if (videoEl.srcObject !== remoteStream) {
      videoEl.srcObject = remoteStream;
    }
    tryPlay(!userMuted);
  });

  peer.addEventListener('icecandidate', ev => {
    if (!ev.candidate || !ev.candidate.candidate) return;
    sendWS({
      type: 'webrtc/candidate',
      candidate: ev.candidate.candidate,
      sdpMid: ev.candidate.sdpMid,
      sdpMLineIndex: ev.candidate.sdpMLineIndex,
    });
  });

  peer.addEventListener('connectionstatechange', () => {
    if (pc !== peer) return;
    switch (peer.connectionState) {
      case 'connected':
        reconnectDelayMs = 1000;
        setStatus('实时');
        break;
      case 'failed':
      case 'closed':
        if (!closedByUser) {
          cleanupSession();
          scheduleReconnect();
        }
        break;
      default:
        break;
    }
  });

  socket.addEventListener('open', async () => {
    if (ws !== socket || pc !== peer) return;
    wsOpened = true;
    peer.addTransceiver('video', { direction: 'recvonly' });
    peer.addTransceiver('audio', { direction: 'recvonly' });

    if (wantInitialMic && talkEnabled) {
      await enableTalk();
      // If mic acquisition failed, still establish downlink stream.
      if (!negotiating && peer.signalingState === 'stable' && !peer.localDescription) {
        await sendOffer();
      }
      return;
    }
    await sendOffer();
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
          tryPlay(!userMuted);
        } catch (_) {
          setStatus('连接应答失败');
        } finally {
          negotiating = false;
          if (pendingRenegotiate) {
            pendingRenegotiate = false;
            void sendOffer();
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
      case 'error': {
        const lowerMsg = String(msg.message || '').toLowerCase();
        if (lowerMsg.includes('forbidden')) {
          markForbidden();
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
    cleanupSession();
    if (closedByUser || forbidden) return;
    if (!wsOpened) {
      void checkAccessAfterWSFailure().then(stopped => {
        if (!stopped) {
          scheduleReconnect();
        }
      });
      return;
    }
    scheduleReconnect();
  });

  socket.addEventListener('error', () => {
    if (ws !== socket) return;
    setStatus('连接出错');
  });
}

window.addEventListener('pagehide', () => {
  closedByUser = true;
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  cleanupSession();
});

window.addEventListener('pageshow', ev => {
  if (ev.persisted && src && !forbidden) {
    closedByUser = false;
    void connect();
  }
});

(async function init() {
  if (!src) {
    setStatus('缺少摄像头参数');
    return;
  }
  try {
    const [streamsResp, iceResp] = await Promise.all([
      fetch('api/streams', { cache: 'no-store' }),
      fetch('api/webrtc/ice'),
    ]);
    if (streamsResp.status === 401 || iceResp.status === 401) {
      location.href = 'login?next=' + encodeURIComponent('stream.html' + location.search);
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
    if (streamsData.permissions && !streamsData.permissions.live) {
      markForbidden();
      return;
    }
    const camInfo = (streamsData.cameras || {})[src];
    if (!camInfo) {
      setStatus('未找到该摄像头');
      return;
    }
    if (camInfo.ptz) {
      ptzEl.hidden = false;
    }
    if (camInfo.talk) {
      talkEnabled = true;
      talkWrapEl.hidden = false;
    }
    if (iceResp.ok) {
      const iceData = await iceResp.json();
      if (Array.isArray(iceData)) {
        iceServers = iceData;
      }
    }
    await connect();
  } catch (err) {
    setStatus('初始化失败：' + (err && err.message ? err.message : String(err)));
  }
})();
