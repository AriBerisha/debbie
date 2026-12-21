import { $, label, show, toast } from "./dom.js";
import { action } from "./client.js";

const dialog = $("tuning");
const number = n => n.toLocaleString("en-US");
const percent = (used, total) => Math.round(100 * used / total);
// Match the terminal's whole percentage for the current conversation.
const usagePercent = (used, total) => total ? Math.floor(100 * used / total) : 0;
const cap = window => window ? Math.floor(window * .85) : 2147483647;
const round = n => n >= 10000 ? Math.round(n / 1000) * 1000 : Math.floor(n);
const efforts = {
  default: ["Model default", "Let the model choose how much to reason."],
  none: ["None", "Request a direct answer without extra reasoning."],
  minimal: ["Minimal", "Use as little reasoning as possible."],
  low: ["Low", "Spend less time on straightforward tasks."],
  medium: ["Medium", "Balance response time and reasoning."],
  high: ["High", "Allow more time for difficult problems."],
  xhigh: ["Extra high", "Spend more time working through complex steps."],
  max: ["Max", "Use the model’s highest reasoning level."],
  ultraworkflow: ["UltraWorkflow", "Encourage parallel work across subagents."]
};

let state, edit;
const tokens = n => number(n) + " tokens";
const display = (id, n) => n ? number(n) : id === "window" ? "Unset" : "Off";

// Use the terminal's recommended shares and rounding, leaving at least
// 15% of a known window for the summary. Exact entries keep their precision.
function suggested(window) {
  if (!window) return 180000;
  return Math.min(cap(window), Math.max(1000, round(Math.floor(window * (window < 32768 ? .7 : .8)))));
}

function compactSteps(window, initial) {
  const steps = window ? [25, 40, 50, 60, 70, 80].map(p => round(Math.floor(window * p / 100)))
    : [50000, 100000, 150000, 180000, 250000, 400000, 600000, 800000];
  steps.push(suggested(window), 180000);
  if (window) steps.push(cap(window));
  if (initial) steps.push(initial);
  return [0, ...new Set(steps.map(n => Math.min(cap(window), Math.max(1000, n))).sort((a, b) => a - b))];
}

export function updateTuning(next) {
  const previous = state;
  state = next;
  if (!state) {
    dialog.close();
    edit = null;
    for (const id of ["tuningModel", "tuningLocal", "windowHint", "compactHint", "compactToggle", "effortValue", "effortHint", "windowMax", "tuningNotice"]) $(id).textContent = "";
    for (const field of dialog.querySelectorAll("input")) {
      field.value = "";
      field.removeAttribute("aria-valuetext");
      field.removeAttribute("aria-invalid");
      if (field.type === "range") {
        field.removeAttribute("max");
        field.parentElement.style.cssText = "";
      }
    }
    $("contextToggle").removeAttribute("aria-label");
    $("contextToggle").removeAttribute("title");
    $("contextToggle").style.removeProperty("--used");
    return;
  }
  const { used, id } = state.tuning;
  const pct = usagePercent(used, state.window);
  const summary = used && state.window ? pct + "% context used" :
    state.window ? number(state.window) + " context" : "Set context";
  const details = state.usage.split(" · ").filter(part => part && !part.startsWith("ctx "));
  $("usage").textContent = [summary, ...details].join(" · ");
  label($("contextToggle"), "Context & effort · " + $("usage").textContent + (state.effort ? " · " + state.effort : ""));
  $("contextToggle").style.setProperty("--used", Math.min(100, pct) + "%");
  if (!edit || !dialog.open) return;
  if (state.session !== edit.session || id !== edit.id) {
    const saving = edit.saving;
    dialog.close();
    if (!saving && state.session === edit.session) toast("Settings changed at the terminal. Reopen to see the latest values.");
  } else if (previous?.tuning?.used !== used) {
    draw();
  } else {
    validate();
  }
}

