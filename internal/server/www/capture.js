function pad2(n) {
  return String(Math.floor(n)).padStart(2, '0');
}

export function formatCaptureTimestamp(date = new Date()) {
  const d = date instanceof Date && !Number.isNaN(date.getTime()) ? date : new Date();
  return (
    String(d.getFullYear()) +
    pad2(d.getMonth() + 1) +
    pad2(d.getDate()) +
    '_' +
    pad2(d.getHours()) +
    pad2(d.getMinutes()) +
    pad2(d.getSeconds())
  );
}

export function buildCaptureFilename(cameraName, kind, ext, epochSec) {
  const rawCam = typeof cameraName === 'string' ? cameraName.trim() : '';
  const safeCam =
    rawCam
      .replace(/[/\\:*?"<>|\x00-\x1f\x7f\s]+/g, '_')
      .replace(/^[._]+|[._]+$/g, '') || 'camera';
  const safeKind = kind === 'playback' ? 'playback' : 'live';
  const safeExt =
    (typeof ext === 'string' ? ext.trim().replace(/^\.+/, '') : '') || 'jpg';
  const date =
    typeof epochSec === 'number' && Number.isFinite(epochSec) && epochSec > 0
      ? new Date(epochSec * 1000)
      : new Date();
  return safeCam + '_' + safeKind + '_' + formatCaptureTimestamp(date) + '.' + safeExt;
}

export function formatElapsedMMSS(ms) {
  const safeMs = typeof ms === 'number' && Number.isFinite(ms) && ms > 0 ? ms : 0;
  const totalSec = Math.floor(safeMs / 1000);
  const hours = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  if (hours > 0) {
    return String(hours) + ':' + pad2(mins) + ':' + pad2(secs);
  }
  return pad2(mins) + ':' + pad2(secs);
}

export function formatFileSize(bytes) {
  if (typeof bytes !== 'number' || !Number.isFinite(bytes) || bytes <= 0) {
    return '0 B';
  }
  if (bytes < 1024) {
    return Math.round(bytes) + ' B';
  }
  const kb = bytes / 1024;
  if (kb < 1024) {
    return (kb < 10 ? kb.toFixed(1) : String(Math.round(kb))) + ' KB';
  }
  const mb = kb / 1024;
  if (mb < 1024) {
    return mb.toFixed(1) + ' MB';
  }
  const gb = mb / 1024;
  return gb.toFixed(2) + ' GB';
}

export function formatExpiryClock(expiresAtSec) {
  if (typeof expiresAtSec !== 'number' || !Number.isFinite(expiresAtSec) || expiresAtSec <= 0) {
    return '';
  }
  const d = new Date(expiresAtSec * 1000);
  if (Number.isNaN(d.getTime())) return '';
  return '有效期至 ' + pad2(d.getHours()) + ':' + pad2(d.getMinutes());
}

export function localizeRecordError(raw, fallback = '录制失败') {
  if (!raw) return fallback;
  const lower = String(raw).toLowerCase();
  if (lower.includes('already in progress')) return '已有录制正在进行';
  if (lower.includes('must be playing')) return '请先开始回放再录制';
  if (lower.includes('fast playback')) return '倍速播放无声音，无法仅录制音频';
  if (lower.includes('too slow')) return '磁盘写入较慢，录制已中止';
  if (lower.includes('timed out')) return '等待视频流超时';
  if (lower.includes('ffmpeg') || lower.includes('unavailable')) return '录制服务暂不可用';
  if (lower.includes('speed changed')) return '播放倍速已切换，请重新录制';
  if (lower.includes('max concurrent') || lower.includes('too many')) return '当前录制任务过多，请稍后再试';
  if (lower.includes('invalid recording mode') || lower.includes('unknown recording mode')) return '不支持的录制模式';
  if (lower.includes('forbidden')) return '无权限访问';
  return fallback;
}

export async function captureVideoSnapshot(videoEl, { cameraName = '', kind = 'live', epochSec = 0 } = {}) {
  if (
    !videoEl ||
    !(videoEl.readyState >= 2) ||
    !(videoEl.videoWidth > 0) ||
    !(videoEl.videoHeight > 0)
  ) {
    throw new Error('画面尚未就绪');
  }

  const width = videoEl.videoWidth;
  const height = videoEl.videoHeight;
  const canvas = document.createElement('canvas');
  canvas.width = width;
  canvas.height = height;

  const ctx = canvas.getContext('2d');
  if (!ctx) {
    throw new Error('浏览器不支持截图');
  }
  ctx.drawImage(videoEl, 0, 0, width, height);

  const blob = await new Promise((resolve, reject) => {
    canvas.toBlob(
      result => {
        if (!result) {
          reject(new Error('截图生成失败'));
        } else {
          resolve(result);
        }
      },
      'image/jpeg',
      0.92
    );
  });

  const filename = buildCaptureFilename(cameraName, kind, 'jpg', epochSec);
  const file = new File([blob], filename, { type: 'image/jpeg' });
  const blobUrl = URL.createObjectURL(blob);

  return {
    file,
    blobUrl,
    filename,
    width,
    height,
    bytes: typeof blob.size === 'number' ? blob.size : 0,
  };
}

export function canShareFile(file) {
  if (
    !file ||
    typeof navigator === 'undefined' ||
    typeof navigator.share !== 'function' ||
    typeof navigator.canShare !== 'function'
  ) {
    return false;
  }
  try {
    return Boolean(navigator.canShare({ files: [file] }));
  } catch (_) {
    return false;
  }
}

export function canShareMime(mimeType, probeFilename) {
  if (
    typeof navigator === 'undefined' ||
    typeof navigator.share !== 'function' ||
    typeof navigator.canShare !== 'function' ||
    typeof File !== 'function'
  ) {
    return false;
  }
  const type = mimeType || 'video/mp4';
  const defaultName =
    type === 'audio/aac' ? 'probe.aac' : type === 'image/jpeg' ? 'probe.jpg' : 'probe.mp4';
  const name = probeFilename || defaultName;
  try {
    const probe = new File([new Uint8Array([0])], name, { type });
    return Boolean(navigator.canShare({ files: [probe] }));
  } catch (_) {
    return false;
  }
}

export function triggerDownload(href, filename) {
  if (!href) return;
  const a = document.createElement('a');
  a.href = href;
  a.download = filename || '';
  a.setAttribute('href', href);
  a.setAttribute('download', filename || '');
  a.style.display = 'none';

  const host = typeof document !== 'undefined' ? document.body : null;
  if (host && typeof host.appendChild === 'function') {
    host.appendChild(a);
  }
  try {
    a.click();
  } finally {
    if (typeof a.remove === 'function') {
      a.remove();
    } else if (a.parentElement && typeof a.parentElement.removeChild === 'function') {
      a.parentElement.removeChild(a);
    } else if (a.parentNode && typeof a.parentNode.removeChild === 'function') {
      a.parentNode.removeChild(a);
    }
  }
}

export function createMediaSaveBanner({ onUnauthorized, onForbidden } = {}) {
  const el = document.createElement('div');
  el.className = 'media-save-banner';
  el.setAttribute('role', 'status');
  el.setAttribute('aria-live', 'polite');
  el.hidden = true;

  const infoEl = document.createElement('div');
  infoEl.className = 'media-save-info';

  const summaryEl = document.createElement('div');
  summaryEl.className = 'media-save-summary';

  const hintEl = document.createElement('div');
  hintEl.className = 'media-save-hint';
  hintEl.hidden = true;

  infoEl.appendChild(summaryEl);
  infoEl.appendChild(hintEl);

  const actionsEl = document.createElement('div');
  actionsEl.className = 'media-save-actions';

  const shareBtn = document.createElement('button');
  shareBtn.type = 'button';
  shareBtn.className = 'media-save-btn media-save-btn-primary';
  shareBtn.textContent = '分享 / 保存';
  shareBtn.hidden = true;

  const downloadBtn = document.createElement('button');
  downloadBtn.type = 'button';
  downloadBtn.className = 'media-save-btn';
  downloadBtn.textContent = '下载';

  const closeBtn = document.createElement('button');
  closeBtn.type = 'button';
  closeBtn.className = 'media-save-close';
  closeBtn.setAttribute('aria-label', '关闭');
  closeBtn.textContent = '×';

  actionsEl.appendChild(shareBtn);
  actionsEl.appendChild(downloadBtn);
  actionsEl.appendChild(closeBtn);

  el.appendChild(infoEl);
  el.appendChild(actionsEl);

  let activeItem = null;
  let cachedFile = null;
  let shareBusy = false;
  let fetchAbort = null;
  let generation = 0;

  function setHint(text) {
    hintEl.textContent = text || '';
    hintEl.hidden = !text;
  }

  function resetResources() {
    generation += 1;
    if (fetchAbort) {
      try {
        fetchAbort.abort();
      } catch (_) {}
      fetchAbort = null;
    }
    if (activeItem && activeItem.blobUrl) {
      try {
        URL.revokeObjectURL(activeItem.blobUrl);
      } catch (_) {}
    }
    activeItem = null;
    cachedFile = null;
    shareBusy = false;
  }

  function abortShare() {
    const hadInFlight = Boolean(fetchAbort) || shareBusy;
    if (fetchAbort) {
      const ctrl = fetchAbort;
      fetchAbort = null;
      try {
        ctrl.abort();
      } catch (_) {}
    }
    if (hadInFlight) {
      generation += 1;
    }
    shareBusy = false;
    shareBtn.disabled = false;
    if (activeItem) {
      shareBtn.textContent = cachedFile ? '点此弹出分享' : '分享 / 保存';
    }
  }

  function invokeSyncShare(file, resetLabelOnDone) {
    if (shareBusy) return;
    const gen = generation;
    shareBusy = true;
    shareBtn.disabled = true;
    let promise;
    try {
      promise = navigator.share({ files: [file] });
    } catch (err) {
      if (gen === generation) {
        shareBusy = false;
        shareBtn.disabled = false;
        if (resetLabelOnDone) {
          shareBtn.textContent = '分享 / 保存';
        }
      }
      if (!err || err.name !== 'AbortError') {
        setHint('分享失败，请改用下载');
      }
      return;
    }
    if (promise && typeof promise.then === 'function') {
      promise
        .then(
          () => {
            if (resetLabelOnDone && gen === generation) {
              shareBtn.textContent = '分享 / 保存';
            }
          },
          err => {
            if (gen !== generation) return;
            if (resetLabelOnDone) {
              shareBtn.textContent = '分享 / 保存';
            }
            if (err && err.name === 'AbortError') return;
            setHint('分享失败，请改用下载');
          }
        )
        .finally(() => {
          if (gen === generation) {
            shareBusy = false;
            shareBtn.disabled = false;
          }
        });
    } else if (gen === generation) {
      shareBusy = false;
      shareBtn.disabled = false;
      if (resetLabelOnDone) {
        shareBtn.textContent = '分享 / 保存';
      }
    }
  }

  shareBtn.addEventListener('click', () => {
    if (!activeItem || shareBusy) return;
    setHint('');

    if (activeItem.kind === 'snapshot') {
      invokeSyncShare(activeItem.file, false);
      return;
    }

    if (cachedFile) {
      invokeSyncShare(cachedFile, true);
      return;
    }

    const gen = generation;
    const item = activeItem;
    shareBusy = true;
    shareBtn.disabled = true;
    shareBtn.textContent = '准备分享中…';
    const ctrl = new AbortController();
    fetchAbort = ctrl;

    let needsRetryPrompt = false;
    (async () => {
      try {
        const resp = await fetch('api/recordings/' + encodeURIComponent(item.id), {
          cache: 'no-store',
          signal: ctrl.signal,
        });
        if (gen !== generation) return;
        if (resp.status === 401) {
          if (typeof onUnauthorized === 'function') onUnauthorized();
          return;
        }
        if (resp.status === 403) {
          if (typeof onForbidden === 'function') onForbidden();
          return;
        }
        if (resp.status === 404) {
          setHint('文件已过期或不存在');
          return;
        }
        if (!resp.ok) {
          setHint('获取文件失败');
          return;
        }
        const blob = await resp.blob();
        if (gen !== generation) return;
        const file = new File([blob], item.filename, {
          type: item.mimeType || 'video/mp4',
        });
        try {
          await navigator.share({ files: [file] });
          if (gen !== generation) return;
          cachedFile = file;
        } catch (shareErr) {
          if (gen !== generation) return;
          if (shareErr && shareErr.name === 'AbortError') {
            cachedFile = file;
            return;
          }
          if (shareErr && shareErr.name === 'NotAllowedError') {
            cachedFile = file;
            needsRetryPrompt = true;
            return;
          }
          setHint('分享失败，请改用下载');
        }
      } catch (err) {
        if (gen !== generation) return;
        if (err && err.name === 'AbortError') return;
        setHint('获取文件失败');
      } finally {
        if (gen === generation) {
          if (fetchAbort === ctrl) fetchAbort = null;
          shareBusy = false;
          shareBtn.disabled = false;
          shareBtn.textContent = needsRetryPrompt ? '点此弹出分享' : '分享 / 保存';
        }
      }
    })();
  });

  downloadBtn.addEventListener('click', () => {
    if (!activeItem) return;
    if (activeItem.kind === 'snapshot') {
      triggerDownload(activeItem.blobUrl, activeItem.filename);
    } else {
      triggerDownload('api/recordings/' + encodeURIComponent(activeItem.id), activeItem.filename);
    }
  });

  function clear() {
    resetResources();
    summaryEl.textContent = '';
    setHint('');
    shareBtn.hidden = true;
    shareBtn.disabled = false;
    shareBtn.textContent = '分享 / 保存';
    el.hidden = true;
  }

  closeBtn.addEventListener('click', clear);

  function showSnapshot(snap) {
    if (!snap || !snap.file) return;
    resetResources();
    activeItem = {
      kind: 'snapshot',
      file: snap.file,
      blobUrl: snap.blobUrl || '',
      filename: snap.filename || 'snapshot.jpg',
      width: snap.width || 0,
      height: snap.height || 0,
      bytes: snap.bytes || 0,
    };
    const parts = ['截图已就绪'];
    if (activeItem.width > 0 && activeItem.height > 0) {
      parts.push(String(activeItem.width) + '×' + String(activeItem.height));
    }
    summaryEl.textContent = parts.join(' · ');
    setHint('');
    shareBtn.hidden = !canShareFile(activeItem.file);
    shareBtn.disabled = false;
    shareBtn.textContent = '分享 / 保存';
    el.hidden = false;
  }

  function showRecording({ id, filename, mimeType, mode, durationMs, bytes, expiresAt } = {}) {
    if (!id) return;
    resetResources();
    const effectiveMode = mode || (mimeType === 'audio/aac' ? 'audio_only' : 'both');
    const effectiveMime = mimeType || (effectiveMode === 'audio_only' ? 'audio/aac' : 'video/mp4');
    const effectiveFilename =
      filename || (effectiveMode === 'audio_only' ? 'recording.aac' : 'recording.mp4');

    activeItem = {
      kind: 'recording',
      id: String(id),
      filename: effectiveFilename,
      mimeType: effectiveMime,
      mode: effectiveMode,
      durationMs: durationMs || 0,
      bytes: bytes || 0,
      expiresAt: expiresAt || 0,
    };

    const isAudioOnly = effectiveMode === 'audio_only' || effectiveMime === 'audio/aac';
    const parts = [isAudioOnly ? '录音已就绪' : '录像已就绪'];
    parts.push(formatElapsedMMSS(activeItem.durationMs));
    if (activeItem.bytes > 0) {
      parts.push(formatFileSize(activeItem.bytes));
    }
    const expiryLabel = formatExpiryClock(activeItem.expiresAt);
    if (expiryLabel) {
      parts.push(expiryLabel);
    }
    summaryEl.textContent = parts.join(' · ');
    setHint('');
    shareBtn.hidden = !canShareMime(activeItem.mimeType, activeItem.filename);
    shareBtn.disabled = false;
    shareBtn.textContent = '分享 / 保存';
    el.hidden = false;
  }

  function destroy() {
    clear();
  }

  return {
    el,
    showSnapshot,
    showRecording,
    abortShare,
    clear,
    destroy,
  };
}
