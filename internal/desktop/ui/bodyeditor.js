// Lightweight zero-dependency JSON code editor overlay with:
// - Syntax highlighting (keys, strings, numbers, booleans, null, {{vars}}, errors)
// - Schema-aware diagnostics for gRPC (Protobuf) & OpenAPI:
//   * Mutually exclusive oneof/oneOf group highlighting, conflict detection & 1-click switcher
//   * Deprecated field & enum value highlighting
// - Schema-aware autocomplete for JSON keys, enum/boolean values & {{template}} variables
// - Line numbers & gutter markers
//
// All DOM nodes are built via createElement / textContent (strict CSP, zero innerHTML).

import { icon } from "./icons.js";
import { t } from "./i18n.js";

const MAX_HIGHLIGHT_CHARS = 200_000;

function el(tag, props = {}) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else if (k === "text") node.textContent = v;
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v === true ? "" : String(v));
  }
  return node;
}

/**
 * Computes line/column index from a 0-based character offset using precomputed line starts.
 * @param {number[]} lineStarts
 * @param {number} offset
 */
function lineAtOffset(lineStarts, offset) {
  let lo = 0;
  let hi = lineStarts.length - 1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (lineStarts[mid] <= offset) lo = mid + 1;
    else hi = mid - 1;
  }
  return Math.max(0, hi);
}

/** @param {string} src */
function computeLineStarts(src) {
  const starts = [0];
  for (let i = 0; i < src.length; i++) {
    if (src[i] === "\n") starts.push(i + 1);
  }
  return starts;
}

/**
 * Character-exact tokenizer for JSON with {{template}} variables.
 * Every character in src is covered by exactly one token in order.
 * @param {string} src
 */
export function tokenizeBody(src) {
  const tokens = [];
  const n = src.length;
  let i = 0;

  while (i < n) {
    const ch = src[i];

    // Whitespace (split newlines out or keep contiguous; line renderer splits on \n).
    if (ch === " " || ch === "\t" || ch === "\r" || ch === "\n") {
      let j = i + 1;
      while (j < n) {
        const c = src[j];
        if (c === " " || c === "\t" || c === "\r" || c === "\n") j++;
        else break;
      }
      tokens.push({ type: "ws", start: i, end: j, raw: src.slice(i, j) });
      i = j;
      continue;
    }

    // Template variable outside string: {{var}}
    if (ch === "{" && src[i + 1] === "{") {
      const endIdx = src.indexOf("}}", i + 2);
      if (endIdx >= 0) {
        const end = endIdx + 2;
        tokens.push({ type: "var", start: i, end, raw: src.slice(i, end) });
        i = end;
        continue;
      }
    }

    // Punctuation
    if (ch === "{" || ch === "}" || ch === "[" || ch === "]" || ch === ":" || ch === ",") {
      tokens.push({ type: "punct", start: i, end: i + 1, raw: ch });
      i++;
      continue;
    }

    // String literal
    if (ch === '"') {
      let j = i + 1;
      let esc = false;
      let closed = false;
      while (j < n) {
        const c = src[j];
        if (esc) {
          esc = false;
          j++;
          continue;
        }
        if (c === "\\") {
          esc = true;
          j++;
          continue;
        }
        if (c === '"') {
          closed = true;
          j++;
          break;
        }
        if (c === "\n" || c === "\r") {
          break;
        }
        j++;
      }
      tokens.push({
        type: closed ? "string" : "invalid",
        start: i,
        end: j,
        raw: src.slice(i, j),
      });
      i = j;
      continue;
    }

    // Number
    if (ch === "-" || (ch >= "0" && ch <= "9")) {
      let j = i;
      if (src[j] === "-") j++;
      if (j < n && src[j] === "0") {
        j++;
      } else if (j < n && src[j] >= "1" && src[j] <= "9") {
        while (j < n && src[j] >= "0" && src[j] <= "9") j++;
      } else {
        tokens.push({ type: "invalid", start: i, end: j, raw: src.slice(i, j) });
        i = j;
        continue;
      }
      if (j < n && src[j] === ".") {
        j++;
        const fracStart = j;
        while (j < n && src[j] >= "0" && src[j] <= "9") j++;
        if (j === fracStart) {
          tokens.push({ type: "invalid", start: i, end: j, raw: src.slice(i, j) });
          i = j;
          continue;
        }
      }
      if (j < n && (src[j] === "e" || src[j] === "E")) {
        j++;
        if (j < n && (src[j] === "+" || src[j] === "-")) j++;
        const expStart = j;
        while (j < n && src[j] >= "0" && src[j] <= "9") j++;
        if (j === expStart) {
          tokens.push({ type: "invalid", start: i, end: j, raw: src.slice(i, j) });
          i = j;
          continue;
        }
      }
      tokens.push({ type: "number", start: i, end: j, raw: src.slice(i, j) });
      i = j;
      continue;
    }

    // Keywords: true, false, null
    if (ch >= "a" && ch <= "z") {
      let j = i + 1;
      while (j < n && ((src[j] >= "a" && src[j] <= "z") || (src[j] >= "A" && src[j] <= "Z") || src[j] === "_" || (src[j] >= "0" && src[j] <= "9"))) {
        j++;
      }
      const word = src.slice(i, j);
      if (word === "true" || word === "false") {
        tokens.push({ type: "bool", start: i, end: j, raw: word });
      } else if (word === "null") {
        tokens.push({ type: "null", start: i, end: j, raw: word });
      } else {
        tokens.push({ type: "invalid", start: i, end: j, raw: word });
      }
      i = j;
      continue;
    }

    // Anything else is invalid JSON
    tokens.push({ type: "invalid", start: i, end: i + 1, raw: ch });
    i++;
  }

  return tokens;
}

/**
 * Builds fast lookup tables from a domain.Operation's schema metadata.
 * @param {object|null|undefined} op
 */
export function buildSchemaIndex(op) {
  const aliasMap = new Map();
  const deprecatedFields = new Set();
  const deprecatedEnums = new Map();
  const requiredFields = new Set();
  const enumValues = new Map();
  const oneofByParent = new Map();
  const oneofByFieldPath = new Map();
  const fieldsByParent = new Map();
  const fieldsByPath = new Map();

  if (!op) {
    return {
      aliasMap,
      deprecatedFields,
      deprecatedEnums,
      requiredFields,
      enumValues,
      oneofByParent,
      oneofByFieldPath,
      fieldsByParent,
      fieldsByPath,
      hasSchema: false,
      hasFields: false,
    };
  }

  const protoAliasByPath = new Map();
  if (op.fieldAliases) {
    for (const [k, v] of Object.entries(op.fieldAliases)) {
      aliasMap.set(k, v);
      const dot = k.lastIndexOf(".");
      const parent = dot >= 0 ? k.slice(0, dot) : "";
      const protoName = dot >= 0 ? k.slice(dot + 1) : k;
      const canonicalPath = parent ? `${parent}.${v}` : v;
      if (protoName && protoName !== v) {
        protoAliasByPath.set(canonicalPath, protoName);
      }
    }
  }

  for (const f of op.requiredFields || []) {
    requiredFields.add(f);
  }

  for (const f of op.deprecatedFields || []) {
    deprecatedFields.add(f);
  }

  if (op.enumValues) {
    for (const [path, vals] of Object.entries(op.enumValues)) {
      if (Array.isArray(vals) && vals.length > 0) {
        enumValues.set(path, vals);
      }
    }
  }

  if (op.deprecatedEnums) {
    for (const [path, vals] of Object.entries(op.deprecatedEnums)) {
      if (Array.isArray(vals) && vals.length > 0) {
        deprecatedEnums.set(path, new Set(vals));
      }
    }
  }

  const oneofFieldByPath = new Map();
  for (const g of op.oneofGroups || []) {
    if (!g || !Array.isArray(g.fields) || g.fields.length < 2) continue;
    const parent = g.parentPath || "";
    if (!oneofByParent.has(parent)) oneofByParent.set(parent, []);
    oneofByParent.get(parent).push(g);
    for (const f of g.fields) {
      const canonicalPath = parent ? `${parent}.${f.jsonName}` : f.jsonName;
      oneofByFieldPath.set(canonicalPath, g);
      oneofFieldByPath.set(canonicalPath, { group: g, field: f });
      if (f.protoName && f.protoName !== f.jsonName) {
        const aliasKey = parent ? `${parent}.${f.protoName}` : f.protoName;
        aliasMap.set(aliasKey, f.jsonName);
        protoAliasByPath.set(canonicalPath, f.protoName);
      }
    }
  }

  const registerField = (fullPath, typeStr) => {
    if (!fullPath || fieldsByPath.has(fullPath)) return;
    const dot = fullPath.lastIndexOf(".");
    const parentPath = dot >= 0 ? fullPath.slice(0, dot) : "";
    const name = dot >= 0 ? fullPath.slice(dot + 1) : fullPath;
    if (!name) return;
    const oneofInfo = oneofFieldByPath.get(fullPath);
    const def = {
      name,
      path: fullPath,
      parentPath,
      protoName: protoAliasByPath.get(fullPath) || oneofInfo?.field.protoName || "",
      type: typeStr || "",
      required: requiredFields.has(fullPath),
      deprecated: deprecatedFields.has(fullPath) || !!oneofInfo?.field.deprecated,
      oneofGroup: oneofInfo?.group || null,
      sampleJson: oneofInfo?.field.sampleJson || "",
      enumValues: enumValues.get(fullPath) || null,
      deprecatedEnums: deprecatedEnums.get(fullPath) || null,
      hasChildren: false,
    };
    fieldsByPath.set(fullPath, def);
    if (!fieldsByParent.has(parentPath)) fieldsByParent.set(parentPath, []);
    fieldsByParent.get(parentPath).push(def);
  };

  if (op.fieldTypes) {
    for (const [fullPath, typeStr] of Object.entries(op.fieldTypes)) {
      registerField(fullPath, typeStr);
    }
  }
  for (const [fullPath] of oneofFieldByPath) {
    registerField(fullPath, "");
  }
  for (const def of fieldsByPath.values()) {
    def.hasChildren = fieldsByParent.has(def.path);
  }

  const hasSchema = oneofByParent.size > 0 || deprecatedFields.size > 0 || deprecatedEnums.size > 0;
  const hasFields = fieldsByParent.size > 0;
  return {
    aliasMap,
    deprecatedFields,
    deprecatedEnums,
    requiredFields,
    enumValues,
    oneofByParent,
    oneofByFieldPath,
    fieldsByParent,
    fieldsByPath,
    hasSchema,
    hasFields,
  };
}

