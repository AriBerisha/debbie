import { $, node, icon, button, label, square, show, toast, size, join, basename, crumbs } from "./dom.js";
import { request, fetchFile } from "./client.js";

export const isImage = name => /\.(png|gif|jpg|jpeg|webp)$/i.test(name);
function typeIcon(name) {
  return isImage(name) ? "picture" : /\.(go|[mc]?js|ts|css|html|py|c|cpp|rs|sh|ps1|json|tsx|jsx)$/i.test(name) ? "source" : "file";
}

let session, folder = "", attach, listing, filterTimer, opened, scope;
const thumbnails = new Map();
const waiting = new Set();
let loading = 0;

function endpoint(api, path, extra = {}) {
  return api + "?" + new URLSearchParams({ session: session.id, path, ...extra });
}

function release(img) {
  if (img.src.startsWith("blob:")) URL.revokeObjectURL(img.src);
  img.removeAttribute("src");
}

// Load just-visible images. Release offscreen object URLs to bound the
// memory needed for a folder with hundreds of pictures.
const observer = new IntersectionObserver(entries => {
  for (const { target, isIntersecting } of entries) {
    const item = thumbnails.get(target);
    if (!item) continue;
    if (isIntersecting) {
      if (!target.src && !item.busy) waiting.add(target);
    } else {
      waiting.delete(target);
      release(target);
    }
    item.visible = isIntersecting;
  }
  pump();
}, { rootMargin: "160px" });

export function releaseImages(container) {
  for (const img of container.querySelectorAll("img")) {
    observer.unobserve(img);
    waiting.delete(img);
    thumbnails.delete(img);
    release(img);
  }
}

function pump() {
  while (loading < 2 && waiting.size) {
    const img = waiting.values().next().value;
    waiting.delete(img);
    const item = thumbnails.get(img);
    if (!item || !item.visible || !img.isConnected) continue;
    loading++;
    item.busy = true;
    fetchFile(endpoint("thumb", item.path, { cover: item.cover ? "1" : "0" }), scope.signal)
      .then(blob => {
        if (thumbnails.has(img) && item.visible && img.isConnected && blob.type.startsWith("image/")) {
          img.src = URL.createObjectURL(blob);
        }
      }).catch(err => {
        if (!thumbnails.has(img) || err.name === "AbortError") return;
        // Only the terminal's refusal is final. A busy one or a line that
        // dropped is asked again while the picture is in view.
        if (!err.status || err.status === 429) {
          setTimeout(() => {
            if (thumbnails.get(img) === item && item.visible && !item.busy) { waiting.add(img); pump(); }
          }, 4000);
          return;
        }
        observer.unobserve(img);
        thumbnails.delete(img);
        if (item.cover) show(img.parentElement, false);
        else img.replaceWith(icon("picture"));
      }).finally(() => { loading--; item.busy = false; pump(); });
  }
}

export function thumb(path, cover = false) {
  const img = node("img", cover ? "" : "thumbnail");
  img.alt = "";
  img.decoding = "async";
  thumbnails.set(img, { path, cover });
  observer.observe(img);
  return img;
}

export function fileLink(path, title = basename(path), image = false) {
  if (!session?.files || !path) return node("span", "", title);
  if (!image || !isImage(path)) {
    return label(button("text-file", () => preview(path), title), "Open " + path);
  }
  const cover = label(button("cover", () => preview(path), thumb(path, true)), "Open " + title);
  const download = square("download", "Download " + basename(path), () => downloadPath(path));
  const name = node("b", "", basename(path));
  name.title = path;
  return node("span", "media", cover, node("span", "caption", icon("picture"), name, download));
}

