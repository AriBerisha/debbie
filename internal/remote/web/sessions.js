import { $, all, show, node, icon, button, square, toast, basename, join, crumbs } from "./dom.js";
import { action, request } from "./client.js";
import { Transcript } from "./messages.js";

let state, layout, previousNav, previousAgent, modelKey, pickingNew;
let selectedFolder, folderParent, selectedModel, loadingFolders, searchDelay;
const agentLog = new Transcript("agentLog", "agentLog", inspect);
export const current = () => state?.sessions.find(s => s.id === state.session);

function inspect(agent) {
  if (!state) return;
  if (state.agent === agent) layout.right("agentPane");
  else action(state.session, "inspect", { agent });
}

export function dismissAgent() {
  if (state?.agent) action(state.session, "inspect", { agent: 0 });
  layout.right("");
}

export function confirmAction(title, text, verb, submit) {
  $("confirmTitle").textContent = title;
  $("confirmText").textContent = text;
  $("confirmNow").textContent = verb;
  $("confirmNow").onclick = async () => {
    $("confirmNow").disabled = true;
    try {
      if (await submit()) $("confirm").close();
    } finally {
      $("confirmNow").disabled = false;
    }
  };
  $("confirm").showModal();
}

function manage() {
  const item = current();
  if (!item) return;
  const path = join(state.project, item.folder);
  $("manageText").textContent = path + " · " + item.model;
  $("nameEdit").value = item.title;
  show($("endSession"), !item.terminal);
  $("endSession").onclick = () => {
    confirmAction("Close “" + item.title + "”?", "This stops the turn and its subagents. Other Cozy sessions keep running. Files and saved history stay on disk.",
      "Close session", () => action(item.id, "close"));
  };
  $("manageForm").onsubmit = async e => {
    e.preventDefault();
    if (await action(item.id, "rename", { text: $("nameEdit").value.trim() })) $("manage").close();
  };
  $("manage").showModal();
}

function marker(status) {
  const names = { done: "check", working: "working", queued: "clock", waiting: "waiting", stopped: "stop" };
  return names[status] ? icon(names[status], "marker " + status) : null;
}

const collapsed = new Set();
function subagents() {
  const session = state.session;
  const group = node("div", "branch-list");
  group.id = "sessionAgents";
  group.hidden = collapsed.has(session);
  const toggle = button("sub-label", () => {
    group.hidden = !group.hidden;
    if (group.hidden) collapsed.add(session);
    else collapsed.delete(session);
    toggle.setAttribute("aria-expanded", String(!group.hidden));
  }, icon("branch"), "Subagents", node("span", "", state.agents.length), icon("angle", "caret"));
  toggle.setAttribute("aria-expanded", String(!group.hidden));
  toggle.setAttribute("aria-controls", group.id);
  for (const agent of state.agents) {
    const row = button("agent-row", () => inspect(agent.id), marker(agent.status),
      node("span", "", agent.name), icon("chevron", "caret"));
    row.setAttribute("aria-current", String(agent.id === state.agent));
    row.title = agent.name + " · " + agent.status;
    row.setAttribute("aria-label", row.title);
    group.append(row);
  }
  return node("div", "subtree", toggle, group);
}

function nav() {
  // Tool counts can change rapidly. Only rebuild for changes to the tree itself.
  const key = JSON.stringify([state.session, state.sessions, state.agents?.map(a => [a.id, a.name, a.status]), state.agent]);
  if (key === previousNav) return;
  previousNav = key;
  const list = $("sessionList");
  const rows = document.createDocumentFragment();
  let alert = false;
  const selected = state.session;
  for (const item of state.sessions) {
    const here = item.id === selected;
    const source = item.terminal ? "Terminal" : basename(item.folder) || state.project;
    const place = item.title === source ? (item.terminal ? state.project : item.model) : source;
    const status = { waiting: "Needs approval", working: "Working", idle: "" }[item.status];
    const meta = node("small", "", node("span", "session-place", place));
    if (status) meta.append(node("span", "session-status " + item.status, marker(item.status), status));
    const open = button("session-open", async () => {
      if (here || await action(selected, "switch", { id: item.id })) layout.hideDrawer();
    }, icon(item.terminal ? "console" : "folder"), node("span", "", node("b", "", item.title), meta));
    open.title = join(state.project, item.folder) + " · " + item.model;
    open.setAttribute("aria-current", String(here));
    const head = node("div", "session-head", open);
    if (here) head.append(square("menu", "Manage session", manage));
    const section = node("section", here ? "session current" : "session", head);
    if (here && state.agents?.length) section.append(subagents());
    rows.append(section);
    if (item.status === "waiting" && !here) alert = true;
  }
  list.replaceChildren(rows);
  show($("sessionsToggle").querySelector("i"), alert);
  $("sessionsToggle").setAttribute("aria-label", alert ? "Cozy sessions, approval needed" : "Cozy sessions");
  const full = state.sessions.length >= state.limit;
  $("newSession").disabled = full;
  $("newSession").title = full ? "Close a session to start another" : "New Cozy session";
  $("sessionCount").textContent = state.sessions.length + " / " + state.limit;
  $("sessionCount").title = state.sessions.length + " of " + state.limit + " Cozy sessions open";
}

