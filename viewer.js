// RustOp Viewer: dirty-tile canvas stream (with MJPEG fallback), low-latency
// mouse/keyboard input, monitor/quality controls, and bidirectional clipboard
// text, PNG images and files.
const $ = (id) => document.getElementById(id);
const canvas = $("screen"), ctx = canvas.getContext("2d", { alpha: false });
const fallbackImg = $("fallback");
const status = $("status"), announce = $("announce"), panel = $("clip"), area = $("cliptext");
const clipErr = $("cliperr"), clipSendBtn = $("clipsend");
const clipImg = $("clipimg"), clipImgDl = $("clipimgdl");
const dropzone = $("dropzone"), downloads = $("downloads"), dllist = $("dllist"), fileInput = $("fileinput");
const monitorSelect = $("monitors"), qualitySelect = $("quality"), zoomBtn = $("zoom"), fsBtn = $("fullscreen");
const touchModeBtn = $("touchmode"), retryBtn = $("retry"), bar = $("bar"), barToggle = $("bartoggle");
const MAX_CLIP = 1 << 20;
const MAX_IMG = 16 << 20;
const MAX_INPUT_EVENTS = 400;
const MAX_INPUT_BYTES = 60 * 1024;
const MAX_UPLOAD_FILES = 32;
const MAX_UPLOAD_FILE = 256 * 1024 * 1024;
let width = 0, height = 0, queue = [], quiet;
let clipboard = false, clipboardImage = false, clipboardFiles = false;
let hold = false, sending = false, streamReady = false, connState = "connecting";
let lastConfirmedMonitor = "", lastConfirmedQuality = "balanced";
let known = null, knownFilesKey = "", knownImageSig = "", clipImgURL = "";
let hostMac = false, usingFallback = false, touchPanMode = false;
let statFrames = 0, statBytes = 0, statTiles = 0, statStamp = performance.now(), statusPinned = false;
let lastFocusBeforeOverlay = null;
const held = new Set();
const remoteHeld = new Set();
const pressedButtons = new Map();
const suppressedPasteKeys = new Set();
const viewerMac = /Mac|iPhone|iPad/.test((navigator.userAgentData && navigator.userAgentData.platform) || navigator.platform || "");
const coarsePointer = window.matchMedia && window.matchMedia("(pointer: coarse)").matches;

if (coarsePointer) {
  touchModeBtn.hidden = false;
}
if (!document.fullscreenEnabled || typeof document.documentElement.requestFullscreen !== "function") {
  fsBtn.disabled = true;
  fsBtn.title = "Fullscreen is not supported in this browser";
}

function announceText(text) {
  if (!announce) return;
  announce.textContent = "";
  requestAnimationFrame(() => { announce.textContent = text; });
}

function say(text, holdMs = 5000, speak = true) {
  status.textContent = text;
  status.style.display = "";
  statusPinned = true;
  if (speak) announceText(text);
  clearTimeout(quiet);
  quiet = setTimeout(() => { statusPinned = false; }, holdMs);
}

function setConnState(next, message) {
  connState = next;
  const ready = next === "connected";
  if (!ready && streamReady) {
    releaseAllRemote();
  }
  streamReady = ready;
  retryBtn.hidden = next !== "auth_failed" && next !== "disconnected";
  if (message) say(message, next === "connected" ? 4000 : 12000);
}

