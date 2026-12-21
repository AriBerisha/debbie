import { $, show, theme, toast } from "./dom.js";

// No cookies, persistent storage, credentials in URLs, or external assets.
// The fragment is scrubbed before the first API call.
function readLink() {
  const link = new URLSearchParams(location.hash.slice(1));
  if (location.hash || location.search) history.replaceState(null, "", "/");
  if (link.has("t")) theme(link.get("theme"));
  const key = link.get("t") || "";
  return /^[a-zA-Z0-9_-]{43}$/.test(key) ? key : "";
}

let ticket = readLink();
let unlock = "", active, hooks, generation = 0;
let lockTimer, warningTimer, touchTimer, lastTouch = 0, deadline = 0, locking;
let commands = [];
export const commandList = () => commands;

function call(path, token, body, signal, keepalive = false) {
  const headers = { Authorization: "Bearer " + token };
  const options = { headers, cache: "no-store", mode: "same-origin", redirect: "error", signal, keepalive };
  if (body != null) {
    headers["Content-Type"] = "application/json";
    options.method = "POST";
    options.body = JSON.stringify(body);
  }
  return fetch("/api/" + path, options);
}

function gate(title, message, otp = false) {
  show($("app"), false);
  show($("gate"), true);
  $("gateTitle").textContent = title;
  $("gateText").textContent = message;
  $("code").value = "";
  show($("pairForm"), otp);
  show($("gateError"), false);
  show($("retry"), false);
  if (otp) $("code").focus({ preventScroll: true });
}

async function pair(code = "") {
  if (!ticket || active) return;
  const id = ++generation;
  const first = ticket !== unlock;
  const opening = $("gate").hidden && setTimeout(() => {
    if (id === generation && !active) gate("Opening session…", "Waiting for your terminal.");
  }, 450);
  show($("retry"), false);
  show($("gateError"), false);
  $("unlock").disabled = true;
  try {
    // A quick unlock must not overtake the request to lock this device.
    if (!first && locking) await locking;
    if (id !== generation) return;
    const res = await call("pair", ticket, { code }, AbortSignal.timeout(12000));
    const result = await res.json();
    if (id !== generation) return;
    if (res.status === 401) {
      ticket = unlock = "";
      gate("New link needed", "Run /rc in your terminal to get a fresh pairing link.");
    } else if (!res.ok) {
      gate(first ? "Pair with Debbie" : "Session locked", "Enter a fresh code from your authenticator.", true);
      $("gateError").textContent = result.error || "Unable to unlock.";
      show($("gateError"), true);
    } else if (result.otp && !result.token) {
      gate(first ? "Pair with Debbie" : "Session locked", "Enter the six-digit code from your authenticator.", true);
    } else if (result.token) {
      ticket = "";
      unlock = result.unlock || "";
      active = { token: result.token, controller: new AbortController(), idle: result.idle * 1000, revision: 0 };
      $("code").value = "";
      $("idleInfo").textContent = (unlock ? "Unlock with a fresh code after " : "A new pairing link is needed after ") + idleSpan() + " idle";
      $("idleLabel").textContent = idleSpan() + " idle lock";
      show($("gate"), false);
      show($("app"), true);
      lastTouch = Date.now();
      resetIdle();
      hooks.start();
      const device = active;
      request("commands").then(res => res.json()).then(list => {
        if (device === active) commands = list;
      }).catch(() => {});
      follow(device);
    } else {
      throw new Error();
    }
  } catch {
    if (id !== generation) return;
    gate("Connection interrupted", "Check that /rc and your connection to the terminal are still active.");
    show($("retry"), true);
  } finally {
    clearTimeout(opening);
    if (id === generation) $("unlock").disabled = false;
  }
}