function elapsed() {
  const info = $("agentTime");
  if (!info) return;
  const seconds = Math.max(0, Math.floor((Date.now() - Number(info.dataset.start)) / 1000));
  info.textContent = seconds < 60 ? seconds + "s" : Math.floor(seconds / 60) + "m " + seconds % 60 + "s";
}

function agentPanel(changed) {
  const a = state.agents?.find(a => a.id === state.agent);
  if (changed) {
    agentLog.clear();
    $("agentInput").value = "";
    if (a) layout.right("agentPane");
    else if (!$("agentPane").hidden) layout.right("");
  }
  if (!a) {
    previousAgent = "";
    $("agentInfo").replaceChildren();
    return;
  }
  // Keep keyboard focus on the subagent controls while tool counts change.
  const key = JSON.stringify([a.id, a.name, a.status, a.started, a.full, state.agentTruncated]);
  if (previousAgent !== key) {
    previousAgent = key;
    const status = { working: "Running", queued: "Queued", waiting: "Needs approval", done: "Done", stopped: "Stopped" }[a.status];
    const meta = node("div", "agent-meta", marker(a.status), status);
    if (a.started && a.status === "working") {
      const time = node("span");
      time.id = "agentTime";
      time.dataset.start = a.started;
      meta.append(time);
    }
    meta.append(node("span", "access", icon(a.full ? "edit" : "eye"), a.full ? "Full access" : "Read-only"));
    const info = $("agentInfo");
    const heading = node("div", "agent-heading", node("h3", "", a.name));
    info.replaceChildren(heading, meta);
    elapsed();
    const id = state.session;
    if (a.status === "waiting") {
      info.append(button("quiet", () => {
        layout.hideDrawer();
        $("pending").querySelector("button")?.focus();
      }, "Review request"));
    }
    if (a.status !== "done" && a.status !== "stopped") {
      const stop = button("", () => action(id, "agentStop", { agent: a.id }), icon("stop"), "Stop");
      stop.id = "agentStop";
      stop.setAttribute("aria-label", "Stop subagent");
      heading.append(stop);
    }
    if (state.agentTruncated) info.append(node("small", "", "Showing recent messages."));
  }
  agentLog.render(state.agentKeep, state.agentMessages, state.agentExtend);
}

export function renderSessions(next, panes) {
  const changed = state?.session !== next.session || state?.agent !== next.agent;
  state = next;
  layout = panes;
  nav();
  agentPanel(changed);
  if ($("chooseModel").open) displayModels();
}

export function resetSessions(openSessions) {
  state = previousNav = previousAgent = null;
  for (const id of collapsed) if (!openSessions?.some(s => s.id === id)) collapsed.delete(id);
  $("newSession").disabled = true;
  agentLog.clear();
  $("sessionList").replaceChildren();
  $("sessionCount").removeAttribute("title");
  $("sessionsToggle").setAttribute("aria-label", "Cozy sessions");
  show($("sessionsToggle").querySelector("i"), false);
  $("agentInfo").replaceChildren();
  $("agentInput").value = "";
  clearTimeout(searchDelay);
  loadingFolders?.abort();
  for (const sheet of all("dialog[open]")) sheet.close();
  selectedFolder = selectedModel = folderParent = modelKey = "";
  for (const id of ["nameEdit","sessionName","folderFilter","modelFilter"]) $(id).value = "";
  $("sessionName").placeholder = "";
  for (const id of ["sessionCount","manageText","folders","folderTrail","scope","confirmTitle","confirmText","modelOptions","modelsText"]) $(id).replaceChildren();
  $("newModel").querySelector("span").textContent = "";
  $("manageForm").onsubmit = $("endSession").onclick = $("confirmNow").onclick = null;
}

function chooseFolder(path) {
  selectedFolder = path;
  for (const row of all(".folder-option")) {
    const on = row.dataset.path === path;
    row.classList.toggle("active", on);
    row.firstElementChild.setAttribute("aria-pressed", String(on));
  }
  const place = join(state.project, path);
  $("scope").replaceChildren("Files and tools start in ", node("strong", "", place),
    ". Approved shell commands can access other folders.");
  $("sessionName").placeholder = basename(path) || "New session";
}