function fmtSize(n) {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

function updateMonitors(list) {
  if (!Array.isArray(list) || list.length <= 1) {
    monitorSelect.hidden = true;
    return;
  }
  monitorSelect.textContent = "";
  for (const m of list) {
    const opt = document.createElement("option");
    opt.value = m.name;
    opt.textContent = `${m.name} (${m.width}×${m.height})`;
    opt.selected = !!m.active;
    if (m.active) lastConfirmedMonitor = m.name;
    monitorSelect.append(opt);
  }
  if (!lastConfirmedMonitor && list.length) lastConfirmedMonitor = list[0].name;
  monitorSelect.hidden = false;
}

let deltaAbort = null;
async function init() {
  setConnState("connecting", "connecting…");
  try {
    const r = await fetch("/info");
    if (r.status === 401 || r.status === 403) {
      setConnState("auth_failed", `authentication failed (${r.status})`);
      return;
    }
    if (!r.ok) throw new Error(`info ${r.status}`);
    const info = await r.json();
    width = info.width; height = info.height;
    if (width && height) { canvas.width = width; canvas.height = height; }
    say(`${width}×${height}` + (info.error ? ` · ${info.error}` : ""));
    clipboard = !!info.clipboard;
    clipboardImage = !!info.clipboardImage;
    clipboardFiles = !!info.clipboardFiles;
    hostMac = info.os === "darwin";
    if (info.quality) {
      qualitySelect.value = info.quality;
      lastConfirmedQuality = info.quality;
    }
    updateMonitors(info.monitors);
    $("paste").hidden = !clipboard;
    $("copy").hidden = !clipboard;
    if (clipboard) {
      remoteClipboard().then(async (data) => {
        known = data.text || "";
        if (data.files && data.files.length) knownFilesKey = filesKey(data.files);
        if (data.hasImage && clipboardImage) {
          try {
            const ir = await post("/clipboard/image/get", {});
            if (ir.ok && ir.status !== 204) {
              knownImageSig = await blobSig(await ir.blob());
            }
          } catch {}
        }
      }, () => {});
    }
    if (info.delta && typeof createImageBitmap === "function" && window.ReadableStream) {
      usingFallback = false;
      canvas.hidden = false;
      fallbackImg.hidden = true;
      runDeltaLoop();
    } else {
      enableFallback();
    }
  } catch (e) {
    setConnState("disconnected", `could not connect (${e.message})`);
  }
}

init();

function enableFallback() {
  usingFallback = true;
  canvas.hidden = true;
  fallbackImg.hidden = false;
  fallbackImg.onload = () => setConnState("connected", `${fallbackImg.naturalWidth || width}×${fallbackImg.naturalHeight || height}`);
  fallbackImg.onerror = () => setConnState("disconnected", "stream lost — press Retry to reconnect");
  fallbackImg.src = `/stream?t=${Date.now()}`;
}

retryBtn.addEventListener("click", (ev) => {
  ev.currentTarget.blur();
  if (deltaAbort) { deltaAbort.abort(); deltaAbort = null; }
  init();
});

// Parse and paint ROV1 dirty-tile frames from /delta with auto-reconnect.
async function runDeltaLoop() {
  let retryMs = 500;
  for (;;) {
    let reader = null;
    const ac = new AbortController();
    deltaAbort = ac;
    try {
      const r = await fetch("/delta", { signal: ac.signal });
      if (r.status === 401 || r.status === 403) {
        setConnState("auth_failed", `authentication failed (${r.status})`);
        return;
      }
      if (!r.ok || !r.body) throw new Error(`stream ${r.status}`);
      reader = r.body.getReader();
      let pending = new Uint8Array(0);
      let pendingOff = 0;
      const readExact = async (n) => {
        const out = new Uint8Array(n);
        let filled = 0;
        while (filled < n) {
          if (pendingOff >= pending.byteLength) {
            const { value, done } = await reader.read();
            if (done) throw new Error(filled === 0 ? "stream closed" : "truncated frame");
            if (!value || !value.byteLength) continue;
            pending = value;
            pendingOff = 0;
          }
          const take = Math.min(n - filled, pending.byteLength - pendingOff);
          out.set(pending.subarray(pendingOff, pendingOff + take), filled);
          pendingOff += take;
          filled += take;
        }
        return out;
      };
      let needKey = true;
      for (;;) {
        const lenHdr = await readExact(4);
        const frameLen = new DataView(lenHdr.buffer, lenHdr.byteOffset, 4).getUint32(0, false);
        if (frameLen === 0 || frameLen > 64 << 20) throw new Error("bad frame length");
        const payload = await readExact(frameLen);
        const isKey = await paintDeltaFrame(payload, needKey);
        if (isKey) {
          needKey = false;
          retryMs = 500;
          if (!streamReady) setConnState("connected", `${width}×${height} · connected`);
        }
      }
    } catch (e) {
      if (ac.signal.aborted) return;
      setConnState("reconnecting", `stream reconnecting… (${e.message})`);
      await new Promise((res) => setTimeout(res, retryMs));
      retryMs = Math.min(retryMs * 2, 4000);
    } finally {
      if (deltaAbort === ac) deltaAbort = null;
      if (reader) {
        await reader.cancel().catch(() => {});
        try { reader.releaseLock(); } catch {}
      }
    }
  }
}

async function paintDeltaFrame(payload, expectKeyframe) {
  if (payload.byteLength < 12) throw new Error("short delta frame");
  const view = new DataView(payload.buffer, payload.byteOffset, payload.byteLength);
  if (payload[0] !== 0x52 || payload[1] !== 0x4f || payload[2] !== 0x56 || payload[3] !== 0x31) {
    throw new Error("bad delta magic");
  }
  const isKey = (payload[4] & 0x01) !== 0;
  if (payload[5] !== 0) throw new Error("bad delta header");
  const fw = view.getUint16(6, false);
  const fh = view.getUint16(8, false);
  const count = view.getUint16(10, false);
  if (fw <= 0 || fh <= 0 || fw > 16384 || fh > 16384) throw new Error("bad frame dimensions");
  if (expectKeyframe && !isKey) throw new Error("expected keyframe");
  if (count > Math.floor((payload.byteLength - 12) / 12)) throw new Error("bad tile count");

  const tiles = [];
  let off = 12;
  for (let i = 0; i < count; i++) {
    if (off + 12 > payload.byteLength) throw new Error("truncated tile header");
    const x = view.getUint16(off, false);
    const y = view.getUint16(off + 2, false);
    const tw = view.getUint16(off + 4, false);
    const th = view.getUint16(off + 6, false);
    const jlen = view.getUint32(off + 8, false);
    off += 12;
    if (tw <= 0 || th <= 0 || x + tw > fw || y + th > fh) throw new Error("bad tile bounds");
    if (jlen === 0 || jlen > payload.byteLength - off) throw new Error("truncated tile payload");
    const blob = new Blob([payload.subarray(off, off + jlen)], { type: "image/jpeg" });
    tiles.push({ x, y, tw, th, blob });
    off += jlen;
  }
  if (off !== payload.byteLength) throw new Error("trailing delta frame data");

  const bitmaps = new Array(tiles.length);
  try {
    const results = await Promise.allSettled(tiles.map((t) => createImageBitmap(t.blob)));
    let firstErr = null;
    for (let i = 0; i < results.length; i++) {
      if (results[i].status === "fulfilled") bitmaps[i] = results[i].value;
      else if (!firstErr) firstErr = results[i].reason;
    }
    if (firstErr) throw firstErr;
    if (canvas.width !== fw || canvas.height !== fh) {
      canvas.width = fw;
      canvas.height = fh;
      width = fw;
      height = fh;
    }
    for (let i = 0; i < bitmaps.length; i++) {
      const t = tiles[i];
      ctx.drawImage(bitmaps[i], t.x, t.y, t.tw, t.th);
    }
  } finally {
    for (const bmp of bitmaps) {
      if (bmp) bmp.close();
    }
  }
  statFrames++;
  statBytes += payload.byteLength;
  statTiles += count;
  const now = performance.now();
  if (now - statStamp >= 1000) {
    const dt = (now - statStamp) / 1000;
    const fps = Math.round(statFrames / dt);
    const kbps = (statBytes / 1024 / dt).toFixed(0);
    if (!statusPinned) {
      status.textContent = `${width}×${height} · ${fps} fps · ${kbps} KB/s`;
      status.style.display = "";
    }
    statFrames = 0; statBytes = 0; statTiles = 0; statStamp = now;
  }
  return isKey;
}

barToggle.addEventListener("click", () => {
  const collapsed = bar.classList.toggle("collapsed");
  barToggle.setAttribute("aria-expanded", collapsed ? "false" : "true");
  barToggle.setAttribute("aria-label", collapsed ? "Expand toolbar" : "Collapse toolbar");
  barToggle.textContent = collapsed ? "▸" : "▾";
});

touchModeBtn.addEventListener("click", () => {
  touchPanMode = !touchPanMode;
  document.body.classList.toggle("pan", touchPanMode);
  touchModeBtn.textContent = touchPanMode ? "Pan" : "Input";
  touchModeBtn.setAttribute("aria-pressed", touchPanMode ? "false" : "true");
  if (touchPanMode) releaseAllRemote();
  say(touchPanMode ? "touch mode: pan and scroll" : "touch mode: remote input", 3000);
});

monitorSelect.addEventListener("change", async () => {
  const requested = monitorSelect.value;
  monitorSelect.disabled = true;
  monitorSelect.blur();
  try {
    const res = await (await post("/monitor", { name: requested })).json();
    if (res.width && res.height) { width = res.width; height = res.height; }
    lastConfirmedMonitor = requested;
    updateMonitors(res.monitors);
    say(`monitor: ${requested} (${width}×${height})`);
  } catch (e) {
    monitorSelect.value = lastConfirmedMonitor;
    say(`monitor: ${e.message}`);
  } finally {
    monitorSelect.disabled = false;
  }
});

qualitySelect.addEventListener("change", async () => {
  const requested = qualitySelect.value;
  qualitySelect.disabled = true;
  qualitySelect.blur();
  try {
    await post("/quality", { quality: requested });
    lastConfirmedQuality = requested;
    say(`quality: ${requested}`);
  } catch (e) {
    qualitySelect.value = lastConfirmedQuality;
    say(`quality: ${e.message}`);
  } finally {
    qualitySelect.disabled = false;
  }
});

zoomBtn.addEventListener("click", (ev) => {
  ev.currentTarget.blur();
  const actual = document.body.classList.toggle("actual");
  zoomBtn.textContent = actual ? "1:1" : "Fit";
  zoomBtn.setAttribute("aria-pressed", actual ? "true" : "false");
});

fsBtn.addEventListener("click", (ev) => {
  ev.currentTarget.blur();
  if (!document.fullscreenEnabled || typeof document.documentElement.requestFullscreen !== "function") {
    say("fullscreen is not supported in this browser");
    return;
  }
  if (!document.fullscreenElement) {
    document.documentElement.requestFullscreen().catch((e) => say(`fullscreen: ${e && e.message ? e.message : "denied"}`));
  } else {
    document.exitFullscreen?.().catch((e) => say(`fullscreen: ${e && e.message ? e.message : "failed"}`));
  }
});
document.addEventListener("fullscreenchange", () => {
  fsBtn.textContent = document.fullscreenElement ? "Exit FS" : "Fullscreen";
});

function send(event, immediate = false) {
  if (event.t === "move" && queue.length && queue[queue.length - 1].t === "move") queue[queue.length - 1] = event;
  else queue.push(event);
  if (immediate) flushInput();
}

function takeBoundedBatch() {
  const batch = [];
  let bytes = 2; // "[" and "]"
  while (queue.length && batch.length < MAX_INPUT_EVENTS) {
    const ev = queue[0];
    const encodedLen = JSON.stringify(ev).length + (batch.length ? 1 : 0);
    if (batch.length > 0 && bytes + encodedLen > MAX_INPUT_BYTES) break;
    queue.shift();
    batch.push(ev);
    bytes += encodedLen;
  }
  return batch;
}

function flushInput() {
  if (!queue.length || hold || sending) return;
  const batch = takeBoundedBatch();
  if (!batch.length) return;
  sending = true;
  for (const ev of batch) {
    if (ev.t === "key") {
      if (ev.d) remoteHeld.add(ev.k);
      else remoteHeld.delete(ev.k);
    }
  }
  fetch("/input", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(batch) })
    .then(async (r) => {
      if (!r.ok) {
        const msg = (await r.text()).trim() || `HTTP ${r.status}`;
        say(`input failed: ${msg}`, 8000);
      }
    })
    .catch(() => say("input failed: connection lost", 8000))
    .finally(() => { sending = false; if (queue.length && !hold) flushInput(); });
}
setInterval(flushInput, 16);

