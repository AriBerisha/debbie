import { $, all, show, node, icon, button, label, expanded, toast, theme, tail, bottom } from "./dom.js";
import { connect, action, signOut, commandList } from "./client.js";
import { listFiles, setFiles } from "./files.js";
import { openTuning, updateTuning } from "./tuning.js";
import { Transcript, pending } from "./messages.js";
import { create, renderSessions, resetSessions, models, current, inspect, dismissAgent, confirmAction } from "./sessions.js";

const prompt = $("prompt");
const desktop = matchMedia("(min-width: 900px)");
const chat = new Transcript("transcript", "scroll", inspect);
const drafts = new Map();
let state, attachments = [], sending = false, selected = -1;

function settings(open) {
  show($("settings"), open);
  expanded($("settingsToggle"), open);
  expanded($("connection"), open);
}

function scrim() {
  const drawer = !$("sessions").hidden || !$("files").hidden || !$("agentPane").hidden;
  show($("scrim"), !desktop.matches && drawer);
  document.querySelector(".chat").inert = !desktop.matches && drawer;
}

function left(open) {
  if (!desktop.matches && open) right("");
  settings(false);
  show($("sessions"), open);
  expanded($("sessionsToggle"), open);
  scrim();
}

function right(id) {
  if (!desktop.matches && id) left(false);
  settings(false);
  show($("files"), id === "files");
  expanded($("filesToggle"), id === "files");
  show($("agentPane"), id === "agentPane");
  scrim();
}

function hideDrawer() {
  if (!desktop.matches) { left(false); right(""); }
}

// Keep an open file or worker view through rotation, but never stack two
// mobile drawers or leave a desktop conversation behind an inert overlay.
desktop.addEventListener("change", () => {
  left(desktop.matches && !!state);
  if (state) resize();
});

function files(open) {
  if (!state?.files) return;
  if (open && state.agent) dismissAgent();
  right(open ? "files" : "");
  if (open) listFiles();
}

function closeMenu() {
  $("suggestions").replaceChildren();
  show($("suggestions"), false);
  selected = -1;
  prompt.removeAttribute("aria-activedescendant");
}

// The arrow keys walk the rows of the menu, whatever fills it.
function openMenu(items, pick) {
  const view = $("suggestions");
  for (const [i, c] of items.entries()) {
    const row = button("", () => pick(c.name), node("b", "", c.name), node("span", "", c.about));
    row.setAttribute("role", "option");
    row.id = "suggestion-" + i;
    view.append(row);
  }
  view.scrollTop = 0;
  show(view, true);
}

function suggestions() {
  closeMenu();
  if (!prompt.value.startsWith("/") || prompt.value.includes("\n")) return;
  const prefix = prompt.value.toLowerCase();
  const items = commandList().filter(c => c.name.startsWith(prefix));
  if (items.length) openMenu(items, choose);
}

function choose(name) {
  closeMenu();
  const args = ["/btw", "/goal", "/mode"];
  if (args.includes(name)) {
    prompt.value = name + " ";
    prompt.focus();
    composer();
  } else {
    prompt.value = name;
    composer();
    submit(true);
  }
}

function resize() {
  prompt.style.height = "auto";
  prompt.style.height = Math.max(24, prompt.scrollHeight) + "px";
}

function composer() {
  resize();
  const value = prompt.value.trim();
  const stop = state?.turn && !value.startsWith("/");
  const key = stop ? "stop" : "send";
  if ($("submit").dataset.key !== key) {
    $("submit").replaceChildren(icon(key));
    $("submit").dataset.key = key;
    label($("submit"), stop ? "Stop turn" : "Send message");
  }
  $("submit").disabled = !state || sending || (!stop && !value);
}

function chips() {
  const view = $("attachments");
  view.replaceChildren();
  for (const path of attachments) {
    const row = button("", () => { attachments = attachments.filter(item => item !== path); chips(); },
      icon("file"), node("span", "", path), icon("close"));
    view.append(label(row, "Remove " + path));
  }
  show(view, attachments.length > 0);
}

function attach(path) {
  if (!attachments.includes(path)) {
    if (attachments.length >= 8) { toast("Attach up to eight files at once."); return false; }
    attachments.push(path);
    chips();
  }
  hideDrawer();
  return true;
}

function sendText(text) {
  return action(state.session, "send", { text, paths: text.startsWith("/") ? [] : attachments });
}

