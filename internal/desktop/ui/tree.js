// Pure helpers for sidebar tree presentation, grouping, path-tree compaction,
// and multi-token search. Zero DOM or runtime dependencies.

const SERVICE_SUFFIX = "Service";

/**
 * Splits a search query into lowercase whitespace-delimited tokens.
 * @param {string} query
 * @returns {string[]}
 */
export function tokenizeQuery(query) {
  return String(query || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
}

/**
 * Returns true if every token appears in the combined text parts (case-insensitive).
 * @param {string[]} tokens
 * @param {...(string|undefined|null)} parts
 * @returns {boolean}
 */
export function matchesTokens(tokens, ...parts) {
  if (!tokens || tokens.length === 0) return true;
  const hay = parts.filter(Boolean).join(" ").toLowerCase();
  return tokens.every((t) => hay.includes(t));
}

/**
 * Returns the short name of a dotted gRPC service or raw tag name.
 * @param {string} group
 * @returns {string}
 */
export function shortGroupName(group) {
  const g = String(group || "").trim();
  if (!g) return "default";
  const dot = g.lastIndexOf(".");
  return dot >= 0 && dot < g.length - 1 ? g.slice(dot + 1) : g;
}

/**
 * Strips a single trailing "Service" suffix when the remaining stem is non-empty.
 * Example: "PodService" -> "Pod", "ServiceService" -> "Service", "Service" -> "Service".
 * @param {string} name
 * @returns {string}
 */
export function stripServiceSuffix(name) {
  const s = String(name || "");
  if (s.length > SERVICE_SUFFIX.length && s.endsWith(SERVICE_SUFFIX)) {
    return s.slice(0, -SERVICE_SUFFIX.length);
  }
  return s;
}

/**
 * Computes collision-safe human-readable labels for all groups in a collection.
 * - For dotted gRPC service names, prefers the shortest unique dot-suffix.
 * - When most groups end with "Service" (e.g. protoc-gen-openapi / gRPC specs),
 *   strips a single trailing "Service" suffix where it does not cause collisions.
 *
 * @param {Array<{group?: string}>} operations
 * @returns {Map<string, string>} raw group -> display label
 */
export function buildGroupLabelMap(operations) {
  const uniqueGroups = [];
  const seen = new Set();
  for (const op of operations || []) {
    const raw = (op.group || "default").trim() || "default";
    if (!seen.has(raw)) {
      seen.add(raw);
      uniqueGroups.push(raw);
    }
  }

  // Step 1: Resolve shortest unique dot-suffix for dotted names (e.g. gRPC packages).
  const baseLabels = new Map();
  const segmentsByGroup = new Map();
  const depthByGroup = new Map();
  for (const g of uniqueGroups) {
    const segs = g.includes(".") ? g.split(".").filter(Boolean) : [g];
    segmentsByGroup.set(g, segs);
    depthByGroup.set(g, 1);
  }

  for (let iter = 0; iter < 16; iter++) {
    const buckets = new Map();
    for (const g of uniqueGroups) {
      const segs = segmentsByGroup.get(g);
      const d = depthByGroup.get(g);
      const candidate = segs.slice(-d).join(".");
      if (!buckets.has(candidate)) buckets.set(candidate, []);
      buckets.get(candidate).push(g);
    }
    let hadCollision = false;
    for (const groupList of buckets.values()) {
      if (groupList.length <= 1) continue;
      for (const g of groupList) {
        const segs = segmentsByGroup.get(g);
        const d = depthByGroup.get(g);
        if (d < segs.length) {
          depthByGroup.set(g, d + 1);
          hadCollision = true;
        }
      }
    }
    if (!hadCollision) break;
  }

  for (const g of uniqueGroups) {
    const segs = segmentsByGroup.get(g);
    const d = depthByGroup.get(g);
    baseLabels.set(g, segs.slice(-d).join("."));
  }

  // Step 2: Strip redundant trailing "Service" if prevalent in the collection and collision-free.
  const nonDefault = uniqueGroups.filter((g) => g !== "default");
  const serviceCount = nonDefault.filter((g) => {
    const lbl = baseLabels.get(g) || "";
    return lbl.length > SERVICE_SUFFIX.length && lbl.endsWith(SERVICE_SUFFIX);
  }).length;
  const shouldStripService = serviceCount >= 2 || (nonDefault.length > 0 && serviceCount / nonDefault.length >= 0.5);

  if (!shouldStripService) return baseLabels;

  const proposed = new Map();
  const counts = new Map();
  for (const g of uniqueGroups) {
    const base = baseLabels.get(g) || g;
    const stripped = g === "default" ? base : stripServiceSuffix(base);
    proposed.set(g, stripped);
    const key = stripped.toLowerCase();
    counts.set(key, (counts.get(key) || 0) + 1);
  }

  const finalLabels = new Map();
  for (const g of uniqueGroups) {
    const base = baseLabels.get(g) || g;
    const cand = proposed.get(g) || base;
    finalLabels.set(g, counts.get(cand.toLowerCase()) === 1 ? cand : base);
  }
  return finalLabels;
}

/**
 * Removes redundant group prefix (e.g. "PodService_ListPodLogs" -> "ListPodLogs")
 * or redundant leading HTTP method prefix ("GET /v1/users" -> "/v1/users") from op.name.
 *
 * @param {{name?: string, group?: string, method?: string, path?: string, protocol?: string}} op
 * @returns {string}
 */
export function cleanOperationName(op) {
  const raw = String(op?.name || "").trim();
  if (!raw) return String(op?.path || "");

  // Avoid "GET  GET /v1/orders" when OpenAPI fell back to "METHOD /path".
  const method = String(op?.method || "").toUpperCase();
  if (op?.protocol !== "grpc" && method && op?.path && raw.toUpperCase() === `${method} ${String(op.path).toUpperCase()}`) {
    return op.path;
  }

  const group = String(op?.group || "").trim();
  if (!group || group === "default") return raw;

  const shortG = shortGroupName(group);
  const stemG = stripServiceSuffix(shortG);
  const prefixes = [...new Set([group, shortG, stemG].filter(Boolean))].sort((a, b) => b.length - a.length);
  const lowerRaw = raw.toLowerCase();

  for (const prefix of prefixes) {
    const lp = prefix.toLowerCase();
    if (!lowerRaw.startsWith(lp) || raw.length <= prefix.length) continue;
    const sep = raw[prefix.length];
    if (sep === "_" || sep === "." || sep === ":" || sep === "/" || sep === "-") {
      const rest = raw.slice(prefix.length + 1).replace(/^[_.:/-]+/, "").trim();
      if (rest) return rest;
    }
  }
  return raw;
}

/**
 * Extracts a concise single-line summary from a possibly multi-line description.
 * @param {string} desc
 * @returns {string}
 */
export function firstDescriptionLine(desc) {
  const text = String(desc || "").trim();
  if (!text) return "";
  const firstLine = text.split(/\r?\n/)[0].trim();
  if (!firstLine) return "";
  // Trim trailing period for cleaner tree labels (keep "..." if any).
  if (firstLine.endsWith(".") && !firstLine.endsWith("...")) {
    return firstLine.slice(0, -1).trim();
  }
  return firstLine;
}

/**
 * Computes a shared leading URL prefix (in segments) across HTTP paths in a group
 * so tag-mode "path" labels can omit repetitive boilerplate like
 * "/v1/dashboard/clusters/{clusterId}".
 * Keeps the last shared static segment when trimming so results never look like bare "…/".
 *
 * @param {string[]} paths
 * @returns {string} prefix to strip (without trailing slash), or "" if nothing to trim
 */
export function computeCommonPathPrefix(paths) {
  const segLists = (paths || [])
    .filter((p) => typeof p === "string" && p.startsWith("/"))
    .map((p) => p.split("/").filter(Boolean));
  if (segLists.length < 2) return "";

  let commonLen = segLists[0].length;
  for (let i = 1; i < segLists.length; i++) {
    const cur = segLists[i];
    const limit = Math.min(commonLen, cur.length);
    let j = 0;
    while (j < limit && cur[j] === segLists[0][j]) j++;
    commonLen = j;
    if (commonLen === 0) return "";
  }

  // Never strip the entire path of any item: leave at least 1 trailing segment on every item.
  const minLen = Math.min(...segLists.map((s) => s.length));
  const trimLen = Math.min(commonLen, minLen - 1);
  if (trimLen < 2) return "";

  return "/" + segLists[0].slice(0, trimLen).join("/");
}

/**
 * Formats an operation's display label for the selected label mode ("name" | "path" | "desc").
 *
 * @param {object} op
 * @param {{labelMode?: string, relPath?: string, commonPrefix?: string, groupPrefix?: string}} [opts]
 * @returns {string}
 */
export function formatOperationLabel(op, { labelMode = "name", relPath = "", commonPrefix = "", groupPrefix = "" } = {}) {
  if (labelMode === "desc") {
    return firstDescriptionLine(op?.description) || cleanOperationName(op);
  }
  if (labelMode === "path") {
    if (op?.protocol === "grpc") {
      return op.path ? op.path.split("/").pop() || op.name : cleanOperationName(op);
    }
    if (relPath) return relPath;
    const p = String(op?.path || "");
    if (commonPrefix && p.startsWith(commonPrefix + "/")) {
      return "…" + p.slice(commonPrefix.length);
    }
    return p || cleanOperationName(op);
  }
  const clean = cleanOperationName(op);
  if (groupPrefix && op?.name && clean !== op.name) {
    return `${groupPrefix} · ${clean}`;
  }
  return clean;
}

/**
 * Builds a rich multi-line tooltip for an operation row.
 * @param {object} op
 * @returns {string}
 */
export function formatOperationTooltip(op) {
  const lines = [];
  const method = op.protocol === "grpc" ? "gRPC" : (op.method || "GET");
  if (op.path) lines.push(`${method} ${op.path}`);
  const clean = cleanOperationName(op);
  if (op.name && op.name !== clean) lines.push(op.name);
  const desc = String(op.description || "").trim();
  if (desc) {
    lines.push(desc.length > 260 ? desc.slice(0, 257).trimEnd() + "…" : desc);
  }
  return lines.join("\n");
}

// ---------------------------------------------------------------------------
// Path-based hierarchical tree builder

function splitHTTPPathSegments(rawPath) {
  const raw = String(rawPath || "").split("/").filter(Boolean);
  const out = [];
  for (const seg of raw) {
    const colon = seg.indexOf(":");
    if (colon > 0) {
      out.push(seg.slice(0, colon), seg.slice(colon));
    } else {
      out.push(seg);
    }
  }
  return out;
}

function isParamSegment(seg) {
  return seg.startsWith("{") && seg.endsWith("}");
}

function isActionSegment(seg) {
  return seg.startsWith(":");
}

function makeTrieNode(segment, kind) {
  return {
    segment,
    kind, // "http" | "grpc"
    fullPath: "",
    children: new Map(),
    ops: [],
    totalOps: 0,
  };
}

function countOps(node) {
  let total = node.ops.length;
  for (const child of node.children.values()) {
    total += countOps(child);
  }
  node.totalOps = total;
  return total;
}

function foldHTTPNode(node, isRoot) {
  for (const child of node.children.values()) {
    foldHTTPNode(child, false);
  }
  countOps(node);
  if (isRoot) return;

  for (const [key, child] of [...node.children.entries()]) {
    if (child.children.size > 0) continue;
    const shouldFold =
      isActionSegment(child.segment) ||
      isParamSegment(child.segment) ||
      child.totalOps === 1;
    if (shouldFold) {
      node.ops.push(...child.ops);
      node.children.delete(key);
    }
  }
  countOps(node);
}

function compactNode(node, sep) {
  for (const child of node.children.values()) {
    compactNode(child, sep);
  }
  while (node.ops.length === 0 && node.children.size === 1) {
    const [onlyChild] = node.children.values();
    if (onlyChild.kind !== node.kind) break;
    const joiner = isActionSegment(onlyChild.segment) ? "" : sep;
    node.segment = node.segment + joiner + onlyChild.segment;
    node.fullPath = onlyChild.fullPath;
    node.ops = onlyChild.ops;
    node.children = onlyChild.children;
  }
}

function computeRelPath(opPath, folderFullPath) {
  const full = String(opPath || "");
  if (!folderFullPath || folderFullPath === "/") return full || "/";
  if (full === folderFullPath) return "/";
  if (full.startsWith(folderFullPath)) {
    const rest = full.slice(folderFullPath.length);
    if (rest.startsWith("/") || rest.startsWith(":")) return rest;
  }
  return full;
}

function buildHTTPSubtree(httpItems) {
  const root = makeTrieNode("", "http");
  root.fullPath = "";

  for (const item of httpItems) {
    const segs = splitHTTPPathSegments(item.op.path);
    let cur = root;
    for (const seg of segs) {
      if (!cur.children.has(seg)) {
        const child = makeTrieNode(seg, "http");
        const joiner = isActionSegment(seg) ? "" : "/";
        child.fullPath = cur.fullPath + joiner + seg;
        cur.children.set(seg, child);
      }
      cur = cur.children.get(seg);
    }
    cur.ops.push(item);
  }

  // Unwrap single-child root prefixes (e.g. a shared "/v1" or "/api/v1" prefix)
  // before folding so top-level resources don't waste an indentation level.
  let effectiveRoot = root;
  while (effectiveRoot.ops.length === 0 && effectiveRoot.children.size === 1) {
    const [only] = effectiveRoot.children.values();
    if (only.children.size === 0) break;
    effectiveRoot = only;
  }

  foldHTTPNode(effectiveRoot, true);
  for (const child of effectiveRoot.children.values()) {
    compactNode(child, "/");
  }
  countOps(effectiveRoot);
  return effectiveRoot;
}

function buildGRPCSubtree(grpcItems) {
  const root = makeTrieNode("", "grpc");
  root.fullPath = "";

  for (const item of grpcItems) {
    const segs = String(item.op.group || "default").split(".").filter(Boolean);
    let cur = root;
    for (const seg of segs) {
      if (!cur.children.has(seg)) {
        const child = makeTrieNode(seg, "grpc");
        child.fullPath = cur.fullPath ? `${cur.fullPath}.${seg}` : seg;
        cur.children.set(seg, child);
      }
      cur = cur.children.get(seg);
    }
    cur.ops.push(item);
  }

  let effectiveRoot = root;
  while (effectiveRoot.ops.length === 0 && effectiveRoot.children.size === 1) {
    const [only] = effectiveRoot.children.values();
    if (only.children.size === 0) break;
    effectiveRoot = only;
  }

  for (const child of effectiveRoot.children.values()) {
    compactNode(child, ".");
  }
  countOps(effectiveRoot);
  return effectiveRoot;
}

function materializeNode(node, colId, sortFn, labelMode, groupLabels) {
  const children = sortFn(
    [...node.children.values()].map((ch) => materializeNode(ch, colId, sortFn, labelMode, groupLabels)),
    (n) => n.label,
    (n) => n.fullPath,
  );
  const distinctGroups = new Set(node.ops.map(({ op }) => (op.group || "default").trim() || "default"));
  const disambiguateGroup = distinctGroups.size > 1;
  const decoratedOps = node.ops.map((item) => {
    const rawGroup = (item.op.group || "default").trim() || "default";
    const groupPrefix = disambiguateGroup && rawGroup !== "default"
      ? (groupLabels?.get(rawGroup) || stripServiceSuffix(shortGroupName(rawGroup)))
      : "";
    return {
      ...item,
      relPath: node.kind === "http" ? computeRelPath(item.op.path, node.fullPath) : cleanOperationName(item.op),
      groupPrefix,
    };
  });
  const ops = sortFn(
    decoratedOps,
    ({ op, relPath, groupPrefix }) => formatOperationLabel(op, { labelMode, relPath, groupPrefix }),
    ({ op }) => `${op.path} ${op.method}`,
  );
  const prefix = node.kind === "grpc" ? "grpc:" : "";
  return {
    key: `p:${colId}:${prefix}${node.fullPath || "/"}`,
    label: node.segment || "/",
    fullPath: node.fullPath || "/",
    kind: node.kind,
    children,
    ops,
    totalOps: node.totalOps,
  };
}

/**
 * Builds a compacted hierarchical tree of folders and operations for a collection.
 *
 * @param {string} colId
 * @param {Array<{op: object, variants: Array<object>}>} items
 * @param {{sortFn?: (list: any[], p: Function, s?: Function) => any[], labelMode?: string, groupLabels?: Map<string, string>}} [opts]
 * @returns {{folders: Array<object>, ops: Array<object>}}
 */
export function buildPathTree(colId, items, { sortFn = (x) => x, labelMode = "name", groupLabels = null } = {}) {
  const httpItems = [];
  const grpcItems = [];
  for (const it of items || []) {
    if (it.op?.protocol === "grpc") grpcItems.push(it);
    else httpItems.push(it);
  }

  const folders = [];
  const rootOps = [];

  if (httpItems.length > 0) {
    const httpRoot = buildHTTPSubtree(httpItems);
    const mat = materializeNode(httpRoot, colId, sortFn, labelMode, groupLabels);
    rootOps.push(...mat.ops);
    folders.push(...mat.children);
  }

  if (grpcItems.length > 0) {
    const grpcRoot = buildGRPCSubtree(grpcItems);
    const mat = materializeNode(grpcRoot, colId, sortFn, labelMode, groupLabels);
    if (httpItems.length > 0) {
      folders.push({
        key: `p:${colId}:grpc:__root__`,
        label: "gRPC",
        fullPath: "gRPC",
        kind: "grpc",
        children: mat.children,
        ops: mat.ops,
        totalOps: mat.totalOps,
      });
    } else {
      rootOps.push(...mat.ops);
      folders.push(...mat.children);
    }
  }

  return { folders, ops: rootOps };
}

/**
 * Collects all collapsible folder keys in a path tree.
 * @param {{folders: Array<object>}} tree
 * @returns {string[]}
 */
export function collectPathFolderKeys(tree) {
  const keys = [];
  const walk = (folders) => {
    for (const f of folders || []) {
      keys.push(f.key);
      walk(f.children);
    }
  };
  walk(tree?.folders);
  return keys;
}

/**
 * Finds the ancestor folder keys that contain opKey inside a path tree.
 * @param {{folders: Array<object>}} tree
 * @param {string} opKey
 * @returns {string[]}
 */
export function findPathAncestorKeys(tree, opKey) {
  const path = [];
  const walk = (folders) => {
    for (const f of folders || []) {
      if (f.ops.some((it) => it.op.key === opKey)) {
        path.push(f.key);
        return true;
      }
      if (walk(f.children)) {
        path.push(f.key);
        return true;
      }
    }
    return false;
  };
  walk(tree?.folders);
  return path;
}
