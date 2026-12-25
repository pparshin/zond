import { callBridge, onEvent, notifyRuntimeReady } from "./rpc.js";
import { renderJSONView, highlightMatches, clearHighlights, expandToElement } from "./jsonview.js";
import { renderGRPCErrorView, normalizeGRPCErrorDetails } from "./grpcerror.js";
import { createBodyEditor } from "./bodyeditor.js";
import { icon, hydrateIcons } from "./icons.js";
import {
  $, el, button, iconButton, isMac, modKey, showToast, openModal, closeModal, isModalOpen,
  confirmDialog, promptDialog, openMenu, openPopover, closeMenu, openPalette, closePalette,
  loadPrefs, savePrefs, makeDraggable, formatBytes, formatDuration,
} from "./ui.js";
import {
  tokenizeQuery, matchesTokens, buildGroupLabelMap, cleanOperationName,
  computeCommonPathPrefix, formatOperationLabel, formatOperationTooltip,
  buildPathTree, collectPathFolderKeys, findPathAncestorKeys,
} from "./tree.js";
import {
  LANGUAGE_MODES, normalizeLanguagePref, getLanguagePref, getActiveLocale,
  setSystemLanguage, applyLanguagePref, getCollator, t, pluralUnit,
  localizeProtoReason, applyStaticTranslations,
} from "./i18n.js";

const state = {
  ws: null,
  buildInfo: null,
  updateStatus: null,
  activeEnv: "",
  activeColId: "",
  activeKind: "", // "op" | "variant" | "manual"
  activeId: "",   // op.key | variant.id | manual.id
  currentReq: null,
  lastResponse: null,
  inFlightCallId: "",
  dirty: false,
  draftTimer: null,
};

let bodyEditor = null;

const prefs = loadPrefs();
const collapsed = new Set(prefs.collapsed || []);
const TREE_SORT_MODES = ["asc", "desc", "none"];
function getTreeSortMeta(mode) {
  if (mode === "desc") {
    return {
      icon: "arrow-down-z-a",
      label: t("sidebar.sortDescLabel"),
      title: t("sidebar.sortDescTitle"),
    };
  }
  if (mode === "none") {
    return {
      icon: "arrow-up-down",
      label: t("sidebar.sortNoneLabel"),
      title: t("sidebar.sortNoneTitle"),
    };
  }
  return {
    icon: "arrow-down-a-z",
    label: t("sidebar.sortAscLabel"),
    title: t("sidebar.sortAscTitle"),
  };
}
let treeSort = TREE_SORT_MODES.includes(prefs.treeSort) ? prefs.treeSort : "asc";
const TREE_GROUP_MODES = ["tag", "path"];
const TREE_LABEL_MODES = ["name", "path", "desc"];
function getTreeLabelMeta(mode) {
  if (mode === "path") return { label: t("sidebar.labelPath"), title: t("sidebar.labelPathTitle") };
  if (mode === "desc") return { label: t("sidebar.labelDesc"), title: t("sidebar.labelDescTitle") };
  return { label: t("sidebar.labelName"), title: t("sidebar.labelNameTitle") };
}
let treeGroupMode = TREE_GROUP_MODES.includes(prefs.treeGroupMode) ? prefs.treeGroupMode : "tag";
let treeLabelMode = TREE_LABEL_MODES.includes(prefs.treeLabelMode) ? prefs.treeLabelMode : "name";

const THEME_MODES = ["system", "light", "dark"];
function getThemeMeta(mode) {
  if (mode === "light") return { icon: "sun", label: t("appearance.themeLight"), desc: t("appearance.themeLightDesc") };
  if (mode === "dark") return { icon: "moon", label: t("appearance.themeDark"), desc: t("appearance.themeDarkDesc") };
  return { icon: "monitor", label: t("appearance.themeSystem"), desc: t("appearance.themeSystemDesc") };
}
function getLanguageMeta(mode) {
  if (mode === "en") return { code: "EN", label: "English", desc: t("appearance.langEnDesc") };
  if (mode === "ru") return { code: "RU", label: "Русский", desc: t("appearance.langRuDesc") };
  return { icon: "monitor", label: t("appearance.langSystem"), desc: t("appearance.langSystemDesc") };
}
const darkMediaQuery = typeof window.matchMedia === "function"
  ? window.matchMedia("(prefers-color-scheme: dark)")
  : null;

function normalizeTheme(value) {
  const v = String(value || "").trim().toLowerCase();
  return THEME_MODES.includes(v) ? v : "system";
}

let themeMode = normalizeTheme(prefs.theme);
let themeSaveSeq = 0;
let languageMode = normalizeLanguagePref(prefs.language);
let languageSaveSeq = 0;
let activeSettingsModal = null;

function resolvedTheme(mode = themeMode) {
  if (mode === "light" || mode === "dark") return mode;
  return darkMediaQuery?.matches ? "dark" : "light";
}

function applyTheme(mode = themeMode, { persistLocal = false } = {}) {
  themeMode = normalizeTheme(mode);
  const resolved = resolvedTheme(themeMode);
  document.documentElement.dataset.theme = resolved;
  const meta = document.querySelector('meta[name="color-scheme"]');
  if (meta) meta.setAttribute("content", resolved);
  if (persistLocal) savePrefs({ theme: themeMode });
}

async function setTheme(nextMode) {
  const target = normalizeTheme(nextMode);
  if (target === themeMode && state.ws?.settings?.theme === target) return;
  const prev = themeMode;
  const seq = ++themeSaveSeq;
  applyTheme(target, { persistLocal: true });
  if (state.ws?.settings) state.ws.settings.theme = target;
  try {
    await callBridge("SetTheme", target);
  } catch (e) {
    if (seq === themeSaveSeq) {
      applyTheme(prev, { persistLocal: true });
      if (state.ws?.settings) state.ws.settings.theme = prev;
    }
    showToast(t("toast.themeSaveError", { error: errMsg(e) }), "error");
  }
}

function applyShortcutLabels() {
  const sendKbd = isMac ? "⌘↵" : "Ctrl+Enter";
  const saveKbd = isMac ? "⌘S" : "Ctrl+S";
  const sidebarKbd = isMac ? "⌘B" : "Ctrl+B";
  const findKbd = isMac ? "⌘F" : "Ctrl+F";
  $("btn-send").title = t("editor.sendTitle", { shortcut: sendKbd });
  $("btn-save").title = t("editor.saveTitle", { shortcut: saveKbd });
  $("btn-toggle-sidebar").title = t("topbar.toggleSidebar", { shortcut: sidebarKbd });
  $("resp-json-search").title = t("response.searchTitle", { shortcut: findKbd });
  setResponseCollapsed(isResponseCollapsed(), { persist: false });
}

function refreshLocalizedUI() {
  applyStaticTranslations(document);
  applyShortcutLabels();
  if (state.ws) {
    renderWorkspace();
    if (state.currentReq) loadEditorFromRequest();
    if (state.lastResponse) renderResponse(state.lastResponse);
  } else {
    updateTreeControls();
  }
  renderUpdateNotifications();
  activeSettingsModal?.rerenderAll();
}

function applyLanguage(mode = languageMode, { persistLocal = false, rerender = false } = {}) {
  languageMode = normalizeLanguagePref(mode);
  const activeChanged = applyLanguagePref(languageMode);
  if (persistLocal) savePrefs({ language: languageMode });
  if (rerender && activeChanged) {
    refreshLocalizedUI();
  }
  return activeChanged;
}

async function setLanguage(nextMode) {
  const target = normalizeLanguagePref(nextMode);
  if (target === languageMode && state.ws?.settings?.language === target) return;
  const prev = languageMode;
  const seq = ++languageSaveSeq;
  const changed = applyLanguage(target, { persistLocal: true, rerender: false });
  if (state.ws?.settings) state.ws.settings.language = target;
  if (changed) {
    refreshLocalizedUI();
  } else {
    activeSettingsModal?.rerenderAll();
  }
  try {
    await callBridge("SetLanguage", target);
  } catch (e) {
    if (seq === languageSaveSeq) {
      const reverted = applyLanguage(prev, { persistLocal: true, rerender: false });
      if (state.ws?.settings) state.ws.settings.language = prev;
      if (reverted) refreshLocalizedUI();
      else activeSettingsModal?.rerenderAll();
    }
    showToast(t("toast.langSaveError", { error: errMsg(e) }), "error");
  }
}

const errMsg = (e) => (e && e.message) || String(e);
const baseName = (p) => String(p || "").split(/[\\/]/).filter(Boolean).pop() || p;
const stop = (fn) => (ev) => { ev.stopPropagation(); fn(ev); };

function errorKindLabel(kind) {
  const key = kind ? `errorKind.${kind}` : "";
  if (key && t(key) !== key) return t(key);
  return kind || t("common.error");
}

function bodyModeLabel(mode) {
  if (mode === "json") return "JSON";
  if (mode === "form-urlencoded") return "Form";
  if (mode === "multipart") return "Multipart";
  if (mode === "raw") return "Raw";
  if (mode === "binary") return t("body.modeFile");
  return "";
}

/** Visual tone of an environment name: production-like environments are highlighted red. */
function envTone(name) {
  const n = String(name || "").toLowerCase();
  if (!n) return "";
  if (/prod|prd|live|master/.test(n)) return "prod";
  if (/stag|stg|pre|uat|qa|test/.test(n)) return "stage";
  if (/dev|local|sandbox/.test(n)) return "dev";
  return "other";
}

// ===========================================================================
// Workspace state

async function refreshState() {
  try {
    state.ws = await callBridge("GetState");
    renderWorkspace();
  } catch (err) {
    showToast(t("toast.stateLoadError", { error: errMsg(err) }), "error");
  }
}

function renderWorkspace() {
  const ws = state.ws;
  if (ws?.settings?.theme) {
    applyTheme(ws.settings.theme, { persistLocal: true });
  }
  let langChanged = false;
  if (ws?.systemLanguage) {
    if (setSystemLanguage(ws.systemLanguage)) langChanged = true;
  }
  if (ws?.settings?.language) {
    if (applyLanguage(ws.settings.language, { persistLocal: true, rerender: false })) langChanged = true;
  }
  if (langChanged) {
    applyStaticTranslations(document);
    applyShortcutLabels();
  }
  const hasWS = !!(ws && ws.workspaceDir);
  $("app").classList.toggle("no-ws", !hasWS);
  $("welcome-view").classList.toggle("hidden", hasWS);
  $("editor-view").classList.toggle("hidden", !hasWS);

  if (!hasWS) {
    $("ws-name").textContent = t("workspace.menuHead");
    $("btn-open-ws").title = t("topbar.createOrSelectWorkspace");
    $("tree-container").textContent = "";
    $("badge-readonly").classList.add("hidden");
    $("badge-keyring").classList.add("hidden");
    return;
  }

  $("ws-name").textContent = ws.meta?.name || baseName(ws.workspaceDir);
  $("btn-open-ws").title = t("topbar.workspaceTooltip", { path: shortWorkspacePath(ws.workspaceDir) });
  $("badge-readonly").classList.toggle("hidden", !ws.readOnly);
  $("badge-keyring").classList.toggle("hidden", !ws.keyringFallback);

  renderEnvSelector();
  renderTree();
  restoreLastItemIfNeeded();
  syncCurrentRequestOpMetadata();
  if (langChanged && state.currentReq) loadEditorFromRequest();
  if (langChanged && state.lastResponse) renderResponse(state.lastResponse);
  updateInsecureBadge();
}

function syncCurrentRequestOpMetadata() {
  const req = state.currentReq;
  if (!req || !req.operationKey) return;
  const col = currentCollection();
  const freshOp = (col?.operations || []).find((o) => o.key === req.operationKey);
  if (freshOp && freshOp !== req._op) {
    req._op = freshOp;
    updateEditorHeader();
    updateBodyModeVisibility();
    validateBodyPreview();
  }
}

function renderEnvSelector() {
  const sel = $("env-select");
  const envs = state.ws?.environments || [];
  if (!state.activeEnv && state.ws?.settings?.lastEnvironmentName) {
    state.activeEnv = state.ws.settings.lastEnvironmentName;
  }
  if (state.activeEnv && !envs.some((e) => e.name === state.activeEnv)) {
    state.activeEnv = envs[0]?.name || "";
  }
  if (!state.activeEnv && envs.length > 0) {
    state.activeEnv = envs[0].name;
  }

  sel.textContent = "";
  sel.appendChild(el("option", { value: "", text: t("topbar.noEnv") }));
  for (const e of envs) sel.appendChild(el("option", { value: e.name, text: e.name }));
  sel.appendChild(el("option", { disabled: true, text: "──────────" }));
  if (state.activeEnv) {
    sel.appendChild(el("option", { value: "__rename__", text: t("topbar.renameEnv", { name: state.activeEnv }) }));
  }
  sel.appendChild(el("option", { value: "__manage__", text: t("topbar.manageEnvs") }));
  sel.value = state.activeEnv;
  updateEnvDot();
  renderAuthSelector();
}

function updateEnvDot() {
  $("env-dot").dataset.tone = envTone(state.activeEnv);
}

async function setActiveEnv(name) {
  state.activeEnv = name;
  $("env-select").value = name;
  updateEnvDot();
  renderAuthSelector();
  updateInsecureBadge();
  if (state.activeColId && state.activeEnv) {
    const colId = state.activeColId;
    const envName = state.activeEnv;
    try {
      const resList = await callBridge("EnsureReflectionForEnv", colId, envName);
      const trustRes = resList?.find((r) => r.trustPrompt);
      if (trustRes) {
        await refreshState();
        promptAndRetrySourceSync(colId, trustRes.sourceId, envName, trustRes.trustPrompt, {
          reopenSettings: false,
          successMsg: t("toast.reflectionUpdated"),
          errorPrefix: "Reflection: ",
        });
      } else if (resList?.some((r) => r.error)) {
        showToast("Reflection: " + resList.find((r) => r.error).error, "error");
      } else if (resList?.some((r) => r.changed)) {
        showToast(resList.find((r) => r.changed).schemaOrigin || t("toast.reflectionUpdated"));
        await refreshState();
      }
    } catch (err) {
      showToast("Reflection: " + errMsg(err), "error");
    }
  }
}

function formatAuthProfileOption(p) {
  return `${p.name || p.id} · ${p.mode === "auto-login" ? t("auth.autoLoginTag") : "Bearer"}`;
}

function renderAuthSelector() {
  const sel = $("req-auth-select");
  const env = currentEnv();
  const colId = state.currentReq?.collectionId || state.activeColId || "";
  const colAuthId = colId ? (env?.collectionAuth?.[colId] || "") : "";
  const currentVal = state.currentReq?.authProfileId || "";
  let defaultLabel = t("auth.envDefault");
  if (colAuthId === "none") {
    defaultLabel = t("auth.colDefaultNamed", { name: t("auth.noAuth") });
  } else if (colAuthId) {
    const colProf = (env?.authProfiles || []).find((p) => p.id === colAuthId);
    defaultLabel = colProf
      ? t("auth.colDefaultNamed", { name: colProf.name || colProf.id })
      : t("auth.colDefault");
  }
  sel.textContent = "";
  sel.appendChild(el("option", { value: "", text: defaultLabel }));
  sel.appendChild(el("option", { value: "none", text: t("auth.noAuth") }));
  for (const p of env?.authProfiles || []) {
    const opt = el("option", { value: p.id, text: formatAuthProfileOption(p) });
    if (p.id === currentVal) opt.selected = true;
    sel.appendChild(opt);
  }
  if (currentVal === "none") sel.value = "none";
}

function currentEnv() {
  return (state.ws?.environments || []).find((e) => e.name === state.activeEnv) || null;
}

function currentCollection() {
  return (state.ws?.collections || []).find((c) => c.id === state.activeColId) || null;
}

function updateInsecureBadge() {
  const insecure = currentEnv()?.tlsProfile?.mode === "insecure";
  $("badge-insecure").classList.toggle("hidden", !insecure);
}

// ===========================================================================
// Sidebar tree

function toggleCollapse(key, { focusKey = null } = {}) {
  if (collapsed.has(key)) collapsed.delete(key);
  else collapsed.add(key);
  savePrefs({ collapsed: [...collapsed] });
  renderTree({ focusKey });
}

function setTreeGroupMode(mode) {
  if (!TREE_GROUP_MODES.includes(mode) || mode === treeGroupMode) return;
  treeGroupMode = mode;
  savePrefs({ treeGroupMode });
  renderTree({ reveal: !!state.currentReq });
}

function setTreeLabelMode(mode) {
  if (!TREE_LABEL_MODES.includes(mode) || mode === treeLabelMode) return;
  treeLabelMode = mode;
  savePrefs({ treeLabelMode });
  renderTree();
}

function openTreeLabelMenu(anchor) {
  openMenu(anchor, [
    { heading: t("sidebar.labelMenuHeading") },
    ...TREE_LABEL_MODES.map((mode) => ({
      label: getTreeLabelMeta(mode).label,
      checked: treeLabelMode === mode,
      onClick: () => setTreeLabelMode(mode),
    })),
  ], { align: "end" });
}

function sortTreeItems(list, getPrimary, getSecondary = null) {
  if (treeSort === "none" || list.length < 2) return list;
  const dir = treeSort === "desc" ? -1 : 1;
  const collator = getCollator();
  return [...list].sort((a, b) => {
    const primary = collator.compare(getPrimary(a) || "", getPrimary(b) || "");
    if (primary !== 0) return primary * dir;
    if (getSecondary) {
      const secondary = collator.compare(getSecondary(a) || "", getSecondary(b) || "");
      if (secondary !== 0) return secondary * dir;
    }
    return 0;
  });
}

function collectionCollapsibleKeys(col) {
  const colKey = "c:" + col.id;
  const subKeys = [];
  const ops = col.operations || [];
  if (treeGroupMode === "path") {
    if (ops.length > 0) {
      const groupLabels = buildGroupLabelMap(ops);
      const pathTree = buildPathTree(col.id, ops.map((op) => ({ op, variants: [] })), {
        labelMode: treeLabelMode,
        groupLabels,
      });
      subKeys.push(...collectPathFolderKeys(pathTree));
    }
  } else {
    const groupNames = new Set();
    for (const op of ops) {
      groupNames.add(op.group || "default");
    }
    const showGroupHeaders = !(groupNames.size === 1 && groupNames.has("default"));
    if (showGroupHeaders) {
      for (const g of groupNames) subKeys.push(`g:${col.id}:${g}`);
    }
  }
  const hasArchived = (col.archive || []).some((arch) => (arch.variants || []).length > 0);
  if (hasArchived) subKeys.push("a:" + col.id);
  return { colKey, subKeys };
}

function getTreeCollapseSummary() {
  const cols = state.ws?.collections || [];
  const allKeys = [];
  let hasExpanded = false;
  for (const col of cols) {
    const { colKey, subKeys } = collectionCollapsibleKeys(col);
    allKeys.push(colKey, ...subKeys);
    if (!collapsed.has(colKey)) {
      if (subKeys.length === 0 || subKeys.some((k) => !collapsed.has(k))) {
        hasExpanded = true;
      }
    }
  }
  return { allKeys, hasExpanded };
}

function setButtonIcon(btn, iconName, size = 14) {
  if (btn.dataset.iconName === iconName) return;
  btn.dataset.iconName = iconName;
  btn.textContent = "";
  btn.appendChild(icon(iconName, size));
}

function updateTreeControls() {
  const sortBtn = $("btn-tree-sort");
  const toggleBtn = $("btn-tree-toggle-all");
  if (!sortBtn || !toggleBtn) return;

  const meta = getTreeSortMeta(treeSort);
  const isSorted = treeSort !== "none";
  setButtonIcon(sortBtn, meta.icon, 14);
  sortBtn.classList.toggle("active", isSorted);
  sortBtn.setAttribute("aria-pressed", String(isSorted));
  sortBtn.setAttribute("aria-label", meta.label);
  sortBtn.title = meta.title;

  const groupWrap = $("tree-group-mode");
  if (groupWrap) {
    groupWrap.querySelectorAll("button[data-group]").forEach((btn) => {
      const on = btn.dataset.group === treeGroupMode;
      btn.classList.toggle("active", on);
      btn.setAttribute("aria-pressed", String(on));
    });
  }
  const labelBtn = $("btn-tree-label");
  const labelVal = $("tree-label-value");
  const labelMeta = getTreeLabelMeta(treeLabelMode);
  if (labelVal) labelVal.textContent = labelMeta.label;
  if (labelBtn) {
    labelBtn.title = labelMeta.title;
    labelBtn.setAttribute("aria-label", labelMeta.title);
  }

  const query = ($("tree-search")?.value || "").trim();
  const { allKeys, hasExpanded } = getTreeCollapseSummary();
  const iconName = hasExpanded ? "chevrons-down-up" : "chevrons-up-down";
  setButtonIcon(toggleBtn, iconName, 14);
  if (query) {
    toggleBtn.disabled = true;
    toggleBtn.title = t("sidebar.toggleAllFilterActive");
    toggleBtn.setAttribute("aria-label", toggleBtn.title);
  } else if (allKeys.length === 0) {
    toggleBtn.disabled = true;
    toggleBtn.title = t("sidebar.toggleAllEmpty");
    toggleBtn.setAttribute("aria-label", toggleBtn.title);
  } else {
    toggleBtn.disabled = false;
    const label = hasExpanded ? t("sidebar.collapseAll") : t("sidebar.expandAll");
    toggleBtn.title = label;
    toggleBtn.setAttribute("aria-label", label);
  }
}

function cycleTreeSort() {
  const idx = TREE_SORT_MODES.indexOf(treeSort);
  treeSort = TREE_SORT_MODES[(idx + 1) % TREE_SORT_MODES.length];
  savePrefs({ treeSort });
  renderTree();
}

function toggleExpandAll() {
  const query = ($("tree-search")?.value || "").trim();
  if (query) return;
  const { allKeys, hasExpanded } = getTreeCollapseSummary();
  if (allKeys.length === 0) return;
  if (hasExpanded) {
    for (const k of allKeys) collapsed.add(k);
  } else {
    for (const k of allKeys) collapsed.delete(k);
  }
  savePrefs({ collapsed: [...collapsed] });
  renderTree();
}

function expandActiveAncestors() {
  if (!state.activeColId) return;
  let changed = false;
  const colKey = "c:" + state.activeColId;
  if (collapsed.delete(colKey)) changed = true;
  if (state.activeKind === "op" || state.activeKind === "variant") {
    if (treeGroupMode === "path") {
      const col = currentCollection();
      const opKey = state.currentReq?.operationKey || state.activeId;
      if (col && opKey) {
        const ops = col.operations || [];
        const groupLabels = buildGroupLabelMap(ops);
        const pathTree = buildPathTree(col.id, ops.map((op) => ({ op, variants: [] })), {
          labelMode: treeLabelMode,
          groupLabels,
        });
        for (const k of findPathAncestorKeys(pathTree, opKey)) {
          if (collapsed.delete(k)) changed = true;
        }
      }
    } else {
      const group = state.currentReq?._op?.group || "default";
      const gKey = `g:${state.activeColId}:${group}`;
      if (collapsed.delete(gKey)) changed = true;
    }
  }
  if (changed) savePrefs({ collapsed: [...collapsed] });
}

function methodLabel(method) {
  const m = (method || "GET").toUpperCase();
  return el("span", { class: "method", data: { method: m }, text: m === "GRPC" ? "gRPC" : m });
}

function treeRow({ depth = 0, cls = "", labelCls = "", active = false, collapsible = false, isCollapsed = false, rowKey = "", collapseKey = "", onClick, lead, label, title, trailing = [], actions = [] }) {
  const data = { depth: String(Math.min(depth, 10)) };
  if (rowKey) data.rowKey = rowKey;
  if (collapseKey) data.collapseKey = collapseKey;
  const row = el("div", {
    class: `tree-row ${cls}` + (active ? " active" : "") + (isCollapsed ? " collapsed" : ""),
    data,
    role: "treeitem",
    tabindex: "-1",
    "aria-expanded": collapsible ? String(!isCollapsed) : undefined,
    "aria-selected": collapsible ? undefined : String(active),
    title,
    onclick: onClick,
  });
  if (collapsible) row.appendChild(el("span", { class: "tree-chevron" }, icon("chevron-down", 14)));
  if (lead) row.appendChild(lead);
  row.appendChild(el("span", { class: "tree-label" + (labelCls ? ` ${labelCls}` : ""), text: label }));
  for (const t of trailing) if (t) row.appendChild(t);
  if (actions.length) row.appendChild(el("span", { class: "tree-actions" }, actions));
  return row;
}

function rowMenuButton(getItems) {
  return iconButton("more", t("common.actions"), (ev) => {
    ev.stopPropagation();
    openMenu(ev.currentTarget, getItems(), { align: "end" });
  }, "icon-btn xs", 14);
}

function focusTreeRow(row) {
  if (!row) return;
  const container = $("tree-container");
  container.querySelectorAll('.tree-row[tabindex="0"]').forEach((r) => { r.tabIndex = -1; });
  row.tabIndex = 0;
  row.focus();
  row.scrollIntoView({ block: "nearest" });
}

function handleTreeKeydown(e) {
  const container = $("tree-container");
  const rows = [...container.querySelectorAll(".tree-row")];
  if (rows.length === 0) return;
  const current = e.target.closest?.(".tree-row");
  const idx = rows.indexOf(current);
  if (idx < 0) return;

  if (e.key === "ArrowDown") {
    e.preventDefault();
    focusTreeRow(rows[Math.min(idx + 1, rows.length - 1)]);
  } else if (e.key === "ArrowUp") {
    e.preventDefault();
    if (idx === 0) {
      $("tree-search")?.focus();
    } else {
      focusTreeRow(rows[idx - 1]);
    }
  } else if (e.key === "Home") {
    e.preventDefault();
    focusTreeRow(rows[0]);
  } else if (e.key === "End") {
    e.preventDefault();
    focusTreeRow(rows[rows.length - 1]);
  } else if (e.key === "ArrowRight") {
    const collapseKey = current.dataset.collapseKey;
    if (!collapseKey) return;
    e.preventDefault();
    if (current.classList.contains("collapsed")) {
      toggleCollapse(collapseKey, { focusKey: current.dataset.rowKey });
    } else if (idx + 1 < rows.length) {
      focusTreeRow(rows[idx + 1]);
    }
  } else if (e.key === "ArrowLeft") {
    e.preventDefault();
    const collapseKey = current.dataset.collapseKey;
    if (collapseKey && !current.classList.contains("collapsed")) {
      toggleCollapse(collapseKey, { focusKey: current.dataset.rowKey });
      return;
    }
    const curDepth = Number(current.dataset.depth || 0);
    for (let i = idx - 1; i >= 0; i--) {
      if (Number(rows[i].dataset.depth || 0) < curDepth && rows[i].dataset.collapseKey) {
        focusTreeRow(rows[i]);
        break;
      }
    }
  } else if (e.key === "Enter" || e.key === " ") {
    e.preventDefault();
    const collapseKey = current.dataset.collapseKey;
    if (collapseKey) {
      toggleCollapse(collapseKey, { focusKey: current.dataset.rowKey });
    } else {
      current.click();
    }
  }
}

