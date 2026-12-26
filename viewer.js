// RustOp Viewer: shows the remote screen, sends mouse and keyboard input
// back in small batches, and carries clipboard text, images and files both ways.
const $ = (id) => document.getElementById(id);
const img = $("screen"), status = $("status"), panel = $("clip"), area = $("cliptext");
const clipImg = $("clipimg"), clipImgDl = $("clipimgdl");
const dropzone = $("dropzone"), downloads = $("downloads"), dllist = $("dllist"), fileInput = $("fileinput");
const MAX_CLIP = 1 << 20;
const MAX_IMG = 16 << 20;
let width = 0, height = 0, queue = [], frames = 0, quiet;
let clipboard = false;      // the host can share text
let clipboardImage = false; // the host can share PNG images
let clipboardFiles = false; // the host can set/read clipboard file paths
let hold = false;           // a paste/upload is updating the remote clipboard: input waits
let sending = false;        // one input batch at a time, so keys arrive in order
let known = null;           // last text clipboard both sides agreed on
let knownFilesKey = "";     // last remote file-list signature offered
let knownImageSig = "";     // last remote PNG signature copied
let clipImgURL = "";
let hostMac = false;
const held = new Set();
const viewerMac = /Mac|iPhone|iPad/.test((navigator.userAgentData && navigator.userAgentData.platform) || navigator.platform || "");

function say(text) {
  status.textContent = text;
  status.style.display = "";
  clearTimeout(quiet);
  quiet = setTimeout(() => { status.style.display = "none"; }, 6000);
}

function fmtSize(n) {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

fetch("/info").then((r) => r.json()).then((info) => {
  width = info.width; height = info.height;
  say(`${width}×${height}` + (info.error ? ` · ${info.error}` : ""));
  clipboard = !!info.clipboard;
  clipboardImage = !!info.clipboardImage;
  clipboardFiles = !!info.clipboardFiles;
  hostMac = info.os === "darwin";
  $("paste").hidden = !clipboard;
  $("copy").hidden = !clipboard;
  if (clipboard) remoteClipboard().then((data) => {
    known = data.text || "";
    if (data.files && data.files.length) knownFilesKey = filesKey(data.files);
  }, () => {});
});
img.src = "/stream";
img.addEventListener("load", () => { frames++; });

function send(event) {
  if (event.t === "move" && queue.length && queue[queue.length - 1].t === "move") queue[queue.length - 1] = event;
  else queue.push(event);
}
setInterval(() => {
  if (!queue.length || hold || sending) return;
  const batch = queue; queue = []; sending = true;
  fetch("/input", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(batch) })
    .catch(() => say("connection lost"))
    .finally(() => { sending = false; });
}, 30);

function position(ev) {
  const box = img.getBoundingClientRect();
  const w = img.naturalWidth || width, h = img.naturalHeight || height;
  if (!w || !h) return null;
  const scale = Math.min(box.width / w, box.height / h);
  const left = box.left + (box.width - w * scale) / 2;
  const top = box.top + (box.height - h * scale) / 2;
  return { x: Math.round((ev.clientX - left) / scale), y: Math.round((ev.clientY - top) / scale) };
}
const button = (ev) => (ev.button === 0 ? 1 : ev.button === 1 ? 2 : ev.button === 2 ? 3 : 0);

img.addEventListener("mousemove", (ev) => { const p = position(ev); if (p) send({ t: "move", x: p.x, y: p.y }); });
img.addEventListener("mousedown", (ev) => { ev.preventDefault(); const p = position(ev); if (p) send({ t: "move", x: p.x, y: p.y }); send({ t: "down", b: button(ev) }); });
img.addEventListener("mouseup", (ev) => { ev.preventDefault(); send({ t: "up", b: button(ev) }); });
img.addEventListener("contextmenu", (ev) => ev.preventDefault());
let wheel = 0;
img.addEventListener("wheel", (ev) => {
  ev.preventDefault();
  wheel += ev.deltaY;
  const steps = Math.trunc(wheel / 60);
  if (steps) { send({ t: "wheel", dy: steps }); wheel -= steps * 60; }
}, { passive: false });

function hostKey(key) {
  if (hostMac === viewerMac) return key;
  if (key === "Control") return "Meta";
  if (key === "Meta" || key === "OS") return "Control";
  return key;
}
const pasteKey = () => (hostMac ? "Meta" : "Control");

const inOverlay = (ev) => ev.target instanceof Element && (ev.target.closest("#clip") !== null || ev.target.closest("#downloads") !== null);
const shortcut = (ev, keys) => (ev.ctrlKey || ev.metaKey) && !ev.altKey && keys.includes(ev.key.toLowerCase());