const activeSurface = () => (usingFallback ? fallbackImg : canvas);

function position(ev, requireInside = false) {
  const el = activeSurface();
  const box = el.getBoundingClientRect();
  const w = usingFallback ? (fallbackImg.naturalWidth || width) : (canvas.width || width);
  const h = usingFallback ? (fallbackImg.naturalHeight || height) : (canvas.height || height);
  if (!w || !h || !box.width || !box.height) return null;
  const scale = Math.min(box.width / w, box.height / h);
  const drawW = w * scale;
  const drawH = h * scale;
  const left = box.left + (box.width - drawW) / 2;
  const top = box.top + (box.height - drawH) / 2;
  const inside = ev.clientX >= left && ev.clientX <= left + drawW && ev.clientY >= top && ev.clientY <= top + drawH;
  if (requireInside && !inside) return null;
  const rawX = Math.round((ev.clientX - left) / scale);
  const rawY = Math.round((ev.clientY - top) / scale);
  return {
    x: Math.max(0, Math.min(w - 1, rawX)),
    y: Math.max(0, Math.min(h - 1, rawY)),
  };
}
const button = (ev) => (ev.button === 0 ? 1 : ev.button === 1 ? 2 : ev.button === 2 ? 3 : 0);

function releaseAllRemote() {
  for (const [, btn] of pressedButtons) {
    if (btn) send({ t: "up", b: btn });
  }
  pressedButtons.clear();
  for (const key of held) send({ t: "key", k: hostKey(key), d: false, s: false });
  held.clear();
  for (const key of remoteHeld) send({ t: "key", k: key, d: false, s: false });
  remoteHeld.clear();
  suppressedPasteKeys.clear();
  flushInput();
}