function renderTree({ reveal = false, focusKey = null } = {}) {
  if (reveal) expandActiveAncestors();
  const container = $("tree-container");
  container.textContent = "";
  const rawQuery = ($("tree-search").value || "").trim();
  const tokens = tokenizeQuery(rawQuery);
  const hasQuery = tokens.length > 0;
  const cols = sortTreeItems(state.ws?.collections || [], (c) => c.name, (c) => c.id);

  if (cols.length === 0) {
    container.appendChild(el("div", { class: "tree-empty" },
      el("div", { text: t("sidebar.emptyTitle") }),
      el("div", { class: "muted", text: t("sidebar.emptyHint") }),
      el("div", { class: "tree-empty-actions" },
        button(t("sidebar.collectionBtn"), { cls: "btn btn-sm", iconName: "plus", onClick: createCollection }),
        button(t("sidebar.importBtn"), { cls: "btn btn-sm btn-ghost", iconName: "download", onClick: runImportFlow }),
      ),
    ));
    updateTreeControls();
    return;
  }

  const renderOpAndVariants = (col, op, variants, depth, labelOpts) => {
    const isActive = state.activeColId === col.id && state.activeKind === "op" && state.activeId === op.key;
    const displayLabel = formatOperationLabel(op, { labelMode: treeLabelMode, ...labelOpts });
    const isPathLabel = treeLabelMode === "path" && op.protocol !== "grpc";
    const opTip = formatOperationTooltip(op) + (op.deprecated ? "\n(deprecated)" : "");
    container.appendChild(treeRow({
      depth,
      cls: op.deprecated ? "is-deprecated" : "",
      active: isActive,
      rowKey: `op:${col.id}:${op.key}`,
      lead: methodLabel(op.protocol === "grpc" ? "GRPC" : op.method),
      label: displayLabel,
      labelCls: isPathLabel ? "is-path" : "",
      title: opTip,
      onClick: () => selectOperation(col.id, op),
      trailing: [isActive && state.dirty ? el("span", { class: "dirty-dot", title: t("sidebar.unsaved") }) : null],
      actions: [rowMenuButton(() => operationMenu(col, op))],
    }));
    const cleanName = cleanOperationName(op);
    for (const v of variants) {
      const vActive = state.activeColId === col.id && state.activeKind === "variant" && state.activeId === v.id;
      container.appendChild(treeRow({
        depth: depth + 1,
        cls: "is-variant",
        active: vActive,
        rowKey: `v:${col.id}:${v.id}`,
        lead: el("span", { class: "variant-glyph" }),
        label: v.name,
        title: v.needsReview ? t("sidebar.needsReviewLong") : t("sidebar.variantTitle", { name: cleanName }),
        onClick: () => selectVariant(col.id, op, v),
        trailing: [
          vActive && state.dirty ? el("span", { class: "dirty-dot", title: t("sidebar.unsaved") }) : null,
          v.needsReview ? el("span", { class: "review-dot", title: t("sidebar.needsReview") }) : null,
        ],
        actions: [rowMenuButton(() => variantMenu(col, v))],
      }));
    }
  };

  let shown = 0;
  for (const col of cols) {
    const colMatches = hasQuery && matchesTokens(tokens, col.name);
    const activeTokens = colMatches ? [] : tokens;

    const manuals = sortTreeItems(
      (col.manualRequests || []).filter((r) =>
        matchesTokens(activeTokens, r.name, r.url, r.method || "GET")),
      (r) => r.name,
      (r) => r.url,
    );

    const allOps = col.operations || [];
    const groupLabels = buildGroupLabelMap(allOps);
    const matchedOpItems = [];
    for (const op of allOps) {
      const variants = sortTreeItems(
        (col.variants || []).filter((v) => v.operationKey === op.key),
        (v) => v.name,
        (v) => v.id,
      );
      const rawGroup = op.group || "default";
      const displayGroup = groupLabels.get(rawGroup) || rawGroup;
      const opMethod = op.protocol === "grpc" ? "grpc" : (op.method || "GET");
      const matchesOp = matchesTokens(
        activeTokens,
        op.name,
        cleanOperationName(op),
        op.path,
        opMethod,
        rawGroup,
        displayGroup,
        op.groupDescription,
        op.description,
        ...variants.map((v) => v.name),
      );
      if (!matchesOp) continue;
      matchedOpItems.push({ op, variants });
    }

    const archived = sortTreeItems(
      (col.archive || []).flatMap((arch) =>
        (arch.variants || []).map((v) => ({ arch, v }))).filter(({ arch, v }) =>
        matchesTokens(activeTokens, v.name, arch.operation.name, arch.operation.path, arch.operation.description)),
      ({ v }) => v.name,
      ({ arch }) => arch.operation.name,
    );

    const total = (col.manualRequests || []).length + allOps.length;
    if (hasQuery && !colMatches && manuals.length === 0 && matchedOpItems.length === 0 && archived.length === 0) continue;
    shown++;

    const colKey = "c:" + col.id;
    const colCollapsed = !hasQuery && collapsed.has(colKey);
    container.appendChild(treeRow({
      depth: 0,
      cls: "is-collection",
      collapsible: true,
      isCollapsed: colCollapsed,
      rowKey: colKey,
      collapseKey: colKey,
      label: col.name,
      onClick: () => toggleCollapse(colKey),
      trailing: [el("span", { class: "tree-count", text: total ? String(total) : "" })],
      actions: [
        iconButton("plus", t("sidebar.newHttpRequest"), stop(() => createManualRequest(col.id)), "icon-btn xs", 14),
        rowMenuButton(() => collectionMenu(col)),
      ],
    }));
    if (colCollapsed) continue;

    if (total === 0 && archived.length === 0) {
      container.appendChild(el("div", { class: "tree-hint", text: t("sidebar.colEmptyHint") }));
    }

    for (const mr of manuals) {
      const isActive = state.activeColId === col.id && state.activeKind === "manual" && state.activeId === mr.id;
      container.appendChild(treeRow({
        depth: 1,
        active: isActive,
        rowKey: `m:${col.id}:${mr.id}`,
        lead: methodLabel(mr.method),
        label: mr.name,
        title: `${mr.method || "GET"} ${mr.url || ""}`.trim(),
        onClick: () => selectManualRequest(col.id, mr),
        trailing: [isActive && state.dirty ? el("span", { class: "dirty-dot", title: t("sidebar.unsaved") }) : null],
        actions: [rowMenuButton(() => manualMenu(col, mr))],
      }));
    }

    if (treeGroupMode === "path") {
      const pathTree = buildPathTree(col.id, matchedOpItems, {
        sortFn: sortTreeItems,
        labelMode: treeLabelMode,
        groupLabels,
      });
      const renderPathFolder = (folder, depth) => {
        const fCollapsed = !hasQuery && collapsed.has(folder.key);
        container.appendChild(treeRow({
          depth,
          cls: "is-path-folder",
          collapsible: true,
          isCollapsed: fCollapsed,
          rowKey: folder.key,
          collapseKey: folder.key,
          label: folder.label,
          title: folder.fullPath,
          onClick: () => toggleCollapse(folder.key),
          trailing: [el("span", { class: "tree-count", text: String(folder.totalOps) })],
        }));
        if (fCollapsed) return;
        for (const item of folder.ops) {
          renderOpAndVariants(col, item.op, item.variants, depth + 1, {
            relPath: item.relPath,
            groupPrefix: item.groupPrefix,
          });
        }
        for (const child of folder.children) {
          renderPathFolder(child, depth + 1);
        }
      };
      for (const item of pathTree.ops) {
        renderOpAndVariants(col, item.op, item.variants, 1, {
          relPath: item.relPath,
          groupPrefix: item.groupPrefix,
        });
      }
      for (const folder of pathTree.folders) {
        renderPathFolder(folder, 1);
      }
    } else {
      const groups = new Map();
      for (const item of matchedOpItems) {
        const g = item.op.group || "default";
        if (!groups.has(g)) groups.set(g, []);
        groups.get(g).push(item);
      }
      const showGroupHeaders = !(groups.size === 1 && groups.has("default"));
      const groupEntries = sortTreeItems(
        [...groups.entries()],
        ([name]) => groupLabels.get(name) || name,
        ([name]) => name,
      );
      for (const [groupName, rawItems] of groupEntries) {
        const commonPrefix = treeLabelMode === "path"
          ? computeCommonPathPrefix(rawItems.map(({ op }) => op.path))
          : "";
        const items = sortTreeItems(
          rawItems,
          ({ op }) => formatOperationLabel(op, { labelMode: treeLabelMode, commonPrefix }),
          ({ op }) => `${op.path} ${op.method}`,
        );
        const gKey = `g:${col.id}:${groupName}`;
        const gCollapsed = !hasQuery && collapsed.has(gKey);
        if (showGroupHeaders) {
          const displayGroup = groupLabels.get(groupName) || groupName;
          const groupDesc = rawItems.find(({ op }) => op.groupDescription)?.op.groupDescription || "";
          const groupTitle = groupDesc
            ? `${groupName}\n${groupDesc}`
            : (displayGroup !== groupName ? groupName : undefined);
          container.appendChild(treeRow({
            depth: 1,
            cls: "is-group",
            collapsible: true,
            isCollapsed: gCollapsed,
            rowKey: gKey,
            collapseKey: gKey,
            label: displayGroup,
            title: groupTitle,
            onClick: () => toggleCollapse(gKey),
            trailing: [el("span", { class: "tree-count", text: String(items.length) })],
          }));
          if (gCollapsed) continue;
        }
        const opDepth = showGroupHeaders ? 2 : 1;
        for (const { op, variants } of items) {
          renderOpAndVariants(col, op, variants, opDepth, { commonPrefix });
        }
      }
    }

    if (archived.length > 0) {
      const aKey = "a:" + col.id;
      const aCollapsed = !hasQuery && collapsed.has(aKey);
      container.appendChild(treeRow({
        depth: 1,
        cls: "is-group",
        collapsible: true,
        isCollapsed: aCollapsed,
        rowKey: aKey,
        collapseKey: aKey,
        label: t("sidebar.archive"),
        title: t("sidebar.archiveTitle"),
        onClick: () => toggleCollapse(aKey),
        trailing: [el("span", { class: "tree-count", text: String(archived.length) })],
      }));
      if (!aCollapsed) {
        for (const { arch, v } of archived) {
          container.appendChild(treeRow({
            depth: 2,
            cls: "is-archived",
            rowKey: `arch:${col.id}:${v.id}`,
            lead: icon("archive", 13),
            label: v.name,
            title: t("sidebar.archivedOpTitle", { name: arch.operation.name }),
            onClick: () => openRebindArchivedModal(col, arch, v),
          }));
        }
      }
    }
  }

  if (hasQuery && shown === 0) {
    container.appendChild(el("div", { class: "tree-empty", text: t("sidebar.nothingFound", { query: rawQuery }) }));
  }

  // Roving tabindex so Tab enters the tree on the active or first visible item.
  const tabTarget = container.querySelector(".tree-row.active") || container.querySelector(".tree-row");
  if (tabTarget) tabTarget.tabIndex = 0;

  updateTreeControls();
  if (focusKey) {
    const focusTarget = [...container.querySelectorAll(".tree-row")].find((r) => r.dataset.rowKey === focusKey);
    if (focusTarget) focusTreeRow(focusTarget);
  } else if (reveal) {
    container.querySelector(".tree-row.active")?.scrollIntoView({ block: "nearest" });
  }
}

function collectionMenu(col) {
  return [
    { label: t("sidebar.newHttpRequest"), icon: "plus", onClick: () => createManualRequest(col.id) },
    { label: t("common.rename"), icon: "pencil", onClick: () => renameCollection(col) },
    { label: t("treeMenu.envVars"), icon: "globe", onClick: () => openCollectionVarsModal(col) },
    { label: t("treeMenu.sources"), icon: "file-code", onClick: () => openSettings("sources", { colId: col.id }) },
    { label: t("treeMenu.export"), icon: "upload", onClick: () => openExportModal(col.id) },
    "sep",
    { label: t("treeMenu.deleteCollection"), icon: "trash", danger: true, onClick: () => deleteCollection(col) },
  ];
}

function manualMenu(col, mr) {
  return [
    { label: t("common.rename"), icon: "pencil", onClick: () => renameManualRequest(col, mr) },
    { label: t("common.duplicate"), icon: "copy", onClick: () => duplicateManualRequest(col, mr) },
    "sep",
    { label: t("common.delete"), icon: "trash", danger: true, onClick: () => deleteManualRequest(col, mr) },
  ];
}

function operationMenu(col, op) {
  return [
    { label: t("treeMenu.createVariant"), icon: "plus", onClick: async () => { await selectOperation(col.id, op); saveCurrentRequest(true); } },
  ];
}

function variantMenu(col, v) {
  return [
    { label: t("treeMenu.deleteVariant"), icon: "trash", danger: true, onClick: () => deleteVariant(col, v) },
  ];
}

function resetSelection() {
  clearTimeout(state.draftTimer);
  state.draftTimer = null;
  state.activeColId = "";
  state.activeKind = "";
  state.activeId = "";
  state.currentReq = null;
  setDirty(false);
}

async function renameCollection(col) {
  if (!col) return;
  const nextName = await promptDialog({
    title: t("dialog.renameCollectionTitle"),
    label: t("common.name"),
    value: col.name,
    placeholder: t("dialog.newCollectionPlaceholder"),
    confirmText: t("common.rename"),
  });
  if (nextName === null || !nextName || nextName === col.name) return;
  try {
    await callBridge("RenameCollection", col.id, nextName);
    await refreshState();
    if (state.currentReq) updateEditorHeader();
    showToast(t("toast.collectionRenamed"));
  } catch (e) { showToast(t("toast.renameError", { error: errMsg(e) }), "error"); }
}

async function renameManualRequest(col, mr) {
  if (!col || !mr) return;
  const nextName = await promptDialog({
    title: t("dialog.renameRequestTitle"),
    label: t("common.name"),
    value: mr.name,
    placeholder: t("editor.newRequest"),
    confirmText: t("common.rename"),
  });
  if (nextName === null || !nextName || nextName === mr.name) return;
  try {
    await callBridge("RenameManualRequest", col.id, mr.id, nextName);
    if (state.activeKind === "manual" && state.activeId === mr.id && state.currentReq) {
      state.currentReq._name = nextName;
      updateEditorHeader();
    }
    await refreshState();
    showToast(t("toast.requestRenamed"));
  } catch (e) { showToast(t("toast.renameError", { error: errMsg(e) }), "error"); }
}

function renameCurrentManualRequest() {
  if (state.activeKind !== "manual" || !state.currentReq?.manualRequestId) return;
  const col = currentCollection();
  const mr = (col?.manualRequests || []).find((m) => m.id === state.currentReq.manualRequestId);
  if (col && mr) renameManualRequest(col, mr);
}

async function renameEnvironment(envName) {
  if (!envName) return;
  const nextName = await promptDialog({
    title: t("dialog.renameEnvTitle"),
    label: t("common.name"),
    value: envName,
    placeholder: t("env.newEnvPlaceholder"),
    confirmText: t("common.rename"),
    hint: t("env.nameHint"),
  });
  if (nextName === null || !nextName || nextName === envName) return;
  try {
    await callBridge("RenameEnvironment", envName, nextName);
    if (state.activeEnv === envName) state.activeEnv = nextName;
    await refreshState();
    showToast(t("toast.envRenamed"));
  } catch (e) { showToast(t("toast.renameError", { error: errMsg(e) }), "error"); }
}

async function deleteCollection(col) {
  const ok = await confirmDialog({
    title: t("dialog.deleteCollectionTitle"),
    message: t("dialog.deleteCollectionMsg", { name: col.name }),
    confirmText: t("common.delete"),
    danger: true,
  });
  if (!ok) return;
  try {
    await callBridge("DeleteCollection", col.id);
    if (state.activeColId === col.id) resetSelection();
    showToast(t("toast.collectionDeleted", { name: col.name }));
    await refreshState();
  } catch (e) { showToast(t("toast.deleteError", { error: errMsg(e) }), "error"); }
}

async function deleteManualRequest(col, mr) {
  const ok = await confirmDialog({ title: t("dialog.deleteRequestTitle"), message: t("dialog.deleteRequestMsg", { name: mr.name }), confirmText: t("common.delete"), danger: true });
  if (!ok) return;
  try {
    await callBridge("DeleteManualRequest", col.id, mr.id);
    if (state.activeKind === "manual" && state.activeId === mr.id) resetSelection();
    showToast(t("toast.requestDeleted"));
    await refreshState();
  } catch (e) { showToast(t("toast.deleteError", { error: errMsg(e) }), "error"); }
}

async function deleteVariant(col, v) {
  const ok = await confirmDialog({ title: t("dialog.deleteVariantTitle"), message: t("dialog.deleteVariantMsg", { name: v.name }), confirmText: t("common.delete"), danger: true });
  if (!ok) return;
  try {
    await callBridge("DeleteVariant", col.id, v.id);
    if (state.activeKind === "variant" && state.activeId === v.id) resetSelection();
    showToast(t("toast.variantDeleted"));
    await refreshState();
  } catch (e) { showToast(t("toast.deleteError", { error: errMsg(e) }), "error"); }
}