export async function listFiles(dir = folder) {
  if (!session?.files) return;
  listing?.abort();
  const controller = new AbortController();
  listing = controller;
  if (dir !== folder) $("filter").value = "";
  folder = dir;
  crumbs($("crumbs"), session.name, dir, listFiles);
  const entries = $("entries");
  releaseImages(entries);
  entries.replaceChildren(node("p", "", "Loading files…"));
  try {
    const res = await request(endpoint("files", dir, { q: $("filter").value }), null, controller.signal);
    const data = await res.json();
    if (controller !== listing) return;
    const rows = document.createDocumentFragment();
    for (const entry of data.entries || []) {
      const path = join(dir, entry.name);
      const row = entry.dir ?
        button("file-row dir", () => listFiles(path), icon("folder"), node("span", "", entry.name), icon("chevron", "caret")) :
        button("file-row", () => preview(path), isImage(path) ? thumb(path) : icon(typeIcon(path)),
          node("span", "", entry.name), node("small", "", size(entry.size)));
      row.title = path;
      rows.append(row);
    }
    if (!rows.childElementCount) rows.append(node("p", "", "No matching files in this folder."));
    if (data.truncated) rows.append(node("p", "", "Filter this folder to narrow the results."));
    entries.replaceChildren(rows);
    entries.scrollTop = 0;
  } catch (err) {
    if (controller === listing && !controller.signal.aborted) entries.replaceChildren(node("p", "error", err.message));
  }
}

function closePreview() {
  opened?.controller.abort();
  opened = null;
  releaseImages($("fileContent"));
  $("fileContent").replaceChildren();
  $("fileName").textContent = $("fileInfo").textContent = "";
}

async function preview(path) {
  closePreview();
  const current = { path, controller: new AbortController() };
  opened = current;
  const body = $("fileContent");
  $("fileName").textContent = path;
  $("downloadFile").disabled = true;
  $("addFile").disabled = true;
  body.replaceChildren(node("p", "", "Opening…"));
  if (!$("preview").open) $("preview").showModal();
  try {
    const blob = await fetchFile(endpoint("file", path), current.controller.signal);
    if (opened !== current) return;
    current.blob = blob;
    let info = size(blob.size);
    let view;
    if (blob.type.startsWith("image/")) {
      view = node("img");
      view.alt = basename(path);
      view.src = URL.createObjectURL(blob);
      view.onload = () => {
        if (opened === current) $("fileInfo").textContent = info + " · " + view.naturalWidth + " × " + view.naturalHeight;
      };
      $("addFile").disabled = false;
    } else if (blob.type.startsWith("text/plain")) {
      const text = await blob.slice(0, 256 * 1024).text();
      if (opened !== current) return;
      if (blob.size > 256 * 1024) info += " · First 256 KiB shown";
      view = node("pre", "", text);
      $("addFile").disabled = false;
    } else {
      view = node("p", "", "No preview for this file type. You can still download it.");
    }
    body.replaceChildren(view);
    body.scrollTop = 0;
    $("fileInfo").textContent = info;
    $("downloadFile").disabled = false;
  } catch (err) {
    if (opened === current) body.replaceChildren(node("p", "error", err.message));
  }
}

function download(blob, path) {
  const link = node("a");
  link.href = URL.createObjectURL(blob);
  link.download = basename(path);
  link.click();
  setTimeout(() => URL.revokeObjectURL(link.href), 1500);
}

async function downloadPath(path) {
  const current = session;
  try {
    const blob = await fetchFile(endpoint("file", path), scope.signal);
    if (session === current) download(blob, path);
  } catch (err) {
    if (session === current) toast(err.message);
  }
}

export function setFiles(state, onAttach) {
  scope?.abort();
  listing?.abort();
  listing = null;
  clearTimeout(filterTimer);
  observer.disconnect();
  for (const img of thumbnails.keys()) release(img);
  thumbnails.clear();
  waiting.clear();
  if ($("preview").open) $("preview").close();
  closePreview();
  $("entries").replaceChildren();
  $("crumbs").replaceChildren();
  folder = $("filter").value = "";
  attach = onAttach;
  scope = new AbortController();
  session = state && { id: state.session, files: state.files, name: state.workspace };
}

$("filter").oninput = () => {
  clearTimeout(filterTimer);
  filterTimer = setTimeout(() => listFiles(), 150);
};
$("reload").onclick = () => listFiles();
$("closePreview").onclick = () => $("preview").close();
// The browser queues the close event. A second file can already be open.
$("preview").onclose = () => { if (!$("preview").open) closePreview(); };
$("downloadFile").onclick = () => { if (opened?.blob) download(opened.blob, opened.path); };
$("addFile").onclick = () => {
  if (opened && attach(opened.path)) $("preview").close();
};