for (const el of [canvas, fallbackImg]) {
  el.addEventListener("pointermove", (ev) => {
    if (!streamReady || touchPanMode) return;
    const isDragging = pressedButtons.has(ev.pointerId);
    const p = position(ev, !isDragging);
    if (p) send({ t: "move", x: p.x, y: p.y });
  });
  el.addEventListener("pointerdown", (ev) => {
    if (!streamReady || touchPanMode) return;
    const p = position(ev, true);
    if (!p) return;
    ev.preventDefault();
    el.focus();
    const btn = button(ev);
    if (!btn) return;
    try { el.setPointerCapture?.(ev.pointerId); } catch {}
    pressedButtons.set(ev.pointerId, btn);
    send({ t: "move", x: p.x, y: p.y });
    send({ t: "down", b: btn }, true);
  });
  const releasePointer = (ev) => {
    const btn = pressedButtons.get(ev.pointerId);
    if (!btn) return;
    ev.preventDefault();
    pressedButtons.delete(ev.pointerId);
    try { el.releasePointerCapture?.(ev.pointerId); } catch {}
    send({ t: "up", b: btn }, true);
  };
  el.addEventListener("pointerup", releasePointer);
  el.addEventListener("pointercancel", releasePointer);
  el.addEventListener("lostpointercapture", releasePointer);
  el.addEventListener("contextmenu", (ev) => ev.preventDefault());
  let wheel = 0;
  el.addEventListener("wheel", (ev) => {
    if (!streamReady) return;
    if (document.body.classList.contains("actual") && ev.altKey) return;
    const p = position(ev, true);
    if (!p) return;
    ev.preventDefault();
    wheel += ev.deltaY;
    const steps = Math.trunc(wheel / 60);
    if (steps) { send({ t: "wheel", dy: steps }, true); wheel -= steps * 60; }
  }, { passive: false });
}