export function openTuning(focus) {
  if (!state?.tuning || dialog.open) return;
  toast("");
  const { tuning, session, window, model } = state;
  const windows = [...tuning.windows];
  if (!windows.includes(window)) windows.push(window);
  windows.sort((a, b) => a - b);
  edit = {
    session, id: tuning.id, window, compact: tuning.compactAt, effort: state.effort || "default",
    windows, compactSteps: compactSteps(window, tuning.compactAt), ratio: null, saving: false
  };
  const title = state.sessions.find(s => s.id === session).title;
  $("tuningModel").textContent = title + " · " + model;
  $("tuningLocal").textContent = "· This session only";
  for (const field of dialog.querySelectorAll("input")) field.removeAttribute("aria-invalid");
  dialog.showModal();
  draw();
  dialog.querySelector(".tuning-body").scrollTop = 0;
  $(focus + "Slider").focus();
}
dialog.onclose = () => { if (!dialog.open) edit = null; };

// The range index is a position among model-specific stops. Token counts
// stay in the draft, including exact values between the stops.
function rail(id, steps, value, text) {
  const el = $(id + "Slider");
  let pos = steps.indexOf(value);
  if (pos < 0) pos = steps.reduce((best, n, i) =>
    Math.abs(n - value) < Math.abs(steps[best] - value) ? i : best, 0);
  el.max = Math.max(steps.length - 1, 1);
  el.disabled = steps.length < 2;
  el.value = pos;
  el.setAttribute("aria-valuetext", text);
  el.parentElement.style.setProperty("--fill", 100 * pos / el.max + "%");
  el.parentElement.style.setProperty("--steps", el.max);
}

function draw() {
  const { window, compact, effort } = edit;
  const { levels, limit, used } = state.tuning;
  for (const id of ["window", "compact"]) {
    const field = $(id + "Tokens");
    if (field !== document.activeElement && !field.hasAttribute("aria-invalid")) field.value = display(id, edit[id]);
    field.parentElement.classList.toggle("empty", !edit[id] && field !== document.activeElement);
  }
  rail("window", edit.windows, window, window ? tokens(window) : "Unset");
  rail("compact", edit.compactSteps, compact, compact ? tokens(compact) : "Off");
  rail("effort", levels, effort, efforts[effort][0]);
  $("windowHint").textContent = used ? "About " + tokens(used) + " in use" +
    (window ? " · " + usagePercent(used, window) + "%" : "") :
    (limit ? "No messages in context yet" : "Match the window configured on your server.");
  $("windowMax").textContent = limit ? number(limit) + " max" : "";
  show($("windowMax"), limit > 0);
  $("compactHint").textContent = !compact ? "Use /compact to summarize manually." :
    window ? "Summarize at " + percent(compact, window) + "% of the window." : "Summarize when the threshold is reached.";
  $("compactToggle").textContent = compact ? "Turn off" : "Turn on";
  $("effortValue").textContent = efforts[effort][0];
  $("effortHint").textContent = efforts[effort][1];
  validate();
}

function changes() {
  const result = {};
  if (edit.window !== state.window) result.window = edit.window;
  // The old threshold may have been capped by the previous window.
  // Send the previewed value even if its effective count looks unchanged.
  if (edit.window !== state.window || edit.compact !== state.tuning.compactAt) {
    result.autoCompact = edit.compact ? Math.max(1000, edit.compact) : 0;
  }
  if (edit.effort !== (state.effort || "default")) result.effort = edit.effort;
  return result;
}