// A lock invalidates all API responses in flight and drops every view and
// draft. Only the unlock-only credential survives and it requires a new OTP.
export function lock(forget = false, notify = true) {
  const old = active;
  ++generation;
  active = null;
  commands = [];
  clearTimeout(lockTimer);
  clearTimeout(warningTimer);
  clearTimeout(touchTimer);
  touchTimer = null;
  old?.controller.abort();
  locking = old && notify
    ? call(forget ? "logout" : "lock", old.token, {}, AbortSignal.timeout(6000), true).catch(() => {})
    : undefined;
  if (forget) unlock = "";
  ticket = unlock;
  hooks.clear();
  $("unlock").disabled = false;
  if (ticket) gate("Session locked", "Enter a fresh authenticator code to continue.", true);
  else gate(forget ? "Disconnected" : "Session locked", "Run /rc in your terminal to get a new pairing link.");
}

// The idle time is the server's, which enforces it.
function idleSpan() {
  const minutes = Math.round(active.idle / 60000);
  return minutes >= 1 ? minutes + " min" : Math.round(active.idle / 1000) + " s";
}

// Count down only near expiry. This is a local reminder, never a request
// that would keep an unattended browser unlocked.
function warnIdle() {
  if (expired()) return;
  const seconds = Math.ceil((deadline - Date.now()) / 1000);
  $("idleLabel").textContent = "Locks in " + Math.max(1, seconds) + "s";
  $("privacy").classList.add("expiring");
  warningTimer = setTimeout(warnIdle, 1000);
}

function resetIdle() {
  deadline = Date.now() + active.idle;
  clearTimeout(lockTimer);
  clearTimeout(warningTimer);
  if ($("privacy").classList.contains("expiring")) {
    $("privacy").classList.remove("expiring");
    $("idleLabel").textContent = idleSpan() + " idle lock";
  }
  lockTimer = setTimeout(() => lock(), active.idle);
  warningTimer = setTimeout(warnIdle, active.idle - 20000);
}

function expired() {
  if (active && Date.now() >= deadline) lock();
  return !active;
}

// Only real interaction counts. Rendering, auto-scroll, streaming and polling
// must never extend a session. Send the trailing touch even for a single tap.
function interaction(e) {
  if (!e.isTrusted || expired()) return;
  resetIdle();
  if (touchTimer != null) return;
  const delay = Math.max(0, lastTouch + 4500 - Date.now());
  touchTimer = setTimeout(() => {
    touchTimer = null;
    if (expired()) return;
    lastTouch = Date.now();
    request("activity", {}).catch(() => {});
  }, delay);
}

const cancelled = () => new DOMException("Disconnected", "AbortError");

export async function request(path, body, signal, limit = AbortSignal.timeout(25000)) {
  if (expired()) throw cancelled();
  const device = active;
  const signals = [device.controller.signal, limit];
  if (signal) signals.push(signal);
  // Time existing lightweight replies. Never ping just for the indicator:
  // /activity is reserved for actual user interaction.
  const started = performance.now();
  const res = await call(path, device.token, body, AbortSignal.any(signals));
  if (device !== active) throw cancelled();
  if (res.ok && (path === "activity" || path === "commands" || res.status === 204 && path.startsWith("state?"))) {
    hooks.timing(Math.round(performance.now() - started));
  }
  if (res.status === 401) {
    lock(false, false);
    throw cancelled();
  }
  if (!res.ok) {
    let message;
    if (res.headers.get("content-type")?.startsWith("application/json")) {
      const json = await res.json();
      message = json.error;
    }
    if (device !== active) throw cancelled();
    const defaults = {404: "File unavailable for remote access.", 409: "The session changed. Try again.",
      413: "This file exceeds 16 MiB.", 429: "Too many requests. Try again shortly."};
    throw Object.assign(new Error(message || defaults[res.status] || "Unable to reach the terminal."), { status: res.status });
  }
  return res;
}

// A large file takes its time on a slow line. Only 25 seconds without a
// byte end the transfer.
export async function fetchFile(path, signal) {
  const stalled = new AbortController();
  let timer;
  const wait = () => {
    clearTimeout(timer);
    timer = setTimeout(() => stalled.abort(new Error("The connection stalled. Try again.")), 25000);
  };
  wait();
  try {
    const res = await request(path, null, signal, stalled.signal);
    const reader = res.body.getReader();
    const parts = [];
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return new Blob(parts, { type: res.headers.get("content-type") || "" });
      parts.push(value);
      wait();
    }
  } finally {
    clearTimeout(timer);
  }
}