function hostKey(key) {
  if (hostMac === viewerMac) return key;
  if (key === "Control") return "Meta";
  if (key === "Meta" || key === "OS") return "Control";
  return key;
}
const pasteKey = () => (hostMac ? "Meta" : "Control");

const inOverlay = (ev) => ev.target instanceof Element && (ev.target.closest("#clip") !== null || ev.target.closest("#downloads") !== null || ev.target.closest("#bar") !== null);
const remoteFocused = () => document.activeElement === canvas || document.activeElement === fallbackImg;
const shortcut = (ev, keys) => (ev.ctrlKey || ev.metaKey) && !ev.altKey && keys.includes(ev.key.toLowerCase());

function jumpToToolbar() {
  releaseAllRemote();
  if (bar.classList.contains("collapsed")) barToggle.click();
  const target = bar.querySelector("button:not([hidden]):not(:disabled), select:not([hidden]):not(:disabled)");
  if (target) target.focus();
  else barToggle.focus();
}

window.addEventListener("keydown", (ev) => {
  if (ev.key === "Escape") {
    if (!panel.hidden) { ev.preventDefault(); closePanel(); return; }
    if (!downloads.hidden) { ev.preventDefault(); closeDownloads(); return; }
  }
  if (ev.ctrlKey && ev.altKey && ev.key.toLowerCase() === "b") {
    ev.preventDefault();
    jumpToToolbar();
    return;
  }
  if (inOverlay(ev) || !remoteFocused() || !streamReady) return;
  const keyId = ev.code || ev.key.toLowerCase();
  if (ev.repeat && suppressedPasteKeys.has(keyId)) {
    ev.preventDefault();
    return;
  }
  const paste = clipboard && !ev.repeat && shortcut(ev, ["v"]);
  if (paste) {
    suppressedPasteKeys.add(keyId);
    startPaste();
    return;
  }
  ev.preventDefault();
  held.add(ev.key);
  send({ t: "key", k: hostKey(ev.key), d: true, s: ev.shiftKey }, true);
  if (clipboard && !ev.repeat && shortcut(ev, ["c", "x"])) afterCopy();
});
window.addEventListener("keyup", (ev) => {
  const keyId = ev.code || ev.key.toLowerCase();
  if (suppressedPasteKeys.delete(keyId)) {
    ev.preventDefault();
    return;
  }
  if (!held.delete(ev.key)) return;
  if (!inOverlay(ev) && remoteFocused()) ev.preventDefault();
  send({ t: "key", k: hostKey(ev.key), d: false, s: ev.shiftKey }, true);
});
window.addEventListener("blur", releaseAllRemote);
document.addEventListener("visibilitychange", () => {
  if (document.hidden) releaseAllRemote();
});