async function submit(typing) {
  if (!state || sending) return;
  closeMenu();
  const text = prompt.value.trim();
  const session = state.session;
  if (state.turn && !text.startsWith("/")) {
    if (typing) { toast("Wait for the current turn or use /btw for a side question."); return; }
    await action(session, "cancel", { id: state.turn });
    return;
  }
  if (!text) return;
  let ok = true;
  if (text === "/sessions") left(true);
  else if (text === "/files") files(true);
  else if (text === "/theme") settings(true);
  else if (/^\/theme (cozy|dark|plain)$/.test(text)) theme(text.slice(7), true);
  else if (text === "/lock") { signOut(); return; }
  else if (text === "/new") create();
  else if (text === "/context") openTuning("window");
  else if (text === "/compact auto") openTuning("compact");
  else if (text === "/effort") openTuning("effort");
  else if (text === "/model" && current().canSwitch) models();
  else if (text === "/clear") {
    confirmAction("Clear this conversation?", "This clears the current context and stops its subagents. Other sessions stay open.", "Clear", async () => {
      if (!await action(session, "send", { text })) return false;
      attachments = [];
      chips();
      return true;
    });
  } else {
    sending = true;
    composer();
    ok = await sendText(text);
    if (session !== state?.session) return;
    sending = false;
    if (ok && !text.startsWith("/")) {
      attachments = [];
      chips();
      bottom($("scroll"));
    }
  }
  if (ok && prompt.value.trim() === text) prompt.value = "";
  composer();
}

function frame(next) {
  const changed = state?.session !== next.session;
  if (!changed && !next.tuning) next.tuning = state.tuning;
  if (!next.sessions && !changed) {
    next.sessions = state.sessions;
    next.agents = state.agents;
    next.limit = state.limit;
  }
  if (next.keepModels && !changed) {
    next.models = state.models;
    next.newModels = state.newModels;
  }
  if (changed) {
    if (state) drafts.set(state.session, { text: prompt.value, attachments });
    for (const id of drafts.keys()) if (!next.sessions.some(s => s.id === id)) drafts.delete(id);
    const draft = drafts.get(next.session);
    prompt.value = draft?.text || "";
    attachments = draft?.attachments || [];
    sending = false;
    chips();
    closeMenu();
    chat.clear();
    resetSessions(next.sessions);
    setFiles(next, attach);
    right("");
  }
  state = next;
  const item = next.sessions.find(s => s.id === next.session);
  const atEnd = changed || tail($("scroll"));
  renderSessions(next, { right, hideDrawer });
  $("project").textContent = next.folder || next.project;
  $("project").title = next.folder ? next.project + "/" + next.folder : next.project;
  $("sessionTitle").textContent = item.title;
  $("sessionDetails").title = "Manage " + item.title;
  $("sessionDetails").disabled = false;
  $("sessionModel").textContent = next.model;
  $("sessionMeta").textContent = [next.provider, next.effort, "Web " + next.web].filter(Boolean).join(" · ");
  $("model").textContent = next.model;
  $("model").title = next.provider + " · " + next.model + (item.canSwitch ? " · Choose model" : "");
  $("mode").querySelector("span").textContent = next.mode.charAt(0).toUpperCase() + next.mode.slice(1);
  $("mode").classList.toggle("danger", next.mode === "yolo");
  updateTuning(next);
  $("filesToggle").disabled = $("attach").disabled = !next.files;
  show($("earlier"), next.truncated);
  chat.render(next.keep, next.messages, next.extend);
  pending(next);
  const empty = !chat.items.length && !next.turn;
  show($("welcome"), empty);
  document.querySelector(".chat").classList.toggle("empty", empty);
  const streaming = next.turn && chat.items.at(-1)?.kind === "assistant";
  show($("activity"), !!next.turn && !next.pending && !streaming);
  $("activity").textContent = next.activity || "Working";
  composer();
  if (atEnd) bottom($("scroll"));
  show($("latest"), !tail($("scroll")));
}

function clear() {
  state = null;
  updateTuning(null);
  drafts.clear();
  chat.clear();
  setFiles(null);
  resetSessions();
  closeMenu();
  pending(null);
  prompt.value = "";
  attachments = [];
  chips();
  settings(false);
  left(false);
  right("");
  toast("");
  $("sessionDetails").disabled = true;
  $("sessionDetails").removeAttribute("title");
  $("mode").querySelector("span").textContent = "";
  duration = "";
  status("start");
  for (const id of ["project", "sessionTitle", "sessionModel", "sessionMeta", "model", "usage", "activity"]) {
    $(id).textContent = $(id).title = "";
  }
}

let transport = "", duration = "";
const connectionModes = {
  start: "Connecting to terminal",
  stream: "Streaming from terminal",
  poll: "Checking for updates periodically",
  retry: "Reconnecting to terminal"
};

