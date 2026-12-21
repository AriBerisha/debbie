import { icon, button, node, copy } from "./dom.js";

// A small, non-recursive subset for chat. Nothing here creates a node
// from HTML. Image markdown is restricted to the session's file API.
function inline(parent, text, localFile) {
  const syntax = /`([^`\n]{1,1000})`|\*\*([^*\n]{1,2000})\*\*|\*([^*\n]{1,1000})\*|(!?)\[([^\]\n]{0,512})\]\(([^()\n]{1,2048})\)/g;
  let last = 0, count = 0;
  for (const m of text.matchAll(syntax)) {
    if (++count > 400) break;
    parent.append(text.slice(last, m.index));
    if (m[1]) parent.append(node("code", "", m[1]));
    else if (m[2]) parent.append(node("strong", "", m[2]));
    else if (m[3]) parent.append(node("em", "", m[3]));
    else {
      const path = m[6].trim();
      const title = m[5] || path;
      if (/^https?:\/\//i.test(path) && !m[4]) {
        const link = node("a", "", title);
        link.href = path;
        link.title = path;
        link.target = "_blank";
        link.rel = "noreferrer noopener";
        parent.append(link);
      } else if (localFile && !/[:\\?#]|^\/|(^|\/)\.\.($|\/)/.test(path)) {
        const name = path.replace(/^(\.\/)+/, "");
        parent.append(localFile(name, title, Boolean(m[4])));
      } else {
        parent.append(title);
      }
    }
    last = m.index + m[0].length;
  }
  parent.append(text.slice(last));
  return parent;
}

export function diff(text) {
  const pre = node("pre");
  if (text.length > 65000 || text.split("\n", 1201).length > 1200) {
    pre.textContent = text;
    return pre;
  }
  const lines = text.split("\n");
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const color = line[0] === "+" ? "added" : line[0] === "-" ? "removed" : "";
    pre.append(color ? node("span", color, line) : line);
    if (i + 1 < lines.length) pre.append("\n");
  }
  return pre;
}

function codeBlock(lang, text) {
  const copyCode = button("quiet", () => copy(text), icon("copy"), "Copy");
  const caption = node("div", "caption", node("span", "", lang || "Code"), copyCode);
  return node("div", "code", caption, lang === "diff" ? diff(text) : node("pre", "", text));
}

function cells(line) {
  return line.trim().replace(/^\||\|$/g, "").split("|").map(s => s.trim());
}

export function markdown(text, localFile) {
  const out = node("div", "answer");
  const lines = text.split(/\r?\n/);
  const list = /^\s{0,8}([-*+]|\d{1,5}\.)\s+(.+)$/;
  let i = 0, blocks = 0;
  while (i < lines.length) {
    if (++blocks > 1500) {
      out.append(node("div", "raw", lines.slice(i).join("\n")));
      break;
    }
    const line = lines[i++];
    if (!line.trim()) continue;
    const fence = line.match(/^\s{0,3}(`{3,}|~{3,})(.*)$/);
    if (fence) {
      const code = [];
      while (i < lines.length && !lines[i].trimStart().startsWith(fence[1])) code.push(lines[i++]);
      i++;
      out.append(codeBlock(fence[2].trim().slice(0, 40), code.join("\n")));
      continue;
    }
    if (/^\s{0,3}(-{3,}|\*{3,}|_{3,})\s*$/.test(line)) {
      out.append(node("hr"));
      continue;
    }
    const header = line.match(/^(#{1,6})\s+(.+)$/);
    if (header) {
      out.append(inline(node("h" + Math.min(4, header[1].length + 1)), header[2], localFile));
      continue;
    }
    if (line.startsWith("> ")) {
      out.append(inline(node("blockquote"), line.slice(2), localFile));
      continue;
    }
    const bullet = line.match(list);
    if (bullet) {
      const numeric = bullet[1].endsWith(".");
      const group = node(numeric ? "ol" : "ul");
      if (numeric) group.start = parseInt(bullet[1], 10);
      let current = bullet, n = 0;
      do {
        group.append(inline(node("li"), current[2], localFile));
        current = lines[i]?.match(list);
        if (!current || current[1].endsWith(".") !== numeric) break;
        i++;
      } while (++n < 300);
      out.append(group);
      continue;
    }
    if (line.includes("|") && lines[i]?.includes("|") && cells(lines[i]).every(c => /^:?-{3,}:?$/.test(c))) {
      const table = node("table");
      const row = (line, tag) => {
        const tr = node("tr");
        for (const value of cells(line).slice(0, 32)) tr.append(inline(node(tag), value, localFile));
        table.append(tr);
      };
      row(line, "th");
      i++;
      while (i < lines.length && lines[i].includes("|") && table.rows.length < 150) row(lines[i++], "td");
      out.append(node("div", "table", table));
      continue;
    }
    const paragraph = [line];
    while (i < lines.length && lines[i].trim() && !list.test(lines[i]) &&
      !/^(?:#{1,6} |>\s|`{3}|~~~)/.test(lines[i])) paragraph.push(lines[i++]);
    out.append(inline(node("div", "paragraph"), paragraph.join("\n"), localFile));
  }
  return out;
}