// Drag and drop files anywhere on the viewer window.
let dragDepth = 0;
function hasFiles(ev) {
  return ev.dataTransfer && Array.from(ev.dataTransfer.types || []).includes("Files");
}
window.addEventListener("dragenter", (ev) => {
  if (!hasFiles(ev)) return;
  ev.preventDefault();
  dragDepth++;
  dropzone.hidden = false;
});
window.addEventListener("dragover", (ev) => {
  if (!hasFiles(ev)) return;
  ev.preventDefault();
  ev.dataTransfer.dropEffect = "copy";
});
window.addEventListener("dragleave", (ev) => {
  if (!hasFiles(ev)) return;
  dragDepth = Math.max(0, dragDepth - 1);
  if (dragDepth === 0) dropzone.hidden = true;
});
window.addEventListener("drop", (ev) => {
  if (!hasFiles(ev)) return;
  ev.preventDefault();
  dragDepth = 0;
  dropzone.hidden = true;
  if (ev.dataTransfer.files && ev.dataTransfer.files.length) {
    uploadFiles(ev.dataTransfer.files, false);
  }
});

$("sendfile").addEventListener("click", (ev) => {
  ev.currentTarget.blur();
  fileInput.value = "";
  fileInput.click();
});
fileInput.addEventListener("change", () => {
  if (fileInput.files && fileInput.files.length) uploadFiles(fileInput.files, false);
});

function uploadFiles(fileList, pressKeys) {
  const files = Array.from(fileList);
  if (!files.length) { hold = false; flushInput(); return; }
  if (files.length > MAX_UPLOAD_FILES) {
    hold = false;
    flushInput();
    say(`send file: too many files (${files.length}, limit ${MAX_UPLOAD_FILES})`, 8000);
    return;
  }
  const oversized = files.find((f) => f.size > MAX_UPLOAD_FILE);
  if (oversized) {
    hold = false;
    flushInput();
    say(`send file: ${oversized.name} is larger than 256 MB`, 8000);
    return;
  }
  const label = files.length === 1 ? files[0].name : `${files.length} files`;
  say(`sending ${label}…`, 30000);
  const form = new FormData();
  for (const f of files) form.append("file", f, f.name || "file");

  const xhr = new XMLHttpRequest();
  xhr.open("POST", "/files/upload");
  xhr.setRequestHeader("X-ROV-Upload", "1");
  xhr.upload.onprogress = (ev) => {
    if (ev.lengthComputable && ev.total > 0) {
      const pct = Math.min(100, Math.round((ev.loaded / ev.total) * 100));
      say(`sending ${label} (${pct}%)…`, 30000, false);
    }
  };
  xhr.onload = () => {
    try {
      if (xhr.status < 200 || xhr.status >= 300) {
        throw new Error((xhr.responseText || "").trim() || `upload failed (${xhr.status})`);
      }
      const res = JSON.parse(xhr.responseText);
      const names = (res.files || []).map((f) => f.name).join(", ");
      const note = res.clipboard ? " · ready to paste" : "";
      say(`saved ${names} to ${res.dir}${note}`, 6000);
      if (pressKeys && res.clipboard) sendPasteShortcut();
    } catch (e) {
      say(`send file: ${e.message}`, 6000);
    } finally {
      hold = false;
      flushInput();
    }
  };
  xhr.onerror = () => {
    say("send file: connection failed", 6000);
    hold = false;
    flushInput();
  };
  xhr.send(form);
}

async function post(path, body) {
  const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  if (!r.ok) throw new Error((await r.text()).trim() || `the host answered ${r.status}`);
  return r;
}
async function remoteClipboard() { return (await post("/clipboard/get", {})).json(); }

function sendPasteShortcut() {
  const mod = pasteKey();
  const events = remoteHeld.has(mod)
    ? [["v", true], ["v", false]]
    : [[mod, true], ["v", true], ["v", false], [mod, false]];
  queue.unshift(...events.map(([k, d]) => ({ t: "key", k, d, s: false })));
  flushInput();
}

async function blobToPNG(blob) {
  if (blob.type === "image/png") return blob;
  const bmp = await createImageBitmap(blob);
  try {
    const canvas2 = document.createElement("canvas");
    canvas2.width = bmp.width;
    canvas2.height = bmp.height;
    canvas2.getContext("2d").drawImage(bmp, 0, 0);
    return await new Promise((resolve, reject) => {
      canvas2.toBlob((b) => (b ? resolve(b) : reject(new Error("could not encode PNG"))), "image/png");
    });
  } finally {
    bmp.close();
  }
}

async function finishImagePaste(blob, pressKeys) {
  try {
    const png = await blobToPNG(blob);
    if (png.size > MAX_IMG) throw new Error("image is larger than 16 MB; RustOp Viewer carries up to 16 MB");
    const r = await fetch("/clipboard/image", {
      method: "POST",
      headers: { "Content-Type": "image/png" },
      body: png,
    });
    if (!r.ok) throw new Error((await r.text()).trim() || `image paste failed (${r.status})`);
    say(`pasted image (${fmtSize(png.size)})`);
    if (pressKeys) sendPasteShortcut();
    return { ok: true };
  } catch (e) {
    say(`paste image: ${e.message}`);
    return { ok: false, error: e.message };
  } finally {
    hold = false;
    flushInput();
  }
}