function timing(ms) {
  duration = ms === 0 ? "<1 ms" : ms < 1000 ? ms + " ms" : (ms / 1000).toFixed(1) + " s";
  showConnection();
}

function status(mode) {
  if (mode === transport) return;
  transport = mode;
  if (mode === "retry" || mode === "start") duration = "";
  $("linkStatus").textContent = connectionModes[mode];
  showConnection();
}

function showConnection() {
  const link = $("connection");
  const offline = transport === "retry";
  const summary = connectionModes[transport];
  const detail = offline ? "Waiting for the terminal to respond." :
    duration ? "Last response in " + duration : "Waiting for a response time.";
  link.dataset.mode = transport;
  link.querySelector("use").setAttribute("href", offline ? "#offline" : "#signal");
  $("responseTime").textContent = offline ? "Reconnecting…" : duration || "…";
  label(link, summary + ". " + detail);
  $("transportMode").textContent = summary;
  $("transportDetail").textContent = detail;
}

$("sessionsToggle").onclick = () => left($("sessions").hidden);
$("closeSessions").onclick = () => left(false);
$("filesToggle").onclick = () => files($("files").hidden);
$("closeFiles").onclick = () => files(false);
$("attach").onclick = () => files(true);
$("closeAgent").onclick = dismissAgent;
$("scrim").onclick = hideDrawer;
$("settingsToggle").onclick = () => settings($("settings").hidden);
$("connection").onclick = $("settingsToggle").onclick;
$("contextToggle").onclick = $("tuningMenu").onclick = () => {
  settings(false);
  openTuning("window");
};
for (const b of all("[data-pick]")) b.onclick = () => theme(b.dataset.pick, true);
$("mode").onclick = () => {
  if (!state) return;
  if (!$("suggestions").hidden) return closeMenu();
  const modes = [{ name: "/mode", about: "Current permissions" }, { name: "/mode plan", about: "Read-only planning" }];
  if (state.mode === "plan") modes.push({ name: "/mode default", about: "Ask before changes and commands" });
  openMenu(modes, cmd => { closeMenu(); sendText(cmd); });
};

$("slashMenu").onclick = () => {
  if (!$("suggestions").hidden) return closeMenu();
  if (prompt.value && !prompt.value.startsWith("/")) {
    toast("Start an empty message with / to use a command.");
    prompt.focus();
    return;
  }
  prompt.value = "/";
  prompt.focus();
  suggestions();
  composer();
};
prompt.oninput = () => { suggestions(); composer(); };
prompt.onkeydown = e => {
  if (e.isComposing) return;
  const rows = $("suggestions").children;
  if (rows.length) {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      selected = e.key === "ArrowDown" ? (selected + 1) % rows.length :
        (selected < 0 ? rows.length - 1 : (selected + rows.length - 1) % rows.length);
      for (let i = 0; i < rows.length; i++) rows[i].setAttribute("aria-selected", String(i === selected));
      prompt.setAttribute("aria-activedescendant", rows[selected].id);
      rows[selected].scrollIntoView({ block: "nearest" });
      return;
    }
    if (e.key === "Tab" || (e.key === "Enter" && selected >= 0)) {
      e.preventDefault();
      rows[Math.max(0, selected)].click();
      return;
    }
  }
  if (e.key === "Enter" && !e.shiftKey && (!matchMedia("(pointer: coarse)").matches || e.ctrlKey || e.metaKey)) {
    e.preventDefault();
    submit(true);
  }
};
$("composer").onsubmit = e => { e.preventDefault(); submit(false); };
$("scroll").onscroll = () => show($("latest"), !tail($("scroll")));
$("latest").onclick = () => bottom($("scroll"));
document.addEventListener("pointerdown", e => {
  if (!e.target.closest("#settings, #settingsToggle, #connection")) settings(false);
  if (!e.target.closest("#composer")) closeMenu();
});
document.addEventListener("keydown", e => {
  if (!state || document.querySelector("dialog[open]")) return;
  if (e.altKey && !e.ctrlKey && !e.metaKey && !e.shiftKey && e.code === "KeyN" && !e.isComposing) {
    e.preventDefault();
    settings(false);
    create();
    return;
  }
  if (e.key !== "Escape") return;
  if (!$("suggestions").hidden) closeMenu();
  else if (!$("settings").hidden) settings(false);
  else if (!$("agentPane").hidden) dismissAgent();
  else if (!$("files").hidden) files(false);
  else left(false);
});

connect({
  frame, clear, status, timing,
  start() {
    status("start");
    left(desktop.matches);
    composer();
  }
});