async function duplicateManualRequest(col, mr) {
  try {
    const before = new Set((col.manualRequests || []).map((m) => m.id));
    const saved = await callBridge("SaveManualRequest", col.id, { ...structuredClone(mr), id: "", name: t("dialog.copySuffix", { name: mr.name }) });
    await refreshState();
    const created = (saved.manualRequests || []).find((m) => !before.has(m.id));
    if (created) selectManualRequest(col.id, created);
  } catch (e) { showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error"); }
}

/** Finds a tree item by key (op key, variant id or manual request id). */
function findItem(key, colId = "") {
  const cols = state.ws?.collections || [];
  const ordered = colId ? [...cols.filter((c) => c.id === colId), ...cols.filter((c) => c.id !== colId)] : cols;
  for (const col of ordered) {
    const mr = (col.manualRequests || []).find((m) => m.id === key);
    if (mr) return { col, kind: "manual", mr };
    const op = (col.operations || []).find((o) => o.key === key);
    if (op) return { col, kind: "op", op };
    const v = (col.variants || []).find((x) => x.id === key);
    if (v) {
      const vop = (col.operations || []).find((o) => o.key === v.operationKey);
      if (vop) return { col, kind: "variant", op: vop, variant: v };
    }
  }
  return null;
}

function openFound(f) {
  if (f.kind === "manual") return selectManualRequest(f.col.id, f.mr);
  if (f.kind === "op") return selectOperation(f.col.id, f.op);
  return selectVariant(f.col.id, f.op, f.variant);
}

function restoreLastItemIfNeeded() {
  if (state.currentReq) return;
  const cols = state.ws?.collections || [];
  const drafts = state.ws?.drafts || [];
  if (drafts.length > 0) {
    const d = drafts[0];
    const found = findItem(d.key, d.collectionId);
    if (found) {
      openFound(found);
      if (!state.dirty && d.request) {
        Object.assign(state.currentReq, d.request);
        setDirty(true);
        loadEditorFromRequest();
      }
      return;
    }
    state.activeColId = d.collectionId || cols[0]?.id || "";
    state.currentReq = structuredClone(d.request);
    state.activeId = d.key;
    state.activeKind = d.request.variantId ? "variant" : (d.request.manualRequestId ? "manual" : "op");
    setDirty(true);
    loadEditorFromRequest();
    return;
  }
  for (const col of cols) {
    if (col.manualRequests?.length > 0) {
      selectManualRequest(col.id, col.manualRequests[0]);
      return;
    }
    if (col.operations?.length > 0) {
      selectOperation(col.id, col.operations[0]);
      return;
    }
  }
  // Open a scratch manual request if the workspace is empty.
  state.currentReq = {
    protocol: "http",
    method: "GET",
    url: "{{baseURL}}",
    queryParams: [],
    headers: [],
    metadata: [],
    bodyMode: "none",
    body: "",
    formFields: [],
    multipartFields: [],
    pathValues: {},
  };
  loadEditorFromRequest();
  clearResponse();
}

// ===========================================================================
// Selection

async function selectManualRequest(colId, mr) {
  flushDraft();
  state.activeColId = colId;
  state.activeKind = "manual";
  state.activeId = mr.id;
  state.currentReq = {
    collectionId: colId,
    manualRequestId: mr.id,
    protocol: "http",
    method: mr.method || "GET",
    url: mr.url || "",
    authProfileId: mr.authProfileId || "",
    queryParams: structuredClone(mr.queryParams || []),
    headers: structuredClone(mr.headers || []),
    metadata: [],
    bodyMode: mr.bodyMode || "none",
    body: mr.body || "",
    formFields: structuredClone(mr.formFields || []),
    multipartFields: structuredClone(mr.multipartFields || []),
    binaryBindingId: mr.binaryBindingId || "",
    contentType: mr.contentType || "",
    timeoutSeconds: mr.timeoutSeconds || 0,
    pathValues: {},
    _name: mr.name,
  };
  applyDraftIfPresent(mr.id);
  loadEditorFromRequest();
  renderTree({ reveal: true });
  await loadCachedResponse(mr.id);
}

async function selectOperation(colId, op) {
  flushDraft();
  state.activeColId = colId;
  state.activeKind = "op";
  state.activeId = op.key;
  const isGRPC = op.protocol === "grpc";
  const pathValues = {};
  for (const pp of op.pathParams || []) {
    pathValues[pp.name] = pp.default || "";
  }
  const queryParams = (op.queryParams || []).map((q) => ({ key: q.name, value: q.default || "", enabled: !!q.required }));
  const headers = (op.headerParams || []).map((h) => ({ key: h.name, value: h.default || "", enabled: !!h.required }));

  state.currentReq = {
    collectionId: colId,
    operationKey: op.key,
    protocol: op.protocol,
    method: isGRPC ? "UNARY" : op.method,
    url: isGRPC ? "{{baseURL}}" : ("{{baseURL}}" + op.path),
    fullMethod: isGRPC ? op.path : "",
    pathValues,
    queryParams,
    headers,
    metadata: [],
    bodyMode: isGRPC ? "json" : (op.defaultBody ? "json" : "none"),
    body: op.defaultBody || (isGRPC ? "{}" : ""),
    formFields: [],
    multipartFields: [],
    contentType: op.contentType || "",
    _name: op.name,
    _op: op,
  };
  applyDraftIfPresent(op.key);
  loadEditorFromRequest();
  renderTree({ reveal: true });
  await loadCachedResponse(op.key);
}

async function selectVariant(colId, op, variant) {
  flushDraft();
  state.activeColId = colId;
  state.activeKind = "variant";
  state.activeId = variant.id;
  const isGRPC = op.protocol === "grpc";
  state.currentReq = {
    collectionId: colId,
    operationKey: op.key,
    variantId: variant.id,
    protocol: op.protocol,
    method: isGRPC ? "UNARY" : op.method,
    url: variant.urlOverride || (isGRPC ? "{{baseURL}}" : ("{{baseURL}}" + op.path)),
    fullMethod: isGRPC ? op.path : "",
    authProfileId: variant.authProfileId || "",
    pathValues: structuredClone(variant.pathValues || {}),
    queryParams: structuredClone(variant.queryParams || []),
    headers: structuredClone(variant.headers || []),
    metadata: structuredClone(variant.metadata || []),
    bodyMode: variant.bodyMode || (isGRPC ? "json" : "none"),
    body: variant.body || "",
    formFields: structuredClone(variant.formFields || []),
    multipartFields: structuredClone(variant.multipartFields || []),
    binaryBindingId: variant.binaryBindingId || "",
    contentType: variant.contentType || op.contentType || "",
    timeoutSeconds: variant.timeoutSeconds || 0,
    _name: variant.name,
    _op: op,
    _variant: variant,
  };
  applyDraftIfPresent(variant.id);
  loadEditorFromRequest();
  renderTree({ reveal: true });
  await loadCachedResponse(variant.id);
}

function applyDraftIfPresent(key) {
  const draft = (state.ws?.drafts || []).find((d) => d.key === key && d.dirty);
  if (draft && draft.request) {
    Object.assign(state.currentReq, draft.request);
    setDirty(true);
  } else {
    setDirty(false);
  }
}

async function loadCachedResponse(key) {
  try {
    const resp = await callBridge("LoadLastResponse", key);
    if (resp) renderResponse(resp);
    else clearResponse();
  } catch (_) {
    clearResponse();
  }
}

// ===========================================================================
// Dirty state & drafts

function setDirty(flag) {
  if (state.dirty !== flag) callBridge("SetDirty", flag).catch(() => {});
  const changed = state.dirty !== flag;
  state.dirty = flag;
  $("req-dirty").classList.toggle("hidden", !flag);
  updateTabCounts();
  clearTimeout(state.draftTimer);
  state.draftTimer = null;
  if (flag && state.currentReq && state.activeId) {
    state.draftTimer = setTimeout(saveDraftNow, 1500);
  }
  if (changed && state.ws?.workspaceDir) renderTree();
}

function saveDraftNow() {
  state.draftTimer = null;
  if (!state.currentReq || !state.activeId || !state.dirty) return;
  const draft = {
    key: state.activeId,
    collectionId: state.activeColId,
    request: sanitizeReqForGo(state.currentReq),
    dirty: true,
  };
  if (state.ws) {
    state.ws.drafts = [draft, ...(state.ws.drafts || []).filter((d) => d.key !== draft.key)];
  }
  callBridge("SaveDraft", draft).catch(() => {});
}

/** Persists a pending draft immediately (before switching to another item). */
function flushDraft() {
  if (state.draftTimer) {
    clearTimeout(state.draftTimer);
    saveDraftNow();
  }
}

async function revertChanges() {
  if (!state.dirty || !state.activeId) return;
  const key = state.activeId;
  clearTimeout(state.draftTimer);
  state.draftTimer = null;
  await callBridge("DeleteDraft", key).catch(() => {});
  if (state.ws) state.ws.drafts = (state.ws.drafts || []).filter((d) => d.key !== key);
  setDirty(false);
  const found = findItem(key, state.activeColId);
  if (found) await openFound(found);
  showToast(t("toast.changesReverted"), "info");
}

function sanitizeReqForGo(r) {
  return {
    callId: r.callId || "",
    collectionId: r.collectionId || state.activeColId || "",
    operationKey: r.operationKey || "",
    variantId: r.variantId || "",
    manualRequestId: r.manualRequestId || "",
    protocol: r.protocol || "http",
    environmentName: state.activeEnv || "",
    authProfileId: r.authProfileId || "",
    method: r.method || "GET",
    url: r.url || "",
    fullMethod: r.fullMethod || "",
    pathValues: r.pathValues || {},
    queryParams: r.queryParams || [],
    headers: r.headers || [],
    metadata: r.metadata || [],
    bodyMode: r.bodyMode || "none",
    body: r.body || "",
    formFields: r.formFields || [],
    multipartFields: r.multipartFields || [],
    binaryBindingId: r.binaryBindingId || "",
    contentType: r.contentType || "",
    timeoutSeconds: Number(r.timeoutSeconds || 0),
    sendAnyway: !!r.sendAnyway,
    allowLinkLocal: !!r.allowLinkLocal,
  };
}

// ===========================================================================
// Request editor

function loadEditorFromRequest() {
  const req = state.currentReq;
  if (!req) return;
  const isGRPC = req.protocol === "grpc";

  $("req-method").classList.toggle("hidden", isGRPC);
  $("grpc-badge").classList.toggle("hidden", !isGRPC);
  if (!isGRPC) {
    $("req-method").value = req.method || "GET";
    $("req-method").dataset.method = req.method || "GET";
  }
  $("req-url").value = req.url || "";

  updateEditorHeader();
  $("tab-headers-label").textContent = isGRPC ? t("editor.tabMetadata") : t("editor.tabHeaders");
  $("headers-section-title").textContent = isGRPC ? t("editor.grpcMetadata") : t("editor.httpHeaders");
  $("rtab-trailers-btn").classList.toggle("hidden", !isGRPC);
  if (!isGRPC && document.querySelector("#resp-tabs .tab.active")?.dataset.rtab === "trailers") {
    activateTab("resp", "pretty");
  }
  // gRPC has no URL parameters: hide the tab and start on the message body.
  $("req-tabs").querySelector('[data-tab="params"]').classList.toggle("hidden", isGRPC);
  const activeReqTab = $("req-tabs").querySelector(".tab.active")?.dataset.tab;
  if (isGRPC && activeReqTab === "params") activateTab("req", "body");

  renderAuthSelector();
  renderPathParams();
  renderKVList($("query-params-list"), req.queryParams, () => setDirty(true), {
    keyPh: "param", empty: t("editor.noQueryParams"),
  });
  renderHeadersList();

  setBodyMode(isGRPC ? "json" : (req.bodyMode || "none"), isGRPC);
  $("req-body").value = req.body || "";
  updateBodyModeVisibility();
  renderKVList($("form-fields-list"), req.formFields, () => setDirty(true), { keyPh: "field", empty: t("body.noFormFields"), addLabel: t("body.addField") });
  renderMultipartList();
  $("binary-file-label").textContent = req.binaryBindingId ? t("body.fileLabel", { id: req.binaryBindingId }) : t("body.fileNotSelected");
  validateBodyPreview();
  updateTabCounts();
}

/** Updates breadcrumbs, schema origin and the review banner without touching editor inputs. */
function updateEditorHeader() {
  const req = state.currentReq;
  if (!req) return;
  const isGRPC = req.protocol === "grpc";
  const col = currentCollection();
  $("req-collection").textContent = col?.name || "";
  $("req-crumb-sep").classList.toggle("hidden", !col);

  const groupEl = $("req-group");
  const groupSep = $("req-group-sep");
  const titleEl = $("req-title");
  const descEl = $("req-description");
  if (req._op) {
    const op = req._op;
    const cleanName = cleanOperationName(op);
    const groupLabels = col ? buildGroupLabelMap(col.operations || []) : null;
    const rawGroup = op.group || "default";
    const displayGroup = rawGroup !== "default" ? (groupLabels?.get(rawGroup) || rawGroup) : "";
    const crumbParts = [];
    if (displayGroup) crumbParts.push(displayGroup);
    if (req._variant) crumbParts.push(cleanName);
    const crumbText = crumbParts.join(" / ");
    groupEl.textContent = crumbText;
    groupEl.title = op.groupDescription ? `${rawGroup}\n${op.groupDescription}` : (rawGroup !== "default" ? rawGroup : "");
    groupEl.classList.toggle("hidden", !crumbText);
    groupSep.classList.toggle("hidden", !crumbText);

    const displayTitle = req._variant ? req._variant.name : cleanName;
    titleEl.textContent = displayTitle || (isGRPC ? t("editor.grpcRequest") : t("editor.newRequest"));
    titleEl.title = !req._variant && op.name && op.name !== cleanName ? op.name : "";

    const desc = String(op.description || "").trim();
    descEl.textContent = desc;
    descEl.classList.remove("expanded");
    descEl.classList.toggle("hidden", !desc);
    $("req-deprecated").classList.toggle("hidden", !op.deprecated);
  } else {
    groupEl.textContent = "";
    groupEl.removeAttribute("title");
    groupEl.classList.add("hidden");
    groupSep.classList.add("hidden");
    titleEl.textContent = req._name || (isGRPC ? t("editor.grpcRequest") : t("editor.newRequest"));
    titleEl.removeAttribute("title");
    descEl.textContent = "";
    descEl.classList.remove("expanded");
    descEl.classList.add("hidden");
    $("req-deprecated").classList.add("hidden");
  }
  $("btn-rename-req").classList.toggle("hidden", !(state.activeKind === "manual" && req.manualRequestId));
  $("req-grpc-method").textContent = isGRPC ? (req.fullMethod || "") : "";

  // Schema origin
  const originEl = $("req-schema-origin");
  originEl.textContent = "";
  originEl.classList.remove("stale");
  originEl.removeAttribute("title");
  if (col && req._op) {
    const src = (col.sources || []).find((s) => s.id === req._op.sourceId);
    if (src) {
      const text = src.schemaOrigin || src.name;
      originEl.append(icon(src.stale ? "alert" : "file-code", 13), el("span", { class: "truncate", text: src.stale ? t("editor.schemaStaleSuffix", { text }) : text }));
      originEl.title = src.stale
        ? t("editor.schemaStaleTitle", { error: src.lastSyncError || t("editor.syncErrorDefault") })
        : t("editor.schemaOriginTitle", { text });
      originEl.classList.toggle("stale", !!src.stale);
    }
  }

  // Needs-review banner
  const v = req._variant;
  const needsReview = !!(v && v.needsReview);
  $("review-banner").classList.toggle("hidden", !needsReview);
  const reasonsList = $("review-reasons");
  reasonsList.textContent = "";
  if (needsReview) {
    for (const reason of v.reviewReasons || []) reasonsList.appendChild(el("li", { text: reason }));
  }
}

function renderHeadersList() {
  const req = state.currentReq;
  const isGRPC = req.protocol === "grpc";
  renderKVList($("headers-list"), isGRPC ? req.metadata : req.headers, () => setDirty(true), {
    keyPh: isGRPC ? "x-request-id" : "Header-Name",
    empty: isGRPC ? t("editor.noMetadata") : t("editor.noHeaders"),
  });
}

function updateTabCounts() {
  const req = state.currentReq;
  const countOn = (arr) => (arr || []).filter((x) => x.enabled !== false && (x.key || "").trim()).length;
  if (!req) return;
  const params = countOn(req.queryParams) + Object.keys(req.pathValues || {}).length;
  const headers = countOn(req.protocol === "grpc" ? req.metadata : req.headers);
  $("count-params").textContent = params ? String(params) : "";
  $("count-headers").textContent = headers ? String(headers) : "";
  const mode = req.protocol === "grpc" ? "json" : (req.bodyMode || "none");
  $("count-body").textContent = bodyModeLabel(mode);
}

function renderPathParams() {
  const req = state.currentReq;
  const keys = Object.keys(req.pathValues || {});
  const list = $("path-params-list");
  list.textContent = "";
  $("path-params-section").classList.toggle("hidden", keys.length === 0);
  for (const k of keys) {
    list.appendChild(el("div", { class: "kv-row kv-path" },
      el("span", { class: "kv-key truncate", text: k, title: `{${k}}` }),
      el("input", {
        type: "text",
        class: "kv-input",
        value: req.pathValues[k] || "",
        placeholder: `{${k}}`,
        spellcheck: "false",
        oninput: (ev) => { req.pathValues[k] = ev.target.value; setDirty(true); },
      }),
    ));
  }
}

/**
 * Key/value table editor with enable toggles, inline delete and an "add" row.
 */
function renderKVList(container, arr, onChange, opts = {}) {
  const { keyPh = t("common.key"), valPh = t("common.value"), empty = t("common.empty"), addLabel = t("common.add") } = opts;
  container.textContent = "";
  const addRow = () => {
    arr.push({ key: "", value: "", enabled: true });
    renderKVList(container, arr, onChange, opts);
    onChange();
    const inputs = container.querySelectorAll(".kv-row:not(.kv-head) .kv-input");
    inputs[inputs.length - 2]?.focus();
  };

  if (arr.length > 0) {
    container.appendChild(el("div", { class: "kv-row kv-head" }, el("span"), el("span", { text: t("common.key") }), el("span", { text: t("common.value") }), el("span")));
  }
  arr.forEach((item, idx) => {
    const row = el("div", { class: "kv-row" + (item.enabled === false ? " disabled" : "") });
    const cb = el("input", { type: "checkbox", class: "check", checked: item.enabled !== false, title: t("editor.toggleEnable") });
    cb.addEventListener("change", () => { item.enabled = cb.checked; row.classList.toggle("disabled", !cb.checked); onChange(); });
    const kInp = el("input", {
      type: "text", class: "kv-input", value: item.key || "", placeholder: keyPh, spellcheck: "false",
      oninput: (e) => { item.key = e.target.value; onChange(); },
    });
    const vInp = el("input", {
      type: "text", class: "kv-input", value: item.value || "", placeholder: valPh, spellcheck: "false",
      oninput: (e) => { item.value = e.target.value; onChange(); },
      onkeydown: (e) => { if (e.key === "Enter" && idx === arr.length - 1) { e.preventDefault(); addRow(); } },
    });
    const delBtn = iconButton("x", t("common.delete"), () => {
      arr.splice(idx, 1);
      renderKVList(container, arr, onChange, opts);
      onChange();
    }, "icon-btn xs danger", 13);
    row.append(cb, kInp, vInp, delBtn);
    container.appendChild(row);
  });
  if (arr.length === 0) container.appendChild(el("div", { class: "kv-empty", text: empty }));
  container.appendChild(el("button", { class: "kv-add", onclick: addRow }, icon("plus", 13), addLabel));
}

function renderMultipartList() {
  const container = $("multipart-fields-list");
  const arr = state.currentReq.multipartFields;
  container.textContent = "";
  if (arr.length > 0) {
    container.appendChild(el("div", { class: "kv-row kv-head" }, el("span"), el("span", { text: t("common.field") }), el("span", { text: t("common.value") }), el("span")));
  }
  arr.forEach((item, idx) => {
    const row = el("div", { class: "kv-row" + (item.enabled === false ? " disabled" : "") });
    const cb = el("input", { type: "checkbox", class: "check", checked: item.enabled !== false });
    cb.addEventListener("change", () => { item.enabled = cb.checked; row.classList.toggle("disabled", !cb.checked); setDirty(true); });
    const nInp = el("input", {
      type: "text", class: "kv-input", value: item.name || "", placeholder: t("body.fieldNamePlaceholder"), spellcheck: "false",
      oninput: (e) => { item.name = e.target.value; setDirty(true); },
    });
    const valNode = item.isFile
      ? el("span", { class: "kv-file truncate" }, icon("file-text", 13), item.fileBindingId || t("body.fileNotSelected"))
      : el("input", {
        type: "text", class: "kv-input", value: item.value || "", placeholder: t("common.value"), spellcheck: "false",
        oninput: (e) => { item.value = e.target.value; setDirty(true); },
      });
    const delBtn = iconButton("x", t("common.delete"), () => { arr.splice(idx, 1); renderMultipartList(); setDirty(true); }, "icon-btn xs danger", 13);
    row.append(cb, nInp, valNode, delBtn);
    container.appendChild(row);
  });
  if (arr.length === 0) container.appendChild(el("div", { class: "kv-empty", text: t("body.noFields") }));
  container.appendChild(el("div", { class: "kv-adds" },
    el("button", {
      class: "kv-add",
      onclick: () => {
        arr.push({ name: "", value: "", isFile: false, enabled: true });
        renderMultipartList();
        setDirty(true);
      },
    }, icon("plus", 13), t("body.textField")),
    el("button", {
      class: "kv-add",
      onclick: async () => {
        try {
          const sel = await callBridge("PickFileBinding", t("body.pickMultipartTitle"));
          if (sel.canceled) return;
          arr.push({ name: "file", isFile: true, fileBindingId: sel.bindingId, enabled: true });
          renderMultipartList();
          setDirty(true);
        } catch (e) { showToast(t("toast.filePickError", { error: errMsg(e) }), "error"); }
      },
    }, icon("file-text", 13), t("body.fileField")),
  ));
}

function getBodyMode() {
  return $("body-mode").dataset.value || "none";
}

function setBodyMode(mode, grpcLocked = false) {
  const seg = $("body-mode");
  seg.dataset.value = mode;
  for (const b of seg.querySelectorAll("button")) {
    b.classList.toggle("active", b.dataset.mode === mode);
    b.disabled = grpcLocked && b.dataset.mode !== "json";
    b.setAttribute("aria-checked", b.dataset.mode === mode ? "true" : "false");
  }
}

function operationHasBodySchema(op) {
  if (!op) return false;
  if (op.protocol === "grpc") return true;
  if (op.defaultBody && String(op.defaultBody).trim() !== "") return true;
  if (op.fieldTypes && Object.keys(op.fieldTypes).length > 0) return true;
  if (Array.isArray(op.oneofGroups) && op.oneofGroups.length > 0) return true;
  return false;
}

function updateBodyModeVisibility() {
  const mode = getBodyMode();
  const canGenerate = operationHasBodySchema(state.currentReq?._op) && (mode === "json" || mode === "none");
  $("body-none-wrap").classList.toggle("hidden", mode !== "none");
  $("body-text-wrap").classList.toggle("hidden", !(mode === "json" || mode === "raw"));
  $("body-form-wrap").classList.toggle("hidden", mode !== "form-urlencoded");
  $("body-multipart-wrap").classList.toggle("hidden", mode !== "multipart");
  $("body-binary-wrap").classList.toggle("hidden", mode !== "binary");
  $("body-generate-group").classList.toggle("hidden", !canGenerate);
  $("btn-format-json").classList.toggle("hidden", mode !== "json");
  $("btn-copy-body").classList.toggle("hidden", !(mode === "json" || mode === "raw"));
}

function replaceTextareaText(textarea, nextText) {
  textarea.focus();
  textarea.setSelectionRange(0, textarea.value.length);
  let inserted = false;
  try {
    inserted = document.execCommand("insertText", false, nextText);
  } catch (_) {
    inserted = false;
  }
  if (!inserted || textarea.value !== nextText) {
    textarea.value = nextText;
  }
  textarea.setSelectionRange(0, 0);
  textarea.scrollTop = 0;
}

async function generateRequestBody({ includeDeprecated = false } = {}) {
  const req = state.currentReq;
  if (!req || !operationHasBodySchema(req._op) || !req.collectionId || !req.operationKey) return;
  try {
    const generated = await callBridge("GenerateOperationBody", req.collectionId, req.operationKey, !!includeDeprecated);
    if (state.currentReq !== req) return;

    activateTab("req", "body");
    const modeChanged = getBodyMode() !== "json";
    if (modeChanged) {
      req.bodyMode = "json";
      setBodyMode("json", req.protocol === "grpc");
      updateBodyModeVisibility();
    }

    const bodyEl = $("req-body");
    const bodyChanged = (bodyEl.value || "") !== generated;
    if (bodyChanged) {
      replaceTextareaText(bodyEl, generated);
      req.body = generated;
    }

    if (modeChanged || bodyChanged) {
      setDirty(true);
      updateTabCounts();
      validateBodyPreview();
      bodyEditor?.closeAutocomplete();
      bodyEditor?.refresh();
      const hasDep = (req._op.deprecatedFields || []).length > 0;
      if (includeDeprecated) {
        showToast(t("toast.bodyGenWithDep"));
      } else if (hasDep) {
        showToast(t("toast.bodyGenNoDep"));
      } else {
        showToast(t("toast.bodyGen"));
      }
    } else {
      bodyEditor?.refresh();
      showToast(t("toast.bodyMatches"), "info");
    }
  } catch (e) {
    showToast(t("toast.bodyGenError", { error: errMsg(e) }), "error");
  }
}

// Collects available {{variable}} metadata (names, scope, secret flag — never values)
// for JSON body autocomplete in the active request context.
function collectActiveVariableMeta() {
  const seen = new Map();
  const add = (list, scope) => {
    for (const v of list || []) {
      const name = String(v?.name || "").trim();
      if (!name || seen.has(name)) continue;
      seen.set(name, { name, secret: !!v.secret, scope });
    }
  };
  add(state.currentReq?.variables, t("body.varScopeRequest"));
  const env = currentEnv();
  if (env) {
    if (state.activeColId) add(env.collectionVars?.[state.activeColId], t("body.varScopeEnv"));
    add(env.variables, t("body.varScopeEnv"));
    for (const p of env.authProfiles || []) {
      for (const ex of p?.login?.extractions || []) {
        const name = String(ex?.variable || "").trim();
        if (!name || seen.has(name)) continue;
        seen.set(name, { name, secret: ex.secret !== false, scope: t("body.varScopeAuth") });
      }
    }
  }
  add(currentCollection()?.variables, t("body.varScopeCollection"));
  return [...seen.values()];
}

// Refresh syntax highlighting, JSON validation ({{var}}-aware), and oneof/deprecated schema diagnostics.
function validateBodyPreview() {
  if (!bodyEditor) return;
  bodyEditor.setContext({
    mode: getBodyMode(),
    op: state.currentReq?._op || null,
    variables: collectActiveVariableMeta(),
  });
}

// ===========================================================================
// Sending & response

function setSending(on) {
  $("btn-send").classList.toggle("hidden", on);
  $("btn-cancel").classList.toggle("hidden", !on);
  $("resp-loading").classList.toggle("hidden", !on);
  $("resp-body").classList.toggle("loading", on);
  if (on) $("resp-empty").classList.add("hidden");
  else if (!state.lastResponse) $("resp-empty").classList.remove("hidden");
}

async function sendCurrentRequest(opts = {}) {
  if (!state.currentReq || state.inFlightCallId) return;
  const callId = "call_" + Date.now() + "_" + Math.random().toString(36).slice(2, 6);
  state.inFlightCallId = callId;
  setSending(true);

  const payload = sanitizeReqForGo(state.currentReq);
  payload.callId = callId;
  if (opts.sendAnyway) payload.sendAnyway = true;
  if (opts.allowLinkLocal) payload.allowLinkLocal = true;

  try {
    const resp = await callBridge("SendRequest", payload);
    if (resp.errorKind === "trust_required" && resp.trustPrompt) {
      openTrustPromptModal(resp.trustPrompt, () => sendCurrentRequest({
        sendAnyway: opts.sendAnyway,
        allowLinkLocal: resp.trustPrompt.reason === "link_local",
      }));
    }
    renderResponse(resp);
  } catch (err) {
    showToast(t("toast.sendError", { error: errMsg(err) }), "error");
  } finally {
    state.inFlightCallId = "";
    setSending(false);
  }
}

const respSearch = {
  marks: [],
  index: -1,
  totalCount: 0,
  truncated: false,
  appliedQuery: "",
  timer: null,
};

function activeResponseTab() {
  return document.querySelector("#resp-tabs .tab.active")?.dataset.rtab || "pretty";
}

function allResponseSearchRoots() {
  return [
    $("resp-grpc-error"),
    $("resp-json-tree"),
    $("resp-hex"),
    $("resp-raw-text"),
    $("resp-headers-body"),
    $("resp-trailers-body"),
    $("resp-details-text"),
  ];
}

function activeResponseSearchRoots() {
  const resp = state.lastResponse;
  if (!resp) return [];
  const tab = activeResponseTab();
  if (tab === "pretty") {
    if (!$("resp-grpc-error").classList.contains("hidden")) return [$("resp-grpc-error")];
    if (resp.isBinary) return [$("resp-hex")];
    if ((resp.isJson && resp.formattedJson) || resp.rawBody) return [$("resp-json-tree")];
    return [];
  }
  if (tab === "raw") return [$("resp-raw-text")];
  if (tab === "headers") return [$("resp-headers-body")];
  if (tab === "trailers") {
    const roots = [$("resp-trailers-body")];
    if (normalizeGRPCErrorDetails(resp).length > 0) roots.push($("resp-details-text"));
    return roots;
  }
  return [];
}

function updateResponseSearchUI() {
  const input = $("resp-json-search");
  const countEl = $("resp-search-count");
  const clearBtn = $("btn-resp-search-clear");
  const prevBtn = $("btn-resp-search-prev");
  const nextBtn = $("btn-resp-search-next");
  const query = input.value;
  const hasQuery = query.length > 0;
  const count = respSearch.marks.length;

  clearBtn.classList.toggle("hidden", !hasQuery);
  prevBtn.disabled = count === 0;
  nextBtn.disabled = count === 0;

  if (!hasQuery || !state.lastResponse) {
    countEl.textContent = "";
    countEl.title = "";
    countEl.classList.add("hidden");
    countEl.classList.remove("is-empty");
    return;
  }

  countEl.classList.remove("hidden");
  if (count === 0) {
    countEl.textContent = "0 / 0";
    countEl.title = t("response.searchNoMatches");
    countEl.classList.add("is-empty");
    return;
  }

  countEl.classList.remove("is-empty");
  const totalLabel = respSearch.truncated ? `${count}+` : String(count);
  countEl.textContent = `${respSearch.index + 1} / ${totalLabel}`;
  countEl.title = respSearch.truncated
    ? t("response.searchShownFirst", { shown: count, total: respSearch.totalCount })
    : t("response.searchMatchOf", { current: respSearch.index + 1, total: count });
}

function scrollMatchIntoView(mark) {
  const scroller = $("resp-body");
  expandToElement(mark, scroller);
  const sRect = scroller.getBoundingClientRect();
  if (sRect.height <= 0) return;
  const mRect = mark.getBoundingClientRect();
  const targetTop = scroller.scrollTop + (mRect.top - sRect.top) - (sRect.height - mRect.height) / 2;
  scroller.scrollTop = Math.max(0, targetTop);
  if (mRect.left < sRect.left + 16 || mRect.right > sRect.right - 16) {
    const targetLeft = scroller.scrollLeft + (mRect.left - sRect.left) - (sRect.width - mRect.width) / 2;
    scroller.scrollLeft = Math.max(0, targetLeft);
  }
}

function setActiveResponseMatch(nextIndex, { scroll = true } = {}) {
  const count = respSearch.marks.length;
  if (count === 0) {
    respSearch.index = -1;
    updateResponseSearchUI();
    return;
  }
  const prev = respSearch.marks[respSearch.index];
  if (prev) prev.classList.remove("active");
  const idx = ((nextIndex % count) + count) % count;
  respSearch.index = idx;
  const mark = respSearch.marks[idx];
  mark.classList.add("active");
  if (scroll) scrollMatchIntoView(mark);
  updateResponseSearchUI();
}

function resetResponseSearchState() {
  clearTimeout(respSearch.timer);
  respSearch.timer = null;
  respSearch.marks = [];
  respSearch.index = -1;
  respSearch.totalCount = 0;
  respSearch.truncated = false;
  respSearch.appliedQuery = "";
  updateResponseSearchUI();
}

function runResponseSearch({ scroll = true } = {}) {
  clearTimeout(respSearch.timer);
  respSearch.timer = null;
  clearHighlights(allResponseSearchRoots());
  const query = $("resp-json-search").value;
  respSearch.appliedQuery = query;
  if (!state.lastResponse || !query) {
    respSearch.marks = [];
    respSearch.index = -1;
    respSearch.totalCount = 0;
    respSearch.truncated = false;
    updateResponseSearchUI();
    return;
  }
  const res = highlightMatches(activeResponseSearchRoots(), query);
  respSearch.marks = res.marks;
  respSearch.totalCount = res.totalCount;
  respSearch.truncated = res.truncated;
  respSearch.index = -1;
  if (res.marks.length > 0) setActiveResponseMatch(0, { scroll });
  else updateResponseSearchUI();
}

function scheduleResponseSearch() {
  clearTimeout(respSearch.timer);
  respSearch.timer = null;
  if (!$("resp-json-search").value) {
    runResponseSearch({ scroll: false });
    return;
  }
  respSearch.timer = setTimeout(() => runResponseSearch({ scroll: true }), 80);
}

function stepResponseSearch(delta) {
  if (!state.lastResponse) return;
  const query = $("resp-json-search").value;
  if (!query) return;
  if (isResponseCollapsed()) setResponseCollapsed(false);
  if (respSearch.timer || query !== respSearch.appliedQuery) {
    runResponseSearch({ scroll: true });
    if (delta < 0 && respSearch.marks.length > 1) {
      setActiveResponseMatch(respSearch.marks.length - 1, { scroll: true });
    }
    return;
  }
  if (respSearch.marks.length > 0) {
    setActiveResponseMatch(respSearch.index + delta, { scroll: true });
  }
}

function focusResponseSearch() {
  if (!state.lastResponse) return false;
  if (isResponseCollapsed()) setResponseCollapsed(false);
  const input = $("resp-json-search");
  input.focus();
  input.select();
  return true;
}

function clearResponse() {
  state.lastResponse = null;
  $("resp-empty").classList.remove("hidden");
  $("resp-status").classList.add("hidden");
  $("resp-tools").classList.add("hidden");
  $("resp-duration").textContent = "";
  $("resp-size").textContent = "";
  $("count-resp-headers").textContent = "";
  $("count-resp-trailers").textContent = "";
  $("resp-truncated").classList.add("hidden");
  $("resp-insecure").classList.add("hidden");
  $("resp-redirect").classList.add("hidden");
  $("resp-error").classList.add("hidden");
  $("resp-grpc-error").textContent = "";
  $("resp-grpc-error").classList.add("hidden");
  $("resp-json-tree").textContent = "";
  $("resp-json-tree").classList.remove("hidden");
  $("resp-hex").classList.add("hidden");
  $("resp-raw-text").textContent = "";
  $("resp-headers-body").textContent = "";
  $("resp-trailers-body").textContent = "";
  $("resp-details-text").textContent = "";
  resetResponseSearchState();
}

function renderResponse(resp) {
  state.lastResponse = resp;
  $("resp-empty").classList.add("hidden");
  $("resp-tools").classList.remove("hidden");

  const pill = $("resp-status");
  let text;
  let tone;
  if (resp.protocol === "grpc" && resp.grpcCode) {
    const hasNum = resp.grpcCode !== "OK" && Number.isInteger(resp.grpcCodeNumber) && resp.grpcCodeNumber !== 0;
    text = hasNum ? `${resp.grpcCode} (${resp.grpcCodeNumber})` : resp.grpcCode;
    tone = resp.grpcCode === "OK" ? "ok" : "danger";
  } else if (resp.statusCode) {
    text = resp.statusText || String(resp.statusCode);
    const c = resp.statusCode;
    tone = c < 300 ? "ok" : c < 400 ? "info" : c < 500 ? "warn" : "danger";
  } else {
    text = errorKindLabel(resp.errorKind);
    tone = resp.errorKind === "canceled" ? "" : "danger";
  }
  pill.textContent = text;
  pill.dataset.tone = tone;
  pill.classList.remove("hidden");

  $("resp-duration").textContent = formatDuration(resp.durationMs ?? 0);
  $("resp-duration").title = t("units.ms", { n: resp.durationMs ?? 0 });
  $("resp-size").textContent = formatBytes(resp.sizeBytes ?? 0);
  $("resp-size").title = t("units.bytesFull", { n: resp.sizeBytes ?? 0 });
  $("resp-truncated").classList.toggle("hidden", !resp.truncated);
  $("resp-insecure").classList.toggle("hidden", !resp.insecureTls);

  const redir = $("resp-redirect");
  if (resp.redirectLocation) {
    $("resp-redirect-url").textContent = resp.redirectLocation;
    redir.classList.remove("hidden");
  } else {
    redir.classList.add("hidden");
  }

  const errEl = $("resp-error");
  const isGRPCError = resp.protocol === "grpc" && !!resp.grpcCode && resp.grpcCode !== "OK";
  const bannerMsg = resp.errorMessage || (isGRPCError ? resp.grpcCode : "");
  if (bannerMsg) {
    $("resp-error-text").textContent = `${errorKindLabel(resp.errorKind)}: ${bannerMsg}`;
    errEl.classList.remove("hidden");
  } else {
    errEl.classList.add("hidden");
  }

  // Pretty / gRPC Error / Hex / Raw (strictly textContent, never HTML execution!)
  const grpcErrEl = $("resp-grpc-error");
  const jsonTree = $("resp-json-tree");
  const hexEl = $("resp-hex");
  if (isGRPCError) {
    jsonTree.textContent = "";
    jsonTree.classList.add("hidden");
    hexEl.classList.add("hidden");
    grpcErrEl.classList.remove("hidden");
    renderGRPCErrorView(grpcErrEl, resp, {
      onCopy: (txt) => {
        navigator.clipboard?.writeText(txt);
        showToast(t("toast.errorDetailsCopied"));
      },
      onToggleView: () => {
        if ($("resp-json-search").value) runResponseSearch({ scroll: false });
      },
    });
  } else if (resp.isBinary) {
    grpcErrEl.textContent = "";
    grpcErrEl.classList.add("hidden");
    jsonTree.textContent = "";
    jsonTree.classList.add("hidden");
    hexEl.textContent = resp.hexPreview || t("response.binaryFallback");
    hexEl.classList.remove("hidden");
  } else if (resp.isJson && resp.formattedJson) {
    grpcErrEl.textContent = "";
    grpcErrEl.classList.add("hidden");
    hexEl.classList.add("hidden");
    jsonTree.classList.remove("hidden");
    renderJSONView(jsonTree, resp.formattedJson);
  } else {
    grpcErrEl.textContent = "";
    grpcErrEl.classList.add("hidden");
    hexEl.classList.add("hidden");
    jsonTree.classList.remove("hidden");
    jsonTree.textContent = "";
    if (resp.rawBody) jsonTree.appendChild(el("pre", { class: "code-out", text: resp.rawBody }));
    else jsonTree.appendChild(el("div", { class: "muted", text: t("response.emptyBody") }));
  }
  const normalizedDetails = normalizeGRPCErrorDetails(resp);
  $("resp-raw-text").textContent = resp.rawBody || resp.formattedJson || resp.hexPreview || normalizedDetails.map((d) => d.json).filter(Boolean).join("\n\n") || "";

  // Headers / initial metadata
  const hBody = $("resp-headers-body");
  hBody.textContent = "";
  const hdrs = resp.protocol === "grpc" ? (resp.initialMetadata || []) : (resp.headers || []);
  for (const h of hdrs) {
    hBody.appendChild(el("tr", {}, el("td", { text: h.key }), el("td", { text: h.value })));
  }
  $("count-resp-headers").textContent = hdrs.length ? String(hdrs.length) : "";

  // gRPC trailers & details
  const tBody = $("resp-trailers-body");
  tBody.textContent = "";
  const trailers = resp.trailers || [];
  for (const t of trailers) {
    tBody.appendChild(el("tr", {}, el("td", { text: t.key }), el("td", { text: t.value })));
  }
  $("count-resp-trailers").textContent = trailers.length ? String(trailers.length) : "";

  const detailsHost = $("resp-details-text");
  detailsHost.textContent = "";
  if (normalizedDetails.length > 0) {
    const rawList = normalizedDetails.map((d) => d.json).filter(Boolean);
    const combined = rawList.length === 1 ? rawList[0] : `[\n${rawList.join(",\n")}\n]`;
    renderJSONView(detailsHost, combined);
  } else {
    detailsHost.appendChild(el("span", { class: "muted", text: "—" }));
  }

  if ($("resp-json-search").value) runResponseSearch({ scroll: true });
  else resetResponseSearchState();
}

// ===========================================================================
// Saving

function manualPayload(req, id, name) {
  return {
    id: id || "",
    name: name || req._name || "HTTP Request",
    method: req.method,
    url: req.url,
    authProfileId: req.authProfileId,
    queryParams: req.queryParams,
    headers: req.headers,
    bodyMode: req.bodyMode,
    body: req.body,
    formFields: req.formFields,
    multipartFields: req.multipartFields,
    binaryBindingId: req.binaryBindingId,
    contentType: req.contentType,
    timeoutSeconds: req.timeoutSeconds,
  };
}

/** Drops the draft of the previously active item when its edits were saved under a different key. */
function dropDraft(key) {
  if (!key) return;
  callBridge("DeleteDraft", key).catch(() => {});
  if (state.ws) state.ws.drafts = (state.ws.drafts || []).filter((d) => d.key !== key);
}

async function saveCurrentRequest(forceNew = false) {
  const req = state.currentReq;
  if (!req) return;
  try {
    let colId = state.activeColId;
    if (!colId) {
      const created = await callBridge("CreateCollection", "Default");
      colId = created.id;
      state.activeColId = colId;
      req.collectionId = colId;
    }

    if (state.activeKind === "manual" && !forceNew) {
      await callBridge("SaveManualRequest", colId, manualPayload(req, req.manualRequestId));
      setDirty(false);
      showToast(t("toast.requestSaved"));
      await refreshState();
      return;
    }

    if (req.operationKey) {
      if (forceNew || !req.variantId) {
        const base = req._name || t("dialog.variantDefault");
        const name = await promptDialog({
          title: t("dialog.saveAsVariantTitle"),
          label: t("dialog.variantNameLabel"),
          value: req.variantId ? t("dialog.copySuffix", { name: base }) : t("dialog.variantSuffix", { name: base }),
          hint: t("dialog.variantHint"),
        });
        if (name === null) return;
        await persistVariant(colId, { ...req, variantId: forceNew ? "" : req.variantId, _name: name || t("dialog.variantDefault") });
        return;
      }
      await persistVariant(colId, req);
      return;
    }

    // New manual request (scratch) or a copy of an existing one.
    const name = await promptDialog({
      title: forceNew ? t("dialog.saveCopyTitle") : t("dialog.saveRequestTitle"),
      label: t("common.name"),
      value: req._name ? (forceNew ? t("dialog.copySuffix", { name: req._name }) : req._name) : t("editor.newRequest"),
    });
    if (name === null) return;
    const prevKey = state.activeId;
    const before = new Set(((state.ws?.collections || []).find((c) => c.id === colId)?.manualRequests || []).map((m) => m.id));
    const saved = await callBridge("SaveManualRequest", colId, manualPayload(req, "", name || "HTTP Request"));
    const created = (saved.manualRequests || []).find((m) => !before.has(m.id));
    if (prevKey) dropDraft(prevKey);
    setDirty(false);
    if (created) {
      state.activeKind = "manual";
      state.activeId = created.id;
      Object.assign(req, { manualRequestId: created.id, _name: created.name, collectionId: colId });
    }
    showToast(t("toast.requestSaved"));
    await refreshState();
    updateEditorHeader();
  } catch (e) {
    showToast(t("toast.saveError", { error: errMsg(e) }), "error");
  }
}

async function persistVariant(colId, req) {
  const prevKey = state.activeId;
  const before = new Set(((state.ws?.collections || []).find((c) => c.id === colId)?.variants || []).map((v) => v.id));
  const saved = await callBridge("SaveVariant", colId, {
    id: req.variantId || "",
    operationKey: req.operationKey,
    name: req._name || t("dialog.variantDefault"),
    authProfileId: req.authProfileId,
    urlOverride: req.url,
    pathValues: req.pathValues,
    queryParams: req.queryParams,
    headers: req.headers,
    metadata: req.metadata,
    bodyMode: req.bodyMode,
    body: req.body,
    formFields: req.formFields,
    multipartFields: req.multipartFields,
    binaryBindingId: req.binaryBindingId,
    contentType: req.contentType,
    timeoutSeconds: req.timeoutSeconds,
    needsReview: false,
    reviewReasons: [],
  });
  const created = !req.variantId ? (saved.variants || []).find((v) => !before.has(v.id)) : null;
  if (created) {
    if (prevKey && prevKey !== created.id) dropDraft(prevKey);
    state.activeKind = "variant";
    state.activeId = created.id;
    Object.assign(state.currentReq, { variantId: created.id, _name: created.name, _variant: created });
  } else if (state.currentReq?._variant) {
    const updated = (saved.variants || []).find((v) => v.id === req.variantId);
    if (updated) state.currentReq._variant = updated;
  }
  setDirty(false);
  showToast(t("toast.variantSaved"));
  await refreshState();
  updateEditorHeader();
}

async function createManualRequest(colId) {
  const name = await promptDialog({ title: t("dialog.newHttpRequestTitle"), label: t("common.name"), value: t("editor.newRequest"), confirmText: t("common.create") });
  if (name === null) return;
  try {
    const col = await callBridge("SaveManualRequest", colId, {
      name: name || "HTTP Request", method: "GET", url: "{{baseURL}}/", bodyMode: "none",
    });
    collapsed.delete("c:" + colId);
    savePrefs({ collapsed: [...collapsed] });
    await refreshState();
    const created = col.manualRequests[col.manualRequests.length - 1];
    if (created) {
      await selectManualRequest(colId, created);
      $("req-url").focus();
    }
  } catch (e) { showToast(t("toast.createRequestError", { error: errMsg(e) }), "error"); }
}

async function createCollection() {
  if (!state.ws?.workspaceDir) { openCreateWorkspaceModal(); return; }
  const name = await promptDialog({ title: t("dialog.newCollectionTitle"), label: t("common.name"), placeholder: t("dialog.newCollectionPlaceholder"), confirmText: t("common.create") });
  if (name === null) return;
  try {
    await callBridge("CreateCollection", name || "Collection");
    await refreshState();
    showToast(t("toast.collectionCreated"));
  } catch (e) { showToast(t("toast.createCollectionError", { error: errMsg(e) }), "error"); }
}

function shortWorkspacePath(p) {
  const pathStr = String(p || "");
  const root = String(state.ws?.workspacesDir || "");
  if (root && (pathStr === root || pathStr.startsWith(root + "/") || pathStr.startsWith(root + "\\"))) {
    return "~/.zond" + pathStr.slice(root.length);
  }
  return pathStr;
}

function previewWorkspaceSlug(name) {
  const map = {
    а: "a", б: "b", в: "v", г: "g", д: "d", е: "e", ё: "e", ж: "zh", з: "z", и: "i", й: "y",
    к: "k", л: "l", м: "m", н: "n", о: "o", п: "p", р: "r", с: "s", т: "t", у: "u", ф: "f",
    х: "h", ц: "ts", ч: "ch", ш: "sh", щ: "sch", ъ: "", ы: "y", ь: "", э: "e", ю: "yu", я: "ya",
  };
  let out = "";
  let lastDash = true;
  for (const ch of String(name || "").trim().toLowerCase()) {
    if (ch in map) {
      if (map[ch]) { out += map[ch]; lastDash = false; }
    } else if (/^[a-z0-9]$/.test(ch)) {
      out += ch;
      lastDash = false;
    } else if (/[\s\-_./]/.test(ch) && !lastDash) {
      out += "-";
      lastDash = true;
    }
  }
  const slug = out.replace(/^-+|-+$/g, "").slice(0, 48).replace(/-+$/g, "");
  return slug || "workspace";
}

function applyWorkspaceState(ws, { reset = false } = {}) {
  state.ws = ws;
  if (reset) {
    state.activeEnv = "";
    resetSelection();
    clearResponse();
  }
  renderWorkspace();
}

async function confirmDiscardDirty(message) {
  if (!state.dirty) return true;
  return confirmDialog({
    title: t("dialog.unsavedChangesTitle"),
    message,
    confirmText: t("dialog.continueWithoutSaving"),
    danger: true,
  });
}

function activeWorkspaceInfo() {
  const list = state.ws?.workspaces || [];
  return list.find((w) => w.active) || (state.ws?.meta?.id
    ? { id: state.ws.meta.id, name: state.ws.meta.name || baseName(state.ws.workspaceDir), path: state.ws.workspaceDir, active: true, managed: false }
    : null);
}

function openWorkspaceMenu(anchor) {
  const list = state.ws?.workspaces || [];
  const rows = list.map((w) => {
    const iconName = w.missing ? "alert" : (w.active ? "check" : "folder");
    const sub = w.missing ? t("workspace.folderMissing") : shortWorkspacePath(w.path);
    const mainBtn = el("button", {
      class: "ws-menu-main",
      title: w.path,
      onclick: () => {
        closeMenu();
        if (w.missing) {
          deleteWorkspace(w);
          return;
        }
        switchWorkspace(w);
      },
    },
      icon(iconName, 14),
      el("span", { class: "ws-menu-text" },
        el("span", { class: "ws-menu-name truncate", text: w.name }),
        el("span", { class: "ws-menu-path truncate", text: sub }),
      ),
    );
    const actions = el("span", { class: "ws-menu-actions" },
      !w.missing ? iconButton("pencil", t("common.rename"), stop(() => { closeMenu(); renameWorkspace(w); }), "icon-btn xs", 13) : null,
      iconButton("trash", t("common.delete"), stop(() => { closeMenu(); deleteWorkspace(w); }), "icon-btn xs danger", 13),
    );
    return el("div", {
      class: "ws-menu-row" + (w.active ? " active" : "") + (w.missing ? " missing" : ""),
    }, mainBtn, actions);
  });

  const actionItem = (label, iconName, onClick, danger = false) => el("button", {
    class: "menu-item" + (danger ? " danger" : ""),
    role: "menuitem",
    onclick: () => { closeMenu(); onClick(); },
  }, icon(iconName, 15), el("span", { text: label }));

  const panel = el("div", { class: "menu ws-menu", role: "menu" },
    el("div", { class: "ws-menu-head", text: t("workspace.menuHead") }),
    el("div", { class: "ws-menu-list" },
      rows.length ? rows : el("div", { class: "ws-menu-empty", text: t("workspace.noSaved") }),
    ),
    el("div", { class: "menu-sep" }),
    actionItem(t("menu.newWorkspace"), "plus", openCreateWorkspaceModal),
    actionItem(t("menu.openExistingFolder"), "folder", openWorkspace),
    state.ws?.workspaceDir ? el("div", { class: "menu-sep" }) : null,
    state.ws?.workspaceDir ? actionItem(t("menu.openWorkspaceFolder"), "external-link", () => callBridge("OpenActiveWorkspaceDir").catch((e) => showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error"))) : null,
  );
  openPopover(anchor, panel, { align: "start" });
}

function openCreateWorkspaceModal() {
  let customToken = "";
  let customDisplayPath = "";

  const nameInput = el("input", {
    type: "text",
    class: "input",
    placeholder: t("workspace.namePlaceholder"),
    spellcheck: "false",
  });
  const pathText = el("span", { class: "mono truncate" });
  const resetBtn = button(t("workspace.defaultLocationBtn"), {
    cls: "btn btn-ghost btn-sm hidden",
    onClick: () => {
      customToken = "";
      customDisplayPath = "";
      updatePathPreview();
    },
  });
  const pickBtn = button(t("workspace.pickOtherFolder"), {
    cls: "btn btn-sm",
    iconName: "folder",
    onClick: async () => {
      try {
        const res = await callBridge("PickCustomWorkspaceDir");
        if (res.canceled) return;
        customToken = res.token || "";
        customDisplayPath = res.displayPath || "";
        updatePathPreview();
      } catch (e) { showToast(t("toast.pickFolderError", { error: errMsg(e) }), "error"); }
    },
  });

  function updatePathPreview() {
    if (customDisplayPath) {
      pathText.textContent = customDisplayPath;
      pathText.title = customDisplayPath;
      resetBtn.classList.remove("hidden");
    } else {
      const preview = `~/.zond/${previewWorkspaceSlug(nameInput.value)}`;
      pathText.textContent = preview;
      pathText.title = state.ws?.workspacesDir ? `${state.ws.workspacesDir}/${previewWorkspaceSlug(nameInput.value)}` : preview;
      resetBtn.classList.add("hidden");
    }
  }

  nameInput.addEventListener("input", updatePathPreview);
  updatePathPreview();

  const submit = async () => {
    const name = nameInput.value.trim();
    if (!name) {
      showToast(t("toast.enterWsName"), "error");
      nameInput.focus();
      return;
    }
    if (!(await confirmDiscardDirty(t("dialog.confirmCreateWsDirty")))) {
      return;
    }
    try {
      const ws = await callBridge("CreateWorkspace", name, customToken);
      closeModal();
      applyWorkspaceState(ws, { reset: true });
      showToast(t("toast.wsCreated", { name }));
    } catch (e) { showToast(t("toast.createWsError", { error: errMsg(e) }), "error"); }
  };
  nameInput.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); submit(); } });

  const body = el("div", { class: "form-grid" },
    el("div", { class: "form-field" },
      el("label", { text: t("common.name") }),
      nameInput,
    ),
    el("div", { class: "form-field" },
      el("label", { text: t("workspace.location") }),
      el("div", { class: "path-box" }, icon("folder", 14), pathText),
      el("div", { class: "path-actions" }, pickBtn, resetBtn),
      el("span", { class: "hint", text: t("workspace.createHint") }),
    ),
  );

  openModal(t("workspace.newTitle"), body, [
    el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
    el("button", { class: "btn btn-primary", text: t("common.create"), onclick: submit }),
  ], { focus: nameInput });
}