function isScreenshotBlob(files) {
  if (files.length !== 1) return false;
  const f = files[0];
  if (!f.type || !f.type.startsWith("image/")) return false;
  const name = (f.name || "").toLowerCase();
  return name === "" || name === "image.png" || name === "image.jpeg" || name === "image.jpg" || name === "blob";
}

let pasteWait = 0;
let pasteSeq = 0;
function startPaste() {
  hold = true;
  const seq = ++pasteSeq;
  clearTimeout(pasteWait);
  pasteWait = setTimeout(() => {
    readClipboard().then((item) => {
      if (seq !== pasteSeq) return;
      if (item.image && clipboardImage) finishImagePaste(item.image, true);
      else finishPaste(item.text || "", true);
    }, () => {
      if (seq !== pasteSeq) return;
      hold = false;
      flushInput();
      say("the browser did not let this page read its clipboard: use Paste here");
    });
  }, 300);
}

document.addEventListener("paste", (ev) => {
  if (inOverlay(ev) || !clipboard || !remoteFocused()) return;
  ev.preventDefault();
  pasteSeq++;
  clearTimeout(pasteWait);
  hold = true;
  const dt = ev.clipboardData;
  const files = dt && dt.files ? Array.from(dt.files) : [];
  if (files.length > 0) {
    if (clipboardImage && isScreenshotBlob(files)) {
      finishImagePaste(files[0], true);
      return;
    }
    uploadFiles(files, true);
    return;
  }
  finishPaste(dt ? dt.getData("text/plain") : "", true);
});

async function readClipboard() {
  if (navigator.clipboard && navigator.clipboard.read && clipboardImage) {
    try {
      const items = await navigator.clipboard.read();
      for (const item of items) {
        const imgType = item.types.find((t) => t.startsWith("image/"));
        if (imgType) return { image: await item.getType(imgType) };
        if (item.types.includes("text/plain")) {
          const blob = await item.getType("text/plain");
          return { text: await blob.text() };
        }
      }
    } catch {
      // Fall through to readText().
    }
  }
  if (navigator.clipboard && navigator.clipboard.readText) {
    return { text: await navigator.clipboard.readText() };
  }
  throw new Error("no clipboard access");
}

async function finishPaste(text, pressKeys) {
  try {
    if (!text) {
      const msg = "this computer's clipboard holds no text";
      say(msg);
      return { ok: false, error: msg };
    }
    if (new TextEncoder().encode(text).length > MAX_CLIP) {
      throw new Error("the clipboard holds more than 1 MB of text; RustOp Viewer carries up to 1 MB");
    }
    await post("/clipboard/set", { text });
    known = text;
    if (pressKeys) sendPasteShortcut();
    return { ok: true };
  } catch (e) {
    say(`paste: ${e.message}`);
    return { ok: false, error: e.message };
  } finally {
    hold = false;
    flushInput();
  }
}

$("paste").addEventListener("click", (ev) => {
  ev.currentTarget.blur();
  hold = true;
  readClipboard().then((item) => {
    if (item.image && clipboardImage) finishImagePaste(item.image, true);
    else finishPaste(item.text || "", true);
  }, () => { hold = false; openPanel("paste"); });
});

function filesKey(files) {
  return files.map((f) => `${f.id}:${f.size}`).join("|");
}

function showDownloads(files) {
  lastFocusBeforeOverlay = document.activeElement;
  dllist.textContent = "";
  for (const f of files) {
    const row = document.createElement("div");
    row.className = "dlrow";
    const name = document.createElement("span");
    name.className = "dlname";
    name.textContent = f.name;
    name.title = f.name;
    const size = document.createElement("span");
    size.className = "dlsize";
    size.textContent = fmtSize(f.size);
    const link = document.createElement("a");
    link.className = "btn";
    link.href = `/files/download?id=${encodeURIComponent(f.id)}`;
    link.download = f.name;
    link.textContent = "Download";
    row.append(name, size, link);
    dllist.append(row);
  }
  downloads.hidden = false;
  $("dlclose").focus();
}
function closeDownloads() {
  downloads.hidden = true;
  if (lastFocusBeforeOverlay && typeof lastFocusBeforeOverlay.focus === "function") {
    lastFocusBeforeOverlay.focus();
  }
  lastFocusBeforeOverlay = null;
}
$("dlclose").addEventListener("click", closeDownloads);