export async function action(session, kind, extra = {}) {
  const device = active;
  try {
    await request("action", { ...extra, kind, session });
    if (device !== active) return false;
    if (device.polling) poll(device).catch(() => {});
    return true;
  } catch (err) {
    if (active === device && err.name !== "AbortError") toast(err.message);
    return false;
  }
}

function receive(device, data) {
  if (device !== active || expired() || !data.session || data.revision <= device.revision) return;
  hooks.frame(data);
  device.revision = data.revision;
}

async function poll(device) {
  const attempt = device.attempt;
  const res = await request("state?since=" + device.revision);
  if (res.status === 204) return;
  const snapshot = await res.json();
  // A late polling response must not replace the basis of the new
  // stream's incremental updates.
  if (attempt === device.attempt) receive(device, snapshot);
}

// Fetch streaming, rather than an EventSource URL, keeps authorization
// in the header. The server emits one data line per event plus heartbeats.
async function stream(device) {
  const attempt = new AbortController();
  let timer = setTimeout(() => attempt.abort(), 5500);
  try {
    const signal = AbortSignal.any([device.controller.signal, attempt.signal]);
    const res = await call("events", device.token, undefined, signal);
    if (device !== active) return;
    if (res.status === 401) { lock(false, false); return; }
    if (!res.ok || !res.headers.get("content-type")?.startsWith("text/event-stream")) throw new Error();
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let pending = "";
    while (device === active) {
      const { done, value } = await reader.read();
      if (done || device !== active) break;
      clearTimeout(timer);
      timer = setTimeout(() => attempt.abort(), 23000);
      pending += decoder.decode(value, { stream: true });
      let end;
      while ((end = pending.indexOf("\n")) >= 0) {
        const line = pending.slice(0, end);
        pending = pending.slice(end + 1);
        if (line.startsWith("data: ")) {
          receive(device, JSON.parse(line.slice(6)));
          if (device === active) hooks.status("stream");
        }
      }
      if (pending.length > 16 << 20) throw new Error();
    }
  } finally {
    clearTimeout(timer);
    attempt.abort();
  }
}

async function follow(device) {
  try { await poll(device); } catch {}
  while (device === active) {
    device.polling = false;
    device.attempt = {};
    try { await stream(device); } catch {}
    // Some proxies buffer or omit SSE. Fall back to snapshots, then
    // periodically try to recover a live stream.
    const until = Date.now() + 45000;
    let failures = 0;
    device.polling = true;
    while (device === active && Date.now() < until) {
      try {
        await poll(device);
        failures = 0;
        if (device === active) hooks.status("poll");
      } catch {
        if (device !== active) return;
        hooks.status("retry");
        failures++;
      }
      await new Promise(resolve => setTimeout(resolve, Math.min(8000, 1500 * (1 + failures))));
    }
  }
}

export function connect(callbacks) {
  hooks = callbacks;
  const open = () => {
    if (ticket) pair();
    else gate("Private link needed", "Open the link or scan the QR code shown by /rc in your terminal.");
  };
  for (const ev of ["pointerdown", "keydown", "input", "wheel", "touchmove"]) {
    document.addEventListener(ev, interaction, { capture: true, passive: true });
  }
  document.addEventListener("visibilitychange", expired);
  window.addEventListener("pageshow", expired);
  window.addEventListener("pagehide", () => { if (active) lock(true); });
  window.addEventListener("hashchange", () => {
    if (active) lock(true);
    else {
      // Replacing a link also invalidates a pending pairing response, even
      // if the replacement fragment is empty or malformed.
      ++generation;
      unlock = "";
    }
    ticket = readLink();
    open();
  });
  $("lockNow").onclick = () => lock();
  $("disconnect").onclick = () => lock(true);
  $("retry").onclick = () => pair();
  $("code").oninput = e => { e.target.value = e.target.value.replace(/\D/g, "").slice(0, 6); };
  $("pairForm").onsubmit = e => {
    e.preventDefault();
    if (!$("unlock").disabled) pair($("code").value);
  };
  open();
}
