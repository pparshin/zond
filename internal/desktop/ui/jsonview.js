// Lightweight zero-dependency JSON renderer with syntax highlighting,
// collapsible objects/arrays, search highlighting, and exact big-number preservation.
// Parses directly into lossless token AST (numbers kept as raw strings, never JS Number).
// All text is inserted via textContent so untrusted API responses can never trigger XSS.

function tokenizeJSON(src) {
  const tokens = [];
  let i = 0;
  const n = src.length;
  while (i < n) {
    const ch = src[i];
    if (ch === " " || ch === "\t" || ch === "\r" || ch === "\n") {
      i++;
      continue;
    }
    if ("{}[]:,".includes(ch)) {
      tokens.push({ type: "punct", value: ch });
      i++;
      continue;
    }
    if (ch === '"') {
      let j = i + 1;
      let esc = false;
      while (j < n) {
        if (esc) {
          esc = false;
        } else if (src[j] === "\\") {
          esc = true;
        } else if (src[j] === '"') {
          break;
        }
        j++;
      }
      tokens.push({ type: "string", value: src.slice(i, j + 1) });
      i = j + 1;
      continue;
    }
    if (ch === "-" || (ch >= "0" && ch <= "9")) {
      let j = i + 1;
      while (j < n && /[0-9eE+\-.]/.test(src[j])) j++;
      tokens.push({ type: "number", value: src.slice(i, j) });
      i = j;
      continue;
    }
    if (src.startsWith("true", i)) {
      tokens.push({ type: "bool", value: "true" });
      i += 4;
      continue;
    }
    if (src.startsWith("false", i)) {
      tokens.push({ type: "bool", value: "false" });
      i += 5;
      continue;
    }
    if (src.startsWith("null", i)) {
      tokens.push({ type: "null", value: "null" });
      i += 4;
      continue;
    }
    throw new Error("Unexpected JSON token at " + i);
  }
  return tokens;
}

function parseAST(tokens) {
  let pos = 0;
  function parseValue(depth) {
    if (depth > 64) throw new Error("JSON nesting too deep");
    const tok = tokens[pos];
    if (!tok) throw new Error("Unexpected end of JSON");
    if (tok.type === "punct" && tok.value === "{") {
      pos++;
      const entries = [];
      if (tokens[pos]?.value === "}") {
        pos++;
        return { kind: "object", entries };
      }
      while (pos < tokens.length) {
        const keyTok = tokens[pos++];
        if (!keyTok || keyTok.type !== "string") throw new Error("Expected string key");
        if (tokens[pos++]?.value !== ":") throw new Error("Expected ':'");
        const val = parseValue(depth + 1);
        entries.push({ key: keyTok.value, value: val });
        const sep = tokens[pos]?.value;
        if (sep === ",") { pos++; continue; }
        if (sep === "}") { pos++; break; }
        throw new Error("Expected ',' or '}'");
      }
      return { kind: "object", entries };
    }
    if (tok.type === "punct" && tok.value === "[") {
      pos++;
      const items = [];
      if (tokens[pos]?.value === "]") {
        pos++;
        return { kind: "array", items };
      }
      while (pos < tokens.length) {
        items.push(parseValue(depth + 1));
        const sep = tokens[pos]?.value;
        if (sep === ",") { pos++; continue; }
        if (sep === "]") { pos++; break; }
        throw new Error("Expected ',' or ']'");
      }
      return { kind: "array", items };
    }
    pos++;
    return { kind: "primitive", type: tok.type, raw: tok.value };
  }
  return parseValue(0);
}

function appendSpan(parent, text, cls) {
  const span = document.createElement("span");
  if (cls) span.className = cls;
  span.textContent = text;
  parent.appendChild(span);
}

function setNodeCollapsed(wrap, collapsed) {
  const children = wrap.querySelector(":scope > .json-node");
  if (!children) return;
  const closeEl = wrap.querySelector(":scope > .json-close");
  const summaryEl = wrap.querySelector(":scope > .json-summary");
  const toggle = wrap.querySelector(":scope > .json-toggle");
  children.classList.toggle("hidden", collapsed);
  if (closeEl) closeEl.classList.toggle("hidden", collapsed);
  if (summaryEl) summaryEl.classList.toggle("hidden", !collapsed);
  if (toggle) toggle.textContent = collapsed ? "▸" : "▾";
}

