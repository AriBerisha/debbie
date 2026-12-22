// User, model, file and command output always arrives as text nodes.
export const $ = id => document.getElementById(id);
export const all = selector => document.querySelectorAll(selector);
export const show = (element, visible) => { element.hidden = !visible; };
export const expanded = (button, open) => button.setAttribute("aria-expanded", String(open));
export const basename = name => name.split("/").pop();
export const join = (dir, name) => dir && name ? dir + "/" + name : dir || name;

export function node(tag, className = "", ...children) {
  const el = document.createElement(tag);
  if (className) el.className = className;
  for (const child of children) if (child != null) el.append(child);
  return el;
}

export function icon(name, extra = "") {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  const use = document.createElementNS(ns, "use");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("class", ("icon " + extra).trim());
  use.setAttribute("href", "#" + name);
  svg.append(use);
  return svg;
}

export function button(className, click, ...children) {
  const b = node("button", className, ...children);
  b.type = "button";
  b.addEventListener("click", click);
  return b;
}

export function label(b, text) {
  b.setAttribute("aria-label", text);
  b.title = text;
  return b;
}

export function square(name, title, click) {
  return label(button("square", click, icon(name)), title);
}

let toastTimer;
export function toast(message) {
  const el = $("toast");
  const dialogs = all("dialog[open]");
  const host = dialogs[dialogs.length - 1] || document.body;
  if (el.parentElement !== host) host.append(el);
  clearTimeout(toastTimer);
  show(el, Boolean(message));
  el.textContent = message || "";
  if (message) toastTimer = setTimeout(() => toast(""), 3800);
}

export async function copy(text) {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      const area = node("textarea");
      area.className = "sr";
      area.value = text;
      (document.querySelector("dialog[open]") || document.body).append(area);
      area.select();
      const ok = document.execCommand("copy");
      area.remove();
      if (!ok) throw new Error();
    }
    toast("Copied");
  } catch {
    toast("Select the text and use your device’s Copy command.");
  }
}

// What this browser keeps for this address alone: the session, until it is
// over, and the look the user picked. One set to keep nothing still works,
// until the page is loaded again.
export const kept = {
  get(name) {
    try { return localStorage.getItem("debbie-" + name) || ""; } catch { return ""; }
  },
  set(name, value) {
    try {
      if (value) localStorage.setItem("debbie-" + name, value);
      else localStorage.removeItem("debbie-" + name);
    } catch {}
  }
};

export function theme(name, picked = false) {
  const choice = ["cozy", "dark", "plain"].includes(name) ? name : "cozy";
  document.documentElement.dataset.theme = choice;
  if (picked) kept.set("theme", choice);
  document.querySelector('meta[name="theme-color"]').content =
    { cozy: "#d3e8e3", dark: "#102d29", plain: "#ffffff" }[choice];
  for (const b of all("[data-pick]")) {
    b.setAttribute("aria-pressed", String(b.dataset.pick === choice));
  }
}

export function crumbs(container, root, dir, visit) {
  const part = (name, path) => button("", () => visit(path), name);
  const top = part(root, "");
  top.prepend(icon("folder"));
  container.replaceChildren(top);
  let path = "";
  for (const name of dir.split("/").filter(Boolean)) {
    path = join(path, name);
    container.append(icon("chevron"), part(name, path));
  }
  container.scrollLeft = container.scrollWidth;
}

export function size(bytes) {
  if (bytes < 1024) return bytes + " B";
  if (bytes < 1024 * 1024) return Number((bytes / 1024).toFixed(1)) + " KiB";
  return Number((bytes / 1048576).toFixed(1)) + " MiB";
}

export const tail = el => el.scrollHeight - el.scrollTop - el.clientHeight < 84;
export const bottom = el => { el.scrollTop = el.scrollHeight; };