async function switchWorkspace(wsInfo) {
  if (!wsInfo || wsInfo.active) return;
  if (!(await confirmDiscardDirty(t("dialog.confirmSwitchWsDirty", { name: wsInfo.name })))) {
    return;
  }
  try {
    const ws = await callBridge("SwitchWorkspace", wsInfo.id);
    applyWorkspaceState(ws, { reset: true });
    showToast(t("toast.wsSwitched", { name: wsInfo.name }));
  } catch (e) { showToast(t("toast.switchWsError", { error: errMsg(e) }), "error"); }
}

async function renameWorkspace(wsInfo) {
  if (!wsInfo) return;
  const nextName = await promptDialog({
    title: t("workspace.renameTitle"),
    label: t("workspace.newNameLabel"),
    value: wsInfo.name,
    placeholder: t("workspace.nameLabelPlaceholder"),
    confirmText: t("common.rename"),
  });
  if (nextName === null || !nextName || nextName === wsInfo.name) return;
  try {
    const ws = await callBridge("RenameWorkspace", wsInfo.id, nextName);
    applyWorkspaceState(ws, { reset: false });
    showToast(t("toast.wsRenamed"));
  } catch (e) { showToast(t("toast.renameError", { error: errMsg(e) }), "error"); }
}

function deleteWorkspace(wsInfo) {
  if (!wsInfo) return;
  let deleteFilesCheck = null;
  const bodyChildren = [];

  if (wsInfo.missing) {
    bodyChildren.push(el("p", { text: t("workspace.deleteMissingMsg", { name: wsInfo.name }) }));
  } else if (wsInfo.managed) {
    bodyChildren.push(el("p", { text: t("workspace.deleteManagedMsg", { name: wsInfo.name }) }));
    bodyChildren.push(el("div", { class: "path-box" }, icon("folder", 14), el("span", { class: "mono truncate", text: shortWorkspacePath(wsInfo.path), title: wsInfo.path })));
  } else {
    bodyChildren.push(el("p", { text: t("workspace.deleteExternalMsg", { name: wsInfo.name }) }));
    bodyChildren.push(el("div", { class: "path-box" }, icon("folder", 14), el("span", { class: "mono truncate", text: wsInfo.path, title: wsInfo.path })));
    deleteFilesCheck = el("input", { type: "checkbox" });
    bodyChildren.push(el("label", { class: "checkbox-field" },
      deleteFilesCheck,
      el("span", { class: "checkbox-field-text" },
        el("strong", { text: t("workspace.deleteAlsoFiles") }),
        el("span", { text: t("workspace.deleteAlsoFilesHint") }),
      ),
    ));
  }

  const confirmBtn = el("button", {
    class: "btn btn-danger",
    text: wsInfo.missing ? t("workspace.removeFromList") : t("common.delete"),
    onclick: async () => {
      const delFiles = wsInfo.managed ? true : !!(deleteFilesCheck && deleteFilesCheck.checked);
      closeModal();
      try {
        const ws = await callBridge("DeleteWorkspace", wsInfo.id, delFiles);
        applyWorkspaceState(ws, { reset: !!wsInfo.active });
        showToast(t("toast.wsDeleted", { name: wsInfo.name }));
      } catch (e) { showToast(t("toast.deleteWsError", { error: errMsg(e) }), "error"); }
    },
  });

  openModal(t("workspace.deleteTitle", { name: wsInfo.name }), el("div", { class: "form-grid" }, ...bodyChildren), [
    el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
    confirmBtn,
  ], { focus: confirmBtn });
}

async function openWorkspace() {
  if (!(await confirmDiscardDirty(t("dialog.confirmOpenWsDirty")))) {
    return;
  }
  const prevDir = state.ws?.workspaceDir || "";
  try {
    const ws = await callBridge("PickAndOpenWorkspace");
    if (!ws || !ws.workspaceDir) return;
    if (ws.workspaceDir === prevDir) {
      applyWorkspaceState(ws, { reset: false });
      return;
    }
    applyWorkspaceState(ws, { reset: true });
  } catch (e) { showToast(t("toast.openWsError", { error: errMsg(e) }), "error"); }
}

// ===========================================================================
// Dialogs: trust prompt, export, import, archive rebind

function openTrustPromptModal(prompt, onApproved, opts = {}) {
  const isLinkLocal = prompt.reason === "link_local";
  const isExternalRef = prompt.reason === "external_ref";
  const isOneShot = isLinkLocal || isExternalRef;
  const title = isLinkLocal
    ? t("trust.linkLocalTitle")
    : isExternalRef
      ? t("trust.externalRefTitle")
      : t("trust.newRecipientTitle");
  const msg = isLinkLocal
    ? t("trust.linkLocalMsg", { hostPort: prompt.hostPort })
    : isExternalRef
      ? t("trust.externalRefMsg", { hostPort: prompt.hostPort })
      : prompt.reason === "plaintext_loopback"
        ? t("trust.plaintextLoopbackMsg", { env: prompt.environment })
        : t("trust.newHostMsg", { env: prompt.environment });

  const details = el("div", { class: "card" }, el("div", { class: "card-body flush" },
    detailRow(t("trust.host"), prompt.hostPort, true),
    prompt.resolvedIp ? detailRow(t("trust.ipAddress"), prompt.resolvedIp, true) : null,
    prompt.viaProxy ? detailRow(t("trust.route"), t("trust.viaProxy")) : null,
    !isOneShot && prompt.environment ? detailRow(t("trust.environment"), prompt.environment) : null,
  ));

  let settled = false;
  const approveBtn = button(isOneShot ? t("trust.allowOnce") : (opts.confirmText || t("trust.trustAndSend")), {
    cls: isOneShot ? "btn btn-warn" : "btn btn-primary",
    onClick: async (ev) => {
      settled = true;
      const run = async () => {
        try {
          if (!isOneShot) {
            await callBridge("AddTrustedRecipient", prompt.environment, prompt.hostPort, !!prompt.allowPlaintext, prompt.resolvedIp || "");
            await refreshState();
          }
          await onApproved();
        } catch (e) {
          showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error");
          if (opts.keepOpen) {
            if (opts.onCancel) opts.onCancel();
            else closeModal();
          }
        }
      };
      if (opts.keepOpen) {
        await withBusy(ev.currentTarget, run);
      } else {
        closeModal();
        await run();
      }
    },
  });

  openModal(title, el("div", { class: "form-grid" }, el("p", { text: msg }), details), [
    el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
    approveBtn,
  ], {
    onClose: () => { if (!settled && opts.onCancel) opts.onCancel(); },
    focus: approveBtn,
  });
}

function promptAndRetrySourceSync(colId, sourceId, envName, trustPrompt, opts = {}) {
  const {
    reopenSettings = false,
    allowLinkLocal = false,
    allowExternalHost = false,
    successMsg = "",
    formatSuccess = null,
    errorPrefix = t("toast.syncErrorPrefix"),
  } = opts;

  const done = async () => {
    await refreshState();
    if (reopenSettings) openSettings("sources", { colId });
    else closeModal();
  };

  openTrustPromptModal(trustPrompt, async () => {
    const nextAllowLinkLocal = allowLinkLocal || trustPrompt.reason === "link_local";
    const nextAllowExternalHost = allowExternalHost || trustPrompt.reason === "external_ref";
    try {
      const res = await callBridge("SyncSource", colId, sourceId, envName, nextAllowLinkLocal, nextAllowExternalHost);
      if (res?.trustPrompt) {
        promptAndRetrySourceSync(colId, sourceId, envName, res.trustPrompt, {
          ...opts,
          allowLinkLocal: nextAllowLinkLocal,
          allowExternalHost: nextAllowExternalHost,
        });
        return;
      }
      const msg = formatSuccess
        ? formatSuccess(res)
        : (successMsg || (res.changed ? t("toast.syncUpdated", { added: res.addedOps?.length || 0, updated: res.updatedOps?.length || 0 }) : t("toast.syncNoChanges")));
      if (msg) showToast(msg);
      await done();
    } catch (e) {
      showToast(errorPrefix + errMsg(e), "error");
      await done();
    }
  }, {
    confirmText: t("trust.trustAndSync"),
    keepOpen: true,
    onCancel: reopenSettings ? () => openSettings("sources", { colId }) : undefined,
  });
}

async function refreshAuthTokenWithTrust(envName, colId, profileId, allowLinkLocal = false) {
  try {
    const prompt = await callBridge("RefreshAuthToken", envName, colId || "", profileId || "", allowLinkLocal);
    if (prompt) {
      openTrustPromptModal(prompt, () => refreshAuthTokenWithTrust(
        envName,
        colId,
        profileId,
        allowLinkLocal || prompt.reason === "link_local",
      ), { confirmText: t("trust.trustAndRefresh") });
      return;
    }
    showToast(t("toast.tokenRefreshed"));
  } catch (e) {
    showToast(t("toast.tokenRefreshError", { error: errMsg(e) }), "error");
  }
}

function detailRow(label, value, mono = false) {
  return el("div", { class: "list-row" },
    el("span", { class: "muted detail-label", text: label }),
    el("span", { class: "truncate" + (mono ? " mono" : ""), text: value }),
  );
}

async function openExportModal(preselectColId) {
  const cols = state.ws?.collections || [];
  if (cols.length === 0) { showToast(t("toast.noCollectionsExport"), "info"); return; }
  const colSel = el("select", { class: "select" });
  for (const c of cols) colSel.appendChild(el("option", { value: c.id, text: c.name }));
  colSel.value = cols.some((c) => c.id === (preselectColId || state.activeColId)) ? (preselectColId || state.activeColId) : cols[0].id;

  const selectedEnvs = new Set();
  const envChips = el("div", { class: "chips" });
  const envs = state.ws?.environments || [];
  for (const e of envs) {
    const chip = el("button", { class: "chip" }, el("span", { class: "env-dot", data: { tone: envTone(e.name) } }), e.name);
    chip.addEventListener("click", () => {
      if (selectedEnvs.has(e.name)) selectedEnvs.delete(e.name); else selectedEnvs.add(e.name);
      chip.classList.toggle("active", selectedEnvs.has(e.name));
      loadPreview();
    });
    envChips.appendChild(chip);
  }
  if (envs.length === 0) envChips.appendChild(el("span", { class: "muted", text: t("export.noEnvs") }));

  const preview = el("pre", { class: "code-out export-preview", text: t("export.loadingPreview") });
  const loadPreview = async () => {
    try {
      preview.textContent = await callBridge("PreviewExport", colSel.value, [...selectedEnvs]);
    } catch (e) { preview.textContent = t("toast.errorPrefix", { error: errMsg(e) }); }
  };
  colSel.addEventListener("change", loadPreview);

  const body = el("div", { class: "form-grid" },
    el("div", { class: "form-field" }, el("label", { text: t("export.collection") }), colSel),
    el("div", { class: "form-field" }, el("label", { text: t("export.includeEnvs") }), envChips,
      el("span", { class: "hint", text: t("export.envHint") })),
    el("div", { class: "banner banner-info flush" }, icon("shield", 16),
      el("div", { class: "banner-body", text: t("export.securityBanner") })),
    el("div", { class: "form-field" }, el("label", { text: t("export.preview") }), preview),
  );
  openModal(t("export.title"), body, [
    el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
    button(t("export.saveJson"), {
      cls: "btn btn-primary",
      iconName: "upload",
      onClick: async () => {
        try {
          const col = cols.find((c) => c.id === colSel.value);
          const saved = await callBridge("ExportWithDialog", colSel.value, [...selectedEnvs], (col?.name || "collection") + ".zond.json");
          if (saved) { showToast(t("toast.exportDone")); closeModal(); }
        } catch (e) { showToast(t("toast.exportError", { error: errMsg(e) }), "error"); }
      },
    }),
  ], { size: "md", focus: colSel });
  loadPreview();
}

async function runImportFlow() {
  if (!state.ws?.workspaceDir) { showToast(t("toast.selectWsFirst"), "info"); return; }
  try {
    const res = await callBridge("PickAndImportJSON", "ask");
    if (res.canceled) return;
    if (res.report?.conflictExists) {
      const resolve = async (strategy) => {
        closeModal();
        try {
          const rep = await callBridge("ResolveImportConflict", res.token, strategy);
          await refreshState();
          showImportReportModal(rep);
        } catch (e) { showToast(t("toast.importError", { error: errMsg(e) }), "error"); }
      };
      openModal(t("import.conflictTitle"),
        el("p", { text: t("import.conflictMsg", { name: res.report.collectionName }) }),
        [
          el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
          el("button", { class: "btn", text: t("import.importCopy"), onclick: () => resolve("copy") }),
          el("button", { class: "btn btn-warn", text: t("import.replace"), onclick: () => resolve("replace") }),
        ],
      );
      return;
    }
    await refreshState();
    showImportReportModal(res.report);
  } catch (e) {
    showToast(t("toast.importError", { error: errMsg(e) }), "error");
  }
}

function showImportReportModal(report) {
  const body = el("div", { class: "form-grid" },
    el("div", { class: "form-row" }, icon("check-circle", 18), el("strong", { text: t("import.importedHeading", { name: report.collectionName }) })),
  );
  if (report.backupPath) {
    body.appendChild(el("p", { class: "muted", text: t("import.backupNote") }));
  }
  if (report.missingSecrets?.length > 0) {
    body.appendChild(listCard(t("import.fillSecretsTitle"), t("import.fillSecretsSub"),
      report.missingSecrets.map((s) => [s.name, s.environment])));
  }
  if (report.sourcesToRebind?.length > 0) {
    body.appendChild(listCard(t("import.rebindSourcesTitle"), t("import.rebindSourcesSub"),
      report.sourcesToRebind.map((src) => [src.name, src.kind])));
  }
  const buttons = [];
  if (report.missingSecrets?.length > 0) {
    buttons.push(el("button", { class: "btn", text: t("import.openEnvs"), onclick: () => openSettings("envs") }));
  }
  if (report.sourcesToRebind?.length > 0) {
    buttons.push(el("button", { class: "btn", text: t("import.openSources"), onclick: () => openSettings("sources") }));
  }
  buttons.push(el("button", { class: "btn btn-primary", text: t("common.done"), onclick: closeModal }));
  openModal(t("import.completeTitle"), body, buttons);
}

