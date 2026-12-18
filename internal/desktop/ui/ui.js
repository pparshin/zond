// Generic UI primitives: DOM builder, modal, confirm/prompt dialogs, dropdown menu,
// toasts and command palette. Everything is built with DOM APIs + textContent (no HTML parsing).

import { icon } from "./icons.js";
import { t } from "./i18n.js";

export const $ = (id) => document.getElementById(id);

export const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
export const modKey = isMac ? "⌘" : "Ctrl";

/**
 * Tiny hyperscript helper.
 * props: class, text, data (dataset object), on<event> handlers, boolean attrs (true/false), other attrs.
 */
export function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else if (k === "text") node.textContent = v;
    else if (k === "data") Object.assign(node.dataset, v);
    else if (k === "value") node.value = v;
    else if (k === "checked") node.checked = !!v;
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v === true ? "" : String(v));
  }
  appendChildren(node, children);
  return node;
}

function appendChildren(node, children) {
  for (const ch of children) {
    if (ch === null || ch === undefined || ch === false) continue;
    if (Array.isArray(ch)) appendChildren(node, ch);
    else node.appendChild(typeof ch === "string" ? document.createTextNode(ch) : ch);
  }
}

/** Button with optional leading icon. */
export function button(label, { cls = "btn", iconName, title, onClick, iconSize = 14 } = {}) {
  return el("button", { class: cls, title, onclick: onClick }, iconName ? icon(iconName, iconSize) : null, label || null);
}

export function iconButton(iconName, title, onClick, cls = "icon-btn sm", size = 14) {
  return el("button", { class: cls, title, "aria-label": title, onclick: onClick }, icon(iconName, size));
}

export function formatBytes(n) {
  const v = Number(n || 0);
  if (v < 1024) return t("units.bytes", { n: v });
  if (v < 1024 * 1024) return t("units.kb", { n: (v / 1024).toFixed(v < 10 * 1024 ? 1 : 0) });
  return t("units.mb", { n: (v / 1024 / 1024).toFixed(1) });
}

export function formatDuration(ms) {
  const v = Number(ms || 0);
  if (v < 1000) return t("units.ms", { n: v });
  return t("units.sec", { n: (v / 1000).toFixed(v < 10000 ? 2 : 1) });
}

// ---------------------------------------------------------------------------
// Toasts

const ERROR_HINT = /^(Ошибка|Не удалось|Невозможно|Reflection:|Некорректн|Error|Failed|Cannot|Unable|Invalid|Delete error|Save error|Send error|Export error|Import error|Rename error|Copy error|Sync error|File selection error|Folder selection error|Contract update error|Reflection error)/;

/**
 * @param {string} msg
 * @param {"ok"|"error"|"info"} [kind] inferred from message when omitted
 */
export function showToast(msg, kind) {
  const k = kind || (ERROR_HINT.test(msg) ? "error" : "ok");
  const host = $("toasts");
  const iconName = k === "error" ? "alert-circle" : k === "ok" ? "check-circle" : "info";
  const node = el("div", { class: `toast ${k}`, role: k === "error" ? "alert" : "status" }, icon(iconName, 16), el("span", { text: msg }));
  host.appendChild(node);
  while (host.children.length > 4) host.firstChild.remove();
  const ttl = k === "error" ? 6000 : 3200;
  const dismiss = () => {
    node.classList.add("leaving");
    setTimeout(() => node.remove(), 200);
  };
  const t = setTimeout(dismiss, ttl);
  node.addEventListener("click", () => { clearTimeout(t); dismiss(); });
}

// ---------------------------------------------------------------------------
// Modal

let modalOnClose = null;

/**
 * Opens the shared modal.
 * @param {string} title
 * @param {Node} bodyNode
 * @param {HTMLElement[]} footerButtons
 * @param {{size?: "sm"|"md"|"lg", onClose?: () => void, focus?: HTMLElement}} [opts]
 */
