import { $, show, node, icon, button, square, copy, bottom, tail, toast } from "./dom.js";
import { action } from "./client.js";
import { fileLink, releaseImages, isImage, thumb } from "./files.js";
import { markdown, diff } from "./markdown.js";

function tool(m, inspect, compact) {
  const detail = node("details", "tool");
  const summary = node("summary");
  const name = node("span", "tool-name");
  const file = m.path;
  const glyph = file && isImage(file) ? "picture" : m.agent ? "branch" :
    m.tool === "shell" ? "terminal" : ["edit", "write_file"].includes(m.tool) ? "source" : "file";
  if (file) {
    const verb = { edit: "Edited", write_file: "Wrote", read_file: "Read" }[m.tool] || m.tool;
    name.append(verb + " ", node("b", "", file));
  } else name.textContent = m.text || m.tool;
  summary.title = m.text;
  summary.append(compact && glyph === "picture" ? thumb(file) : icon(glyph), name);
  const stats = m.text.match(/\(\+(\d+) -(\d+)\)$/);
  if (stats) summary.append(node("span", "delta", node("b", "added", "+" + stats[1]), " ", node("b", "removed", "−" + stats[2])));
  summary.append(icon("chevron", "caret"));
  if (m.status === "done") summary.append(icon("check", "end"));
  else if (["waiting", "running"].includes(m.status)) {
    const dot = node("i", "dot " + m.status);
    dot.setAttribute("aria-label", m.status);
    summary.append(dot);
  } else summary.append(node("small", "error", m.status));
  detail.append(summary);
  detail.ontoggle = () => {
    if (!detail.open || detail.children.length > 1) return;
    if (m.text) detail.append(node("div", "raw", m.text));
    if (m.preview) detail.append(diff(m.preview));
    if (m.detail) detail.append(node("div", "raw", m.detail));
    if (m.output) detail.append(node("pre", "", m.output));
    if (file) detail.append(fileLink(file, "Open " + file));
    if (m.agent) detail.append(button("quiet", () => inspect(m.agent), icon("branch"), "View subagent"));
  };
  const row = node("div", "message tool-row", detail);
  if (!compact && file && isImage(file)) row.append(fileLink(file, file, true));
  return row;
}

function message(m, byline, inspect, compact) {
  if (m.kind === "tool") return tool(m, inspect, compact);
  if (m.kind === "user") {
    const el = node("div", "message user", m.text);
    if (m.detail) el.append(node("small", "attached-note", m.detail));
    return el;
  }
  if (m.kind === "assistant") {
    const el = node("div", "message assistant");
    if (byline) el.append(node("div", "byline", icon("spark"), "Debbie"));
    const copyMessage = square("copy", "Copy reply", () => copy(m.text));
    copyMessage.classList.add("copy-message");
    el.append(markdown(m.text, fileLink), copyMessage);
    return el;
  }
  if (m.kind === "aside") {
    return node("div", "message aside", node("b", "", "Side question"), node("p", "", m.detail), markdown(m.text, fileLink));
  }
  return node("div", "message note", m.text);
}

// Keep the same DOM for each unchanged prefix. A streaming token doesn't
// collapse an earlier tool, re-request its attachments or move a reader.
export class Transcript {
  constructor(name, scroll, inspect) {
    this.view = $(name);
    this.scroll = $(scroll);
    this.inspect = inspect;
    this.items = [];
  }

  clear() {
    releaseImages(this.view);
    this.view.replaceChildren();
    this.items = [];
  }