/**
 * Validates JSON syntax allowing {{var}} in both string and non-string positions.
 * Returns { error: string, errorLine: number } (errorLine is 0-based or -1).
 * @param {string} raw
 */
export function validateJSONWithVars(raw) {
  const trimmed = (raw || "").trim();
  if (!trimmed) return { error: "", errorLine: -1 };

  let sanitized = "";
  let inStr = false;
  let esc = false;
  for (let i = 0; i < raw.length;) {
    const ch = raw[i];
    if (inStr) {
      if (esc) { sanitized += ch; esc = false; i++; continue; }
      if (ch === "\\") { sanitized += ch; esc = true; i++; continue; }
      if (ch === '"') { sanitized += ch; inStr = false; i++; continue; }
      if (ch === "{" && raw[i + 1] === "{") {
        const end = raw.indexOf("}}", i + 2);
        if (end >= 0) { sanitized += " ".repeat(end + 2 - i); i = end + 2; continue; }
      }
      sanitized += ch;
      i++;
      continue;
    }
    if (ch === '"') { sanitized += ch; inStr = true; i++; continue; }
    if (ch === "{" && raw[i + 1] === "{") {
      const end = raw.indexOf("}}", i + 2);
      if (end >= 0) {
        // Preserve length & line numbers by padding with spaces after "0".
        const len = end + 2 - i;
        sanitized += "0" + " ".repeat(Math.max(0, len - 1));
        i = end + 2;
        continue;
      }
    }
    sanitized += ch;
    i++;
  }

  try {
    JSON.parse(sanitized);
    return { error: "", errorLine: -1 };
  } catch (e) {
    const msg = e && e.message ? e.message : String(e);
    let errorLine = -1;
    const posMatch = /position\s+(\d+)/i.exec(msg);
    if (posMatch) {
      const pos = Number(posMatch[1]);
      if (Number.isFinite(pos)) {
        const starts = computeLineStarts(raw);
        errorLine = lineAtOffset(starts, Math.min(pos, raw.length));
      }
    } else {
      const lineMatch = /line\s+(\d+)/i.exec(msg);
      if (lineMatch) {
        errorLine = Math.max(0, Number(lineMatch[1]) - 1);
      }
    }
    return { error: msg, errorLine };
  }
}

function unquoteJSONString(raw) {
  try {
    return JSON.parse(raw);
  } catch (_) {
    if (raw.length >= 2 && raw[0] === '"' && raw[raw.length - 1] === '"') {
      return raw.slice(1, -1);
    }
    return raw;
  }
}

/**
 * Tolerant structural parser + schema analyzer.
 * Annotates key/value tokens in place with role & diagnostic flags and returns
 * parsed objects, diagnostics, syntax error, and per-line metadata.
 * @param {string} src
 * @param {object|null|undefined} op
 */
export function analyzeJSONBody(src, op) {
  const tokens = tokenizeBody(src || "");
  const lineStarts = computeLineStarts(src || "");
  const schema = buildSchemaIndex(op);
  const sig = [];
  for (let i = 0; i < tokens.length; i++) {
    if (tokens[i].type !== "ws") sig.push(tokens[i]);
  }

  const objects = [];
  let pos = 0;

  function parseValue(parentPath, depth) {
    if (pos >= sig.length || depth > 48) return null;
    const tok = sig[pos];
    if (tok.type === "punct" && tok.raw === "{") {
      return parseObject(parentPath, depth);
    }
    if (tok.type === "punct" && tok.raw === "[") {
      return parseArray(parentPath, depth);
    }
    if (tok.type === "punct" && (tok.raw === "}" || tok.raw === "]" || tok.raw === "," || tok.raw === ":")) {
      return null;
    }
    pos++;
    return { kind: "primitive", token: tok, start: tok.start, end: tok.end };
  }

  function parseArray(parentPath, depth) {
    const open = sig[pos++];
    let end = open.end;
    while (pos < sig.length) {
      const t = sig[pos];
      if (t.type === "punct" && t.raw === "]") {
        end = t.end;
        pos++;
        break;
      }
      if (t.type === "punct" && t.raw === "}") {
        break;
      }
      if (t.type === "punct" && t.raw === ",") {
        pos++;
        continue;
      }
      const before = pos;
      const item = parseValue(parentPath, depth + 1);
      if (item) end = item.end;
      if (pos === before) pos++;
    }
    return { kind: "array", start: open.start, end };
  }

  function parseObject(parentPath, depth) {
    const openBrace = sig[pos++];
    const obj = {
      kind: "object",
      parentPath,
      openBrace,
      closeBrace: null,
      start: openBrace.start,
      end: openBrace.end,
      properties: [],
    };
    objects.push(obj);

    while (pos < sig.length) {
      const t = sig[pos];
      if (t.type === "punct" && t.raw === "}") {
        obj.closeBrace = t;
        obj.end = t.end;
        pos++;
        break;
      }
      if (t.type === "punct" && t.raw === "]") {
        break;
      }
      if (t.type === "punct" && t.raw === ",") {
        pos++;
        continue;
      }

      if (t.type === "string" && sig[pos + 1]?.type === "punct" && sig[pos + 1].raw === ":") {
        const keyToken = t;
        keyToken.isKey = true;
        pos += 2; // consume key and ':'

        const rawKey = unquoteJSONString(keyToken.raw);
        const lookupKey = parentPath ? `${parentPath}.${rawKey}` : rawKey;
        const canonicalKey = schema.aliasMap.get(lookupKey) || rawKey;
        const fullPath = parentPath ? `${parentPath}.${canonicalKey}` : canonicalKey;

        const valNode = parseValue(fullPath, depth + 1);
        const valueEnd = valNode ? valNode.end : keyToken.end;
        let commaAfter = null;
        if (sig[pos]?.type === "punct" && sig[pos].raw === ",") {
          commaAfter = sig[pos];
          pos++;
        }

        obj.properties.push({
          rawKey,
          canonicalKey,
          fullPath,
          keyToken,
          valueNode: valNode,
          valueEnd,
          commaAfter,
          line: lineAtOffset(lineStarts, keyToken.start),
          obj,
        });
        obj.end = commaAfter ? commaAfter.end : valueEnd;
        continue;
      }

      // Unexpected token inside object; advance to recover cleanly.
      pos++;
    }

    obj.scopeEnd = obj.closeBrace
      ? obj.closeBrace.end
      : (pos < sig.length ? sig[pos].start : (src || "").length);
    return obj;
  }

  if (sig.length > 0) {
    parseValue("", 0);
  }

  const diagnostics = [];
  const lineMeta = new Map(); // line -> { error, conflict, deprecated, oneof, messages: [] }
  const markLine = (line, kind, message) => {
    if (line < 0) return;
    let m = lineMeta.get(line);
    if (!m) {
      m = { error: false, conflict: false, deprecated: false, oneof: false, messages: [] };
      lineMeta.set(line, m);
    }
    m[kind] = true;
    if (message && !m.messages.includes(message)) m.messages.push(message);
  };

  // Mark invalid lexer tokens
  for (const tok of tokens) {
    if (tok.type === "invalid") {
      markLine(lineAtOffset(lineStarts, tok.start), "error", t("bodyDiag.syntaxError"));
    }
  }

  // Schema checks per object
  const conflicts = [];
  const deprecatedList = [];

  for (const obj of objects) {
    // 1. Oneof group checks on this object
    const groups = schema.oneofByParent.get(obj.parentPath) || [];
    for (const group of groups) {
      const fieldSet = new Set(group.fields.map((f) => f.jsonName));
      const present = obj.properties.filter((p) => fieldSet.has(p.canonicalKey));

      if (present.length >= 2) {
        const names = present.map((p) => p.rawKey);
        const scopePrefix = obj.parentPath ? `${obj.parentPath} · ` : "";
        const lineNum = present[0].line + 1;
        const msg = t("bodyDiag.oneofConflict", { scope: scopePrefix, name: group.name, line: lineNum, fields: names.join(", ") });
        const conflictEntry = {
          kind: "oneof-conflict",
          group,
          obj,
          present,
          line: present[0].line,
          start: present[0].keyToken.start,
          end: present[0].keyToken.end,
          message: msg,
        };
        conflicts.push(conflictEntry);
        diagnostics.push(conflictEntry);
        for (const p of present) {
          p.keyToken.conflict = true;
          p.keyToken.oneofGroup = group;
          p.oneofGroup = group;
          markLine(p.line, "conflict", msg);
        }
      } else if (present.length === 1) {
        const p = present[0];
        p.keyToken.oneofGroup = group;
        p.oneofGroup = group;
        const others = group.fields
          .filter((f) => f.jsonName !== p.canonicalKey)
          .map((f) => f.jsonName);
        const hint = t("bodyDiag.oneofHint", { name: group.name, others: others.join(", ") });
        markLine(p.line, "oneof", hint);
      }
    }

    // 2. Deprecated fields & deprecated enum values
    for (const p of obj.properties) {
      if (schema.deprecatedFields.has(p.fullPath)) {
        p.keyToken.deprecated = true;
        p.deprecated = true;
        const msg = t("bodyDiag.deprecatedField", { name: p.rawKey });
        const depEntry = {
          kind: "deprecated",
          prop: p,
          label: p.rawKey,
          line: p.line,
          start: p.keyToken.start,
          end: p.keyToken.end,
          message: msg,
        };
        deprecatedList.push(depEntry);
        diagnostics.push(depEntry);
        markLine(p.line, "deprecated", msg);
      }

      const depEnumSet = schema.deprecatedEnums.get(p.fullPath);
      if (depEnumSet && p.valueNode?.kind === "primitive" && p.valueNode.token.type === "string") {
        const valStr = unquoteJSONString(p.valueNode.token.raw);
        if (depEnumSet.has(valStr)) {
          p.valueNode.token.deprecated = true;
          const vLine = lineAtOffset(lineStarts, p.valueNode.token.start);
          const msg = t("bodyDiag.deprecatedEnum", { value: valStr, name: p.rawKey });
          const depEntry = {
            kind: "deprecated",
            prop: p,
            label: `${p.rawKey}=${valStr}`,
            line: vLine,
            start: p.valueNode.token.start,
            end: p.valueNode.token.end,
            message: msg,
          };
          deprecatedList.push(depEntry);
          diagnostics.push(depEntry);
          markLine(vLine, "deprecated", msg);
        }
      }
    }
  }

  const syntax = validateJSONWithVars(src || "");
  if (syntax.error && syntax.errorLine >= 0) {
    markLine(syntax.errorLine, "error", t("bodyDiag.jsonError", { error: syntax.error }));
  }

  return {
    tokens,
    lineStarts,
    lineCount: lineStarts.length,
    objects,
    schema,
    diagnostics,
    conflicts,
    deprecatedList,
    lineMeta,
    syntaxError: syntax.error,
    syntaxErrorLine: syntax.errorLine,
  };
}