export function openModal(title, bodyNode, footerButtons = [], opts = {}) {
  closeMenu();
  if (modalOnClose) {
    const prev = modalOnClose;
    modalOnClose = null;
    prev();
  }
  $("modal").className = "modal" + (opts.size && opts.size !== "sm" ? ` size-${opts.size}` : "");
  $("modal-title").textContent = title || "";
  const body = $("modal-body");
  body.textContent = "";
  body.appendChild(bodyNode);
  const footer = $("modal-footer");
  footer.textContent = "";
  for (const btn of footerButtons) footer.appendChild(btn);
  modalOnClose = opts.onClose || null;
  $("modal-backdrop").classList.remove("hidden");
  requestAnimationFrame(() => {
    const target = opts.focus || body.querySelector("input:not([type=checkbox]), textarea, select") || footer.querySelector(".btn-primary");
    target?.focus();
    if (target instanceof HTMLInputElement && target.type === "text") target.select();
  });
}

export function closeModal() {
  $("modal-backdrop").classList.add("hidden");
  const cb = modalOnClose;
  modalOnClose = null;
  if (cb) cb();
}

export function isModalOpen() {
  return !$("modal-backdrop").classList.contains("hidden");
}

/** @returns {Promise<boolean>} */
export function confirmDialog({ title, message, confirmText = t("common.confirm"), cancelText = t("common.cancel"), danger = false }) {
  return new Promise((resolve) => {
    let done = false;
    const finish = (v) => { if (!done) { done = true; resolve(v); } };
    const ok = el("button", { class: danger ? "btn btn-danger" : "btn btn-primary", text: confirmText, onclick: () => { finish(true); closeModal(); } });
    const body = typeof message === "string" ? el("p", { text: message }) : message;
    openModal(title, body, [el("button", { class: "btn", text: cancelText, onclick: () => closeModal() }), ok], {
      onClose: () => finish(false),
      focus: ok,
    });
  });
}

/** @returns {Promise<string|null>} */
export function promptDialog({ title, label, value = "", placeholder = "", confirmText = t("common.save"), hint }) {
  return new Promise((resolve) => {
    let done = false;
    const finish = (v) => { if (!done) { done = true; resolve(v); } };
    const input = el("input", { type: "text", class: "input", value, placeholder, spellcheck: "false" });
    const submit = () => { finish(input.value.trim()); closeModal(); };
    input.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); submit(); } });
    const body = el("div", { class: "form-field" },
      label ? el("label", { text: label }) : null,
      input,
      hint ? el("span", { class: "hint", text: hint }) : null,
    );
    openModal(title, body, [
      el("button", { class: "btn", text: t("common.cancel"), onclick: () => closeModal() }),
      el("button", { class: "btn btn-primary", text: confirmText, onclick: submit }),
    ], { onClose: () => finish(null), focus: input });
  });
}

// ---------------------------------------------------------------------------
// Dropdown menu

let activeMenu = null;

/**
 * Opens a dropdown menu anchored to an element.
 * @param {HTMLElement} anchor
 * @param {Array<{label: string, icon?: string, kbd?: string, danger?: boolean, onClick: () => void} | "sep">} items
 */
export function openMenu(anchor, items, { align = "start" } = {}) {
  const wasSame = activeMenu?.anchor === anchor;
  closeMenu();
  if (wasSame) return;
  const menu = el("div", { class: "menu", role: "menu" });
  for (const it of items) {
    if (!it) continue;
    if (it === "sep") { menu.appendChild(el("div", { class: "menu-sep" })); continue; }
    if (it.heading) { menu.appendChild(el("div", { class: "menu-heading", text: it.heading })); continue; }
    const lead = it.checked !== undefined
      ? (it.checked ? icon("check", 14) : el("span", { class: "menu-check-spacer", "aria-hidden": "true" }))
      : (it.icon ? icon(it.icon, 15) : null);
    menu.appendChild(el("button", {
      class: "menu-item" + (it.danger ? " danger" : "") + (it.checked ? " is-checked" : ""),
      role: it.checked !== undefined ? "menuitemradio" : "menuitem",
      "aria-checked": it.checked !== undefined ? String(!!it.checked) : undefined,
      onclick: () => { closeMenu(); it.onClick(); },
    }, lead, el("span", { text: it.label }), it.kbd ? el("kbd", { text: it.kbd }) : null));
  }
  mountPopover(anchor, menu, { align });
  menu.querySelector(".menu-item")?.focus();
  menu.addEventListener("keydown", (e) => {
    const list = [...menu.querySelectorAll(".menu-item")];
    const idx = list.indexOf(document.activeElement);
    if (e.key === "ArrowDown") { e.preventDefault(); list[(idx + 1) % list.length]?.focus(); }
    if (e.key === "ArrowUp") { e.preventDefault(); list[(idx - 1 + list.length) % list.length]?.focus(); }
  });
}