function renderNode(node, comma) {
  if (node.kind === "primitive") {
    const frag = document.createDocumentFragment();
    const cls = node.type === "string" ? "json-str"
      : node.type === "number" ? "json-num"
      : node.type === "bool" ? "json-bool" : "json-null";
    appendSpan(frag, node.raw, cls);
    if (comma) frag.appendChild(document.createTextNode(","));
    return frag;
  }

  const isObj = node.kind === "object";
  const count = isObj ? node.entries.length : node.items.length;
  const openChar = isObj ? "{" : "[";
  const closeChar = isObj ? "}" : "]";

  if (count === 0) {
    const span = document.createElement("span");
    span.textContent = openChar + closeChar + (comma ? "," : "");
    return span;
  }

  const wrap = document.createElement("span");
  const toggle = document.createElement("span");
  toggle.className = "json-toggle";
  toggle.textContent = "▾";

  const openEl = document.createElement("span");
  openEl.textContent = openChar;

  const summaryEl = document.createElement("span");
  summaryEl.className = "json-summary muted hidden";
  summaryEl.textContent = ` … ${count} ${closeChar}` + (comma ? "," : "");

  const children = document.createElement("div");
  children.className = "json-node";

  if (isObj) {
    node.entries.forEach((entry, idx) => {
      const line = document.createElement("div");
      appendSpan(line, entry.key, "json-key");
      line.appendChild(document.createTextNode(": "));
      line.appendChild(renderNode(entry.value, idx < count - 1));
      children.appendChild(line);
    });
  } else {
    node.items.forEach((item, idx) => {
      const line = document.createElement("div");
      line.appendChild(renderNode(item, idx < count - 1));
      children.appendChild(line);
    });
  }

  const closeEl = document.createElement("span");
  closeEl.className = "json-close";
  closeEl.textContent = closeChar + (comma ? "," : "");

  toggle.addEventListener("click", () => {
    setNodeCollapsed(wrap, !children.classList.contains("hidden"));
  });

  wrap.appendChild(toggle);
  wrap.appendChild(openEl);
  wrap.appendChild(summaryEl);
  wrap.appendChild(children);
  wrap.appendChild(closeEl);
  return wrap;
}

/** Expands any collapsed JSON ancestor nodes containing el up to stopAt. */
export function expandToElement(el, stopAt) {
  let node = el?.parentElement;
  while (node && node !== stopAt) {
    if (node.classList.contains("json-node") && node.classList.contains("hidden")) {
      const wrap = node.parentElement;
      if (wrap) setNodeCollapsed(wrap, false);
    }
    node = node.parentElement;
  }
}

/** Removes all search highlight <mark> elements under roots and restores original text nodes. */
export function clearHighlights(roots) {
  const parents = new Set();
  for (const root of roots) {
    if (!root) continue;
    const marks = root.querySelectorAll("mark.json-match");
    for (const mark of marks) {
      const parent = mark.parentNode;
      if (!parent) continue;
      parent.replaceChild(document.createTextNode(mark.textContent || ""), mark);
      parents.add(parent);
    }
  }
  for (const parent of parents) parent.normalize();
}

/**
 * Highlights case-insensitive occurrences of query in text nodes under roots.
 * Skips JSON collapse chrome (.json-toggle, .json-summary) and caps DOM marks to keep large responses responsive.
 */
export function highlightMatches(roots, query, { maxMarks = 2000 } = {}) {
  clearHighlights(roots);
  if (!query) return { marks: [], totalCount: 0, truncated: false };

  const q = query.toLowerCase();
  const qLen = q.length;
  const toReplace = [];
  let totalCount = 0;
  let markedCount = 0;

  for (const root of roots) {
    if (!root) continue;
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    let node;
    while ((node = walker.nextNode())) {
      const parent = node.parentElement;
      if (!parent || parent.classList.contains("json-toggle") || parent.classList.contains("json-summary")) {
        continue;
      }
      const text = node.nodeValue;
      if (!text || text.length < qLen) continue;
      const lower = text.toLowerCase();
      let found = lower.indexOf(q, 0);
      if (found === -1) continue;

      const offsets = [];
      while (found !== -1) {
        totalCount++;
        if (markedCount < maxMarks) {
          offsets.push(found);
          markedCount++;
        }
        found = lower.indexOf(q, found + qLen);
      }
      if (offsets.length > 0) {
        toReplace.push({ node, text, offsets });
      }
    }
  }

  const marks = [];
  for (const { node, text, offsets } of toReplace) {
    if (!node.parentNode) continue;
    const frag = document.createDocumentFragment();
    let idx = 0;
    for (const pos of offsets) {
      if (pos > idx) frag.appendChild(document.createTextNode(text.slice(idx, pos)));
      const mark = document.createElement("mark");
      mark.className = "json-match";
      mark.textContent = text.slice(pos, pos + qLen);
      frag.appendChild(mark);
      marks.push(mark);
      idx = pos + qLen;
    }
    if (idx < text.length) frag.appendChild(document.createTextNode(text.slice(idx)));
    node.parentNode.replaceChild(frag, node);
  }

  return { marks, totalCount, truncated: totalCount > maxMarks };
}

/**
 * Renders formatted JSON into container with syntax highlighting, collapsible nodes, and optional search.
 * Falls back safely to plain textContent if the document is truncated or too large.
 */
export function renderJSONView(container, jsonText, query = "") {
  container.textContent = "";
  if (!jsonText) return { marks: [], totalCount: 0, truncated: false };
  if (jsonText.length > 512 * 1024) {
    const pre = document.createElement("pre");
    pre.className = "code-out";
    pre.textContent = jsonText;
    container.appendChild(pre);
  } else {
    try {
      const ast = parseAST(tokenizeJSON(jsonText));
      container.appendChild(renderNode(ast, false));
    } catch (_) {
      const pre = document.createElement("pre");
      pre.className = "code-out";
      pre.textContent = jsonText;
      container.appendChild(pre);
    }
  }
  return query ? highlightMatches([container], query) : { marks: [], totalCount: 0, truncated: false };
}