async function blobSig(blob) {
  const head = new Uint8Array(await blob.slice(0, 64).arrayBuffer());
  let h = blob.size;
  for (const b of head) h = ((h * 31) ^ b) >>> 0;
  return `${blob.size}:${h}`;
}

async function pullRemoteImage(always) {
  let r;
  try {
    r = await post("/clipboard/image/get", {});
  } catch (e) {
    say(`copy image: ${e.message}`);
    return false;
  }
  if (r.status === 204) return false;
  const blob = await r.blob();
  const sig = await blobSig(blob);
  if (!always && sig === knownImageSig) return false;
  knownImageSig = sig;
  if (navigator.clipboard && navigator.clipboard.write && typeof ClipboardItem !== "undefined") {
    try {
      await navigator.clipboard.write([new ClipboardItem({ "image/png": blob })]);
      say(`copied image from remote (${fmtSize(blob.size)})`);
      return true;
    } catch {
      // Browser denied async image write: show fallback preview & download.
    }
  }
  openImagePanel(blob);
  return true;
}

async function fromRemote(always) {
  let data;
  try { data = await remoteClipboard(); } catch (e) { say(`copy: ${e.message}`); return false; }

  if (data.files && data.files.length > 0) {
    const key = filesKey(data.files);
    if (!always && key === knownFilesKey) return false;
    knownFilesKey = key;
    showDownloads(data.files);
    say(`${data.files.length === 1 ? data.files[0].name : `${data.files.length} files`} ready to download`);
    return true;
  }
  if (data.hasImage && clipboardImage) {
    return pullRemoteImage(always);
  }
  const text = data.text || "";
  if (!text) { if (always) say("the remote clipboard is empty"); return false; }
  if (!always && text === known) return false;
  known = text;
  try {
    await navigator.clipboard.writeText(text);
    say("copied from the remote");
  } catch {
    openPanel("copy", text);
  }
  return true;
}
function afterCopy() {
  setTimeout(async () => { if (!(await fromRemote(false))) setTimeout(() => fromRemote(false), 800); }, 250);
}
$("copy").addEventListener("click", (ev) => { ev.currentTarget.blur(); fromRemote(true); });

function clearClipImgURL() {
  if (clipImgURL) { URL.revokeObjectURL(clipImgURL); clipImgURL = ""; }
}
function openPanel(mode, text) {
  lastFocusBeforeOverlay = document.activeElement;
  clearClipImgURL();
  clipErr.hidden = true;
  clipErr.textContent = "";
  clipImg.hidden = true;
  clipImgDl.hidden = true;
  area.hidden = false;
  $("clipnote").textContent = mode === "paste"
    ? "The browser does not let this page read its clipboard. Paste into this box (Ctrl+V or ⌘V), then Send to remote."
    : "The browser does not let this page write its clipboard. The remote's text is selected: press Ctrl+C (or ⌘C) to copy it.";
  clipSendBtn.hidden = mode !== "paste";
  clipSendBtn.disabled = false;
  panel.hidden = false;
  area.value = text || "";
  area.focus();
  area.select();
}
function openImagePanel(blob) {
  lastFocusBeforeOverlay = document.activeElement;
  clearClipImgURL();
  clipErr.hidden = true;
  clipErr.textContent = "";
  clipImgURL = URL.createObjectURL(blob);
  area.hidden = true;
  clipSendBtn.hidden = true;
  $("clipnote").textContent = "The browser did not let this page write the remote image to your clipboard. Download it or right-click to copy:";
  clipImg.src = clipImgURL;
  clipImg.hidden = false;
  clipImgDl.href = clipImgURL;
  clipImgDl.hidden = false;
  panel.hidden = false;
  $("clipclose").focus();
}
function closePanel() {
  clearClipImgURL();
  panel.hidden = true;
  clipErr.hidden = true;
  clipErr.textContent = "";
  clipSendBtn.disabled = false;
  area.value = "";
  clipImg.src = "";
  if (lastFocusBeforeOverlay && typeof lastFocusBeforeOverlay.focus === "function") {
    lastFocusBeforeOverlay.focus();
  }
  lastFocusBeforeOverlay = null;
}
$("clipclose").addEventListener("click", closePanel);
clipSendBtn.addEventListener("click", async () => {
  const text = area.value;
  clipErr.hidden = true;
  clipErr.textContent = "";
  clipSendBtn.disabled = true;
  hold = true;
  const res = await finishPaste(text, true);
  clipSendBtn.disabled = false;
  if (res && res.ok) {
    closePanel();
  } else {
    clipErr.textContent = (res && res.error) ? res.error : "Could not send text to remote";
    clipErr.hidden = false;
    area.focus();
  }
});