function listCard(title, subtitle, rows) {
  return el("div", { class: "card" },
    el("div", { class: "card-head" }, el("div", {}, el("h3", { text: title }), el("p", { text: subtitle }))),
    el("div", { class: "card-body flush" }, rows.map(([main, side]) =>
      el("div", { class: "list-row" }, el("span", { class: "spacer mono truncate", text: main, title: main }), el("span", { class: "badge", text: side })))),
  );
}

function openRebindArchivedModal(col, arch, variant) {
  const sel = el("select", { class: "select" });
  for (const op of col.operations || []) {
    sel.appendChild(el("option", { value: op.key, text: `${op.protocol === "grpc" ? "gRPC" : op.method} ${op.path} — ${op.name}` }));
  }
  const hasOps = (col.operations || []).length > 0;
  openModal(t("rebind.title"), el("div", { class: "form-grid" },
    el("p", { text: t("rebind.msg", { name: variant.name, path: arch.operation.path }) }),
    hasOps ? el("div", { class: "form-field" }, el("label", { text: t("rebind.newOperation") }), sel)
      : el("p", { class: "muted", text: t("rebind.noOps") }),
  ), [
    el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
    hasOps ? el("button", {
      class: "btn btn-primary", text: t("rebind.bindBtn"),
      onclick: async () => {
        try {
          await callBridge("RebindArchivedVariant", col.id, arch.operation.key, variant.id, sel.value);
          closeModal();
          showToast(t("toast.variantRebound"));
          await refreshState();
        } catch (e) { showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error"); }
      },
    }) : null,
  ].filter(Boolean));
}

// ===========================================================================
// Settings window (environments · sources · trusted hosts · proxy · appearance)

function getSettingsSections() {
  return [
    { id: "envs", icon: "globe", label: t("settings.secEnvs"), desc: t("settings.secEnvsDesc"), render: renderEnvSection, requiresWS: true },
    { id: "sources", icon: "file-code", label: t("settings.secSources"), desc: t("settings.secSourcesDesc"), render: renderSourcesSection, requiresWS: true },
    { id: "trust", icon: "shield", label: t("settings.secTrust"), desc: t("settings.secTrustDesc"), render: renderTrustSection, requiresWS: true },
    { id: "proxy", icon: "network", label: t("settings.secProxy"), desc: t("settings.secProxyDesc"), render: renderProxySection, requiresWS: true },
    { id: "appearance", icon: "sun-moon", label: t("settings.secAppearance"), desc: t("settings.secAppearanceDesc"), render: renderAppearanceSection, requiresWS: false },
    { id: "about", icon: "info", label: t("settings.secAbout"), desc: t("settings.secAboutDesc"), render: renderAboutSection, requiresWS: false },
  ];
}

function openSettings(sectionId, opts = {}) {
  const hasWS = !!state.ws?.workspaceDir;
  const initialSections = getSettingsSections();
  const requested = initialSections.find((x) => x.id === sectionId);
  let current = requested && (hasWS || !requested.requiresWS)
    ? requested.id
    : (hasWS ? "envs" : "appearance");
  const navHeading = el("h2", { text: t("settings.title") });
  const navFootNote = el("div", { text: t("settings.navFoot") });
  const navFootVersion = el("div", { class: "nav-version mono" });
  const navFoot = el("div", { class: "nav-foot" }, navFootNote, navFootVersion);
  const nav = el("nav", { class: "settings-nav" }, navHeading);
  const title = el("h3");
  const desc = el("p");
  const content = el("div", { class: "settings-content" });
  const foot = el("div", { class: "settings-foot" });
  const navButtons = initialSections.map((s) => {
    const labelSpan = el("span", { text: s.label });
    const b = el("button", { onclick: () => { current = s.id; render(); } }, icon(s.icon, 16), labelSpan);
    nav.appendChild(b);
    return [s.id, b, labelSpan];
  });
  nav.appendChild(navFoot);
  const closeBtn = iconButton("x", t("common.closeEsc"), closeModal, "icon-btn", 16);
  const main = el("div", { class: "settings-main" },
    el("div", { class: "settings-head" },
      el("div", { class: "spacer" }, title, desc),
      closeBtn),
    content,
    foot,
  );
  const ctx = { content, foot, opts, rerender: () => render() };
  function render() {
    const sections = getSettingsSections();
    const s = sections.find((x) => x.id === current) || sections[0];
    navButtons.forEach(([id, b, labelSpan]) => {
      const sec = sections.find((x) => x.id === id);
      if (sec) labelSpan.textContent = sec.label;
      b.classList.toggle("active", id === s.id);
    });
    navHeading.textContent = t("settings.title");
    navFootNote.textContent = t("settings.navFoot");
    navFootVersion.textContent = state.buildInfo?.version ? `Zond ${state.buildInfo.version}` : "";
    navFootVersion.classList.toggle("hidden", !state.buildInfo?.version);
    closeBtn.title = t("common.closeEsc");
    closeBtn.setAttribute("aria-label", t("common.closeEsc"));
    const modalTitle = $("modal-title");
    if (modalTitle) modalTitle.textContent = t("settings.title");
    title.textContent = s.label;
    desc.textContent = s.desc;
    content.textContent = "";
    foot.textContent = "";
    if (s.requiresWS && !state.ws?.workspaceDir) {
      content.appendChild(emptyBlock(
        "folder",
        t("settings.noWsTitle"),
        t("settings.noWsMsg"),
      ));
      return;
    }
    s.render(ctx);
  }
  const onSystemThemeChange = () => {
    if (current === "appearance") render();
  };
  darkMediaQuery?.addEventListener("change", onSystemThemeChange);
  const controller = { rerenderAll: render };
  activeSettingsModal = controller;
  render();
  openModal(t("settings.title"), el("div", { class: "settings" }, nav, main), [], {
    size: "lg",
    focus: navButtons.find(([id]) => id === current)?.[1],
    onClose: () => {
      if (activeSettingsModal === controller) activeSettingsModal = null;
      darkMediaQuery?.removeEventListener("change", onSystemThemeChange);
      content.textContent = "";
      foot.textContent = "";
    },
  });
}

function card(titleText, subtitle, ...bodyChildren) {
  return el("section", { class: "card" },
    el("div", { class: "card-head" }, el("div", { class: "spacer" }, el("h3", { text: titleText }), subtitle ? el("p", { text: subtitle }) : null)),
    el("div", { class: "card-body" }, bodyChildren),
  );
}

function emptyBlock(iconName, titleText, text, action) {
  return el("div", { class: "settings-empty" }, icon(iconName, 28), el("strong", { text: titleText }), el("p", { text }), action || null);
}

/** Two-step destructive button: first click arms it, second click within 3s confirms. */
function armedButton(label, armedLabel, onConfirm, cls = "btn btn-sm btn-ghost-danger") {
  let armed = false;
  let timer = null;
  const textNode = document.createTextNode(label);
  const b = el("button", { class: cls }, icon("trash", 14), textNode);
  b.addEventListener("click", async () => {
    if (!armed) {
      armed = true;
      textNode.textContent = armedLabel;
      b.classList.add("armed");
      timer = setTimeout(() => { armed = false; textNode.textContent = label; b.classList.remove("armed"); }, 3000);
      return;
    }
    clearTimeout(timer);
    await onConfirm();
  });
  return b;
}

async function withBusy(btn, fn) {
  btn.disabled = true;
  try { await fn(); } finally { btn.disabled = false; }
}

function pickFileButton(label, title, currentId, onPicked) {
  const status = el("span", { class: currentId ? "badge badge-ok" : "badge", text: currentId ? t("common.selected") : t("common.notSelected") });
  const b = button(label, {
    cls: "btn btn-sm",
    iconName: "file-text",
    onClick: async () => {
      try {
        const res = await callBridge("PickFileBinding", title);
        if (!res.canceled && res.bindingId) {
          onPicked(res.bindingId);
          status.className = "badge badge-ok";
          status.textContent = res.displayName || t("common.selected");
        }
      } catch (e) { showToast(t("toast.filePickError", { error: errMsg(e) }), "error"); }
    },
  });
  return el("div", { class: "form-row" }, b, status);
}

function cleanCollectionVarsList(list) {
  const out = [];
  for (const v of list || []) {
    const name = (v.name || "").trim();
    if (!name) continue;
    out.push({ name, value: v.secret ? "" : (v.value || ""), secret: !!v.secret });
  }
  return out;
}

function cleanCollectionVarsMap(map) {
  const out = {};
  for (const [colId, list] of Object.entries(map || {})) {
    const cleaned = cleanCollectionVarsList(list);
    if (cleaned.length > 0) out[colId] = cleaned;
  }
  return out;
}

function cleanCollectionAuthMap(map, authProfiles) {
  const valid = new Set((authProfiles || []).map((p) => (p.id || "").trim()).filter(Boolean));
  const out = {};
  for (const [colId, rawId] of Object.entries(map || {})) {
    const id = String(rawId || "").trim();
    if (!id) continue;
    if (id !== "none" && !valid.has(id)) continue;
    out[colId] = id;
  }
  return out;
}

function isGRPCCollection(col) {
  if ((col?.manualRequests || []).length > 0) return false;
  const ops = col?.operations || [];
  if (ops.length > 0) return ops.every((op) => op.protocol === "grpc");
  const srcs = col?.sources || [];
  return srcs.length > 0 && srcs.every((s) => s.kind === "proto" || s.kind === "reflection");
}

function collectionVarPlaceholder(name, isGRPC = false) {
  const n = (name || "").trim();
  if (n === "grpcTarget") return "service.dev:50051";
  if (n === "baseURL" || n === "") return isGRPC ? "service.dev:50051" : "https://service.dev.example.com";
  return t("common.value");
}

function renderCollectionOverrideBlock({
  iconNode,
  title,
  badge,
  sub,
  vars,
  isGRPC,
  authProfiles,
  defaultAuthProfileId,
  authProfileId,
  onAuthChange,
  onAdd,
  onRemove,
  focusRow,
}) {
  const hasBaseURL = vars.some((v) => (v.name || "").trim() === "baseURL");
  const head = el("div", { class: "col-override-head" },
    iconNode,
    el("span", { class: "col-override-title truncate", text: title, title }),
    badge || null,
    sub ? el("span", { class: "col-override-sub truncate", text: sub, title: sub }) : null,
    el("span", { class: "spacer" }),
    !hasBaseURL ? button("baseURL", {
      cls: "btn btn-sm btn-ghost",
      iconName: "plus",
      title: t("env.overrideBaseURLTitle"),
      onClick: () => onAdd("baseURL"),
    }) : null,
    button(t("env.variableBtn"), {
      cls: "btn btn-sm btn-ghost",
      iconName: "plus",
      title: t("env.addOverrideTitle"),
      onClick: () => onAdd(""),
    }),
  );

  const block = el("div", { class: "col-override-block" }, head);
  const profiles = authProfiles || [];
  if (onAuthChange && (profiles.length > 0 || authProfileId)) {
    const defProf = defaultAuthProfileId ? profiles.find((p) => p.id === defaultAuthProfileId) : null;
    const defLabel = defProf
      ? t("auth.envDefaultNamed", { name: defProf.name || defProf.id })
      : t("auth.envDefault");
    const authSel = el("select", { class: "select select-sm col-override-auth-select" },
      el("option", { value: "", text: defLabel }),
      el("option", { value: "none", text: t("auth.noAuth") }),
      ...profiles.map((p) => el("option", { value: p.id, text: formatAuthProfileOption(p) })),
    );
    const hasSelected = authProfileId === "none" || profiles.some((p) => p.id === authProfileId);
    authSel.value = hasSelected ? authProfileId : "";
    authSel.addEventListener("change", () => onAuthChange(authSel.value));
    block.appendChild(el("div", { class: "col-override-auth" },
      el("span", { class: "col-override-auth-label" }, icon("key", 13), t("auth.profileLabel")),
      authSel,
    ));
  }
  if (vars.length > 0) {
    const table = el("div", { class: "kv kv-flush" },
      el("div", { class: "kv-row kv-col-var kv-head" }, el("span", { text: t("common.name") }), el("span", { text: t("common.value") }), el("span")),
    );
    let lastNameInp = null;
    let lastValInp = null;
    vars.forEach((v, idx) => {
      const valInp = el("input", {
        type: v.secret ? "password" : "text",
        class: "kv-input",
        value: v.secret ? "" : (v.value || ""),
        placeholder: v.secret ? t("env.secretFromEnv") : collectionVarPlaceholder(v.name, isGRPC),
        disabled: !!v.secret,
        spellcheck: "false",
        autocomplete: "off",
        oninput: (e) => { v.value = e.target.value; },
      });
      const nameInp = el("input", {
        type: "text",
        class: "kv-input",
        value: v.name || "",
        placeholder: "baseURL",
        disabled: !!v.secret,
        spellcheck: "false",
        oninput: (e) => {
          v.name = e.target.value;
          if (!v.secret) valInp.placeholder = collectionVarPlaceholder(v.name, isGRPC);
        },
      });
      const del = iconButton("x", t("env.deleteOverrideTitle"), () => onRemove(idx), "icon-btn xs danger", 13);
      table.appendChild(el("div", { class: "kv-row kv-col-var" }, nameInp, valInp, del));
      lastNameInp = nameInp;
      lastValInp = valInp;
    });
    block.appendChild(table);
    if (focusRow) {
      requestAnimationFrame(() => {
        (focusRow.focusVal ? lastValInp : lastNameInp)?.focus();
      });
    }
  }
  return block;
}

function openCollectionVarsModal(col) {
  const envs = state.ws?.environments || [];
  if (envs.length === 0) {
    openModal(t("env.colVarsModalTitle", { name: col.name }), emptyBlock(
      "globe",
      t("env.emptyTitle"),
      t("env.colVarsNoEnvsMsg"),
    ), [
      el("button", { class: "btn", text: t("common.close"), onclick: closeModal }),
      button(t("env.createEnvBtn"), {
        cls: "btn btn-primary",
        iconName: "plus",
        onClick: () => { closeModal(); openSettings("envs"); },
      }),
    ], { size: "md" });
    return;
  }

  const workingByEnv = {};
  const authByEnv = {};
  for (const env of envs) {
    workingByEnv[env.name] = structuredClone(env.collectionVars?.[col.id] || []);
    authByEnv[env.name] = env.collectionAuth?.[col.id] || "";
  }

  const listWrap = el("div", { class: "col-vars-modal-list" });
  const render = (focusTarget) => {
    listWrap.textContent = "";
    for (const env of envs) {
      const vars = workingByEnv[env.name];
      const authProfileId = authByEnv[env.name] || "";
      const defaultBase = (env.variables || []).find((v) => v.name === "baseURL" && !v.secret)?.value || "";
      const sub = (vars.length === 0 && !authProfileId)
        ? (defaultBase ? t("env.defaultValue", { value: defaultBase }) : t("env.inheritsEnv"))
        : "";
      listWrap.appendChild(renderCollectionOverrideBlock({
        iconNode: el("span", { class: "env-dot", data: { tone: envTone(env.name) } }),
        title: env.name,
        badge: env.name === state.activeEnv ? el("span", { class: "badge badge-accent", text: t("common.active") }) : null,
        sub,
        vars,
        isGRPC: isGRPCCollection(col),
        authProfiles: env.authProfiles || [],
        defaultAuthProfileId: env.defaultAuthProfileId || "",
        authProfileId,
        onAuthChange: (nextId) => {
          authByEnv[env.name] = nextId;
          render();
        },
        onAdd: (presetName) => {
          vars.push({ name: presetName || "", value: "", secret: false });
          render({ envName: env.name, focusVal: !!presetName });
        },
        onRemove: (idx) => {
          vars.splice(idx, 1);
          render();
        },
        focusRow: focusTarget && focusTarget.envName === env.name ? focusTarget : null,
      }));
    }
  };
  render();

  const body = el("div", { class: "stack" },
    el("p", {
      class: "muted",
      text: t("env.colVarsModalHint"),
    }),
    listWrap,
  );

  const saveBtn = button(t("common.save"), {
    cls: "btn btn-primary",
    iconName: "check",
    onClick: (ev) => withBusy(ev.currentTarget, async () => {
      try {
        for (const env of envs) {
          const cleaned = cleanCollectionVarsList(workingByEnv[env.name]);
          const original = cleanCollectionVarsList(env.collectionVars?.[col.id]);
          const nextAuth = (authByEnv[env.name] || "").trim();
          const origAuth = (env.collectionAuth?.[col.id] || "").trim();
          if (JSON.stringify(cleaned) === JSON.stringify(original) && nextAuth === origAuth) continue;
          await callBridge("SaveCollectionEnvOverrides", col.id, env.name, cleaned, nextAuth);
        }
        closeModal();
        showToast(t("toast.colVarsSaved", { name: col.name }));
        await refreshState();
      } catch (e) { showToast(t("toast.colVarsSaveError", { error: errMsg(e) }), "error"); }
    }),
  });

  openModal(t("env.colVarsModalTitle", { name: col.name }), body, [
    el("button", { class: "btn", text: t("common.cancel"), onclick: closeModal }),
    saveBtn,
  ], { size: "md" });
}

function renderEnvSection(ctx) {
  const { content, foot } = ctx;
  const envs = state.ws?.environments || [];
  if (!envs.some((e) => e.name === ctx.opts.envName)) {
    ctx.opts.envName = (envs.some((e) => e.name === state.activeEnv) ? state.activeEnv : envs[0]?.name) || "";
  }
  const env = envs.find((e) => e.name === ctx.opts.envName);

  // Environment switcher chips + inline creation
  const chips = el("div", { class: "chips" });
  for (const e of envs) {
    chips.appendChild(el("button", {
      class: "chip" + (e.name === ctx.opts.envName ? " active" : ""),
      onclick: () => { ctx.opts.envName = e.name; ctx.rerender(); },
    }, el("span", { class: "env-dot", data: { tone: envTone(e.name) } }), e.name));
  }
  const newChip = el("button", { class: "chip dashed" }, icon("plus", 13), t("env.newEnv"));
  newChip.addEventListener("click", () => {
    const inp = el("input", { type: "text", class: "input input-sm chip-input", placeholder: t("env.newEnvPlaceholder"), spellcheck: "false" });
    const create = async () => {
      const name = inp.value.trim();
      if (!name) { inp.replaceWith(newChip); return; }
      try {
        await callBridge("SaveEnvironment", { name, tlsProfile: { mode: "system" }, variables: [], authProfiles: [] });
        ctx.opts.envName = name;
        await refreshState();
        ctx.rerender();
        showToast(t("toast.envCreated", { name }));
      } catch (e) { showToast(t("toast.createEnvError", { error: errMsg(e) }), "error"); }
    };
    inp.addEventListener("keydown", (e) => {
      if (e.key === "Enter") { e.preventDefault(); create(); }
      if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); inp.replaceWith(newChip); }
    });
    inp.addEventListener("blur", () => { if (!inp.value.trim() && inp.isConnected) inp.replaceWith(newChip); });
    newChip.replaceWith(inp);
    inp.focus();
  });
  chips.appendChild(newChip);
  content.appendChild(chips);

  if (!env) {
    content.appendChild(emptyBlock("globe", t("env.emptyTitle"), t("env.emptyMsg")));
    return;
  }

  const secretSet = new Set(state.ws?.secretStatus?.[env.name] || []);
  const working = structuredClone(env);
  working.variables = (working.variables || []).map((v) => {
    const trimmed = (v.name || "").trim();
    return {
      ...v,
      _storedSecretName: v.secret && secretSet.has(trimmed) ? trimmed : "",
      _pendingSecret: undefined,
      _revealed: false,
      _revealedValue: undefined,
    };
  });
  working.collectionVars = working.collectionVars || {};
  working.collectionAuth = working.collectionAuth || {};
  working.authProfiles = working.authProfiles || [];
  working.tlsProfile = working.tlsProfile || { mode: "system" };

  // Header: name + actions
  const titleEl = el("h3", { class: "env-title", text: env.name });
  const activeBadge = env.name === state.activeEnv ? el("span", { class: "badge badge-accent", text: t("common.active") }) : null;
  let renameBtn;
  let copyBtn;
  let delBtn;
  const setActionsVisible = (visible) => {
    activeBadge?.classList.toggle("hidden", !visible);
    renameBtn.classList.toggle("hidden", !visible);
    copyBtn.classList.toggle("hidden", !visible);
    delBtn.classList.toggle("hidden", !visible);
  };
  const startInlineRename = () => {
    if (!titleEl.isConnected) return;
    let saving = false;
    const inp = el("input", {
      type: "text",
      class: "input input-sm",
      value: env.name,
      placeholder: t("env.newEnvPlaceholder"),
      title: t("env.nameHint"),
      spellcheck: "false",
    });
    const cancel = () => {
      if (saving) return;
      renameForm.replaceWith(titleEl);
      setActionsVisible(true);
    };
    const commit = async () => {
      if (saving) return;
      const next = inp.value.trim();
      if (!next || next === env.name) {
        cancel();
        return;
      }
      saving = true;
      inp.disabled = true;
      saveRenameBtn.disabled = true;
      cancelRenameBtn.disabled = true;
      try {
        await callBridge("RenameEnvironment", env.name, next);
        if (state.activeEnv === env.name) state.activeEnv = next;
        ctx.opts.envName = next;
        await refreshState();
        ctx.rerender();
        showToast(t("toast.envRenamed"));
      } catch (e) {
        saving = false;
        inp.disabled = false;
        saveRenameBtn.disabled = false;
        cancelRenameBtn.disabled = false;
        showToast(t("toast.renameError", { error: errMsg(e) }), "error");
        inp.focus();
        inp.select();
      }
    };
    const saveRenameBtn = button(t("common.save"), { cls: "btn btn-sm btn-primary", onClick: commit });
    const cancelRenameBtn = iconButton("x", t("common.cancel"), cancel, "icon-btn sm", 14);
    const renameForm = el("div", { class: "env-rename-form" }, inp, saveRenameBtn, cancelRenameBtn);
    inp.addEventListener("keydown", (e) => {
      if (e.key === "Enter") { e.preventDefault(); commit(); }
      if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); cancel(); }
    });
    setActionsVisible(false);
    titleEl.replaceWith(renameForm);
    inp.focus();
    inp.select();
  };
  renameBtn = button(t("common.rename"), {
    cls: "btn btn-sm btn-ghost",
    iconName: "pencil",
    onClick: startInlineRename,
  });
  copyBtn = button(t("common.duplicate"), {
    cls: "btn btn-sm btn-ghost",
    iconName: "copy",
    onClick: async () => {
      try {
        const copyName = env.name + "-copy";
        await callBridge("CopyEnvironment", env.name, copyName);
        ctx.opts.envName = copyName;
        await refreshState();
        ctx.rerender();
      } catch (e) { showToast(t("toast.copyError", { error: errMsg(e) }), "error"); }
    },
  });
  delBtn = armedButton(t("common.delete"), t("common.confirmDelete"), async () => {
    try {
      await callBridge("DeleteEnvironment", env.name);
      if (state.activeEnv === env.name) state.activeEnv = "";
      ctx.opts.envName = "";
      await refreshState();
      ctx.rerender();
      showToast(t("toast.envDeleted", { name: env.name }));
    } catch (e) { showToast(t("toast.deleteError", { error: errMsg(e) }), "error"); }
  });
  content.appendChild(el("div", { class: "env-head" },
    el("span", { class: "env-dot", data: { tone: envTone(env.name) } }), titleEl,
    activeBadge,
    el("span", { class: "spacer" }), renameBtn, copyBtn, delBtn));

  // Variables
  const varsList = el("div", { class: "kv kv-flush" });
  const renderVars = () => {
    varsList.textContent = "";
    if (working.variables.length > 0) {
      varsList.appendChild(el("div", { class: "kv-row kv-var kv-head" }, el("span", { text: t("common.name") }), el("span", { text: t("common.value") }), el("span", { text: t("env.secret") }), el("span")));
    }
    working.variables.forEach((v, idx) => {
      const nameInp = el("input", {
        type: "text", class: "kv-input", value: v.name, placeholder: "baseURL", spellcheck: "false",
        oninput: (e) => { v.name = e.target.value; },
      });
      const hasStored = Boolean(v._storedSecretName);
      const isCleared = v._pendingSecret === "";
      const isRevealed = !!v._revealed;
      const secretPlaceholder = isCleared && hasStored
        ? t("env.secretWillClear")
        : (hasStored ? t("env.secretStoredPlaceholder") : t("env.secretNewPlaceholder"));
      const displayVal = !v.secret
        ? (v.value || "")
        : (v._pendingSecret !== undefined ? v._pendingSecret : (isRevealed && v._revealedValue !== undefined ? v._revealedValue : ""));

      const valInp = el("input", {
        type: v.secret && !isRevealed ? "password" : "text",
        class: "kv-input",
        value: displayVal,
        placeholder: v.secret ? secretPlaceholder : "https://api.example.com",
        spellcheck: "false",
        autocomplete: "off",
        oninput: (e) => {
          const val = e.target.value;
          if (!v.secret) {
            v.value = val;
            return;
          }
          if (v._revealed) {
            if (!hasStored && val === "") {
              v._pendingSecret = undefined;
            } else if (hasStored && v._revealedValue !== undefined && val === v._revealedValue) {
              v._pendingSecret = undefined;
            } else {
              v._pendingSecret = val;
            }
            if (hasStored) {
              valInp.placeholder = val === "" ? t("env.secretWillClear") : t("env.secretStoredPlaceholder");
            }
          } else {
            v._pendingSecret = val === "" ? undefined : val;
            if (val === "" && hasStored) {
              valInp.placeholder = t("env.secretStoredPlaceholder");
            }
          }
        },
      });

      let valCell = valInp;
      if (v.secret) {
        const revealBtn = iconButton(
          isRevealed ? "eye-off" : "eye",
          isRevealed ? t("env.hideValue") : t("env.showValue"),
          async (ev) => {
            if (v._revealed) {
              v._revealed = false;
              v._revealedValue = undefined;
              renderVars();
              return;
            }
            if (v._pendingSecret !== undefined || !v._storedSecretName) {
              v._revealed = true;
              renderVars();
              return;
            }
            await withBusy(ev.currentTarget, async () => {
              try {
                v._revealedValue = await callBridge("RevealSecret", env.name, v._storedSecretName);
                v._revealed = true;
                renderVars();
              } catch (e) {
                showToast(t("toast.revealSecretError", { error: errMsg(e) }), "error");
              }
            });
          },
          "icon-btn xs kv-reveal" + (isRevealed ? " active" : ""),
          13,
        );
        revealBtn.setAttribute("aria-pressed", String(isRevealed));
        valCell = el("div", { class: "kv-val-wrap" }, valInp, revealBtn);
      }

      const sw = el("input", { type: "checkbox", class: "switch", checked: !!v.secret, title: t("env.storeAsSecretTitle") });
      sw.addEventListener("change", async () => {
        if (sw.checked) {
          v.secret = true;
          if (v.value) {
            v._pendingSecret = v.value;
          }
          v.value = "";
          v._revealed = false;
          v._revealedValue = undefined;
          renderVars();
          return;
        }
        if (v._pendingSecret !== undefined) {
          v.value = v._pendingSecret;
          v._pendingSecret = undefined;
        } else if (v._revealedValue !== undefined) {
          v.value = v._revealedValue;
        } else if (v._storedSecretName) {
          sw.disabled = true;
          try {
            v.value = await callBridge("RevealSecret", env.name, v._storedSecretName);
          } catch (e) {
            sw.checked = true;
            sw.disabled = false;
            showToast(t("toast.revealSecretError", { error: errMsg(e) }), "error");
            return;
          }
        }
        v.secret = false;
        v._revealed = false;
        v._revealedValue = undefined;
        renderVars();
      });
      const del = iconButton("x", t("env.deleteVarTitle"), () => { working.variables.splice(idx, 1); renderVars(); }, "icon-btn xs danger", 13);
      varsList.appendChild(el("div", { class: "kv-row kv-var" }, nameInp, valCell,
        el("label", { class: "kv-switch" }, sw, v.secret ? icon(hasStored && !isCleared ? "lock" : "key", 13) : null), del));
    });
    if (working.variables.length === 0) varsList.appendChild(el("div", { class: "kv-empty", text: t("env.noVars") }));
    varsList.appendChild(el("button", {
      class: "kv-add",
      onclick: () => {
        working.variables.push({
          name: "",
          value: "",
          secret: false,
          _storedSecretName: "",
          _pendingSecret: undefined,
          _revealed: false,
          _revealedValue: undefined,
        });
        renderVars();
        const inputs = varsList.querySelectorAll(".kv-row:not(.kv-head) .kv-input");
        inputs[inputs.length - 2]?.focus();
      },
    }, icon("plus", 13), t("env.addVar")));
  };
  renderVars();
  content.appendChild(el("section", { class: "card" },
    el("div", { class: "card-head" }, el("div", { class: "spacer" },
      el("h3", { text: t("env.varsTitle") }),
      el("p", { text: t("env.varsDesc") }))),
    el("div", { class: "card-body flush" }, varsList),
  ));

  // Per-collection overrides
  const cols = state.ws?.collections || [];
  let renderColOverrides = null;
  if (cols.length > 0) {
    const colOverridesList = el("div", { class: "col-overrides-list" });
    renderColOverrides = (focusTarget) => {
      colOverridesList.textContent = "";
      for (const col of cols) {
        const list = working.collectionVars[col.id] || [];
        const colAuthId = working.collectionAuth[col.id] || "";
        const ensureList = () => {
          if (!working.collectionVars[col.id]) working.collectionVars[col.id] = [];
          return working.collectionVars[col.id];
        };
        const block = renderCollectionOverrideBlock({
          iconNode: icon("layers", 14),
          title: col.name,
          sub: (list.length === 0 && !colAuthId) ? t("env.inheritsEnv") : "",
          vars: list,
          isGRPC: isGRPCCollection(col),
          authProfiles: working.authProfiles,
          defaultAuthProfileId: working.defaultAuthProfileId || "",
          authProfileId: colAuthId,
          onAuthChange: (nextId) => {
            if (nextId) working.collectionAuth[col.id] = nextId;
            else delete working.collectionAuth[col.id];
            renderColOverrides();
          },
          onAdd: (presetName) => {
            const arr = ensureList();
            arr.push({ name: presetName || "", value: "", secret: false });
            renderColOverrides({ colId: col.id, focusVal: !!presetName });
          },
          onRemove: (idx) => {
            list.splice(idx, 1);
            if (list.length === 0) delete working.collectionVars[col.id];
            renderColOverrides();
          },
          focusRow: focusTarget && focusTarget.colId === col.id ? focusTarget : null,
        });
        colOverridesList.appendChild(block);
      }
    };
    renderColOverrides();
    content.appendChild(el("section", { class: "card" },
      el("div", { class: "card-head" }, el("div", { class: "spacer" },
        el("h3", { text: t("env.colOverridesTitle") }),
        el("p", { text: t("env.colOverridesDesc") }))),
      el("div", { class: "card-body flush" }, colOverridesList),
    ));
  }

  // TLS profile
  const tlsBody = el("div", { class: "form-grid" });
  const TLS_HINTS = {
    system: t("env.tlsHintSystem"),
    "custom-ca": t("env.tlsHintCustomCA"),
    mtls: t("env.tlsHintMTLS"),
    insecure: t("env.tlsHintInsecure"),
    plaintext: t("env.tlsHintPlaintext"),
  };
  const renderTLS = () => {
    tlsBody.textContent = "";
    const modeSel = el("select", { class: "select" },
      el("option", { value: "system", text: t("env.tlsSystem") }),
      el("option", { value: "custom-ca", text: t("env.tlsCustomCA") }),
      el("option", { value: "mtls", text: t("env.tlsMTLS") }),
      el("option", { value: "insecure", text: t("env.tlsInsecure") }),
      el("option", { value: "plaintext", text: t("env.tlsPlaintext") }),
    );
    const mode = working.tlsProfile.mode || "system";
    modeSel.value = mode;
    modeSel.addEventListener("change", () => { working.tlsProfile.mode = modeSel.value; renderTLS(); });
    tlsBody.appendChild(el("div", { class: "form-field" }, el("label", { text: t("env.tlsModeLabel") }), modeSel,
      el("span", { class: mode === "insecure" ? "hint text-warn" : "hint", text: TLS_HINTS[mode] || "" })));
    if (mode === "custom-ca" || mode === "mtls") {
      tlsBody.appendChild(el("div", { class: "form-field" }, el("label", { text: t("env.caCertLabel") }),
        pickFileButton(t("env.pickPem"), t("env.pickCaTitle"), working.tlsProfile.caBindingId, (id) => { working.tlsProfile.caBindingId = id; })));
    }
    if (mode === "mtls") {
      tlsBody.appendChild(el("div", { class: "cols-2" },
        el("div", { class: "form-field" }, el("label", { text: t("env.clientCertLabel") }),
          pickFileButton(t("env.pickBtn"), t("env.pickClientCertTitle"), working.tlsProfile.clientCertBindingId, (id) => { working.tlsProfile.clientCertBindingId = id; })),
        el("div", { class: "form-field" }, el("label", { text: t("env.clientKeyLabel") }),
          pickFileButton(t("env.pickBtn"), t("env.pickClientKeyTitle"), working.tlsProfile.clientKeyBindingId, (id) => { working.tlsProfile.clientKeyBindingId = id; })),
      ));
    }
  };
  renderTLS();
  content.appendChild(card(t("env.tlsTitle"), t("env.tlsDesc"), tlsBody));

  // Auth profiles
  const authList = el("div", { class: "auth-list" });
  const renderAuthProfiles = () => {
    authList.textContent = "";
    if (working.authProfiles.length === 0) {
      authList.appendChild(el("div", { class: "list-empty", text: t("env.noAuthProfiles") }));
    }
    working.authProfiles.forEach((p, idx) => {
      const isDefault = working.defaultAuthProfileId === p.id;
      const nameInp = el("input", { type: "text", class: "input input-sm", value: p.name || "", placeholder: t("env.profileNamePlaceholder"), oninput: (e) => { p.name = e.target.value; renderColOverrides?.(); } });
      const modeSel = el("select", { class: "select select-sm" },
        el("option", { value: "bearer", text: t("env.manualBearer") }),
        el("option", { value: "auto-login", text: t("env.autoLogin") }),
      );
      modeSel.value = p.mode || "bearer";
      modeSel.addEventListener("change", () => {
        p.mode = modeSel.value;
        if (p.mode === "auto-login" && !p.login) {
          p.login = {
            method: "POST", url: "{{authBaseURL}}", bodyMode: "json",
            body: '{"username":"{{login}}","password":"{{password}}"}',
            extractions: [{ variable: "access_token", jsonPointer: "/access_token", secret: true }],
            tokenVar: "access_token",
          };
        }
        renderAuthProfiles();
        renderColOverrides?.();
      });
      const defSw = el("input", { type: "checkbox", class: "switch", checked: isDefault });
      defSw.addEventListener("change", () => { working.defaultAuthProfileId = defSw.checked ? p.id : ""; renderAuthProfiles(); renderColOverrides?.(); });
      const del = iconButton("trash", t("env.deleteProfileTitle"), () => {
        const removedId = p.id;
        working.authProfiles.splice(idx, 1);
        if (working.defaultAuthProfileId === removedId) working.defaultAuthProfileId = "";
        for (const colId of Object.keys(working.collectionAuth)) {
          if (working.collectionAuth[colId] === removedId) delete working.collectionAuth[colId];
        }
        renderAuthProfiles();
        renderColOverrides?.();
      }, "icon-btn sm danger", 14);

      const block = el("div", { class: "auth-profile" },
        el("div", { class: "form-row" }, nameInp, modeSel,
          el("label", { class: "toggle-label" }, defSw, t("common.default")), del),
        el("div", { class: "cols-2" },
          el("div", { class: "form-field" }, el("label", { text: t("env.header") }),
            el("input", { type: "text", class: "input input-sm", value: p.headerName || "", placeholder: "Authorization", oninput: (e) => { p.headerName = e.target.value; } })),
          el("div", { class: "form-field" }, el("label", { text: t("env.prefix") }),
            el("input", { type: "text", class: "input input-sm", value: p.headerPrefix || "", placeholder: "Bearer", oninput: (e) => { p.headerPrefix = e.target.value; } })),
        ),
      );
      if (p.mode === "bearer" || !p.mode) {
        block.appendChild(el("div", { class: "form-field" }, el("label", { text: t("env.bearerSecretLabel") }),
          el("input", { type: "text", class: "input input-sm mono", value: p.bearerSecret || "", placeholder: "bearer_token", oninput: (e) => { p.bearerSecret = e.target.value; } })));
      } else if (p.login) {
        const bodyInp = el("textarea", { class: "code-editor compact", spellcheck: "false", oninput: (e) => { p.login.body = e.target.value; } });
        bodyInp.value = p.login.body || "";
        block.append(
          el("div", { class: "form-field" }, el("label", { text: t("env.loginUrlLabel") }),
            el("input", { type: "text", class: "input input-sm mono", value: p.login.url || "", placeholder: "{{authBaseURL}}/login", oninput: (e) => { p.login.url = e.target.value; } })),
          el("div", { class: "form-field" }, el("label", { text: t("env.jsonBodyLabel") }), bodyInp),
          el("div", { class: "form-field" }, el("label", { text: t("env.extractLabel") }),
            el("input", {
              type: "text",
              class: "input input-sm mono",
              value: (p.login.extractions || []).map((ex) => `${ex.variable}=${ex.jsonPointer}`).join(", "),
              placeholder: "access_token=/data/access_token, userID=/data/user/id",
              oninput: (e) => {
                p.login.extractions = e.target.value.split(",").map((pair) => {
                  const [v, ptr] = pair.split("=").map((s) => (s || "").trim());
                  return v && ptr ? { variable: v, jsonPointer: ptr, secret: true } : null;
                }).filter(Boolean);
              },
            }),
            el("span", { class: "hint", text: t("env.extractHint") })),
          el("div", { class: "cols-2" },
            el("div", { class: "form-field" }, el("label", { text: t("env.tokenVarLabel") }),
              el("input", { type: "text", class: "input input-sm mono", value: p.login.tokenVar || "access_token", oninput: (e) => { p.login.tokenVar = e.target.value; } })),
            el("div", { class: "form-field" }, el("label", { text: t("env.expiresInPtrLabel") }),
              el("input", { type: "text", class: "input input-sm mono", value: p.login.expiresInPtr || "", placeholder: "/data/expires_in", oninput: (e) => { p.login.expiresInPtr = e.target.value; } })),
          ),
        );
      }
      authList.appendChild(block);
    });
  };
  renderAuthProfiles();
  content.appendChild(el("section", { class: "card" },
    el("div", { class: "card-head" },
      el("div", { class: "spacer" }, el("h3", { text: t("env.authProfilesTitle") }), el("p", { text: t("env.authProfilesDesc") })),
      button(t("env.authProfileBtn"), {
        cls: "btn btn-sm",
        iconName: "plus",
        onClick: () => {
          working.authProfiles.push({ id: "auth_" + Date.now(), name: "Auth", mode: "bearer", bearerSecret: "bearer_token" });
          renderAuthProfiles();
          renderColOverrides?.();
        },
      })),
    el("div", { class: "card-body flush" }, authList),
  ));

  // Footer
  foot.append(
    el("button", { class: "btn btn-ghost", text: t("env.resetChanges"), onclick: () => ctx.rerender() }),
    button(t("env.saveEnv"), {
      cls: "btn btn-primary",
      iconName: "check",
      onClick: async (ev) => {
        await withBusy(ev.currentTarget, async () => {
          try {
            const cleanVars = [];
            const secretChanges = [];
            const seenNames = new Set();

            for (const v of working.variables) {
              const name = (v.name || "").trim();
              const hasValue = v.secret
                ? (v._pendingSecret !== undefined && v._pendingSecret !== "") || (Boolean(v._storedSecretName) && v._pendingSecret !== "")
                : Boolean(v.value);
              if (!name) {
                if (hasValue) {
                  showToast(t("toast.envSaveEmptyName"), "error");
                  return;
                }
                continue;
              }
              if (seenNames.has(name)) {
                showToast(t("toast.envSaveDuplicate", { name }), "error");
                return;
              }
              seenNames.add(name);

              if (v.secret) {
                cleanVars.push({ name, value: "", secret: true });
                const oldName = v._storedSecretName || "";
                if (v._pendingSecret !== undefined) {
                  if (v._pendingSecret === "" && oldName) {
                    secretChanges.push({ oldName, newName: name, delete: true });
                  } else if (v._pendingSecret !== "") {
                    secretChanges.push({ oldName, newName: name, value: v._pendingSecret, hasValue: true });
                  }
                } else if (oldName && oldName !== name) {
                  secretChanges.push({ oldName, newName: name });
                }
              } else {
                cleanVars.push({ name, value: v.value || "", secret: false });
                if (v._storedSecretName) {
                  secretChanges.push({ oldName: v._storedSecretName, newName: "" });
                }
              }
            }

            const payload = {
              ...working,
              variables: cleanVars,
              collectionVars: cleanCollectionVarsMap(working.collectionVars),
              collectionAuth: cleanCollectionAuthMap(working.collectionAuth, working.authProfiles),
            };
            await callBridge("SaveEnvironmentWithSecrets", payload, secretChanges);
            showToast(t("toast.envSaved"));
            await refreshState();
            updateInsecureBadge();
            ctx.rerender();
          } catch (e) { showToast(t("toast.envSaveError", { error: errMsg(e) }), "error"); }
        });
      },
    }),
  );
}