async function folders(dir, filtering = false) {
  loadingFolders?.abort();
  const controller = new AbortController();
  loadingFolders = controller;
  folderParent = dir;
  if (!filtering) {
    $("folderFilter").value = "";
    chooseFolder(dir);
  }
  crumbs($("folderTrail"), state.project, dir, folders);
  const target = $("folders");
  target.replaceChildren(node("p", "hint", "Loading folders…"));
  $("createNow").disabled = true;
  const query = new URLSearchParams({ session: state.session, path: dir, q: $("folderFilter").value });
  try {
    const result = await request("folders?" + query, null, controller.signal);
    const data = await result.json();
    if (controller.signal.aborted || !state) return;
    const list = document.createDocumentFragment();
    for (const item of data.entries || []) {
      const path = join(dir, item.name);
      const mode = button("file-row dir", () => chooseFolder(path), icon("folder"), node("span", "", item.name), icon("check", "check"));
      const deeper = square("chevron", "Browse " + item.name, () => folders(path));
      const row = node("div", "folder-option", mode, deeper);
      row.dataset.path = path;
      list.append(row);
    }
    if (!list.childElementCount) list.append(node("p", "hint", "No matching subfolders."));
    if (data.truncated) list.append(node("p", "hint", "Use Find to narrow the results."));
    target.replaceChildren(list);
    chooseFolder(selectedFolder);
    $("createNow").disabled = false;
  } catch (err) {
    if (!controller.signal.aborted) target.replaceChildren(node("p", "error", err.message));
  }
}

export function create() {
  if (!state) return;
  if (state.sessions.length >= state.limit) return toast("Close another Cozy session first.");
  $("sessionName").value = "";
  selectedModel = state.sessions[0].model;
  $("newModel").querySelector("span").textContent = selectedModel;
  $("create").showModal();
  show($("folderFilter"), false);
  folders("");
}

export function models(forNew = false) {
  if (!forNew && !current().canSwitch) {
    return toast(state.model + " · Use /model in the terminal to change its model.");
  }
  if (!forNew && (state.turn || state.pending || current().workers)) return toast("Wait for this session’s work to finish before switching models.");
  pickingNew = forNew;
  modelKey = null;
  $("modelsText").textContent = "This choice only affects " + (forNew ? "the new session." : "this session.");
  $("modelFilter").value = "";
  $("chooseModel").showModal();
  displayModels();
  action(state.session, forNew ? "newModels" : "models").then(ok => {
    if (!ok) $("chooseModel").close();
  });
}

function displayModels() {
  const catalog = pickingNew ? state.newModels : state.models;
  const target = $("modelOptions");
  const filter = $("modelFilter").value.trim().toLowerCase();
  const selected = pickingNew ? selectedModel : state.model;
  const key = JSON.stringify([catalog, filter, selected]);
  if (modelKey === key) return;
  modelKey = key;
  target.replaceChildren();
  if (!catalog || catalog.loading) {
    target.append(node("p", "hint", "Getting models from your provider…"));
    return;
  }
  if (catalog.error) target.append(node("p", "hint", catalog.error));
  const names = new Set([pickingNew ? state.sessions[0].model : state.model, ...(catalog.names || [])]);
  const session = state.session;
  for (const name of names) {
    if (!name.toLowerCase().includes(filter)) continue;
    const row = button("file-row", async () => {
      if (pickingNew) {
        selectedModel = name;
        $("newModel").querySelector("span").textContent = name;
      } else if (name !== selected && !await action(session, "model", { text: name })) return;
      $("chooseModel").close();
    }, icon("spark"), node("span", "", name), name === selected ? icon("check", "check") : null);
    row.title = name;
    row.setAttribute("aria-pressed", String(name === selected));
    target.append(row);
  }
  if (!target.childElementCount) target.append(node("p", "hint", "No matching models."));
}

for (const b of all(".dismiss")) b.onclick = () => b.closest("dialog").close();
$("newSession").disabled = true;
$("newSession").onclick = create;
$("sessionDetails").onclick = manage;
$("newModel").onclick = () => models(true);
$("model").onclick = () => { if (state) models(); };
$("modelFilter").oninput = displayModels;
$("findFolder").onclick = () => {
  const field = $("folderFilter");
  show(field, field.hidden);
  if (!field.hidden) field.focus();
  else { field.value = ""; folders(folderParent, true); }
};
$("folderFilter").oninput = () => {
  clearTimeout(searchDelay);
  searchDelay = setTimeout(() => folders(folderParent, true), 140);
};
$("create").onclose = () => {
  if ($("create").open) return;
  loadingFolders?.abort();
  clearTimeout(searchDelay);
};
$("createForm").onsubmit = async e => {
  e.preventDefault();
  if ($("createNow").disabled) return;
  $("createNow").disabled = true;
  const created = await action(state.session, "new", {
    folder: selectedFolder, text: $("sessionName").value.trim(), model: selectedModel
  });
  if (created) {
    $("create").close();
    layout.hideDrawer();
  }
  $("createNow").disabled = false;
};
$("agentForm").onsubmit = async e => {
  e.preventDefault();
  const text = $("agentInput").value.trim();
  if (!text || !state?.agent) return;
  const { session, agent } = state;
  const sent = await action(session, "agentSend", { agent, text });
  if (sent && state?.session === session && state.agent === agent && $("agentInput").value.trim() === text) $("agentInput").value = "";
};
setInterval(elapsed, 1000);
export { inspect };