function validate() {
  const { window, compact } = edit;
  const { limit, used } = state.tuning;
  let error = "";
  if ($("windowTokens").hasAttribute("aria-invalid")) error = "Enter at least 1,024 tokens, for example 32k.";
  else if (limit && window > limit && window !== state.window) error = "The provider accepts up to " + tokens(limit) + ".";
  else if ($("compactTokens").hasAttribute("aria-invalid")) error = cap(window) < 1000 ?
    "Enter " + tokens(cap(window)) + " or choose Off." : "Enter at least 1,000 tokens or choose Off.";
  else if (compact > cap(window)) error = "Leave room for the summary. The maximum is " + tokens(cap(window)) + ".";
  else if (state.turn || state.pending) error = "You can apply changes when this turn finishes.";
  else if (state.sessions.find(s => s.id === state.session).workers) error = "Wait for this session’s subagents to finish.";
  $("applyTuning").disabled = !!error || edit.saving || !Object.keys(changes()).length;
  const warning = window && used >= window ? "The conversation already fills this window." :
    compact && used >= compact ? "This conversation is already past the auto-compact threshold." : "";
  $("tuningNotice").textContent = error || warning;
  show($("tuningNotice"), !!(error || warning));
}

function changeWindow(window) {
  edit.window = window;
  edit.compactSteps = compactSteps(window, window === state.window ? state.tuning.compactAt : 0);
  if (edit.compact) {
    if (edit.ratio != null && window) edit.compact = Math.min(cap(window), Math.max(1000, Math.round(edit.ratio * window)));
    else edit.compact = window === state.window ? state.tuning.compactAt : suggested(window);
  }
}

function changeCompact(n) {
  edit.compact = n;
  edit.ratio = edit.window && n ? n / edit.window : null;
}

$("windowSlider").oninput = e => {
  $("windowTokens").removeAttribute("aria-invalid");
  changeWindow(edit.windows[e.target.value]);
  draw();
};
$("compactSlider").oninput = e => {
  $("compactTokens").removeAttribute("aria-invalid");
  changeCompact(edit.compactSteps[e.target.value]);
  draw();
};
$("effortSlider").oninput = e => {
  edit.effort = state.tuning.levels[e.target.value];
  draw();
};
$("windowMax").onclick = () => {
  $("windowTokens").removeAttribute("aria-invalid");
  changeWindow(state.tuning.limit);
  draw();
};
$("compactToggle").onclick = () => {
  $("compactTokens").removeAttribute("aria-invalid");
  changeCompact(edit.compact ? 0 : suggested(edit.window));
  draw();
};
$("recommend").onclick = () => {
  $("windowTokens").removeAttribute("aria-invalid");
  $("compactTokens").removeAttribute("aria-invalid");
  edit.ratio = null;
  changeWindow(state.tuning.limit || state.window || 32768);
  edit.compact = suggested(edit.window);
  edit.effort = "default";
  draw();
};

for (const id of ["window", "compact"]) {
  const field = $(id + "Tokens");
  field.onfocus = () => {
    if (!field.hasAttribute("aria-invalid")) field.value = edit[id] || "";
    field.parentElement.classList.remove("empty");
    field.select();
  };
  field.oninput = () => {
    const value = field.value.trim().toLowerCase().replaceAll(",", "");
    const match = /^(\d+(?:\.\d+)?)([km]?)$/.exec(value);
    const n = match ? Math.floor(Number(match[1]) * ({ k: 1000, m: 1000000 }[match[2]] || 1)) :
      value === "off" ? 0 : NaN;
    if (n <= 2147483647 && (id === "window" ? n >= 1024 : n === 0 || n >= Math.min(1000, cap(edit.window)))) {
      field.removeAttribute("aria-invalid");
      if (id === "window") changeWindow(n);
      else changeCompact(n);
    } else field.setAttribute("aria-invalid", "true");
    draw();
  };
  field.onblur = () => {
    if (!edit || field.hasAttribute("aria-invalid")) return;
    field.value = display(id, edit[id]);
    field.parentElement.classList.toggle("empty", !edit[id]);
  };
}

$("tuningForm").onsubmit = async e => {
  e.preventDefault();
  if (!edit || $("applyTuning").disabled) return;
  const pending = edit;
  pending.saving = true;
  validate();
  const ok = await action(pending.session, "tune", { id: pending.id, ...changes() });
  if (ok && state?.session === pending.session) {
    if (edit === pending) dialog.close();
    toast("Session settings updated");
  } else if (edit === pending) {
    pending.saving = false;
    validate();
  }
};