/**
 * Opens a custom popover anchored to an element, integrated with closeMenu() dismissal.
 * @param {HTMLElement} anchor
 * @param {HTMLElement} panel
 */
export function openPopover(anchor, panel, { align = "start" } = {}) {
  const wasSame = activeMenu?.anchor === anchor;
  closeMenu();
  if (wasSame) return;
  mountPopover(anchor, panel, { align });
}

function mountPopover(anchor, menu, { align = "start" } = {}) {
  document.body.appendChild(menu);
  // Keep hover-only row actions visible while the menu is open (and measurable right now).
  anchor.closest(".tree-row")?.classList.add("menu-open");
  const r = anchor.getBoundingClientRect();
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  let left = align === "end" ? r.right - mw : r.left;
  left = Math.max(8, Math.min(left, window.innerWidth - mw - 8));
  let top = r.bottom + 4;
  if (top + mh > window.innerHeight - 8) top = Math.max(8, r.top - mh - 4);
  menu.style.left = `${left}px`;
  menu.style.top = `${top}px`;
  activeMenu = { menu, anchor };
}

export function closeMenu() {
  if (!activeMenu) return false;
  activeMenu.anchor.closest(".tree-row")?.classList.remove("menu-open");
  activeMenu.menu.remove();
  activeMenu = null;
  return true;
}

document.addEventListener("mousedown", (e) => {
  if (activeMenu && !activeMenu.menu.contains(e.target) && !activeMenu.anchor.contains(e.target)) closeMenu();
}, true);
window.addEventListener("resize", () => closeMenu());
window.addEventListener("blur", () => closeMenu());

// ---------------------------------------------------------------------------
// Command palette

let paletteEl = null;

/**
 * Item: { group, label, hint?, icon?, method?, keywords?, run: () => void }
 * @param {() => Array<object>} getItems
 */