// ===========================================================================
// Token-span JSON editing helpers for oneof conflict resolution & switching

function getLineIndent(src, offset) {
  const lineStart = src.lastIndexOf("\n", Math.max(0, offset - 1)) + 1;
  let i = lineStart;
  while (i < offset && (src[i] === " " || src[i] === "\t")) i++;
  return src.slice(lineStart, i);
}

function formatIndentedSample(sampleJson, indent) {
  const raw = sampleJson || '""';
  try {
    const parsed = JSON.parse(raw);
    const pretty = JSON.stringify(parsed, null, 2);
    if (!pretty.includes("\n")) return pretty;
    return pretty.replace(/\n/g, "\n" + indent);
  } catch (_) {
    return raw;
  }
}

/**
 * Removes a property at propIndex inside obj from src, preserving surrounding formatting & {{vars}}.
 * @param {string} src
 * @param {object} obj
 * @param {number} propIndex
 */
export function removeJSONProperty(src, obj, propIndex) {
  const props = obj.properties;
  if (propIndex < 0 || propIndex >= props.length) return src;
  const prop = props[propIndex];

  if (props.length === 1) {
    // Only property in this object: remove entire line if standalone, else property span.
    const lineStart = src.lastIndexOf("\n", Math.max(0, prop.keyToken.start - 1)) + 1;
    const beforeOnLine = src.slice(lineStart, prop.keyToken.start);
    const endPos = prop.commaAfter ? prop.commaAfter.end : prop.valueEnd;
    const nextNL = src.indexOf("\n", endPos);
    const afterOnLine = nextNL >= 0 ? src.slice(endPos, nextNL) : src.slice(endPos);
    if (/^[ \t]*$/.test(beforeOnLine) && /^[ \t\r]*$/.test(afterOnLine)) {
      const cutEnd = nextNL >= 0 ? nextNL + 1 : src.length;
      return src.slice(0, lineStart) + src.slice(cutEnd);
    }
    return src.slice(0, prop.keyToken.start) + src.slice(endPos);
  }

  if (propIndex < props.length - 1) {
    // Not the last property: remove through its trailing comma (and newline if standalone line).
    const endPos = prop.commaAfter ? prop.commaAfter.end : prop.valueEnd;
    const lineStart = src.lastIndexOf("\n", Math.max(0, prop.keyToken.start - 1)) + 1;
    const beforeOnLine = src.slice(lineStart, prop.keyToken.start);
    const nextNL = src.indexOf("\n", endPos);
    const afterOnLine = nextNL >= 0 ? src.slice(endPos, nextNL) : src.slice(endPos);
    if (/^[ \t]*$/.test(beforeOnLine) && /^[ \t\r]*$/.test(afterOnLine) && nextNL >= 0) {
      return src.slice(0, lineStart) + src.slice(nextNL + 1);
    }
    let cutEnd = endPos;
    while (cutEnd < src.length && (src[cutEnd] === " " || src[cutEnd] === "\t")) cutEnd++;
    return src.slice(0, prop.keyToken.start) + src.slice(cutEnd);
  }

  // Last property (propIndex > 0): remove from previous property's comma through this property's end.
  const prev = props[propIndex - 1];
  const cutStart = prev.commaAfter ? prev.commaAfter.start : prev.valueEnd;
  const cutEnd = prop.commaAfter ? prop.commaAfter.end : prop.valueEnd;
  return src.slice(0, cutStart) + src.slice(cutEnd);
}

/**
 * Resolves a oneof conflict or switches a oneof branch inside a target object.
 * Returns { text, selectStart, selectEnd }.
 * @param {string} src
 * @param {object} op
 * @param {string} parentPath
 * @param {number} objIndexInParent
 * @param {object} group
 * @param {object} targetField
 */
export function applyOneofSwitch(src, op, parentPath, objIndexInParent, group, targetField) {
  const fieldSet = new Set(group.fields.map((f) => f.jsonName));

  const findTargetObj = (analysis) => {
    const matching = analysis.objects.filter((o) => o.parentPath === parentPath);
    return matching[objIndexInParent] || matching[0] || null;
  };

  let text = src;
  let analysis = analyzeJSONBody(text, op);
  let obj = findTargetObj(analysis);
  if (!obj) return { text, selectStart: 0, selectEnd: 0 };

  const present = obj.properties.filter((p) => fieldSet.has(p.canonicalKey));

  // Case 1: target field is already present (e.g. resolving a conflict by keeping it).
  const keepProp = present.find((p) => p.canonicalKey === targetField.jsonName);
  if (keepProp) {
    // Remove all other present branches of this group iteratively.
    let guard = 0;
    while (guard++ < 32) {
      analysis = analyzeJSONBody(text, op);
      obj = findTargetObj(analysis);
      if (!obj) break;
      const idx = obj.properties.findIndex(
        (p) => fieldSet.has(p.canonicalKey) && p.canonicalKey !== targetField.jsonName,
      );
      if (idx < 0) break;
      text = removeJSONProperty(text, obj, idx);
    }
    analysis = analyzeJSONBody(text, op);
    obj = findTargetObj(analysis);
    const kept = obj?.properties.find((p) => p.canonicalKey === targetField.jsonName);
    return {
      text,
      selectStart: kept ? kept.keyToken.start : 0,
      selectEnd: kept ? kept.keyToken.end : 0,
    };
  }

  // Case 2: one or more other branches of this oneof are present -> remove extras, replace the first one in place.
  if (present.length > 0) {
    let guard = 0;
    while (guard++ < 32) {
      analysis = analyzeJSONBody(text, op);
      obj = findTargetObj(analysis);
      if (!obj) break;
      const allGroupIdxs = [];
      obj.properties.forEach((p, idx) => {
        if (fieldSet.has(p.canonicalKey)) allGroupIdxs.push(idx);
      });
      if (allGroupIdxs.length <= 1) break;
      text = removeJSONProperty(text, obj, allGroupIdxs[allGroupIdxs.length - 1]);
    }
    analysis = analyzeJSONBody(text, op);
    obj = findTargetObj(analysis);
    const prop = obj?.properties.find((p) => fieldSet.has(p.canonicalKey));
    if (prop) {
      const indent = getLineIndent(text, prop.keyToken.start);
      const sample = formatIndentedSample(targetField.sampleJson, indent);
      const keyPart = `"${targetField.jsonName}": `;
      const replacement = keyPart + sample;
      const start = prop.keyToken.start;
      text = text.slice(0, start) + replacement + text.slice(prop.valueEnd);
      const valStart = start + keyPart.length;
      return { text, selectStart: valStart, selectEnd: valStart + sample.length };
    }
  }

  // Case 3: no branch of this oneof is currently present -> insert into obj.
  if (!obj.openBrace || !obj.closeBrace) {
    return { text, selectStart: 0, selectEnd: 0 };
  }
  const objText = text.slice(obj.openBrace.start, obj.closeBrace.end);
  const multiline = objText.includes("\n");
  const baseIndent = getLineIndent(text, obj.openBrace.start);

  if (obj.properties.length === 0) {
    const propIndent = baseIndent + "  ";
    const sample = formatIndentedSample(targetField.sampleJson, propIndent);
    const keyPart = `"${targetField.jsonName}": `;
    const inserted = `{\n${propIndent}${keyPart}${sample}\n${baseIndent}}`;
    const start = obj.openBrace.start;
    text = text.slice(0, start) + inserted + text.slice(obj.closeBrace.end);
    const valStart = start + 2 + propIndent.length + keyPart.length;
    return { text, selectStart: valStart, selectEnd: valStart + sample.length };
  }

  const last = obj.properties[obj.properties.length - 1];
  const insertAt = last.commaAfter ? last.commaAfter.end : last.valueEnd;
  const prefixComma = last.commaAfter ? "" : ",";

  if (multiline) {
    const propIndent = getLineIndent(text, last.keyToken.start);
    const sample = formatIndentedSample(targetField.sampleJson, propIndent);
    const keyPart = `"${targetField.jsonName}": `;
    const inserted = `${prefixComma}\n${propIndent}${keyPart}${sample}`;
    text = text.slice(0, insertAt) + inserted + text.slice(insertAt);
    const valStart = insertAt + prefixComma.length + 1 + propIndent.length + keyPart.length;
    return { text, selectStart: valStart, selectEnd: valStart + sample.length };
  }

  const sample = formatIndentedSample(targetField.sampleJson, "");
  const keyPart = `"${targetField.jsonName}": `;
  const inserted = `${prefixComma} ${keyPart}${sample}`;
  text = text.slice(0, insertAt) + inserted + text.slice(insertAt);
  const valStart = insertAt + prefixComma.length + 1 + keyPart.length;
  return { text, selectStart: valStart, selectEnd: valStart + sample.length };
}

// ===========================================================================
// Schema-aware JSON Autocomplete Engine (keys, enum/bool values, {{vars}})

const MAX_AC_ITEMS = 50;

function isIdentChar(ch) {
  if (!ch) return false;
  const c = ch.charCodeAt(0);
  return (c >= 48 && c <= 57) || (c >= 65 && c <= 90) || (c >= 97 && c <= 122) || c === 95 || c === 45;
}

function isSubsequence(needle, haystack) {
  let ni = 0;
  for (let hi = 0; hi < haystack.length && ni < needle.length; hi++) {
    if (haystack[hi] === needle[ni]) ni++;
  }
  return ni === needle.length;
}

/**
 * Scores how well a candidate matches query (-1 = no match, lower = better).
 * @param {string} query
 * @param {string} primary
 * @param {string} [alias]
 */