const SOURCE_ICONS = { proto: "file-code", openapi: "braces", reflection: "radar" };
const SOURCE_LABELS = { proto: "Proto", openapi: "OpenAPI", reflection: "Reflection" };

function formatRootSummary(root) {
  const parts = [];
  if (root.reason) parts.push(localizeProtoReason(root.reason));
  const imps = root.resolvedImports || [];
  if (imps.length > 0) {
    const preview = imps.slice(0, 2).join(", ");
    const suffix = imps.length > 2 ? t("protoSetup.andMoreInline", { count: imps.length - 2 }) : "";
    parts.push(t("protoSetup.resolvesSummary", {
      count: imps.length,
      unit: pluralUnit("protoSetup.resolvesImport", imps.length),
      preview,
      suffix,
    }));
  }
  return parts.join(" · ");
}

function openProtoSourceModal(initialSetup, { colId, reopenSettings = true } = {}) {
  let setup = initialSetup;
  let committed = false;
  let closed = false;
  let commitError = "";

  const isEdit = !!setup.sourceId;
  const nameInput = el("input", {
    type: "text",
    class: "input",
    value: setup.name || "",
    placeholder: t("protoSetup.namePlaceholder"),
    spellcheck: "false",
  });

  const filesSection = el("div");
  const rootsSection = el("div");
  const statusSection = el("div");
  const errorSection = el("div");

  const discardSession = () => {
    if (!committed && setup?.sessionId) {
      callBridge("DiscardProtoSourceSetup", setup.sessionId).catch(() => {});
    }
  };

  const commitBtn = button(isEdit ? t("common.save") : t("sources.connectBtn"), {
    cls: "btn btn-primary",
    iconName: "check",
    onClick: (ev) => withBusy(ev.currentTarget, async () => {
      commitError = "";
      renderError();
      try {
        const res = await callBridge("CommitProtoSourceSetup", setup.sessionId, nameInput.value.trim());
        committed = true;
        closed = true;
        await refreshState();
        const opDelta = res?.changed
          ? ` (+${res.addedOps?.length || 0} / ~${res.updatedOps?.length || 0})`
          : "";
        showToast((isEdit ? t("toast.protoUpdated") : t("toast.protoConnected")) + opDelta);
        if (reopenSettings) openSettings("sources", { colId });
        else closeModal();
      } catch (e) {
        commitError = errMsg(e);
        renderError();
        await refreshState();
      }
    }),
  });

  const renderError = () => {
    errorSection.textContent = "";
    if (!commitError) return;
    errorSection.appendChild(el("div", { class: "banner banner-danger flush" },
      icon("alert-circle", 16),
      el("div", { class: "banner-body" },
        el("strong", { text: t("protoSetup.compileError") }),
        el("div", { text: commitError }),
      ),
    ));
  };

  const runAction = async (fn) => {
    commitError = "";
    renderError();
    try {
      const next = await fn();
      if (next && next.sessionId) {
        if (!nameInput.value.trim() && next.name) nameInput.value = next.name;
        setup = next;
        renderDynamic();
      }
    } catch (e) {
      showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error");
    }
  };

  const renderDynamic = () => {
    // 1. Selected files & folders
    filesSection.textContent = "";
    const filesMeta = [];
    filesMeta.push(`${setup.fileCount || 0} ${pluralUnit("protoSetup.protoFile", setup.fileCount || 0)}`);
    if (setup.projectLabel) filesMeta.push(t("protoSetup.projectLabel", { label: setup.projectLabel }));

    const filesBody = el("div", { class: "card-body flush" });
    if (setup.missingFiles > 0) {
      filesBody.appendChild(el("div", { class: "list-row" },
        icon("alert", 15),
        el("div", { class: "list-row-main" },
          el("div", {
            class: "list-row-sub",
            text: t("protoSetup.missingFiles", { count: setup.missingFiles }),
          }),
        ),
      ));
    }
    const files = setup.files || [];
    if (files.length === 0) {
      filesBody.appendChild(el("div", { class: "list-empty", text: t("protoSetup.noFiles") }));
    } else {
      for (const f of files) {
        filesBody.appendChild(el("div", { class: "list-row" },
          icon(f.isDir ? "folder-code" : "file-code", 15),
          el("div", { class: "list-row-main" },
            el("div", { class: "list-row-title" },
              el("span", { class: "mono truncate", text: f.displayName, title: f.displayName }),
              el("span", { class: "badge badge-outline", text: f.isDir ? t("protoSetup.folderBadge") : t("protoSetup.fileBadge") }),
            ),
          ),
          iconButton("x", t("protoSetup.removeFileTitle"), () => runAction(() => callBridge("RemoveProtoSetupFile", setup.sessionId, f.token))),
        ));
      }
    }
    filesSection.appendChild(el("section", { class: "card" },
      el("div", { class: "card-head" },
        el("div", { class: "spacer" },
          el("h3", { text: t("protoSetup.filesCardTitle") }),
          el("p", { text: filesMeta.join(" · ") }),
        ),
        el("div", { class: "proto-setup-actions" },
          button(t("protoSetup.addFilesBtn"), {
            cls: "btn btn-sm btn-ghost",
            iconName: "plus",
            onClick: () => runAction(() => callBridge("AddProtoSetupFiles", setup.sessionId, false)),
          }),
          button(t("protoSetup.addFolderBtn"), {
            cls: "btn btn-sm btn-ghost",
            iconName: "plus",
            onClick: () => runAction(() => callBridge("AddProtoSetupFiles", setup.sessionId, true)),
          }),
        ),
      ),
      filesBody,
    ));

    // 2. Import roots (discovered candidates + existing + manual)
    rootsSection.textContent = "";
    const rootsBody = el("div", { class: "card-body flush" });
    const roots = setup.roots || [];
    if (roots.length === 0) {
      rootsBody.appendChild(el("div", { class: "list-empty", text: t("protoSetup.noRoots") }));
    } else {
      for (const r of roots) {
        const badgeCls = r.origin === "discovered"
          ? "badge badge-accent"
          : (r.origin === "manual" ? "badge badge-info" : "badge badge-outline");
        const badgeLabel = r.origin === "discovered"
          ? t("protoSetup.badgeDiscovered")
          : (r.origin === "manual" ? t("protoSetup.badgeManual") : t("protoSetup.badgeExisting"));
        const cb = el("input", {
          type: "checkbox",
          checked: !!r.selected,
          onchange: () => runAction(() => callBridge("ToggleProtoSetupImportRoot", setup.sessionId, r.token, cb.checked)),
        });
        const subText = formatRootSummary(r);
        const fullImportsTip = (r.resolvedImports || []).length > 0
          ? r.resolvedImports.join("\n")
          : subText;
        const removeBtn = r.origin !== "discovered"
          ? iconButton("x", t("protoSetup.removeRootTitle"), (ev) => {
            ev.preventDefault();
            ev.stopPropagation();
            runAction(() => callBridge("RemoveProtoSetupImportRoot", setup.sessionId, r.token));
          })
          : null;

        rootsBody.appendChild(el("label", { class: "list-row proto-root-row" + (r.selected ? "" : " is-unchecked") },
          cb,
          el("div", { class: "list-row-main" },
            el("div", { class: "list-row-title" },
              el("span", { class: "mono truncate", text: r.displayName, title: r.displayName }),
              el("span", { class: badgeCls, text: badgeLabel }),
            ),
            subText ? el("div", { class: "list-row-sub", text: subText, title: fullImportsTip }) : null,
          ),
          removeBtn,
        ));
      }
    }
    rootsSection.appendChild(el("section", { class: "card" },
      el("div", { class: "card-head" },
        el("div", { class: "spacer" },
          el("h3", { text: t("protoSetup.rootsCardTitle") }),
          el("p", { text: t("protoSetup.rootsCardDesc") }),
        ),
        button(t("protoSetup.addRootBtn"), {
          cls: "btn btn-sm btn-ghost",
          iconName: "plus",
          onClick: () => runAction(() => callBridge("PickProtoSetupImportRoot", setup.sessionId)),
        }),
      ),
      rootsBody,
    ));

    // 3. Live import resolution status banner
    statusSection.textContent = "";
    const unresolved = setup.unresolvedImports || [];
    if ((setup.fileCount || 0) === 0) {
      statusSection.appendChild(el("div", { class: "banner banner-warn flush" },
        icon("alert", 16),
        el("div", { class: "banner-body", text: t("protoSetup.noProtoFound") }),
      ));
    } else if (unresolved.length > 0) {
      const listEl = el("ul", { class: "proto-import-list" });
      for (const imp of unresolved.slice(0, 8)) {
        listEl.appendChild(el("li", { text: imp }));
      }
      if (unresolved.length > 8) {
        listEl.appendChild(el("li", { text: t("protoSetup.andMore", { count: unresolved.length - 8 }) }));
      }
      statusSection.appendChild(el("div", { class: "banner banner-warn flush" },
        icon("alert", 16),
        el("div", { class: "banner-body" },
          el("strong", { text: t("protoSetup.unresolvedTitle", { count: unresolved.length }) }),
          listEl,
          el("div", {
            class: "hint",
            text: t("protoSetup.unresolvedHint"),
          }),
        ),
      ));
    } else {
      const selectedCount = roots.filter((r) => r.selected).length;
      const msg = selectedCount > 0
        ? t("protoSetup.allResolvedCount", { count: selectedCount })
        : t("protoSetup.allResolved");
      statusSection.appendChild(el("div", { class: "banner banner-ok flush" },
        icon("check-circle", 16),
        el("div", { class: "banner-body", text: msg }),
      ));
    }

    commitBtn.disabled = (setup.fileCount || 0) === 0;
  };

  renderDynamic();
  renderError();

  const body = el("div", { class: "form-grid" },
    el("div", { class: "form-field" },
      el("label", { text: t("protoSetup.nameLabel") }),
      nameInput,
    ),
    filesSection,
    rootsSection,
    statusSection,
    errorSection,
  );

  const cancelBtn = el("button", {
    class: "btn",
    text: t("common.cancel"),
    onclick: () => {
      closed = true;
      discardSession();
      if (reopenSettings) openSettings("sources", { colId });
      else closeModal();
    },
  });

  openModal(isEdit ? t("protoSetup.editTitle") : t("protoSetup.newTitle"), body, [cancelBtn, commitBtn], {
    size: "md",
    focus: commitBtn,
    onClose: () => {
      if (!closed) {
        closed = true;
        discardSession();
      }
    },
  });
}