window.addEventListener("keydown", (ev) => {
  if (inOverlay(ev)) return;
  const paste = clipboard && !ev.repeat && shortcut(ev, ["v"]);
  if (!paste) ev.preventDefault();
  held.add(ev.key);
  send({ t: "key", k: hostKey(ev.key), d: true, s: ev.shiftKey });
  if (paste) startPaste();
  else if (clipboard && !ev.repeat && shortcut(ev, ["c", "x"])) afterCopy();
});
window.addEventListener("keyup", (ev) => {
  if (inOverlay(ev)) return;
  ev.preventDefault();
  held.delete(ev.key);
  send({ t: "key", k: hostKey(ev.key), d: false, s: ev.shiftKey });
});
window.addEventListener("blur", () => {
  for (const key of held) send({ t: "key", k: hostKey(key), d: false, s: false });
  held.clear();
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

async function uploadFiles(fileList, pressKeys) {
  const files = Array.from(fileList);
  if (!files.length) return;
  const label = files.length === 1 ? files[0].name : `${files.length} files`;
  say(`sending ${label}…`);
  const form = new FormData();
  for (const f of files) form.append("file", f, f.name || "file");
  try {
    const r = await fetch("/files/upload", {
      method: "POST",
      headers: { "X-ROV-Upload": "1" },
      body: form,
    });
    if (!r.ok) throw new Error((await r.text()).trim() || `upload failed (${r.status})`);
    const res = await r.json();
    const names = (res.files || []).map((f) => f.name).join(", ");
    const note = res.clipboard ? " · ready to paste" : "";
    say(`saved ${names} to ${res.dir}${note}`);
    if (pressKeys && res.clipboard) sendPasteShortcut();
  } catch (e) {
    say(`send file: ${e.message}`);
  } finally {
    hold = false;
  }
}

async function post(path, body) {
  const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  if (!r.ok) throw new Error((await r.text()).trim() || `the host answered ${r.status}`);
  return r;
}
async function remoteClipboard() { return (await post("/clipboard/get", {})).json(); }

function sendPasteShortcut() {
  for (const [k, d] of [[pasteKey(), true], ["v", true], ["v", false], [pasteKey(), false]]) {
    send({ t: "key", k, d, s: false });
  }
}

// Convert any browser image blob to PNG for the host clipboard.
async function blobToPNG(blob) {
  if (blob.type === "image/png") return blob;
  const bmp = await createImageBitmap(blob);
  try {
    const canvas = document.createElement("canvas");
    canvas.width = bmp.width;
    canvas.height = bmp.height;
    canvas.getContext("2d").drawImage(bmp, 0, 0);
    return await new Promise((resolve, reject) => {
      canvas.toBlob((b) => (b ? resolve(b) : reject(new Error("could not encode PNG"))), "image/png");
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
  } catch (e) {
    say(`paste image: ${e.message}`);
  } finally {
    hold = false;
  }
}

// A clipboard screenshot has a generic synthetic name ("image.png", "blob", "").
// Real files copied in Finder/Explorer carry their filename and go through /files/upload.
function isScreenshotBlob(files) {
  if (files.length !== 1) return false;
  const f = files[0];
  if (!f.type || !f.type.startsWith("image/")) return false;
  const name = (f.name || "").toLowerCase();
  return name === "" || name === "image.png" || name === "image.jpeg" || name === "image.jpg" || name === "blob";
}

let pasteWait;
function startPaste() {
  hold = true;
  pasteWait = setTimeout(() => {
    readClipboard().then((item) => {
      if (item.image && clipboardImage) finishImagePaste(item.image, false);
      else finishPaste(item.text || "", false);
    }, () => {
      hold = false;
      say("the browser did not let this page read its clipboard: use Paste here");
    });
  }, 300);
}

document.addEventListener("paste", (ev) => {
  if (inOverlay(ev) || !clipboard) return;
  ev.preventDefault();
  const keysQueued = hold;
  clearTimeout(pasteWait);
  hold = true;
  const dt = ev.clipboardData;
  const files = dt && dt.files ? Array.from(dt.files) : [];
  if (files.length > 0) {
    if (clipboardImage && isScreenshotBlob(files)) {
      finishImagePaste(files[0], !keysQueued);
      return;
    }
    uploadFiles(files, !keysQueued);
    return;
  }
  finishPaste(dt ? dt.getData("text/plain") : "", !keysQueued);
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
    if (!text) { say("this computer's clipboard holds no text"); return; }
    if (new TextEncoder().encode(text).length > MAX_CLIP) throw new Error("the clipboard holds more than 1 MB of text; RustOp Viewer carries up to 1 MB");
    await post("/clipboard/set", { text });
    known = text;
    if (pressKeys) sendPasteShortcut();
  } catch (e) {
    say(`paste: ${e.message}`);
  } finally {
    hold = false;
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
}
$("dlclose").addEventListener("click", () => { downloads.hidden = true; });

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
  clearClipImgURL();
  clipImg.hidden = true;
  clipImgDl.hidden = true;
  area.hidden = false;
  $("clipnote").textContent = mode === "paste"
    ? "The browser does not let this page read its clipboard. Paste into this box (Ctrl+V or ⌘V), then Send to remote."
    : "The browser does not let this page write its clipboard. The remote's text is selected: press Ctrl+C (or ⌘C) to copy it.";
  $("clipsend").hidden = mode !== "paste";
  panel.hidden = false;
  area.value = text || "";
  area.focus();
  area.select();
}
function openImagePanel(blob) {
  clearClipImgURL();
  clipImgURL = URL.createObjectURL(blob);
  area.hidden = true;
  $("clipsend").hidden = true;
  $("clipnote").textContent = "The browser did not let this page write the remote image to your clipboard. Download it or right-click to copy:";
  clipImg.src = clipImgURL;
  clipImg.hidden = false;
  clipImgDl.href = clipImgURL;
  clipImgDl.hidden = false;
  panel.hidden = false;
}
function closePanel() { clearClipImgURL(); panel.hidden = true; area.value = ""; clipImg.src = ""; }
$("clipclose").addEventListener("click", closePanel);
$("clipsend").addEventListener("click", () => { const text = area.value; closePanel(); hold = true; finishPaste(text, true); });