function scoreCandidate(query, primary, alias = "") {
  if (!query) return 0;
  const q = query.toLowerCase();
  const p = primary.toLowerCase();
  const a = alias ? alias.toLowerCase() : "";
  if (p === q || (a && a === q)) return 0;
  if (p.startsWith(q)) return 1;
  if (a && a.startsWith(q)) return 2;
  if (p.includes(q)) return 3;
  if (a && a.includes(q)) return 4;
  if (q.length >= 2 && isSubsequence(q, p)) return 5;
  if (q.length >= 2 && a && isSubsequence(q, a)) return 6;
  return -1;
}

/**
 * Computes a default JSON value snippet and ideal cursor range for a schema field.
 * @param {object} field
 * @param {string} indent
 * @param {boolean} multiline
 */
export function defaultValueTemplate(field, indent = "", multiline = true) {
  if (field?.sampleJson) {
    const formatted = formatIndentedSample(field.sampleJson, indent);
    if (formatted === '""') {
      return {
        text: '""',
        cursorOffsetStart: 1,
        cursorOffsetEnd: 1,
        autoTriggerValue: !!(field.enumValues && field.enumValues.length > 0),
      };
    }
    return {
      text: formatted,
      cursorOffsetStart: 0,
      cursorOffsetEnd: formatted.length,
      autoTriggerValue: false,
    };
  }

  if (field?.enumValues && field.enumValues.length > 0) {
    return { text: '""', cursorOffsetStart: 1, cursorOffsetEnd: 1, autoTriggerValue: true };
  }

  const t = String(field?.type || "").toLowerCase();
  if (t === "bool" || t === "boolean") {
    return { text: "false", cursorOffsetStart: 0, cursorOffsetEnd: 5, autoTriggerValue: false };
  }
  if (t === "int64" || t === "sint64" || t === "sfixed64" || t === "uint64" || t === "fixed64") {
    return { text: '"0"', cursorOffsetStart: 1, cursorOffsetEnd: 2, autoTriggerValue: false };
  }
  if (
    t === "int32" || t === "sint32" || t === "sfixed32" || t === "uint32" || t === "fixed32" ||
    t === "integer" || t === "float" || t === "double" || t === "number"
  ) {
    return { text: "0", cursorOffsetStart: 0, cursorOffsetEnd: 1, autoTriggerValue: false };
  }
  if (t.startsWith("list<") || t.startsWith("array")) {
    return { text: "[]", cursorOffsetStart: 1, cursorOffsetEnd: 1, autoTriggerValue: false };
  }
  if (t.startsWith("map<")) {
    return { text: "{}", cursorOffsetStart: 1, cursorOffsetEnd: 1, autoTriggerValue: false };
  }
  if (t === "object" || t === "message" || field?.hasChildren) {
    if (multiline) {
      const innerIndent = indent + "  ";
      const text = `{\n${innerIndent}\n${indent}}`;
      const pos = 2 + innerIndent.length;
      return { text, cursorOffsetStart: pos, cursorOffsetEnd: pos, autoTriggerValue: false };
    }
    return { text: "{}", cursorOffsetStart: 1, cursorOffsetEnd: 1, autoTriggerValue: false };
  }
  return { text: '""', cursorOffsetStart: 1, cursorOffsetEnd: 1, autoTriggerValue: false };
}

function nextNonWSChar(src, offset) {
  let i = offset;
  while (i < src.length) {
    const ch = src[i];
    if (ch !== " " && ch !== "\t" && ch !== "\r" && ch !== "\n") return ch;
    i++;
  }
  return "";
}

function detectActiveFragment(src, tokens, cursor) {
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (tok.start > cursor) break;
    if (tok.type === "string" && tok.start < cursor && cursor < tok.end) {
      return {
        inString: true,
        closedString: true,
        replaceStart: tok.start,
        replaceEnd: tok.end,
        query: src.slice(tok.start + 1, cursor),
      };
    }
    if (tok.type === "invalid" && tok.raw[0] === '"' && tok.start < cursor && cursor <= tok.end) {
      return {
        inString: true,
        closedString: false,
        replaceStart: tok.start,
        replaceEnd: cursor,
        query: src.slice(tok.start + 1, cursor),
      };
    }
    if ((tok.type === "number" || tok.type === "var") && tok.start <= cursor && cursor <= tok.end) {
      return {
        inString: false,
        closedString: false,
        replaceStart: cursor,
        replaceEnd: cursor,
        query: "",
        insideLiteral: true,
      };
    }
  }

  let s = cursor;
  while (s > 0 && isIdentChar(src[s - 1])) s--;
  let e = cursor;
  while (e < src.length && isIdentChar(src[e])) e++;

  if (s < cursor) {
    // Ensure the scanned identifier is not part of a string, number, or {{var}} token.
    for (let i = 0; i < tokens.length; i++) {
      const tok = tokens[i];
      if (tok.start > s) break;
      if (tok.end > s && (tok.type === "string" || tok.type === "number" || tok.type === "var")) {
        return { inString: false, closedString: false, replaceStart: cursor, replaceEnd: cursor, query: "" };
      }
    }
    return {
      inString: false,
      closedString: false,
      replaceStart: s,
      replaceEnd: e,
      query: src.slice(s, cursor),
    };
  }

  return { inString: false, closedString: false, replaceStart: cursor, replaceEnd: cursor, query: "" };
}

/**
 * Computes schema-aware completion candidates at cursor position in a JSON body.
 * Supports:
 * - {{variable}} names anywhere in the body
 * - JSON object property keys (nested objects & arrays of objects)
 * - Enum and boolean field values
 *
 * @param {string} src
 * @param {number} cursor
 * @param {ReturnType<typeof analyzeJSONBody>|null} analysis
 * @param {Array<{name: string, secret?: boolean, scope?: string}>} [variables]
 * @param {{manual?: boolean}} [opts]
 */