export function openPalette(getItems, { placeholder = t("topbar.searchPrompt") } = {}) {
  if (paletteEl) { closePalette(); return; }
  closeMenu();
  const all = getItems();
  const input = el("input", { class: "palette-input", placeholder, spellcheck: "false", autocomplete: "off" });
  const list = el("div", { class: "palette-list", role: "listbox" });
  let filtered = [];
  let sel = 0;

  const render = () => {
    const q = input.value.trim().toLowerCase();
    const tokens = q.split(/\s+/).filter(Boolean);
    filtered = all
      .map((it) => {
        const hay = `${it.label} ${it.hint || ""} ${it.keywords || ""} ${it.group || ""}`.toLowerCase();
        if (!tokens.every((t) => hay.includes(t))) return null;
        const pos = tokens.length ? it.label.toLowerCase().indexOf(tokens[0]) : 0;
        return { it, score: pos === -1 ? 1000 : pos };
      })
      .filter(Boolean)
      .sort((a, b) => (tokens.length ? a.score - b.score : 0))
      .slice(0, 80)
      .map((x) => x.it);
    if (tokens.length) {
      // keep groups contiguous while preserving rank order inside them
      const order = [];
      for (const it of filtered) if (!order.includes(it.group)) order.push(it.group);
      filtered.sort((a, b) => order.indexOf(a.group) - order.indexOf(b.group));
    }
    sel = Math.min(sel, Math.max(0, filtered.length - 1));
    list.textContent = "";
    if (filtered.length === 0) {
      list.appendChild(el("div", { class: "palette-empty", text: t("palette.empty") }));
      return;
    }
    let lastGroup = null;
    filtered.forEach((it, idx) => {
      if (it.group !== lastGroup) {
        list.appendChild(el("div", { class: "palette-group", text: it.group }));
        lastGroup = it.group;
      }
      const row = el("div", {
        class: "palette-item" + (idx === sel ? " selected" : ""),
        role: "option",
        onmousemove: () => { if (sel !== idx) { sel = idx; highlight(); } },
        onclick: () => choose(idx),
      },
        it.method ? el("span", { class: "method", data: { method: it.method }, text: it.method === "GRPC" ? "gRPC" : it.method })
          : icon(it.icon || "arrow-right", 15),
        el("span", { class: "palette-label", text: it.label }),
        it.hint ? el("span", { class: "palette-hint", text: it.hint }) : null,
      );
      list.appendChild(row);
    });
  };

  const highlight = () => {
    const rows = list.querySelectorAll(".palette-item");
    rows.forEach((r, i) => r.classList.toggle("selected", i === sel));
    rows[sel]?.scrollIntoView({ block: "nearest" });
  };

  const choose = (idx) => {
    const it = filtered[idx];
    if (!it) return;
    closePalette();
    it.run();
  };

  input.addEventListener("input", () => { sel = 0; render(); });
  input.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown") { e.preventDefault(); sel = Math.min(sel + 1, filtered.length - 1); highlight(); }
    else if (e.key === "ArrowUp") { e.preventDefault(); sel = Math.max(sel - 1, 0); highlight(); }
    else if (e.key === "Enter") { e.preventDefault(); choose(sel); }
    else if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closePalette(); }
  });

  const box = el("div", { class: "palette", role: "dialog", "aria-label": t("palette.aria") },
    el("div", { class: "palette-input-wrap" }, icon("search", 18), input),
    list,
    el("div", { class: "palette-foot" },
      el("span", {}, el("kbd", { text: "↑" }), el("kbd", { text: "↓" }), t("palette.footSelect")),
      el("span", {}, el("kbd", { text: "↵" }), t("palette.footOpen")),
      el("span", {}, el("kbd", { text: "Esc" }), t("palette.footClose")),
    ),
  );
  paletteEl = el("div", { class: "palette-backdrop", onmousedown: (e) => { if (e.target === paletteEl) closePalette(); } }, box);
  document.body.appendChild(paletteEl);
  render();
  input.focus();
}

export function closePalette() {
  if (!paletteEl) return false;
  paletteEl.remove();
  paletteEl = null;
  return true;
}

// ---------------------------------------------------------------------------
// Persistent UI preferences (layout only — never secrets or request data)

const PREFS_KEY = "zond.ui.v1";

export function loadPrefs() {
  try {
    return JSON.parse(localStorage.getItem(PREFS_KEY) || "{}") || {};
  } catch (_) {
    return {};
  }
}

export function savePrefs(patch) {
  try {
    const next = { ...loadPrefs(), ...patch };
    localStorage.setItem(PREFS_KEY, JSON.stringify(next));
  } catch (_) { /* storage unavailable: layout prefs are best-effort */ }
}

/** Drag helper for splitters. onMove receives (dx, dy) relative to drag start. */
export function makeDraggable(handle, { onStart, onMove, onEnd }) {
  handle.addEventListener("mousedown", (start) => {
    start.preventDefault();
    const ctx = onStart?.() ?? {};
    handle.classList.add("dragging");
    document.body.style.cursor = getComputedStyle(handle).cursor;
    const move = (ev) => onMove(ev.clientX - start.clientX, ev.clientY - start.clientY, ctx);
    const up = () => {
      handle.classList.remove("dragging");
      document.body.style.cursor = "";
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      onEnd?.(ctx);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  });
}