function renderSourcesSection(ctx) {
  const { content } = ctx;
  const cols = state.ws?.collections || [];
  if (cols.length === 0) {
    content.appendChild(emptyBlock("layers", t("sources.noColsTitle"),
      t("sources.noColsMsg"),
      button(t("sources.createColBtn"), { cls: "btn btn-primary", iconName: "plus", onClick: async () => { closeModal(); await createCollection(); } })));
    return;
  }
  if (!cols.some((c) => c.id === ctx.opts.colId)) {
    ctx.opts.colId = cols.some((c) => c.id === state.activeColId) ? state.activeColId : cols[0].id;
  }
  const col = cols.find((c) => c.id === ctx.opts.colId);

  if (cols.length > 1) {
    const colSel = el("select", { class: "select" });
    for (const c of cols) colSel.appendChild(el("option", { value: c.id, text: c.name }));
    colSel.value = col.id;
    colSel.addEventListener("change", () => { ctx.opts.colId = colSel.value; ctx.rerender(); });
    content.appendChild(el("div", { class: "form-field" }, el("label", { text: t("sources.collectionLabel") }), colSel));
  }

  const after = async (msg) => {
    if (msg) showToast(msg);
    await refreshState();
    ctx.rerender();
  };

  // Connected sources
  const list = el("div", { class: "card-body flush" });
  if ((col.sources || []).length === 0) {
    list.appendChild(el("div", { class: "list-empty", text: t("sources.noneConnected") }));
  }
  for (const src of col.sources || []) {
    const srcOps = (col.operations || []).filter((o) => o.sourceId === src.id);
    const srcOpKeys = new Set(srcOps.map((o) => o.key));
    const srcVariantCount = (col.variants || []).filter((v) => srcOpKeys.has(v.operationKey)).length;
    const syncBtn = button(t("common.refresh"), {
      cls: "btn btn-sm btn-ghost",
      iconName: "refresh",
      onClick: (ev) => withBusy(ev.currentTarget, async () => {
        try {
          const res = await callBridge("SyncSource", col.id, src.id, state.activeEnv, false, false);
          if (res?.trustPrompt) {
            promptAndRetrySourceSync(col.id, src.id, state.activeEnv, res.trustPrompt, {
              reopenSettings: true,
              formatSuccess: (r) => (r.changed ? t("toast.syncUpdated", { added: r.addedOps?.length || 0, updated: r.updatedOps?.length || 0 }) : t("toast.syncNoChanges")),
              errorPrefix: t("toast.syncErrorPrefix"),
            });
            return;
          }
          await after(res.changed ? t("toast.syncUpdated", { added: res.addedOps?.length || 0, updated: res.updatedOps?.length || 0 }) : t("toast.syncNoChanges"));
        } catch (e) {
          showToast(t("toast.syncErrorPrefix") + errMsg(e), "error");
          await after();
        }
      }),
    });
    const isProto = src.kind === "proto";
    const isLocalOpenAPI = src.kind === "openapi" && !src.url;
    const rebindBtn = isProto
      ? button(t("sources.configure"), {
        cls: "btn btn-sm btn-ghost",
        iconName: "settings",
        onClick: async () => {
          try {
            const setup = await callBridge("OpenProtoSourceSetup", col.id, src.id);
            if (setup?.sessionId) openProtoSourceModal(setup, { colId: col.id, reopenSettings: true });
          } catch (e) {
            showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error");
            await after();
          }
        },
      })
      : (isLocalOpenAPI ? button(t("sources.rebind"), {
        cls: "btn btn-sm btn-ghost",
        iconName: "link",
        onClick: async () => {
          try {
            const res = await callBridge("RebindSourceWithDialog", col.id, src.id, src.kind);
            if (res?.sourceId) await after(t("toast.sourceRebound"));
          } catch (e) {
            showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error");
            await after();
          }
        },
      }) : null);
    const delBtn = armedButton(t("common.delete"), t("common.confirmDelete"), async () => {
      await withBusy(delBtn, async () => {
        try {
          await callBridge("DeleteSource", col.id, src.id);
          const activeOpKey = state.activeKind === "op" ? state.activeId
            : (state.activeKind === "variant" ? state.currentReq?.operationKey : "");
          if (state.activeColId === col.id && activeOpKey && srcOpKeys.has(activeOpKey)) {
            resetSelection();
          }
          await after(t("toast.sourceDeleted", { name: src.name }));
        } catch (e) { showToast(t("toast.deleteError", { error: errMsg(e) }), "error"); }
      });
    });
    delBtn.title = srcVariantCount > 0
      ? t("sources.deleteSourceWithVariants", { ops: srcOps.length, variants: srcVariantCount })
      : t("sources.deleteSourceNoVariants");
    const subText = src.stale
      ? (src.lastSyncError || t("sources.syncError"))
      : (src.schemaOrigin || src.url || src.target || "");
    list.appendChild(el("div", { class: "list-row" },
      el("span", { class: "source-icon" }, icon(SOURCE_ICONS[src.kind] || "file-code", 16)),
      el("div", { class: "list-row-main" },
        el("div", { class: "list-row-title" }, el("span", { class: "truncate", text: src.name, title: src.name }),
          el("span", { class: "badge", text: SOURCE_LABELS[src.kind] || src.kind }),
          src.stale ? el("span", { class: "badge badge-danger", text: t("sources.staleBadge") }) : null),
        el("div", { class: "list-row-sub", text: subText, title: subText }),
      ),
      syncBtn, rebindBtn, delBtn,
    ));
  }
  content.appendChild(el("section", { class: "card" },
    el("div", { class: "card-head" },
      el("div", { class: "spacer" }, el("h3", { text: t("sources.connectedTitle") }), el("p", { text: t("sources.collectionSubtitle", { name: col.name }) })),
      button(t("sources.varsBtn"), {
        cls: "btn btn-sm btn-ghost",
        iconName: "globe",
        title: t("sources.varsBtnTitle"),
        onClick: () => openCollectionVarsModal(col),
      })),
    list,
  ));

  // Add source
  const tile = (iconName, titleText, sub, fn) => el("button", {
    class: "action-tile",
    onclick: async () => {
      try { await fn(); } catch (e) { showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error"); await after(); }
    },
  }, icon(iconName, 18), el("strong", { text: titleText }), el("span", { text: sub }));

  const urlInput = el("input", { type: "text", class: "input mono", placeholder: "{{baseURL}}/swagger.json", spellcheck: "false" });
  const urlBtn = button(t("sources.loadBtn"), {
    cls: "btn",
    onClick: (ev) => withBusy(ev.currentTarget, async () => {
      if (!urlInput.value.trim()) { urlInput.focus(); return; }
      try {
        const res = await callBridge("AddOpenAPIURLSource", col.id, "", urlInput.value.trim(), "", state.activeEnv, false, false);
        if (res?.trustPrompt) {
          await refreshState();
          promptAndRetrySourceSync(col.id, res.sourceId, state.activeEnv, res.trustPrompt, {
            reopenSettings: true,
            successMsg: t("toast.openAPIUrlLoaded"),
            errorPrefix: t("toast.openAPIUrlErrorPrefix"),
          });
          return;
        }
        await after(t("toast.openAPIUrlLoaded"));
      } catch (e) { showToast(t("toast.openAPIUrlErrorPrefix") + errMsg(e), "error"); await after(); }
    }),
  });
  const reflInput = el("input", { type: "text", class: "input mono", placeholder: t("sources.reflPlaceholder"), spellcheck: "false" });
  const reflBtn = button(t("sources.connectBtn"), {
    cls: "btn",
    onClick: (ev) => withBusy(ev.currentTarget, async () => {
      if (!reflInput.value.trim()) { reflInput.focus(); return; }
      try {
        const res = await callBridge("AddReflectionSource", col.id, "", reflInput.value.trim(), "", state.activeEnv, false);
        if (res?.trustPrompt) {
          await refreshState();
          promptAndRetrySourceSync(col.id, res.sourceId, state.activeEnv, res.trustPrompt, {
            reopenSettings: true,
            successMsg: t("toast.reflConnected"),
            errorPrefix: t("toast.reflErrorPrefix"),
          });
          return;
        }
        await after(t("toast.reflConnected"));
      } catch (e) { showToast(t("toast.reflErrorPrefix") + errMsg(e), "error"); await after(); }
    }),
  });
  urlInput.addEventListener("keydown", (e) => { if (e.key === "Enter") urlBtn.click(); });
  reflInput.addEventListener("keydown", (e) => { if (e.key === "Enter") reflBtn.click(); });

  content.appendChild(card(t("sources.addTitle"), t("sources.addDesc"),
    el("div", { class: "action-tiles" },
      tile("file-code", t("sources.tileProtoFiles"), t("sources.tileProtoFilesSub"), async () => {
        const setup = await callBridge("StartProtoSourceSetup", col.id, false);
        if (setup && !setup.canceled && setup.sessionId) {
          openProtoSourceModal(setup, { colId: col.id, reopenSettings: true });
        }
      }),
      tile("folder-code", t("sources.tileProtoDir"), t("sources.tileProtoDirSub"), async () => {
        const setup = await callBridge("StartProtoSourceSetup", col.id, true);
        if (setup && !setup.canceled && setup.sessionId) {
          openProtoSourceModal(setup, { colId: col.id, reopenSettings: true });
        }
      }),
      tile("braces", t("sources.tileOpenAPIFile"), t("sources.tileOpenAPIFileSub"), async () => {
        const res = await callBridge("AddOpenAPIFileSourceWithDialog", col.id, "");
        if (res?.sourceId) await after(t("toast.openAPIFileAdded"));
      }),
    ),
    el("div", { class: "form-field" }, el("label", { text: t("sources.openAPIUrlLabel") }), el("div", { class: "inline-add" }, urlInput, urlBtn),
      el("span", { class: "hint", text: t("sources.openAPIUrlHint") })),
    el("div", { class: "form-field" }, el("label", { text: t("sources.grpcReflectionLabel") }), el("div", { class: "inline-add" }, reflInput, reflBtn)),
  ));
}

function renderTrustSection(ctx) {
  const { content } = ctx;
  const list = state.ws?.localBindings?.trustedRecipients || [];
  const envs = state.ws?.environments || [];

  const body = el("div", { class: "card-body flush" });
  if (list.length === 0) {
    body.appendChild(el("div", {
      class: "list-empty",
      text: t("trustSec.empty"),
    }));
  }
  for (const r of list) {
    body.appendChild(el("div", { class: "list-row" },
      el("span", { class: "source-icon" }, icon("shield", 16)),
      el("div", { class: "list-row-main" },
        el("div", { class: "list-row-title" }, el("span", { class: "mono truncate", text: r.hostPort, title: r.hostPort }),
          r.allowPlaintext ? el("span", { class: "badge badge-warn", text: "plaintext loopback" }) : null),
        el("div", { class: "list-row-sub", text: [r.environment ? t("trustSec.envLabel", { env: r.environment }) : t("topbar.noEnv"), r.resolvedIp].filter(Boolean).join(" · ") }),
      ),
      button(t("trustSec.revoke"), {
        cls: "btn btn-sm btn-ghost-danger",
        onClick: async () => {
          try {
            await callBridge("RemoveTrustedRecipient", r.environment, r.hostPort);
            await refreshState();
            ctx.rerender();
            showToast(t("toast.trustRevoked"));
          } catch (e) { showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error"); }
        },
      }),
    ));
  }
  content.appendChild(el("section", { class: "card" },
    el("div", { class: "card-head" }, el("div", { class: "spacer" }, el("h3", { text: t("trustSec.cardTitle") }),
      el("p", { text: t("trustSec.cardDesc") }))),
    body,
  ));

  // Manual trust addition
  const envSel = el("select", { class: "select" });
  for (const e of envs) envSel.appendChild(el("option", { value: e.name, text: e.name }));
  envSel.appendChild(el("option", { value: "", text: t("topbar.noEnv") }));
  envSel.value = envs.some((e) => e.name === state.activeEnv) ? state.activeEnv : (envs[0]?.name || "");

  const hostInput = el("input", {
    type: "text",
    class: "input mono",
    placeholder: t("trustSec.hostPlaceholder"),
    spellcheck: "false",
  });
  const plaintextSw = el("input", { type: "checkbox", class: "switch" });
  const addBtn = button(t("common.add"), {
    cls: "btn btn-primary",
    iconName: "plus",
    onClick: (ev) => withBusy(ev.currentTarget, async () => {
      const host = hostInput.value.trim();
      if (!host) { hostInput.focus(); return; }
      try {
        await callBridge("AddTrustedRecipient", envSel.value, host, plaintextSw.checked, "");
        showToast(t("toast.trustAdded"));
        await refreshState();
        ctx.rerender();
      } catch (e) { showToast(t("toast.errorPrefix", { error: errMsg(e) }), "error"); }
    }),
  });
  hostInput.addEventListener("keydown", (e) => { if (e.key === "Enter") addBtn.click(); });

  content.appendChild(card(t("trustSec.addCardTitle"), t("trustSec.addCardDesc"),
    el("div", { class: "form-field" }, el("label", { text: t("trust.environment") }), envSel),
    el("div", { class: "form-field" }, el("label", { text: t("trustSec.hostPortLabel") }), el("div", { class: "inline-add" }, hostInput, addBtn),
      el("span", { class: "hint", text: t("trustSec.hostPortHint") })),
    el("label", { class: "toggle-label" }, plaintextSw, t("trustSec.allowPlaintext")),
  ));
}

function renderProxySection(ctx) {
  const { content, foot } = ctx;
  const lb = state.ws?.localBindings || {};
  const proxyUrl = el("input", { type: "text", class: "input mono", value: lb.proxy?.url || "", placeholder: "http://proxy.corp:8080", spellcheck: "false" });
  const noProxy = el("input", { type: "text", class: "input mono", value: (lb.proxy?.noProxy || []).join(", "), placeholder: "localhost, 127.0.0.1, .internal", spellcheck: "false" });
  content.appendChild(card(t("proxy.cardTitle"), t("proxy.cardDesc"),
    el("div", { class: "form-field" }, el("label", { text: t("proxy.urlLabel") }), proxyUrl,
      el("span", { class: "hint", text: t("proxy.urlHint") })),
    el("div", { class: "form-field" }, el("label", { text: t("proxy.noProxyLabel") }), noProxy,
      el("span", { class: "hint", text: t("proxy.noProxyHint") })),
  ));
  content.appendChild(el("div", { class: "banner banner-info flush" }, icon("info", 16),
    el("div", { class: "banner-body", text: t("proxy.localBanner") })));
  foot.append(button(t("common.save"), {
    cls: "btn btn-primary",
    iconName: "check",
    onClick: async () => {
      try {
        const list = noProxy.value.split(",").map((s) => s.trim()).filter(Boolean);
        await callBridge("SaveProxyConfig", { url: proxyUrl.value.trim(), noProxy: list }, lb.envProxies || {});
        showToast(t("toast.proxySaved"));
        await refreshState();
      } catch (e) { showToast(t("toast.proxySaveError", { error: errMsg(e) }), "error"); }
    },
  }));
}

function buildThemePreviewPane(tone) {
  return el("div", { class: `theme-preview-pane is-${tone}`, "aria-hidden": "true" },
    el("div", { class: "theme-preview-side" },
      el("span", { class: "theme-preview-bar" }),
      el("span", { class: "theme-preview-bar sm" }),
      el("span", { class: "theme-preview-bar xs" }),
    ),
    el("div", { class: "theme-preview-main" },
      el("span", { class: "theme-preview-bar accent" }),
      el("span", { class: "theme-preview-box" }),
    ),
  );
}

function buildThemePreview(mode) {
  if (mode === "system") {
    return el("div", { class: "theme-preview", "aria-hidden": "true" },
      buildThemePreviewPane("light"),
      buildThemePreviewPane("dark"),
    );
  }
  return el("div", { class: "theme-preview", "aria-hidden": "true" },
    buildThemePreviewPane(mode),
  );
}

function renderAppearanceSection(ctx) {
  const { content } = ctx;
  const grid = el("div", { class: "theme-options", role: "radiogroup", "aria-label": t("appearance.themeTitle") });

  const selectTheme = async (mode, focusSelected = false) => {
    await setTheme(mode);
    if (!content.isConnected) return;
    ctx.rerender();
    if (focusSelected) {
      content.querySelector(`.theme-card[data-theme-mode="${mode}"]`)?.focus();
    }
  };

  for (const mode of THEME_MODES) {
    const meta = getThemeMeta(mode);
    const active = themeMode === mode;
    const btn = el("button", {
      type: "button",
      class: "theme-card" + (active ? " active" : ""),
      role: "radio",
      "aria-checked": String(active),
      tabindex: active ? "0" : "-1",
      data: { themeMode: mode },
      onclick: () => selectTheme(mode, false),
      onkeydown: (e) => {
        const idx = THEME_MODES.indexOf(mode);
        let nextIdx = -1;
        if (e.key === "ArrowRight" || e.key === "ArrowDown") nextIdx = (idx + 1) % THEME_MODES.length;
        else if (e.key === "ArrowLeft" || e.key === "ArrowUp") nextIdx = (idx - 1 + THEME_MODES.length) % THEME_MODES.length;
        if (nextIdx !== -1) {
          e.preventDefault();
          selectTheme(THEME_MODES[nextIdx], true);
        }
      },
    },
      buildThemePreview(mode),
      el("div", { class: "theme-card-meta" },
        el("div", { class: "theme-card-head" },
          icon(meta.icon, 15),
          el("strong", { text: meta.label }),
          el("span", { class: "theme-card-check", "aria-hidden": "true" }, icon("check", 14)),
        ),
        el("span", { class: "theme-card-desc", text: meta.desc }),
      ),
    );
    grid.appendChild(btn);
  }

  const systemHint = themeMode === "system"
    ? el("p", {
      class: "section-hint",
      text: resolvedTheme("system") === "dark"
        ? t("appearance.themeSystemActiveDark")
        : t("appearance.themeSystemActiveLight"),
    })
    : null;

  content.appendChild(card(
    t("appearance.themeTitle"),
    t("appearance.themeDesc"),
    grid,
    systemHint,
  ));

  // Interface language selector
  const langGrid = el("div", { class: "theme-options", role: "radiogroup", "aria-label": t("appearance.langTitle") });

  const selectLanguage = async (mode, focusSelected = false) => {
    await setLanguage(mode);
    if (!content.isConnected) return;
    if (focusSelected) {
      content.querySelector(`.lang-card[data-lang-mode="${mode}"]`)?.focus();
    }
  };

  for (const mode of LANGUAGE_MODES) {
    const meta = getLanguageMeta(mode);
    const active = getLanguagePref() === mode;
    const lead = meta.icon
      ? icon(meta.icon, 15)
      : el("span", { class: "lang-code", text: meta.code });
    const btn = el("button", {
      type: "button",
      class: "theme-card lang-card" + (active ? " active" : ""),
      role: "radio",
      "aria-checked": String(active),
      tabindex: active ? "0" : "-1",
      data: { langMode: mode },
      onclick: () => selectLanguage(mode, false),
      onkeydown: (e) => {
        const idx = LANGUAGE_MODES.indexOf(mode);
        let nextIdx = -1;
        if (e.key === "ArrowRight" || e.key === "ArrowDown") nextIdx = (idx + 1) % LANGUAGE_MODES.length;
        else if (e.key === "ArrowLeft" || e.key === "ArrowUp") nextIdx = (idx - 1 + LANGUAGE_MODES.length) % LANGUAGE_MODES.length;
        if (nextIdx !== -1) {
          e.preventDefault();
          selectLanguage(LANGUAGE_MODES[nextIdx], true);
        }
      },
    },
      el("div", { class: "theme-card-meta" },
        el("div", { class: "theme-card-head" },
          lead,
          el("strong", { text: meta.label }),
          el("span", { class: "theme-card-check", "aria-hidden": "true" }, icon("check", 14)),
        ),
        el("span", { class: "theme-card-desc", text: meta.desc }),
      ),
    );
    langGrid.appendChild(btn);
  }

  const langSystemHint = getLanguagePref() === "system"
    ? el("p", {
      class: "section-hint",
      text: getActiveLocale() === "ru"
        ? t("appearance.langSystemActiveRu")
        : t("appearance.langSystemActiveEn"),
    })
    : null;

  content.appendChild(card(
    t("appearance.langTitle"),
    t("appearance.langDesc"),
    langGrid,
    langSystemHint,
  ));
}

function formatBuildInfoText(info) {
  const ver = info?.version || "dev";
  const lines = [`Zond ${ver}`];
  if (info?.commit) {
    lines.push(`Commit: ${info.commit}${info.dirty ? "-dirty" : ""}`);
  }
  if (info?.date) {
    lines.push(`Built: ${info.date}`);
  }
  return lines.join("\n");
}

function renderAboutSection(ctx) {
  const { content } = ctx;
  if (!state.buildInfo) {
    loadBuildInfo();
  }
  const info = state.buildInfo || { version: "dev", commit: "", date: "", dirty: false };

  const hero = el("div", { class: "about-hero" },
    el("span", { class: "brand-mark" }, icon("radar", 24)),
    el("div", { class: "about-hero-meta" },
      el("div", { class: "about-hero-title" },
        el("strong", { text: "Zond" }),
        el("span", { class: "badge badge-accent mono", text: info.version || "dev" }),
        info.dirty ? el("span", { class: "badge badge-warn", text: t("about.dirty"), title: t("about.dirtyTitle") }) : null,
      ),
      el("p", { text: t("about.appSubtitle") }),
    ),
  );
  content.appendChild(hero);

  const metaRow = (label, valueNode) => el("tr", {},
    el("td", { class: "about-meta-key", text: label }),
    el("td", { class: "about-meta-val" }, valueNode),
  );

  const versionCell = el("span", { class: "about-val-inline" },
    el("span", { class: "mono", text: info.version || "dev" }),
    info.dirty ? el("span", { class: "badge badge-warn", text: t("about.dirty"), title: t("about.dirtyTitle") }) : null,
  );
  const commitText = info.commit
    ? (info.dirty ? `${info.commit}-dirty` : info.commit)
    : t("about.unknown");
  const dateText = info.date || t("about.unknown");

  const table = el("table", { class: "kv-table about-meta" },
    el("tbody", {},
      metaRow(t("about.version"), versionCell),
      metaRow(t("about.commit"), el("span", { class: "mono", text: commitText })),
      metaRow(t("about.date"), el("span", { class: "mono", text: dateText })),
    ),
  );

  const copyBtn = button(t("about.copyBtn"), {
    iconName: "copy",
    cls: "btn btn-sm",
    onClick: () => {
      navigator.clipboard?.writeText(formatBuildInfoText(info));
      showToast(t("about.copied"), "ok");
    },
  });

  content.appendChild(card(
    t("about.buildTitle"),
    t("about.buildDesc"),
    table,
    el("div", { class: "about-actions" }, copyBtn),
  ));

  renderUpdatesCard(ctx);
}

function formatUpdateTimestamp(iso) {
  if (!iso) return "";
  try {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "";
    return d.toLocaleString(getActiveLocale() === "ru" ? "ru-RU" : "en-US", {
      year: "numeric",
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  } catch (_) {
    return "";
  }
}

function formatDownloadProgress(st) {
  const done = Number(st?.downloadedBytes || 0);
  const total = Number(st?.totalBytes || st?.assetSize || 0);
  if (total > 0) {
    const pct = Math.min(100, Math.round((done / total) * 100));
    return `${pct}% (${formatBytes(done)} / ${formatBytes(total)})`;
  }
  if (done > 0) return formatBytes(done);
  return "";
}

function renderUpdatesCard(ctx) {
  const { content } = ctx;
  const st = state.updateStatus || {
    state: "idle",
    currentVersion: state.buildInfo?.version || "dev",
    available: false,
    canAutoInstall: false,
    signedBuild: false,
  };
  const autoEnabled = state.ws?.settings ? state.ws.settings.autoCheckUpdates !== false : true;
  const busy = st.state === "checking" || st.state === "downloading" || st.state === "installing";

  const autoSwitch = el("input", {
    type: "checkbox",
    class: "switch",
    checked: autoEnabled,
    onchange: () => setAutoCheckUpdates(autoSwitch.checked),
  });
  const autoRow = el("div", { class: "form-field" },
    el("label", { class: "toggle-label" }, autoSwitch, t("updates.autoCheckLabel")),
    el("span", { class: "hint", text: t("updates.autoCheckHint") }),
  );

  const statusItems = [];
  if (st.state === "checking") {
    statusItems.push(
      el("div", { class: "update-status-row" },
        el("span", { class: "spinner" }),
        el("span", { text: t("updates.checking") }),
      ),
    );
  } else if (st.state === "downloading") {
    const done = Number(st.downloadedBytes || 0);
    const total = Number(st.totalBytes || st.assetSize || 0);
    const pct = total > 0 ? Math.min(100, Math.round((done / total) * 100)) : 15;
    statusItems.push(
      el("div", { class: "update-progress-wrap" },
        el("div", { class: "update-status-row" },
          el("span", { class: "spinner" }),
          el("span", { text: t("updates.downloading", { version: st.latestVersion || "", progress: formatDownloadProgress(st) }) }),
        ),
        el("progress", { class: "update-progress", max: 100, value: pct }),
      ),
    );
  } else if (st.state === "installing") {
    statusItems.push(
      el("div", { class: "update-status-row" },
        el("span", { class: "spinner" }),
        el("span", { text: t("updates.installing") }),
      ),
    );
  } else if (st.state === "error" && st.error) {
    statusItems.push(
      el("div", { class: "banner banner-danger flush" },
        icon("alert-circle", 16),
        el("div", { class: "banner-body", text: t("updates.errorPrefix", { error: st.error }) }),
      ),
    );
  } else if (st.available) {
    statusItems.push(
      el("div", { class: "update-status-row" },
        el("span", { class: "badge badge-accent", text: t("updates.available", { version: st.latestVersion }) }),
        st.signedBuild ? el("span", { class: "badge badge-ok" }, icon("shield", 12), t("updates.signedBadge")) : null,
      ),
    );
  } else if (st.isDevBuild) {
    const devText = st.latestVersion
      ? t("updates.devBuildLatest", { version: st.latestVersion })
      : t("updates.devBuild");
    statusItems.push(
      el("div", { class: "update-status-row" },
        el("span", { class: "badge badge-outline", text: devText }),
      ),
    );
  } else if (st.state === "up_to_date") {
    statusItems.push(
      el("div", { class: "update-status-row" },
        el("span", { class: "badge badge-ok" }, icon("check-circle", 12), t("updates.upToDate")),
      ),
    );
  }

  if (st.checkedAt && !busy) {
    const formatted = formatUpdateTimestamp(st.checkedAt);
    if (formatted) {
      statusItems.push(el("p", { class: "update-meta-note", text: t("updates.lastChecked", { time: formatted }) }));
    }
  }

  if (st.available && st.releaseNotes) {
    statusItems.push(
      el("div", { class: "form-field" },
        el("label", { text: t("updates.releaseNotesLabel") }),
        el("pre", { class: "update-notes", text: st.releaseNotes }),
      ),
    );
  }

  if (st.available && !st.canAutoInstall && !busy) {
    let hintText = t("updates.manualHint");
    if (st.installMode === "homebrew") hintText = t("updates.homebrewHint");
    else if (st.installMode === "deb") hintText = t("updates.debHint");
    else if (st.installMode === "readonly") hintText = t("updates.readOnlyHint");
    else if (!st.signedBuild) hintText = t("updates.unsignedBuildHint");

    statusItems.push(el("p", { class: "update-meta-note", text: hintText }));
    if (st.manualHint) {
      statusItems.push(
        el("div", { class: "update-cmd-row" },
          el("code", { text: st.manualHint }),
          iconButton("copy", t("updates.copyCommand"), () => {
            navigator.clipboard?.writeText(st.manualHint);
            showToast(t("updates.commandCopied"), "ok");
          }),
        ),
      );
    }
  }

  const actionBtns = [];
  if (st.available && st.canAutoInstall && !busy) {
    actionBtns.push(button(t("updates.installBtn"), {
      cls: "btn btn-sm btn-primary",
      iconName: "download",
      onClick: () => startInstallUpdate(),
    }));
  }
  if (st.available && !busy) {
    actionBtns.push(button(t("updates.openReleaseBtn"), {
      cls: st.canAutoInstall ? "btn btn-sm" : "btn btn-sm btn-primary",
      iconName: "external-link",
      onClick: () => openUpdateReleasePage(),
    }));
  }
  const checkBtn = button(t("updates.checkBtn"), {
    cls: "btn btn-sm",
    iconName: "refresh",
    onClick: () => checkForUpdates({ silent: false }),
  });
  checkBtn.disabled = busy;
  actionBtns.push(checkBtn);

  content.appendChild(card(
    t("updates.cardTitle"),
    t("updates.cardDesc"),
    autoRow,
    ...statusItems,
    el("div", { class: "about-actions" }, ...actionBtns),
  ));
}

function renderUpdateNotifications() {
  const st = state.updateStatus;
  const pill = $("btn-update-pill");
  const pillText = $("update-pill-text");
  const banner = $("update-banner");
  const bannerText = $("update-banner-text");
  const bannerAction = $("btn-update-banner-action");

  if (!st || !st.available) {
    pill?.classList.add("hidden");
    banner?.classList.add("hidden");
    return;
  }

  if (pill && pillText) {
    pillText.textContent = st.latestVersion || "";
    pill.title = t("updates.pillTitle", { version: st.latestVersion || "" });
    pill.classList.remove("hidden");
  }

  const busy = st.state === "downloading" || st.state === "installing";
  const dismissed = prefs.dismissedUpdateVersion && prefs.dismissedUpdateVersion === st.latestVersion;
  if (banner && bannerText && bannerAction) {
    if (dismissed && !busy) {
      banner.classList.add("hidden");
      return;
    }
    if (st.state === "downloading") {
      bannerText.textContent = t("updates.downloading", { version: st.latestVersion || "", progress: formatDownloadProgress(st) });
    } else if (st.state === "installing") {
      bannerText.textContent = t("updates.installing");
    } else {
      bannerText.textContent = t("updates.availableBanner", { version: st.latestVersion || "" });
    }
    bannerAction.textContent = st.canAutoInstall ? t("updates.installBtn") : t("updates.openReleaseBtn");
    bannerAction.disabled = busy;
    banner.classList.remove("hidden");
  }
}

function applyUpdateStatus(st) {
  if (!st || typeof st !== "object") return;
  state.updateStatus = st;
  renderUpdateNotifications();
  activeSettingsModal?.rerenderAll?.();
}

async function loadUpdateStatus() {
  try {
    const st = await callBridge("GetUpdateStatus");
    applyUpdateStatus(st);
  } catch (_) {
    // Ignore when running outside Wails runtime.
  }
}

async function setAutoCheckUpdates(enabled) {
  const next = Boolean(enabled);
  const prev = state.ws?.settings ? state.ws.settings.autoCheckUpdates !== false : true;
  if (state.ws?.settings) state.ws.settings.autoCheckUpdates = next;
  try {
    await callBridge("SetAutoCheckUpdates", next);
  } catch (e) {
    if (state.ws?.settings) state.ws.settings.autoCheckUpdates = prev;
    activeSettingsModal?.rerenderAll?.();
    showToast(t("updates.toastSettingError", { error: errMsg(e) }), "error");
  }
}

async function checkForUpdates({ silent = false } = {}) {
  try {
    const st = await callBridge("CheckForUpdates");
    applyUpdateStatus(st);
    if (!silent) {
      if (st?.available) {
        if (prefs.dismissedUpdateVersion === st.latestVersion) {
          prefs.dismissedUpdateVersion = "";
          savePrefs({ dismissedUpdateVersion: "" });
          renderUpdateNotifications();
        }
        showToast(t("updates.toastAvailable", { version: st.latestVersion }), "info");
      } else if (st?.isDevBuild) {
        showToast(
          st.latestVersion ? t("updates.devBuildLatest", { version: st.latestVersion }) : t("updates.devBuild"),
          "info",
        );
      } else {
        showToast(t("updates.toastUpToDate", { version: st?.currentVersion || state.buildInfo?.version || "dev" }), "ok");
      }
    }
  } catch (e) {
    if (!silent) {
      showToast(t("updates.errorPrefix", { error: errMsg(e) }), "error");
    }
  }
}

async function startInstallUpdate() {
  if (state.dirty) {
    const ok = await confirmDialog({
      title: t("updates.confirmDirtyTitle"),
      message: t("updates.confirmDirtyMsg"),
      confirmText: t("updates.confirmDirtyBtn"),
      danger: true,
    });
    if (!ok) return;
  }
  try {
    await callBridge("InstallUpdate");
  } catch (e) {
    showToast(t("updates.errorPrefix", { error: errMsg(e) }), "error");
  }
}

async function openUpdateReleasePage() {
  try {
    await callBridge("OpenUpdateReleaseURL");
  } catch (e) {
    showToast(t("updates.toastOpenUrlError", { error: errMsg(e) }), "error");
  }
}

async function loadBuildInfo() {
  try {
    const info = await callBridge("GetBuildInfo");
    if (info && typeof info === "object") {
      state.buildInfo = info;
      activeSettingsModal?.rerenderAll?.();
    }
  } catch (_) {
    // Ignore when running outside Wails runtime.
  }
}

// ===========================================================================
// Command palette

function openCommandPalette() {
  openPalette(() => {
    const items = [];
    const hasWS = !!state.ws?.workspaceDir;
    if (hasWS) {
      for (const col of state.ws.collections || []) {
        for (const mr of col.manualRequests || []) {
          items.push({ group: t("palette.groupRequests"), method: mr.method || "GET", label: mr.name, hint: col.name, keywords: `${mr.method || "GET"} ${mr.url || ""}`, run: () => selectManualRequest(col.id, mr) });
        }
        const groupLabels = buildGroupLabelMap(col.operations || []);
        for (const op of col.operations || []) {
          const method = op.protocol === "grpc" ? "GRPC" : op.method;
          const cleanName = cleanOperationName(op);
          const rawGroup = op.group || "default";
          const displayGroup = rawGroup !== "default" ? (groupLabels.get(rawGroup) || rawGroup) : "";
          const label = displayGroup ? `${displayGroup} · ${cleanName}` : cleanName;
          const keywords = [rawGroup, displayGroup, op.name, op.path, method, op.description, op.groupDescription].filter(Boolean).join(" ");
          items.push({ group: t("palette.groupRequests"), method, label, hint: `${col.name} · ${op.path}`, keywords, run: () => selectOperation(col.id, op) });
          for (const v of (col.variants || []).filter((x) => x.operationKey === op.key)) {
            items.push({ group: t("palette.groupRequests"), method, label: `${label} › ${v.name}`, hint: col.name, keywords, run: () => selectVariant(col.id, op, v) });
          }
        }
      }
      for (const e of state.ws.environments || []) {
        if (e.name === state.activeEnv) continue;
        items.push({ group: t("palette.groupEnvs"), icon: "globe", label: t("palette.switchTo", { name: e.name }), keywords: "окружение env environment", run: () => setActiveEnv(e.name) });
      }
    }
    for (const w of state.ws?.workspaces || []) {
      if (w.active || w.missing) continue;
      items.push({ group: t("palette.groupWorkspaces"), icon: "folder", label: t("palette.switchTo", { name: w.name }), hint: shortWorkspacePath(w.path), keywords: "workspace рабочая папка", run: () => switchWorkspace(w) });
    }
    const cmd = (label, iconName, run, keywords = "", hint = "") => items.push({ group: t("palette.groupCommands"), icon: iconName, label, run, keywords, hint });
    if (hasWS) {
      if (state.currentReq) {
        cmd(t("palette.cmdSend"), "send", () => sendCurrentRequest(), "send run отправить", `${modKey}↵`);
        cmd(t("palette.cmdSave"), "check", () => saveCurrentRequest(false), "save сохранить", `${modKey}S`);
        if (operationHasBodySchema(state.currentReq._op)) {
          cmd(t("palette.cmdGenBody"), "sparkles", () => generateRequestBody({ includeDeprecated: false }), "generate body template contract сгенерировать тело контракт");
          cmd(t("palette.cmdGenBodyDep"), "sparkles", () => generateRequestBody({ includeDeprecated: true }), "generate body deprecated сгенерировать тело устаревшие");
        }
        if (state.lastResponse) cmd(t("palette.cmdFindResp"), "search", () => focusResponseSearch(), "find search response найти ответ", `${modKey}F`);
        if (state.dirty) cmd(t("palette.cmdRevert"), "refresh", () => revertChanges(), "revert discard отменить");
      }
      cmd(t("palette.cmdNewReq"), "plus", () => {
        const colId = state.activeColId || state.ws.collections?.[0]?.id;
        if (colId) createManualRequest(colId); else createCollection();
      }, "new request новый запрос");
      if (state.activeKind === "manual" && state.currentReq?.manualRequestId) {
        cmd(t("palette.cmdRenameReq"), "pencil", () => renameCurrentManualRequest(), "request rename переименовать запрос");
      }
      cmd(t("palette.cmdNewCol"), "layers", () => createCollection(), "new collection новая коллекция");
      const curCol = currentCollection();
      if (curCol) {
        cmd(t("palette.cmdRenameCol"), "pencil", () => renameCollection(curCol), "collection rename переименовать коллекцию");
      }
      if (state.activeEnv) {
        cmd(t("palette.cmdRenameEnv"), "pencil", () => renameEnvironment(state.activeEnv), "environment env rename переименовать окружение");
      }
      cmd(t("palette.cmdEnvs"), "globe", () => openSettings("envs"), "env variables secrets tls auth окружения секреты", `${modKey},`);
      cmd(t("palette.cmdSources"), "file-code", () => openSettings("sources"), "openapi swagger proto reflection источники");
      cmd(t("palette.cmdTrust"), "shield", () => openSettings("trust"), "trust доверенные");
      cmd(t("palette.cmdProxy"), "network", () => openSettings("proxy"), "proxy прокси");
      cmd(t("palette.cmdImport"), "download", () => runImportFlow(), "import импорт");
      cmd(t("palette.cmdExport"), "upload", () => openExportModal(), "export экспорт");
      cmd(t("palette.cmdToggleSidebar"), "sidebar", () => toggleSidebar(), "sidebar боковая панель", `${modKey}B`);
      cmd(t("palette.cmdToggleResp"), "panel-bottom", () => toggleResponsePane(), "response panel ответ панель скрыть показать", `${modKey}J`);
      const { allKeys, hasExpanded } = getTreeCollapseSummary();
      if (allKeys.length > 0) {
        cmd(
          hasExpanded ? t("palette.cmdCollapseAll") : t("palette.cmdExpandAll"),
          hasExpanded ? "chevrons-down-up" : "chevrons-up-down",
          () => toggleExpandAll(),
          "collapse expand tree свернуть развернуть",
        );
      }
      cmd(
        treeGroupMode === "path" ? t("palette.cmdGroupTags") : t("palette.cmdGroupPaths"),
        treeGroupMode === "path" ? "tag" : "folder-tree",
        () => setTreeGroupMode(treeGroupMode === "path" ? "tag" : "path"),
        "group tags paths группировка теги пути дерево",
      );
      for (const mode of TREE_LABEL_MODES) {
        if (mode === treeLabelMode) continue;
        cmd(
          t("palette.cmdTreeLabel", { label: getTreeLabelMeta(mode).label }),
          "file-text",
          () => setTreeLabelMode(mode),
          "label name path description подписи имя путь описание",
        );
      }
      cmd(t("palette.cmdCycleSort"), getTreeSortMeta(treeSort).icon, () => cycleTreeSort(), "sort alphabet сортировка алфавит");
      const curWS = activeWorkspaceInfo();
      if (curWS) {
        cmd(t("palette.cmdRenameWs"), "pencil", () => renameWorkspace(curWS), "workspace rename переименовать");
        cmd(t("palette.cmdDeleteWs"), "trash", () => deleteWorkspace(curWS), "workspace delete удалить");
      }
    }
    cmd(t("palette.cmdAppearance"), "sun-moon", () => openSettings("appearance"), "theme appearance dark light system language english russian тема оформление язык английский русский");
    for (const mode of THEME_MODES) {
      if (mode === themeMode) continue;
      const meta = getThemeMeta(mode);
      cmd(t("palette.cmdTheme", { label: meta.label }), meta.icon, () => setTheme(mode), "theme appearance dark light system тема оформление светлая тёмная темная системная");
    }
    for (const mode of LANGUAGE_MODES) {
      if (mode === getLanguagePref()) continue;
      const meta = getLanguageMeta(mode);
      cmd(t("palette.cmdLanguage", { label: meta.label }), "globe", () => setLanguage(mode), "language locale english russian system язык английский русский системный");
    }
    cmd(t("palette.cmdNewWs"), "plus", () => openCreateWorkspaceModal(), "workspace new create новый");
    cmd(t("palette.cmdOpenWs"), "folder", () => openWorkspace(), "workspace folder open открыть");
    cmd(t("palette.cmdOpenLog"), "terminal", () => callBridge("OpenLogDir").catch(() => {}), "log журнал");
    cmd(t("palette.cmdCheckUpdates"), "download", () => { openSettings("about"); checkForUpdates({ silent: false }); }, "update upgrade version release обновить обновление версия релиз");
    cmd(t("palette.cmdAbout"), "info", () => openSettings("about"), "about version build commit date о программе версия сборка коммит дата");
    return items;
  });
}

// ===========================================================================
// Layout: sidebar, splitter, tabs

function toggleSidebar() {
  const app = $("app");
  const next = !app.classList.contains("sidebar-collapsed");
  app.classList.toggle("sidebar-collapsed", next);
  $("btn-toggle-sidebar").classList.toggle("active", !next);
  savePrefs({ sidebarCollapsed: next });
}

function isResponseCollapsed() {
  return $("editor-view").classList.contains("resp-collapsed");
}

function setResponseCollapsed(nextCollapsed, { persist = true } = {}) {
  const next = Boolean(nextCollapsed);
  $("editor-view").classList.toggle("resp-collapsed", next);
  const btn = $("btn-toggle-resp");
  const shortcut = isMac ? "⌘J" : "Ctrl+J";
  const label = next ? t("response.showPane") : t("response.hidePane");
  btn.title = `${label} (${shortcut})`;
  btn.setAttribute("aria-label", label);
  btn.setAttribute("aria-expanded", next ? "false" : "true");
  if (persist) savePrefs({ responseCollapsed: next });
}

function toggleResponsePane() {
  setResponseCollapsed(!isResponseCollapsed());
}

function activateTab(group, name) {
  if (group === "req") {
    $("req-tabs").querySelectorAll(".tab").forEach((t) => t.classList.toggle("active", t.dataset.tab === name));
    document.querySelectorAll(".panels .tab-panel").forEach((p) => p.classList.toggle("active", p.id === "panel-" + name));
  } else {
    $("resp-tabs").querySelectorAll(".tab").forEach((t) => t.classList.toggle("active", t.dataset.rtab === name));
    document.querySelectorAll(".resp-body .rtab-panel").forEach((p) => p.classList.toggle("active", p.id === "rpanel-" + name));
    if (state.lastResponse && $("resp-json-search").value) runResponseSearch({ scroll: true });
  }
}

function initLayout() {
  const app = $("app");
  if (prefs.sidebarWidth) app.style.setProperty("--sidebar-w", `${prefs.sidebarWidth}px`);
  if (prefs.sidebarCollapsed) app.classList.add("sidebar-collapsed");
  $("btn-toggle-sidebar").classList.toggle("active", !prefs.sidebarCollapsed);
  if (prefs.responseHeight) $("response-pane").style.height = `${prefs.responseHeight}px`;
  setResponseCollapsed(Boolean(prefs.responseCollapsed), { persist: false });

  makeDraggable($("sidebar-resizer"), {
    onStart: () => ({ w: $("sidebar").getBoundingClientRect().width }),
    onMove: (dx, _dy, ctx) => {
      ctx.next = Math.round(Math.max(200, Math.min(520, ctx.w + dx)));
      app.style.setProperty("--sidebar-w", `${ctx.next}px`);
    },
    onEnd: (ctx) => { if (ctx.next) savePrefs({ sidebarWidth: ctx.next }); },
  });

  const respPane = $("response-pane");
  makeDraggable($("resp-splitter"), {
    onStart: () => ({ h: respPane.getBoundingClientRect().height }),
    onMove: (_dx, dy, ctx) => {
      if (isResponseCollapsed()) return;
      ctx.next = Math.round(Math.max(120, Math.min(window.innerHeight - 260, ctx.h - dy)));
      respPane.style.height = `${ctx.next}px`;
    },
    onEnd: (ctx) => { if (ctx.next) savePrefs({ responseHeight: ctx.next }); },
  });

  // Keyboard hints reflect the platform modifier key.
  if (!isMac) {
    $("kbd-palette").textContent = "Ctrl K";
    $("kbd-send").textContent = "Ctrl ↵";
    $("kbd-send-hint").textContent = "Ctrl";
  }
  applyShortcutLabels();
}

// ===========================================================================
// Event wiring

function initUI() {
  applyTheme(themeMode);
  applyLanguage(languageMode);
  darkMediaQuery?.addEventListener("change", () => {
    if (themeMode === "system") applyTheme("system");
  });
  hydrateIcons();
  applyStaticTranslations(document);
  initLayout();

  $("modal-close").addEventListener("click", closeModal);
  $("modal-backdrop").addEventListener("mousedown", (e) => { if (e.target === $("modal-backdrop")) closeModal(); });

  $("btn-open-ws").addEventListener("click", (ev) => openWorkspaceMenu(ev.currentTarget));
  $("btn-welcome-create").addEventListener("click", openCreateWorkspaceModal);
  $("btn-welcome-open").addEventListener("click", openWorkspace);
  $("btn-new-col").addEventListener("click", createCollection);
  $("btn-tree-sort").addEventListener("click", cycleTreeSort);
  $("btn-tree-toggle-all").addEventListener("click", toggleExpandAll);
  $("tree-group-mode").addEventListener("click", (e) => {
    const btn = e.target.closest("button[data-group]");
    if (btn) setTreeGroupMode(btn.dataset.group);
  });
  $("btn-tree-label").addEventListener("click", (ev) => openTreeLabelMenu(ev.currentTarget));
  $("tree-container").addEventListener("keydown", handleTreeKeydown);
  $("req-description").addEventListener("click", () => $("req-description").classList.toggle("expanded"));
  $("btn-rename-req").addEventListener("click", renameCurrentManualRequest);
  $("btn-toggle-sidebar").addEventListener("click", toggleSidebar);
  $("btn-palette").addEventListener("click", openCommandPalette);
  $("btn-settings").addEventListener("click", () => openSettings());
  $("btn-update-pill").addEventListener("click", () => openSettings("about"));
  $("btn-update-banner-details").addEventListener("click", () => openSettings("about"));
  $("btn-update-banner-action").addEventListener("click", () => {
    if (state.updateStatus?.canAutoInstall) startInstallUpdate();
    else openUpdateReleasePage();
  });
  $("btn-update-banner-dismiss").addEventListener("click", () => {
    const ver = state.updateStatus?.latestVersion || "";
    prefs.dismissedUpdateVersion = ver;
    savePrefs({ dismissedUpdateVersion: ver });
    renderUpdateNotifications();
  });
  $("btn-more").addEventListener("click", (ev) => openMenu(ev.currentTarget, [
    { label: t("menu.importJson"), icon: "download", onClick: runImportFlow },
    { label: t("menu.exportJson"), icon: "upload", onClick: () => openExportModal() },
    "sep",
    { label: t("menu.newWorkspace"), icon: "plus", onClick: openCreateWorkspaceModal },
    { label: t("menu.openExistingFolder"), icon: "folder", onClick: openWorkspace },
    state.ws?.workspaceDir ? { label: t("menu.openWorkspaceFolder"), icon: "external-link", onClick: () => callBridge("OpenActiveWorkspaceDir").catch(() => {}) } : null,
    "sep",
    { label: t("menu.workspacesDir"), icon: "folder", onClick: () => callBridge("OpenWorkspacesDir").catch(() => {}) },
    { label: t("menu.openLogDir"), icon: "terminal", onClick: () => callBridge("OpenLogDir").catch(() => {}) },
    { label: t("menu.openConfigDir"), icon: "external-link", onClick: () => callBridge("OpenConfigDir").catch(() => {}) },
    "sep",
    { label: t("menu.checkUpdates"), icon: "download", onClick: () => { openSettings("about"); checkForUpdates({ silent: false }); } },
    { label: t("menu.about"), icon: "info", onClick: () => openSettings("about") },
  ], { align: "end" }));

  $("tree-search").addEventListener("input", () => renderTree());
  $("tree-search").addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      if (e.target.value) { e.target.value = ""; renderTree(); }
      else e.target.blur();
    } else if (e.key === "ArrowDown") {
      const firstRow = $("tree-container").querySelector(".tree-row");
      if (firstRow) { e.preventDefault(); focusTreeRow(firstRow); }
    } else if (e.key === "Enter" && e.target.value.trim()) {
      const firstLeaf = $("tree-container").querySelector(".tree-row:not([data-collapse-key])");
      if (firstLeaf) { e.preventDefault(); firstLeaf.click(); }
    }
  });

  $("env-select").addEventListener("change", (e) => {
    const v = e.target.value;
    if (v === "__rename__") {
      e.target.value = state.activeEnv;
      renameEnvironment(state.activeEnv);
      return;
    }
    if (v === "__manage__") {
      e.target.value = state.activeEnv;
      openSettings("envs");
      return;
    }
    setActiveEnv(v);
  });

  // Request editors
  $("req-method").addEventListener("change", (e) => {
    e.target.dataset.method = e.target.value;
    if (state.currentReq) { state.currentReq.method = e.target.value; setDirty(true); }
  });
  $("req-url").addEventListener("input", (e) => { if (state.currentReq) { state.currentReq.url = e.target.value; setDirty(true); } });
  $("req-url").addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.metaKey && !e.ctrlKey) { e.preventDefault(); sendCurrentRequest(); } });
  $("req-auth-select").addEventListener("change", (e) => { if (state.currentReq) { state.currentReq.authProfileId = e.target.value; setDirty(true); } });

  const body = $("req-body");
  bodyEditor = createBodyEditor({
    shell: $("body-editor-shell"),
    gutter: $("req-body-gutter"),
    highlight: $("req-body-highlight"),
    textarea: body,
    schemaBar: $("body-schema-bar"),
    summaryEl: $("body-diag-summary"),
    onChange: (nextVal) => {
      if (state.currentReq) {
        state.currentReq.body = nextVal;
        setDirty(true);
      }
    },
  });
  body.addEventListener("input", (e) => {
    if (state.currentReq) {
      state.currentReq.body = e.target.value;
      setDirty(true);
      validateBodyPreview();
    }
  });
  body.addEventListener("keydown", (e) => {
    if (e.defaultPrevented) return;
    if (e.key === "Tab" && !e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey) {
      e.preventDefault();
      body.setRangeText("  ", body.selectionStart, body.selectionEnd, "end");
      body.dispatchEvent(new Event("input"));
    }
  });

  $("body-mode").addEventListener("click", (e) => {
    const btn = e.target.closest("button[data-mode]");
    if (!btn || btn.disabled || !state.currentReq) return;
    state.currentReq.bodyMode = btn.dataset.mode;
    setBodyMode(btn.dataset.mode, state.currentReq.protocol === "grpc");
    updateBodyModeVisibility();
    validateBodyPreview();
    setDirty(true);
  });

  $("btn-pick-binary").addEventListener("click", async () => {
    if (!state.currentReq) return;
    try {
      const sel = await callBridge("PickFileBinding", t("body.pickBinaryTitle"));
      if (sel.canceled) return;
      state.currentReq.binaryBindingId = sel.bindingId;
      $("binary-file-label").textContent = sel.displayName;
      setDirty(true);
    } catch (e) { showToast(t("toast.filePickError", { error: errMsg(e) }), "error"); }
  });

  $("btn-generate-body").addEventListener("click", () => generateRequestBody({ includeDeprecated: false }));
  $("btn-generate-body-menu").addEventListener("click", (ev) => {
    const op = state.currentReq?._op;
    if (!operationHasBodySchema(op)) return;
    const depCount = (op.deprecatedFields || []).length;
    openMenu(ev.currentTarget, [
      {
        label: t("body.generateNoDep"),
        icon: "sparkles",
        onClick: () => generateRequestBody({ includeDeprecated: false }),
      },
      {
        label: depCount > 0 ? t("body.generateWithDepCount", { count: depCount }) : t("body.generateWithDep"),
        icon: "alert",
        onClick: () => generateRequestBody({ includeDeprecated: true }),
      },
    ], { align: "end" });
  });

  $("btn-format-json").addEventListener("click", () => {
    try {
      const parsed = JSON.parse(body.value);
      const formatted = JSON.stringify(parsed, null, 2);
      body.value = formatted;
      if (state.currentReq) { state.currentReq.body = formatted; setDirty(true); }
      validateBodyPreview();
    } catch (e) {
      showToast(t("toast.formatError"), "error");
    }
  });
  $("btn-copy-body").addEventListener("click", () => {
    navigator.clipboard?.writeText(body.value || "");
    showToast(t("toast.bodyCopied"));
  });

  $("btn-send").addEventListener("click", () => sendCurrentRequest());
  $("btn-send-anyway").addEventListener("click", () => sendCurrentRequest({ sendAnyway: true }));
  $("btn-mark-reviewed").addEventListener("click", () => saveCurrentRequest(false));
  $("btn-cancel").addEventListener("click", () => {
    if (state.inFlightCallId) callBridge("CancelRequest", state.inFlightCallId).catch(() => {});
  });
  $("btn-save").addEventListener("click", () => saveCurrentRequest(false));
  $("btn-save-menu").addEventListener("click", (ev) => {
    const req = state.currentReq;
    openMenu(ev.currentTarget, [
      { label: t("common.save"), icon: "check", kbd: `${modKey}S`, onClick: () => saveCurrentRequest(false) },
      state.activeKind === "manual" && req?.manualRequestId
        ? { label: t("common.rename"), icon: "pencil", onClick: () => renameCurrentManualRequest() }
        : null,
      req?.operationKey
        ? (req.variantId ? { label: t("editor.saveAsNewVariant"), icon: "plus", onClick: () => saveCurrentRequest(true) } : null)
        : (req?.manualRequestId ? { label: t("editor.saveAsCopy"), icon: "copy", onClick: () => saveCurrentRequest(true) } : null),
      state.dirty ? "sep" : null,
      state.dirty ? { label: t("editor.revertChanges"), icon: "refresh", onClick: revertChanges } : null,
    ], { align: "end" });
  });
  $("btn-refresh-token").addEventListener("click", async () => {
    if (!state.activeEnv) { showToast(t("toast.selectEnvFirst"), "info"); return; }
    const colId = state.currentReq?.collectionId || state.activeColId || "";
    await refreshAuthTokenWithTrust(state.activeEnv, colId, state.currentReq?.authProfileId || "", false);
  });

  // Response actions
  $("btn-toggle-resp").addEventListener("click", toggleResponsePane);
  const respSearchInput = $("resp-json-search");
  respSearchInput.addEventListener("input", () => scheduleResponseSearch());
  respSearchInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.metaKey && !e.ctrlKey && !e.altKey) {
      e.preventDefault();
      stepResponseSearch(e.shiftKey ? -1 : 1);
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      if (respSearchInput.value) {
        respSearchInput.value = "";
        runResponseSearch({ scroll: false });
      } else {
        respSearchInput.blur();
      }
    }
  });
  $("btn-resp-search-prev").addEventListener("click", () => stepResponseSearch(-1));
  $("btn-resp-search-next").addEventListener("click", () => stepResponseSearch(1));
  $("btn-resp-search-clear").addEventListener("click", () => {
    respSearchInput.value = "";
    runResponseSearch({ scroll: false });
    respSearchInput.focus();
  });
  $("btn-copy-resp").addEventListener("click", () => {
    const resp = state.lastResponse;
    const txt = resp?.formattedJson || resp?.rawBody || resp?.hexPreview || normalizeGRPCErrorDetails(resp).map((d) => d.json).filter(Boolean).join("\n\n") || "";
    navigator.clipboard?.writeText(txt);
    showToast(t("toast.responseCopied"));
  });
  $("btn-save-resp").addEventListener("click", async () => {
    const resp = state.lastResponse;
    const txt = resp?.rawBody || resp?.formattedJson || resp?.hexPreview || normalizeGRPCErrorDetails(resp).map((d) => d.json).filter(Boolean).join("\n\n") || "";
    if (!txt) return;
    try {
      const saved = await callBridge("SaveResponseBodyWithDialog", resp?.isJson ? "response.json" : "response.txt", txt);
      if (saved) showToast(t("toast.responseSaved"));
    } catch (e) { showToast(t("toast.saveError", { error: errMsg(e) }), "error"); }
  });
  $("btn-follow-redirect").addEventListener("click", () => {
    if (!state.lastResponse?.redirectLocation || !state.currentReq) return;
    try {
      const next = new URL(state.lastResponse.redirectLocation, state.lastResponse.resolvedTarget || undefined).toString();
      state.currentReq.url = next;
      $("req-url").value = next;
      setDirty(true);
      sendCurrentRequest();
    } catch (e) { showToast(t("toast.invalidRedirect"), "error"); }
  });

  // Tabs
  $("req-tabs").addEventListener("click", (e) => {
    const btn = e.target.closest(".tab");
    if (btn) activateTab("req", btn.dataset.tab);
  });
  $("resp-tabs").addEventListener("click", (e) => {
    const btn = e.target.closest(".tab");
    if (!btn) return;
    if (isResponseCollapsed()) setResponseCollapsed(false);
    activateTab("resp", btn.dataset.rtab);
  });

  // Global keyboard shortcuts
  window.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      if (bodyEditor?.closeAutocomplete() || closeMenu() || closePalette()) { e.preventDefault(); return; }
      if (isModalOpen()) { e.preventDefault(); closeModal(); }
      return;
    }
    if (e.key === "F3" && !e.metaKey && !e.ctrlKey && !e.altKey) {
      if (!isModalOpen() && state.lastResponse && $("resp-json-search").value) {
        e.preventDefault();
        stepResponseSearch(e.shiftKey ? -1 : 1);
      }
      return;
    }
    if (!(e.metaKey || e.ctrlKey) || e.altKey) return;
    const k = e.key.toLowerCase();
    if (k === "k") {
      e.preventDefault();
      openCommandPalette();
    } else if (k === "f") {
      if (!isModalOpen() && focusResponseSearch()) e.preventDefault();
    } else if (k === "g") {
      if (!isModalOpen() && state.lastResponse && $("resp-json-search").value) {
        e.preventDefault();
        stepResponseSearch(e.shiftKey ? -1 : 1);
      }
    } else if (e.key === "Enter") {
      e.preventDefault();
      if (!isModalOpen()) sendCurrentRequest();
    } else if (k === "s") {
      e.preventDefault();
      if (!isModalOpen()) saveCurrentRequest(false);
    } else if (k === "b") {
      e.preventDefault();
      toggleSidebar();
    } else if (k === "j") {
      if (!isModalOpen() && state.ws?.workspaceDir) {
        e.preventDefault();
        toggleResponsePane();
      }
    } else if (e.key === ",") {
      e.preventDefault();
      if (!isModalOpen()) openSettings();
    }
  });

  // Wails backend events
  onEvent("workspace:opened", (ws) => applyWorkspaceState(ws, { reset: true }));
  onEvent("menu:create-workspace", () => openCreateWorkspaceModal());
  onEvent("menu:import", () => runImportFlow());
  onEvent("menu:export", () => openExportModal());
  onEvent("menu:check-updates", () => { openSettings("about"); checkForUpdates({ silent: false }); });
  onEvent("menu:about", () => openSettings("about"));
  onEvent("update:status", (st) => applyUpdateStatus(st));
  onEvent("source:synced", async () => { showToast(t("toast.contractUpdated")); await refreshState(); });
  onEvent("source:sync-error", async (p) => { showToast(t("toast.contractUpdateError", { error: p?.error || "" }), "error"); await refreshState(); });
  onEvent("workspace:external-change", () => {
    if (!state.dirty) {
      refreshState();
      showToast(t("events.externalUpdated"), "info");
      return;
    }
    openModal(t("events.externalTitle"),
      el("p", { text: t("events.externalMsg") }),
      [
        el("button", { class: "btn", text: t("events.keepMine"), onclick: closeModal }),
        el("button", {
          class: "btn btn-primary", text: t("events.reloadDisk"),
          onclick: async () => { closeModal(); resetSelection(); await refreshState(); },
        }),
      ],
    );
  });
  onEvent("app:confirm-close", () => {
    openModal(t("events.confirmCloseTitle"),
      el("p", { text: t("events.confirmCloseMsg") }),
      [
        el("button", { class: "btn", text: t("events.goBack"), onclick: closeModal }),
        el("button", {
          class: "btn btn-ghost-danger", text: t("events.dontSave"),
          onclick: () => callBridge("ConfirmForceClose"),
        }),
        el("button", {
          class: "btn btn-primary", text: t("events.saveAndQuit"),
          onclick: async () => {
            closeModal();
            await saveCurrentRequest(false);
            if (!state.dirty) callBridge("ConfirmForceClose");
          },
        }),
      ],
    );
  });

  updateTreeControls();
  clearResponse();
  notifyRuntimeReady();
  loadBuildInfo();
  loadUpdateStatus();
  refreshState();
}

initUI();