  render(keep, suffix, extend = false) {
    const follow = !this.items.length || tail(this.scroll);
    suffix ||= [];
    if (extend) {
      if (!suffix.length || this.items[keep]?.id !== suffix[0].id) throw new Error("Snapshot required");
      suffix[0].text = this.items[keep].text + suffix[0].text;
    }
    let from = 0;
    while (from < suffix.length && this.items[keep]?.id === suffix[from].id &&
      JSON.stringify(this.items[keep]) === JSON.stringify(suffix[from])) {
      from++;
      keep++;
    }
    if (keep === this.items.length && from === suffix.length) return;
    const open = new Set();
    while (this.items.length > keep) {
      const last = this.view.lastElementChild;
      const old = this.items.pop();
      if (last.querySelector("details[open]")) open.add(old.id);
      releaseImages(last);
      last.remove();
    }
    let byline = true;
    for (let i = keep - 1; i >= 0; i--) {
      if (this.items[i].kind === "assistant") { byline = false; break; }
      if (this.items[i].kind === "user") break;
    }
    const fragment = document.createDocumentFragment();
    for (let i = from; i < suffix.length; i++) {
      const m = suffix[i];
      const el = message(m, byline, this.inspect, this.view.id === "agentLog");
      if (m.kind === "assistant") byline = false;
      if (m.kind === "user") byline = true;
      if (open.has(m.id) && el.firstElementChild?.tagName === "DETAILS") el.firstElementChild.open = true;
      fragment.append(el);
      this.items.push(m);
    }
    this.view.append(fragment);
    if (follow) bottom(this.scroll);
  }
}

function questions(p, respond, panel, body) {
  const answers = [];
  for (const [i, question] of p.questions.entries()) {
    const field = node("fieldset", "", node("legend", "", question.title));
    const inputs = [];
    const text = node("input", "line-input");
    text.placeholder = "Or type an answer…";
    text.setAttribute("aria-label", "Your own answer");
    text.maxLength = 4096;
    text.autocomplete = "off";
    for (const [j, option] of (question.options || []).entries()) {
      const input = node("input");
      input.type = question.multi ? "checkbox" : "radio";
      input.name = "question-" + i;
      input.value = String(j);
      if (!question.multi) input.onchange = () => { text.value = ""; };
      inputs.push(input);
      field.append(node("label", "", input, node("span", "", option)));
    }
    if (!question.multi) text.oninput = () => { if (text.value) for (const input of inputs) input.checked = false; };
    field.append(text);
    answers.push(() => ({
      selected: inputs.filter(input => input.checked).map(input => Number(input.value)),
      text: text.value.trim()
    }));
    body.append(field);
  }
  const send = () => {
    const values = answers.map(read => read());
    if (values.some(a => !a.selected.length && !a.text)) return toast("Answer each question or skip.");
    respond("answer", { answers: values });
  };
  panel.append(node("div", "actions", button("quiet", () => respond("skip"), "Skip"), button("primary", send, "Send answers")));
}

let pendingID;
export function pending(state) {
  const panel = $("pending");
  const p = state?.pending;
  if (pendingID === p?.id) return;
  pendingID = p?.id;
  panel.replaceChildren();
  show(panel, !!p);
  if (!p) return;
  const respond = async (kind, extra = {}) => {
    const buttons = panel.querySelectorAll("button");
    for (const b of buttons) b.disabled = true;
    if (!await action(state.session, kind, { ...extra, id: p.id })) {
      for (const b of buttons) b.disabled = false;
    }
  };
  const body = node("div", "request-body", node("h3", "", p.title));
  panel.append(body);
  if (p.questions) return questions(p, respond, panel, body);
  if (p.agent) body.append(node("p", "", "Subagent · " + p.agent));
  if (p.outside) body.append(node("p", "error", "Outside the project\n" + p.outside.join("\n")));
  if (p.tainted) body.append(node("p", "error", "Web or MCP content may have influenced this request."));
  if (p.summary) body.append(node("div", "raw", p.summary));
  if (p.preview) body.append(diff(p.preview));
  if (p.localOnly) body.append(node("p", "error", "This request is too long to approve here. Deny it or stop the turn."));
  const note = node("input", "line-input");
  note.placeholder = "Optional note if you deny";
  note.setAttribute("aria-label", note.placeholder);
  note.maxLength = 4096;
  note.autocomplete = "off";
  const explain = button("quiet", () => { show(note, true); note.focus(); show(explain, false); }, "Add note");
  const deny = button("quiet danger", () => respond("deny", { text: note.value }), "Deny");
  const allow = button("primary", () => respond("approve"), "Allow once");
  show(allow, !p.localOnly);
  show(note, false);
  body.append(note);
  panel.append(node("div", "actions", explain, deny, allow));
}