export function getCompletionContext(src, cursor, analysis, variables = [], opts = {}) {
  const manual = !!opts.manual;
  const text = src || "";
  const pos = Math.max(0, Math.min(cursor || 0, text.length));

  // 1. Template variable completion: {{var}} (works inside strings and outside, even without schema).
  const lineStart = text.lastIndexOf("\n", Math.max(0, pos - 1)) + 1;
  const beforeOnLine = text.slice(lineStart, pos);
  const varMatch = /\{\{([A-Za-z0-9_.-]*)$/.exec(beforeOnLine);
  if (varMatch && Array.isArray(variables) && variables.length > 0) {
    const query = varMatch[1];
    const replaceStart = pos - varMatch[0].length;
    const hasClose = text.slice(pos, pos + 2) === "}}";
    const replaceEnd = hasClose ? pos + 2 : pos;

    const scored = [];
    for (const v of variables) {
      if (!v || !v.name) continue;
      const sc = scoreCandidate(query, v.name);
      if (sc < 0) continue;
      scored.push({
        score: sc,
        kind: "var",
        name: v.name,
        label: `{{${v.name}}}`,
        detail: v.scope || "",
        secret: !!v.secret,
      });
    }
    scored.sort((a, b) => a.score - b.score || a.name.localeCompare(b.name));
    if (scored.length === 0) return null;
    return {
      kind: "var",
      query,
      replaceStart,
      replaceEnd,
      items: scored.slice(0, MAX_AC_ITEMS),
    };
  }

  if (!analysis || !analysis.schema) return null;
  const schema = analysis.schema;
  if (!schema.hasFields && schema.enumValues.size === 0) return null;

  const tokens = analysis.tokens;
  const lineStarts = analysis.lineStarts;
  const frag = detectActiveFragment(text, tokens, pos);
  if (frag.insideLiteral) return null;

  // 2. Walk structural tokens strictly before frag.replaceStart to find enclosing container & state.
  const sig = [];
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (tok.type === "ws") continue;
    if (tok.start >= frag.replaceStart) break;
    sig.push(tok);
  }

  const stack = [];
  for (let i = 0; i < sig.length; i++) {
    const tok = sig[i];
    const top = stack.length > 0 ? stack[stack.length - 1] : null;

    if (tok.type === "punct" && tok.raw === "{") {
      let nextParent = "";
      if (top) {
        nextParent = top.kind === "object" ? (top.currentKeyPath || top.parentPath) : top.parentPath;
      }
      stack.push({
        kind: "object",
        parentPath: nextParent,
        openOffset: tok.start,
        expect: "key",
        currentKey: null,
        currentKeyPath: null,
        lastValueEnd: -1,
        lastValueLine: -1,
      });
      continue;
    }

    if (tok.type === "punct" && tok.raw === "[") {
      let nextParent = "";
      if (top) {
        nextParent = top.kind === "object" ? (top.currentKeyPath || top.parentPath) : top.parentPath;
      }
      stack.push({
        kind: "array",
        parentPath: nextParent,
        openOffset: tok.start,
        expect: "value",
      });
      continue;
    }

    if (tok.type === "punct" && (tok.raw === "}" || tok.raw === "]")) {
      const wantKind = tok.raw === "}" ? "object" : "array";
      if (top && top.kind === wantKind) {
        stack.pop();
        const parent = stack.length > 0 ? stack[stack.length - 1] : null;
        if (parent) {
          parent.expect = "afterValue";
          if (parent.kind === "object") {
            parent.lastValueEnd = tok.end;
            parent.lastValueLine = lineAtOffset(lineStarts, tok.end);
          }
        }
      }
      continue;
    }

    if (!top) continue;

    if (tok.type === "punct" && tok.raw === ",") {
      if (top.kind === "object") {
        top.expect = "key";
        top.currentKey = null;
        top.currentKeyPath = null;
      } else {
        top.expect = "value";
      }
      continue;
    }

    if (tok.type === "punct" && tok.raw === ":") {
      if (top.kind === "object") {
        top.expect = "value";
      }
      continue;
    }

    if (top.kind === "object") {
      const nextTok = sig[i + 1];
      const followedByColon = nextTok && nextTok.type === "punct" && nextTok.raw === ":";
      if (tok.type === "string" && (top.expect === "key" || followedByColon)) {
        const rawKey = unquoteJSONString(tok.raw);
        const lookupKey = top.parentPath ? `${top.parentPath}.${rawKey}` : rawKey;
        const canonicalKey = schema.aliasMap.get(lookupKey) || rawKey;
        top.currentKey = canonicalKey;
        top.currentKeyPath = top.parentPath ? `${top.parentPath}.${canonicalKey}` : canonicalKey;
        top.expect = "colon";
      } else if (top.expect === "value") {
        top.expect = "afterValue";
        top.lastValueEnd = tok.end;
        top.lastValueLine = lineAtOffset(lineStarts, tok.end);
      }
      continue;
    }

    if (top.kind === "array" && top.expect === "value") {
      top.expect = "afterValue";
    }
  }

  const top = stack.length > 0 ? stack[stack.length - 1] : null;
  if (!top) return null;

  const cursorLine = lineAtOffset(lineStarts, pos);
  const nextCh = nextNonWSChar(text, frag.replaceEnd);

  // 3. Object KEY completion
  let isKeyPos = false;
  let missingCommaAt = null;
  if (top.kind === "object") {
    if (top.expect === "key") {
      isKeyPos = true;
    } else if (top.expect === "afterValue" && top.lastValueEnd >= 0 && cursorLine > top.lastValueLine) {
      if (frag.inString || frag.query.length > 0 || manual) {
        isKeyPos = true;
        missingCommaAt = top.lastValueEnd;
      }
    }
  }

  if (isKeyPos) {
    const hasColonAfter = nextCh === ":";
    if (!manual && !frag.inString && frag.query.length === 0) return null;

    const candidates = schema.fieldsByParent.get(top.parentPath) || [];
    if (candidates.length === 0) return null;

    const matchedObj = analysis.objects.find((o) => o.openBrace && o.openBrace.start === top.openOffset) || null;
    const existingKeys = new Set();
    const activeOneofByGroup = new Map();
    if (matchedObj) {
      for (const prop of matchedObj.properties) {
        if (prop.keyToken && prop.keyToken.start === frag.replaceStart) continue;
        existingKeys.add(prop.canonicalKey);
        if (prop.oneofGroup) {
          if (!activeOneofByGroup.has(prop.oneofGroup)) {
            activeOneofByGroup.set(prop.oneofGroup, prop.rawKey);
          }
        }
      }
    }

    const scored = [];
    for (const field of candidates) {
      if (existingKeys.has(field.name)) continue;
      const sc = scoreCandidate(frag.query, field.name, field.protoName);
      if (sc < 0) continue;
      const conflictBranch = field.oneofGroup ? activeOneofByGroup.get(field.oneofGroup) || "" : "";
      scored.push({
        score: sc,
        kind: "key",
        name: field.name,
        label: field.name,
        protoName: field.protoName,
        type: field.type,
        required: field.required,
        deprecated: field.deprecated,
        oneofName: field.oneofGroup ? field.oneofGroup.name : "",
        oneofConflictWith: conflictBranch,
        field,
      });
    }

    scored.sort((a, b) => {
      if (a.score !== b.score) return a.score - b.score;
      if (a.deprecated !== b.deprecated) return a.deprecated ? 1 : -1;
      if (a.required !== b.required) return a.required ? -1 : 1;
      return a.name.localeCompare(b.name);
    });

    if (scored.length === 0) return null;
    if (
      !manual &&
      frag.closedString &&
      hasColonAfter &&
      scored.length === 1 &&
      scored[0].name === unquoteJSONString(text.slice(frag.replaceStart, frag.replaceEnd))
    ) {
      return null;
    }

    return {
      kind: "key",
      parentPath: top.parentPath,
      query: frag.query,
      replaceStart: frag.replaceStart,
      replaceEnd: frag.replaceEnd,
      hasColonAfter,
      missingCommaAt,
      items: scored.slice(0, MAX_AC_ITEMS),
    };
  }

  // 4. VALUE completion (enum values & booleans)
  const isValuePos =
    (top.kind === "object" && top.expect === "value" && !!top.currentKeyPath) ||
    (top.kind === "array" && top.expect === "value" && !!top.parentPath);

  if (isValuePos) {
    const fieldPath = top.kind === "object" ? top.currentKeyPath : top.parentPath;
    const field = schema.fieldsByPath.get(fieldPath) || null;
    const enums = schema.enumValues.get(fieldPath) || null;
    const depSet = schema.deprecatedEnums.get(fieldPath) || null;

    if (enums && enums.length > 0) {
      if (!manual && !frag.inString && frag.query.length === 0) return null;
      const scored = [];
      for (const val of enums) {
        const sc = scoreCandidate(frag.query, val);
        if (sc < 0) continue;
        scored.push({
          score: sc,
          kind: "value",
          name: val,
          label: val,
          insertText: JSON.stringify(val),
          type: "enum",
          deprecated: !!(depSet && depSet.has(val)),
        });
      }
      scored.sort((a, b) => {
        if (a.score !== b.score) return a.score - b.score;
        if (a.deprecated !== b.deprecated) return a.deprecated ? 1 : -1;
        return a.name.localeCompare(b.name);
      });
      if (scored.length === 0) return null;
      if (
        !manual &&
        frag.closedString &&
        scored.length === 1 &&
        scored[0].insertText === text.slice(frag.replaceStart, frag.replaceEnd)
      ) {
        return null;
      }
      return {
        kind: "value",
        fieldPath,
        query: frag.query,
        replaceStart: frag.replaceStart,
        replaceEnd: frag.replaceEnd,
        items: scored.slice(0, MAX_AC_ITEMS),
      };
    }

    const fieldType = String(field?.type || "").toLowerCase();
    const isBoolField = fieldType === "bool" || fieldType === "boolean" ||
      (top.kind === "array" && (fieldType === "list<bool>" || fieldType === "array<boolean>"));
    if (isBoolField && !frag.inString) {
      if (!manual && frag.query.length === 0) return null;
      const scored = [];
      for (const b of ["true", "false"]) {
        const sc = scoreCandidate(frag.query, b);
        if (sc < 0) continue;
        scored.push({
          score: sc,
          kind: "value",
          name: b,
          label: b,
          insertText: b,
          type: "bool",
          deprecated: false,
        });
      }
      scored.sort((a, b) => a.score - b.score);
      if (scored.length === 0) return null;
      if (!manual && scored.length === 1 && scored[0].insertText === text.slice(frag.replaceStart, frag.replaceEnd)) {
        return null;
      }
      return {
        kind: "value",
        fieldPath,
        query: frag.query,
        replaceStart: frag.replaceStart,
        replaceEnd: frag.replaceEnd,
        items: scored,
      };
    }
  }

  return null;
}

/**
 * Applies a selected completion item to src and returns the minimal edit span + resulting cursor.
 * @param {string} src
 * @param {NonNullable<ReturnType<typeof getCompletionContext>>} ctx
 * @param {object} item
 */
export function applyCompletion(src, ctx, item) {
  const text = src || "";
  if (ctx.kind === "var") {
    const replacement = `{{${item.name}}}`;
    const nextText = text.slice(0, ctx.replaceStart) + replacement + text.slice(ctx.replaceEnd);
    const caret = ctx.replaceStart + replacement.length;
    return {
      text: nextText,
      editStart: ctx.replaceStart,
      editEnd: ctx.replaceEnd,
      replacement,
      selectStart: caret,
      selectEnd: caret,
      retrigger: false,
    };
  }

  if (ctx.kind === "value") {
    const replacement = item.insertText;
    const nextText = text.slice(0, ctx.replaceStart) + replacement + text.slice(ctx.replaceEnd);
    const caret = ctx.replaceStart + replacement.length;
    return {
      text: nextText,
      editStart: ctx.replaceStart,
      editEnd: ctx.replaceEnd,
      replacement,
      selectStart: caret,
      selectEnd: caret,
      retrigger: false,
    };
  }

  // Key completion
  const editStart = ctx.missingCommaAt != null ? ctx.missingCommaAt : ctx.replaceStart;
  const prefix = ctx.missingCommaAt != null
    ? "," + text.slice(ctx.missingCommaAt, ctx.replaceStart)
    : "";

  if (ctx.hasColonAfter) {
    const keyText = JSON.stringify(item.name);
    const replacement = prefix + keyText;
    const nextText = text.slice(0, editStart) + replacement + text.slice(ctx.replaceEnd);
    const caret = editStart + replacement.length;
    return {
      text: nextText,
      editStart,
      editEnd: ctx.replaceEnd,
      replacement,
      selectStart: caret,
      selectEnd: caret,
      retrigger: false,
    };
  }

  const indent = getLineIndent(text, ctx.replaceStart);
  const multiline = text.includes("\n");
  const valTmpl = defaultValueTemplate(item.field, indent, multiline);
  const nextCh = nextNonWSChar(text, ctx.replaceEnd);
  const needsComma = nextCh !== "" && nextCh !== "," && nextCh !== "}" && nextCh !== "]";
  const keyPart = JSON.stringify(item.name) + ": ";
  const replacement = prefix + keyPart + valTmpl.text + (needsComma ? "," : "");
  const nextText = text.slice(0, editStart) + replacement + text.slice(ctx.replaceEnd);
  const valStart = editStart + prefix.length + keyPart.length;

  return {
    text: nextText,
    editStart,
    editEnd: ctx.replaceEnd,
    replacement,
    selectStart: valStart + valTmpl.cursorOffsetStart,
    selectEnd: valStart + valTmpl.cursorOffsetEnd,
    retrigger: !!valTmpl.autoTriggerValue,
  };
}

// ===========================================================================
// DOM Highlight Renderer & Interactive Editor Controller

/** Splits a string token's text into plain text + {{var}} spans without losing characters. */
function appendStringToken(parent, raw, baseCls) {
  let i = 0;
  const n = raw.length;
  while (i < n) {
    const start = raw.indexOf("{{", i);
    if (start < 0) {
      const span = document.createElement("span");
      span.className = baseCls;
      span.textContent = raw.slice(i);
      parent.appendChild(span);
      break;
    }
    const end = raw.indexOf("}}", start + 2);
    if (end < 0) {
      const span = document.createElement("span");
      span.className = baseCls;
      span.textContent = raw.slice(i);
      parent.appendChild(span);
      break;
    }
    if (start > i) {
      const span = document.createElement("span");
      span.className = baseCls;
      span.textContent = raw.slice(i, start);
      parent.appendChild(span);
    }
    const varSpan = document.createElement("span");
    varSpan.className = "tok-var";
    varSpan.textContent = raw.slice(start, end + 2);
    parent.appendChild(varSpan);
    i = end + 2;
  }
}

function tokenClass(tok) {
  if (tok.type === "ws") return "";
  if (tok.type === "punct") return "tok-punct";
  if (tok.type === "var") return "tok-var";
  if (tok.type === "number") return "tok-num";
  if (tok.type === "bool") return "tok-bool";
  if (tok.type === "null") return "tok-null";
  if (tok.type === "invalid") return "tok-err";
  if (tok.type === "string") {
    const parts = [tok.isKey ? "tok-key" : "tok-str"];
    if (tok.conflict) parts.push("tok-conflict");
    else if (tok.oneofGroup) parts.push("tok-oneof");
    if (tok.deprecated) parts.push("tok-deprecated");
    return parts.join(" ");
  }
  return "";
}

function renderHighlightLines(container, analysis) {
  const frag = document.createDocumentFragment();
  let lineIdx = 0;

  const makeLineDiv = (idx) => {
    const div = document.createElement("div");
    div.className = "code-line";
    const meta = analysis.lineMeta.get(idx);
    if (meta) {
      if (meta.error) div.classList.add("has-error");
      else if (meta.conflict) div.classList.add("has-conflict");
      else if (meta.deprecated) div.classList.add("has-deprecated");
      else if (meta.oneof) div.classList.add("has-oneof");
    }
    return div;
  };

  let curLine = makeLineDiv(lineIdx);
  frag.appendChild(curLine);

  for (const tok of analysis.tokens) {
    const cls = tokenClass(tok);
    if (!tok.raw.includes("\n")) {
      if (!cls) {
        curLine.appendChild(document.createTextNode(tok.raw));
      } else if (tok.type === "string" && !tok.isKey && tok.raw.includes("{{")) {
        appendStringToken(curLine, tok.raw, cls);
      } else {
        const span = document.createElement("span");
        span.className = cls;
        span.textContent = tok.raw;
        curLine.appendChild(span);
      }
      continue;
    }

    const parts = tok.raw.split("\n");
    for (let p = 0; p < parts.length; p++) {
      const seg = parts[p];
      if (seg) {
        if (!cls) {
          curLine.appendChild(document.createTextNode(seg));
        } else {
          const span = document.createElement("span");
          span.className = cls;
          span.textContent = seg;
          curLine.appendChild(span);
        }
      }
      if (p < parts.length - 1) {
        lineIdx++;
        curLine = makeLineDiv(lineIdx);
        frag.appendChild(curLine);
      }
    }
  }

  container.textContent = "";
  container.appendChild(frag);
}

function renderGutter(gutter, analysis, activeLine, onLineClick) {
  const frag = document.createDocumentFragment();
  for (let i = 0; i < analysis.lineCount; i++) {
    const meta = analysis.lineMeta.get(i);
    const row = document.createElement("div");
    row.className = "gutter-line" + (i === activeLine ? " is-active" : "");
    row.dataset.line = String(i);

    const mark = document.createElement("span");
    mark.className = "gutter-mark";
    if (meta) {
      if (meta.error) {
        mark.classList.add("is-error");
        row.title = meta.messages.join("\n");
      } else if (meta.conflict) {
        mark.classList.add("is-conflict");
        row.title = meta.messages.join("\n");
      } else if (meta.deprecated) {
        mark.classList.add("is-deprecated");
        row.title = meta.messages.join("\n");
      } else if (meta.oneof) {
        mark.classList.add("is-oneof");
        row.title = meta.messages.join("\n");
      }
    }

    const num = document.createElement("span");
    num.className = "gutter-num";
    num.textContent = String(i + 1);

    row.appendChild(mark);
    row.appendChild(num);
    if (meta) {
      row.classList.add("is-clickable");
      row.addEventListener("click", () => onLineClick(i));
    }
    frag.appendChild(row);
  }
  gutter.textContent = "";
  gutter.appendChild(frag);
}

/**
 * Finds the most relevant object + oneof groups for the cursor position.
 * Falls back to root-level oneof groups when cursor is not inside a nested oneof object.
 */
function findRelevantOneofContexts(analysis, cursorOffset) {
  const results = [];
  const seen = new Set();

  const addForObj = (obj) => {
    const groups = analysis.schema.oneofByParent.get(obj.parentPath) || [];
    if (groups.length === 0) return;
    const sameParent = analysis.objects.filter((o) => o.parentPath === obj.parentPath);
    const objIndex = Math.max(0, sameParent.indexOf(obj));
    for (const group of groups) {
      const k = `${obj.parentPath}#${objIndex}:${group.name}`;
      if (seen.has(k)) continue;
      seen.add(k);
      results.push({ obj, objIndex, group });
    }
  };

  // Deepest enclosing object at cursor offset
  let enclosing = null;
  for (const obj of analysis.objects) {
    const objEnd = obj.scopeEnd ?? obj.end;
    if (cursorOffset >= obj.start && cursorOffset <= objEnd) {
      if (!enclosing || (objEnd - obj.start) <= ((enclosing.scopeEnd ?? enclosing.end) - enclosing.start)) {
        enclosing = obj;
      }
    }
  }
  if (enclosing) addForObj(enclosing);

  // Always include root-level oneof groups (up to 4) so user can switch them at any time.
  const rootObj = analysis.objects.find((o) => o.parentPath === "");
  if (rootObj) {
    const rootGroups = analysis.schema.oneofByParent.get("") || [];
    for (const group of rootGroups.slice(0, 4)) {
      const k = `#0:${group.name}`;
      if (seen.has(k)) continue;
      seen.add(k);
      results.push({ obj: rootObj, objIndex: 0, group });
    }
  }

  return results;
}

/**
 * Creates and manages the syntax-highlighted, schema-aware JSON body editor.
 */
export function createBodyEditor({ shell, gutter, highlight, textarea, schemaBar, summaryEl, onChange }) {
  let currentOp = null;
  let currentMode = "json";
  let currentVars = [];
  let lastAnalysis = null;
  let lastRenderedValue = null;
  let activeLine = -1;
  let errorCycleIdx = 0;
  let warnCycleIdx = 0;

  // Autocomplete popup state
  let acPopup = null;
  let acListEl = null;
  let acCtx = null;
  let acIndex = 0;
  let measureCtx = null;

  function measureLinePrefixWidth(prefix, cs) {
    const expanded = prefix.replace(/\t/g, "  ");
    if (!expanded) return 0;
    if (!measureCtx) {
      const canvas = document.createElement("canvas");
      measureCtx = canvas.getContext("2d");
    }
    if (!measureCtx) return expanded.length * 7.5;
    const font = cs.font && cs.font !== ""
      ? cs.font
      : `${cs.fontWeight || "400"} ${cs.fontSize || "12.5px"} ${cs.fontFamily || "monospace"}`;
    measureCtx.font = font;
    return measureCtx.measureText(expanded).width;
  }

  function appendHighlightedLabel(parent, label, query) {
    if (!query) {
      parent.textContent = label;
      return;
    }
    const idx = label.toLowerCase().indexOf(query.toLowerCase());
    if (idx < 0) {
      parent.textContent = label;
      return;
    }
    if (idx > 0) parent.appendChild(document.createTextNode(label.slice(0, idx)));
    const mark = el("span", { class: "ac-match", text: label.slice(idx, idx + query.length) });
    parent.appendChild(mark);
    if (idx + query.length < label.length) {
      parent.appendChild(document.createTextNode(label.slice(idx + query.length)));
    }
  }

  function closeAutocomplete() {
    const wasOpen = !!acPopup;
    if (acPopup) {
      acPopup.remove();
      acPopup = null;
      acListEl = null;
    }
    acCtx = null;
    acIndex = 0;
    return wasOpen;
  }

  function positionAutocompletePopup() {
    if (!acPopup || !acCtx || !lastAnalysis) return;
    const raw = textarea.value || "";
    const cursor = textarea.selectionStart || 0;
    const lineIdx = lineAtOffset(lastAnalysis.lineStarts, cursor);
    const lineStart = lastAnalysis.lineStarts[lineIdx] ?? 0;

    // Anchor horizontally at the start of the active token on the same line so typing doesn't jitter.
    const anchorOffset = acCtx.replaceStart >= lineStart && acCtx.replaceStart <= cursor
      ? acCtx.replaceStart
      : cursor;
    const cs = window.getComputedStyle(textarea);
    const padTop = parseFloat(cs.paddingTop) || 10;
    const padLeft = parseFloat(cs.paddingLeft) || 12;
    const lineHeight = parseFloat(cs.lineHeight) || 20;
    const rect = textarea.getBoundingClientRect();

    const prefixWidth = measureLinePrefixWidth(raw.slice(lineStart, anchorOffset), cs);
    const caretX = rect.left + padLeft + prefixWidth - textarea.scrollLeft;
    const caretY = rect.top + padTop + lineIdx * lineHeight - textarea.scrollTop;

    // Hide if the caret line is scrolled outside the visible editor viewport.
    if (caretY + lineHeight < rect.top || caretY > rect.bottom) {
      closeAutocomplete();
      return;
    }

    const pw = acPopup.offsetWidth || 280;
    const ph = acPopup.offsetHeight || 180;
    const margin = 8;

    let left = Math.max(rect.left + 4, Math.min(caretX, rect.right - 24));
    left = Math.max(margin, Math.min(left, window.innerWidth - pw - margin));

    let top = caretY + lineHeight + 2;
    if (top + ph > window.innerHeight - margin) {
      const above = caretY - ph - 2;
      if (above >= margin) top = above;
      else top = Math.max(margin, window.innerHeight - ph - margin);
    }

    acPopup.style.left = `${Math.round(left)}px`;
    acPopup.style.top = `${Math.round(top)}px`;
  }

  function setAcIndex(nextIdx) {
    if (!acCtx || !acListEl) return;
    const count = acCtx.items.length;
    if (count === 0) return;
    acIndex = ((nextIdx % count) + count) % count;
    const rows = acListEl.children;
    for (let i = 0; i < rows.length; i++) {
      const active = i === acIndex;
      rows[i].classList.toggle("is-active", active);
      rows[i].setAttribute("aria-selected", active ? "true" : "false");
    }
    const activeRow = rows[acIndex];
    if (activeRow) activeRow.scrollIntoView({ block: "nearest" });
  }

  function acceptCompletion(idx) {
    if (!acCtx) return;
    const item = acCtx.items[idx];
    if (!item) return;
    const ctx = acCtx;
    closeAutocomplete();

    const raw = textarea.value || "";
    const res = applyCompletion(raw, ctx, item);
    textarea.focus();
    textarea.setRangeText(res.replacement, res.editStart, res.editEnd, "end");
    textarea.setSelectionRange(res.selectStart, res.selectEnd);

    onChange(textarea.value);
    refresh();

    if (res.retrigger) {
      openAutocomplete(true);
    }
  }

  function renderAutocompletePopup() {
    if (!acCtx || acCtx.items.length === 0) {
      closeAutocomplete();
      return;
    }

    if (!acPopup) {
      acPopup = el("div", {
        class: "ac-popup",
        role: "listbox",
        "aria-label": t("bodyDiag.acAria"),
      });
      acListEl = el("div", { class: "ac-list" });
      acPopup.appendChild(acListEl);
      acPopup.appendChild(el("div", {
        class: "ac-footer",
        text: t("bodyDiag.acFooter"),
      }));
      document.body.appendChild(acPopup);
    }

    const frag = document.createDocumentFragment();
    const query = acCtx.query || "";
    const items = acCtx.items;
    if (acIndex >= items.length) acIndex = 0;

    items.forEach((item, idx) => {
      const cls = ["ac-item"];
      if (idx === acIndex) cls.push("is-active");
      if (item.deprecated) cls.push("is-deprecated");
      if (item.kind === "var") cls.push("is-var");

      const tipParts = [];
      if (item.kind === "key") {
        if (item.protoName && item.protoName !== item.name) tipParts.push(`proto: ${item.protoName}`);
        if (item.required) tipParts.push(t("bodyDiag.requiredField"));
        if (item.oneofName) {
          tipParts.push(
            item.oneofConflictWith
              ? t("bodyDiag.oneofAlreadySet", { name: item.oneofName, other: item.oneofConflictWith })
              : t("bodyDiag.oneofGroup", { name: item.oneofName }),
          );
        }
        if (item.deprecated) tipParts.push(t("bodyDiag.deprecated"));
      } else if (item.kind === "value") {
        if (item.deprecated) tipParts.push(t("bodyDiag.deprecatedValue"));
      } else if (item.kind === "var") {
        if (item.detail) tipParts.push(item.detail);
        if (item.secret) tipParts.push(t("bodyDiag.secret"));
      }

      const row = el("button", {
        type: "button",
        class: cls.join(" "),
        role: "option",
        "aria-selected": idx === acIndex ? "true" : "false",
        title: tipParts.length > 0 ? tipParts.join(" · ") : undefined,
      });
      row.addEventListener("mousedown", (e) => {
        // Prevent textarea blur before applying completion.
        e.preventDefault();
        acceptCompletion(idx);
      });
      row.addEventListener("mouseenter", () => {
        if (acIndex !== idx) setAcIndex(idx);
      });

      const dotCls = item.kind === "var"
        ? "ac-dot is-var"
        : item.kind === "value"
          ? "ac-dot is-val"
          : item.oneofName
            ? "ac-dot is-oneof"
            : "ac-dot is-key";
      row.appendChild(el("span", { class: dotCls, "aria-hidden": "true" }));

      const main = el("span", { class: "ac-main" });
      const labelEl = el("span", { class: "ac-label" });
      appendHighlightedLabel(labelEl, item.label, query);
      main.appendChild(labelEl);
      if (item.kind === "key" && item.protoName && item.protoName !== item.name && query &&
          item.protoName.toLowerCase().includes(query.toLowerCase()) &&
          !item.name.toLowerCase().includes(query.toLowerCase())) {
        main.appendChild(el("span", { class: "ac-alias", text: item.protoName }));
      }
      row.appendChild(main);

      const badges = el("span", { class: "ac-badges" });
      if (item.required) {
        badges.appendChild(el("span", { class: "ac-badge is-req", text: t("bodyDiag.reqBadge") }));
      }
      if (item.oneofName) {
        badges.appendChild(el("span", {
          class: "ac-badge is-oneof" + (item.oneofConflictWith ? " is-conflict" : ""),
          text: "oneof",
        }));
      }
      if (item.secret) {
        badges.appendChild(el("span", { class: "ac-badge is-secret", text: t("bodyDiag.secret") }));
      }
      if (item.deprecated) {
        badges.appendChild(el("span", { class: "ac-badge is-dep", text: "dep" }));
      }
      if (badges.childNodes.length > 0) row.appendChild(badges);

      const typeText = item.kind === "var" ? (item.detail || "var") : (item.type || "");
      if (typeText) {
        row.appendChild(el("span", { class: "ac-type", text: typeText }));
      }

      frag.appendChild(row);
    });

    acListEl.textContent = "";
    acListEl.appendChild(frag);
    positionAutocompletePopup();
  }

  function openAutocomplete(manual = false) {
    if (currentMode !== "json" || !lastAnalysis) {
      closeAutocomplete();
      return;
    }
    const raw = textarea.value || "";
    if (raw.length > MAX_HIGHLIGHT_CHARS) {
      closeAutocomplete();
      return;
    }
    if (textarea.selectionStart !== textarea.selectionEnd) {
      closeAutocomplete();
      return;
    }
    const cursor = textarea.selectionStart || 0;
    const ctx = getCompletionContext(raw, cursor, lastAnalysis, currentVars, { manual });
    if (!ctx || ctx.items.length === 0) {
      closeAutocomplete();
      return;
    }
    acCtx = ctx;
    acIndex = 0;
    renderAutocompletePopup();
  }

  function syncScroll() {
    highlight.scrollTop = textarea.scrollTop;
    highlight.scrollLeft = textarea.scrollLeft;
    gutter.scrollTop = textarea.scrollTop;
  }

  function focusRange(start, end) {
    textarea.focus();
    textarea.setSelectionRange(start, end);
    // Scroll target line into view smoothly.
    if (lastAnalysis) {
      const line = lineAtOffset(lastAnalysis.lineStarts, start);
      const targetY = Math.max(0, line * 20 - textarea.clientHeight / 3);
      textarea.scrollTop = targetY;
      syncScroll();
      updateCursorUI();
    }
  }

  function applyEditedText(nextText, selectStart, selectEnd) {
    textarea.value = nextText;
    onChange(nextText);
    refresh();
    focusRange(selectStart, selectEnd);
  }

  function collectErrorItems(analysis) {
    const items = [];
    if (analysis.syntaxError) {
      const line = analysis.syntaxErrorLine >= 0 ? analysis.syntaxErrorLine : 0;
      const offset = analysis.lineStarts[line] ?? 0;
      items.push({
        kind: "syntax",
        line,
        start: offset,
        end: offset,
        message: analysis.syntaxErrorLine >= 0
          ? t("bodyDiag.jsonErrorLine", { line: line + 1, error: analysis.syntaxError })
          : t("bodyDiag.jsonError", { error: analysis.syntaxError }),
      });
    }
    for (const c of analysis.conflicts) items.push(c);
    return items;
  }

  function renderSummary(errorItems, warnItems) {
    if (!summaryEl) return;
    summaryEl.textContent = "";
    if (currentMode !== "json") return;

    if (errorItems.length > 0) {
      const btn = el("button", {
        type: "button",
        class: "diag-counter is-error",
        title: t("bodyDiag.errorsTitle", { count: errorItems.length, list: errorItems.map((e) => "• " + e.message).join("\n") }),
        "aria-label": t("bodyDiag.errorsAria", { count: errorItems.length }),
        onclick: () => {
          const item = errorItems[errorCycleIdx % errorItems.length];
          errorCycleIdx = (errorCycleIdx + 1) % errorItems.length;
          focusRange(item.start, item.end);
        },
      });
      btn.appendChild(icon("alert-circle", 13));
      btn.appendChild(el("span", { text: String(errorItems.length) }));
      summaryEl.appendChild(btn);
    }

    if (warnItems.length > 0) {
      const btn = el("button", {
        type: "button",
        class: "diag-counter is-warn",
        title: t("bodyDiag.warningsTitle", { count: warnItems.length, list: warnItems.map((w) => "• " + w.message).join("\n") }),
        "aria-label": t("bodyDiag.warningsAria", { count: warnItems.length }),
        onclick: () => {
          const item = warnItems[warnCycleIdx % warnItems.length];
          warnCycleIdx = (warnCycleIdx + 1) % warnItems.length;
          focusRange(item.start, item.end);
        },
      });
      btn.appendChild(icon("alert", 13));
      btn.appendChild(el("span", { text: String(warnItems.length) }));
      summaryEl.appendChild(btn);
    }
  }

  function renderSchemaBar() {
    if (!lastAnalysis || currentMode !== "json") {
      schemaBar.textContent = "";
      schemaBar.classList.add("hidden");
      return;
    }

    const errorItems = collectErrorItems(lastAnalysis);
    const { conflicts, deprecatedList } = lastAnalysis;
    const cursor = textarea.selectionStart || 0;
    const oneofContexts = findRelevantOneofContexts(lastAnalysis, cursor);

    if (errorItems.length === 0 && deprecatedList.length === 0 && oneofContexts.length === 0) {
      schemaBar.textContent = "";
      schemaBar.classList.add("hidden");
      return;
    }

    const frag = document.createDocumentFragment();

    // 1. JSON syntax error
    if (lastAnalysis.syntaxError) {
      const synItem = errorItems[0];
      const row = el("div", { class: "schema-row is-conflict" });
      row.appendChild(el("span", { class: "schema-icon is-error" }));
      row.lastChild.appendChild(icon("alert-circle", 13));
      row.appendChild(el("button", {
        type: "button",
        class: "schema-msg-btn",
        text: synItem.message,
        title: t("bodyDiag.jumpSyntax"),
        onclick: () => focusRange(synItem.start, synItem.end),
      }));
      frag.appendChild(row);
    }

    // 2. Oneof conflicts with 1-click resolution
    for (const c of conflicts) {
      const sameParent = lastAnalysis.objects.filter((o) => o.parentPath === c.obj.parentPath);
      const objIndex = Math.max(0, sameParent.indexOf(c.obj));
      const row = el("div", { class: "schema-row is-conflict" });
      const iconWrap = el("span", { class: "schema-icon is-error" });
      iconWrap.appendChild(icon("alert-circle", 13));
      row.appendChild(iconWrap);
      row.appendChild(el("button", {
        type: "button",
        class: "schema-msg-btn",
        text: c.message,
        title: t("bodyDiag.jumpConflict"),
        onclick: () => focusRange(c.start, c.end),
      }));

      const actions = el("span", { class: "schema-pills" });
      for (const p of c.present) {
        const fieldDef = c.group.fields.find((f) => f.jsonName === p.canonicalKey) || { jsonName: p.canonicalKey };
        actions.appendChild(el("button", {
          type: "button",
          class: "schema-pill is-fix",
          text: t("bodyDiag.keepField", { field: p.rawKey }),
          title: t("bodyDiag.removeOtherOneof", { name: c.group.name }),
          onclick: () => {
            const res = applyOneofSwitch(textarea.value, currentOp, c.obj.parentPath, objIndex, c.group, fieldDef);
            applyEditedText(res.text, res.selectStart, res.selectEnd);
          },
        }));
      }
      row.appendChild(actions);
      frag.appendChild(row);
    }

    // 3. Deprecated fields / enum values currently in the body
    if (deprecatedList.length > 0) {
      const row = el("div", { class: "schema-row is-deprecated" });
      const iconWrap = el("span", { class: "schema-icon is-warn" });
      iconWrap.appendChild(icon("alert", 13));
      row.appendChild(iconWrap);
      row.appendChild(el("span", { class: "schema-label", text: `deprecated (${deprecatedList.length}):` }));
      const pills = el("span", { class: "schema-pills" });
      for (const d of deprecatedList) {
        pills.appendChild(el("button", {
          type: "button",
          class: "schema-pill is-deprecated",
          text: `${d.label} (${t("bodyDiag.lineShort", { line: d.line + 1 })})`,
          title: d.message,
          onclick: () => focusRange(d.start, d.end),
        }));
      }
      row.appendChild(pills);
      frag.appendChild(row);
    }

    // 4. Active oneof group switchers
    for (const ctx of oneofContexts) {
      const { obj, objIndex, group } = ctx;
      const fieldSet = new Set(group.fields.map((f) => f.jsonName));
      const present = obj.properties.filter((p) => fieldSet.has(p.canonicalKey));
      const presentMap = new Map(present.map((p) => [p.canonicalKey, p]));
      const isConflict = present.length >= 2;
      const prefixLabel = group.parentPath ? `${group.parentPath} · ` : "";

      const row = el("div", { class: "schema-row is-oneof" });
      row.appendChild(el("span", { class: "schema-dot " + (isConflict ? "is-conflict" : "is-oneof") }));
      row.appendChild(el("span", {
        class: "schema-label",
        text: `${prefixLabel}oneof ${group.name}:`,
        title: t("bodyDiag.oneofSwitchTitle"),
      }));

      const pills = el("span", { class: "schema-pills" });
      for (const f of group.fields) {
        const matchedProp = presentMap.get(f.jsonName);
        const cls = ["schema-pill"];
        if (matchedProp) cls.push(isConflict ? "is-conflict" : "is-active");
        if (f.deprecated) cls.push("is-deprecated");
        const displayName = matchedProp ? matchedProp.rawKey : f.jsonName;
        const tipParts = [];
        if (matchedProp && !isConflict) tipParts.push(t("bodyDiag.activeBranch"));
        else if (matchedProp && isConflict) tipParts.push(t("bodyDiag.keepOnlyThis"));
        else tipParts.push(t("bodyDiag.switchOneofTo", { group: group.name, field: f.jsonName }));
        if (f.protoName && f.protoName !== f.jsonName) tipParts.push(`proto: ${f.protoName}`);
        if (f.deprecated) tipParts.push(t("bodyDiag.deprecated"));

        pills.appendChild(el("button", {
          type: "button",
          class: cls.join(" "),
          text: displayName,
          title: tipParts.join(" · "),
          onclick: () => {
            if (matchedProp && !isConflict) {
              focusRange(matchedProp.keyToken.start, matchedProp.keyToken.end);
              return;
            }
            const res = applyOneofSwitch(textarea.value, currentOp, obj.parentPath, objIndex, group, f);
            applyEditedText(res.text, res.selectStart, res.selectEnd);
          },
        }));
      }
      row.appendChild(pills);
      frag.appendChild(row);
    }

    schemaBar.textContent = "";
    schemaBar.appendChild(frag);
    schemaBar.classList.remove("hidden");
  }

  function updateCursorUI() {
    if (!lastAnalysis || currentMode !== "json") return;
    const nextLine = lineAtOffset(lastAnalysis.lineStarts, textarea.selectionStart || 0);
    if (nextLine !== activeLine) {
      const prev = gutter.querySelector(".gutter-line.is-active");
      if (prev) prev.classList.remove("is-active");
      activeLine = nextLine;
      const cur = gutter.children[activeLine];
      if (cur) cur.classList.add("is-active");
    }
    renderSchemaBar();
  }

  function refresh() {
    const raw = textarea.value || "";
    lastRenderedValue = raw;
    const enableHighlight = currentMode === "json" && raw.length <= MAX_HIGHLIGHT_CHARS;
    shell.classList.toggle("is-highlighted", enableHighlight);
    gutter.classList.toggle("hidden", !enableHighlight);
    highlight.classList.toggle("hidden", !enableHighlight);

    if (summaryEl) summaryEl.textContent = "";

    if (currentMode !== "json") {
      lastAnalysis = null;
      closeAutocomplete();
      schemaBar.textContent = "";
      schemaBar.classList.add("hidden");
      return;
    }

    if (!enableHighlight) {
      // Large JSON fallback: syntax check only without heavy DOM tokenization.
      lastAnalysis = null;
      closeAutocomplete();
      const syntax = validateJSONWithVars(raw);
      if (syntax.error) {
        const msg = t("bodyDiag.jsonError", { error: syntax.error });
        renderSummary([{ kind: "syntax", line: Math.max(0, syntax.errorLine), start: 0, end: 0, message: msg }], []);
        const row = el("div", { class: "schema-row is-conflict" });
        const iconWrap = el("span", { class: "schema-icon is-error" });
        iconWrap.appendChild(icon("alert-circle", 13));
        row.appendChild(iconWrap);
        row.appendChild(el("span", { class: "schema-msg-btn", text: msg }));
        schemaBar.textContent = "";
        schemaBar.appendChild(row);
        schemaBar.classList.remove("hidden");
      } else {
        schemaBar.textContent = "";
        schemaBar.classList.add("hidden");
      }
      return;
    }

    lastAnalysis = analyzeJSONBody(raw, currentOp);
    activeLine = lineAtOffset(lastAnalysis.lineStarts, textarea.selectionStart || 0);

    renderHighlightLines(highlight, lastAnalysis);
    renderGutter(gutter, lastAnalysis, activeLine, (line) => {
      const offset = lastAnalysis.lineStarts[line] ?? 0;
      const diag = lastAnalysis.diagnostics.find((d) => d.line === line);
      if (diag) focusRange(diag.start, diag.end);
      else focusRange(offset, offset);
    });

    const errorItems = collectErrorItems(lastAnalysis);
    renderSummary(errorItems, lastAnalysis.deprecatedList);
    renderSchemaBar();
    syncScroll();
  }

  textarea.addEventListener("input", () => {
    refresh();
    openAutocomplete(false);
  });

  textarea.addEventListener("keydown", (e) => {
    if (currentMode !== "json") return;

    // Manual trigger: Ctrl+Space (cross-platform) or Option/Alt+Escape (macOS standard).
    const isManualTrigger =
      (e.ctrlKey && !e.metaKey && !e.altKey && e.code === "Space") ||
      (e.altKey && !e.ctrlKey && !e.metaKey && e.key === "Escape");
    if (isManualTrigger) {
      e.preventDefault();
      e.stopPropagation();
      openAutocomplete(true);
      return;
    }

    if (!acCtx || !acPopup) return;

    if (e.key === "ArrowDown") {
      e.preventDefault();
      setAcIndex(acIndex + 1);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setAcIndex(acIndex - 1);
    } else if (e.key === "PageDown") {
      e.preventDefault();
      setAcIndex(Math.min(acCtx.items.length - 1, acIndex + 6));
    } else if (e.key === "PageUp") {
      e.preventDefault();
      setAcIndex(Math.max(0, acIndex - 6));
    } else if (e.key === "Tab" && !e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey) {
      e.preventDefault();
      e.stopImmediatePropagation();
      acceptCompletion(acIndex);
    } else if (e.key === "Enter" && !e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey) {
      e.preventDefault();
      e.stopImmediatePropagation();
      acceptCompletion(acIndex);
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      closeAutocomplete();
    }
  });

  textarea.addEventListener("scroll", () => {
    syncScroll();
    closeAutocomplete();
  });
  textarea.addEventListener("keyup", (e) => {
    updateCursorUI();
    if (e.key === "ArrowLeft" || e.key === "ArrowRight" || e.key === "Home" || e.key === "End") {
      closeAutocomplete();
    }
  });
  textarea.addEventListener("click", () => {
    updateCursorUI();
    closeAutocomplete();
  });
  textarea.addEventListener("focus", updateCursorUI);
  textarea.addEventListener("blur", () => closeAutocomplete());

  document.addEventListener("mousedown", (e) => {
    if (acPopup && !acPopup.contains(e.target) && e.target !== textarea) {
      closeAutocomplete();
    }
  }, true);
  window.addEventListener("resize", () => closeAutocomplete());
  window.addEventListener("blur", () => closeAutocomplete());

  return {
    setContext({ mode, op, variables }) {
      const nextMode = mode || "none";
      const nextOp = op || null;
      if (Array.isArray(variables)) currentVars = variables;
      const contextChanged = nextMode !== currentMode || nextOp !== currentOp;
      currentMode = nextMode;
      currentOp = nextOp;
      if (contextChanged || (textarea.value || "") !== lastRenderedValue) {
        closeAutocomplete();
        refresh();
      }
    },
    refresh,
    syncScroll,
    closeAutocomplete,
    isAutocompleteOpen() {
      return !!(acPopup && acCtx);
    },
    getAnalysis() {
      return lastAnalysis;
    },
  };
}
