// Zero-dependency Wails v3.1.0 runtime bridge for Zond.
const BRIDGE_PREFIX = "github.com/zond-app/zond/internal/desktop.Bridge.";
const CLIENT_ID = "zond-" + Math.random().toString(36).slice(2, 10);
let callSeq = 0;

/**
 * Calls a bound Go method on internal/desktop.Bridge over Wails v3 /wails/runtime.
 * @param {string} method
 * @param {...any} args
 * @returns {Promise<any>}
 */
export async function callBridge(method, ...args) {
  const callId = `${CLIENT_ID}-${++callSeq}`;
  const payload = {
    object: 0, // Call
    method: 0, // CallBinding
    args: {
      "call-id": callId,
      methodName: BRIDGE_PREFIX + method,
      args,
    },
  };

  const resp = await fetch("/wails/runtime", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "x-wails-client-id": CLIENT_ID,
      "x-wails-window-name": "main",
    },
    body: JSON.stringify(payload),
  });

  const ct = resp.headers.get("Content-Type") || "";
  if (!resp.ok) {
    if (ct.includes("application/json")) {
      const errObj = await resp.json();
      throw new Error(errObj.message || "RPC error");
    }
    throw new Error(await resp.text());
  }
  if (ct.includes("application/json")) {
    return resp.json();
  }
  return resp.text();
}

const listeners = new Map();

/**
 * Registers a listener for Wails custom events emitted from Go.
 */
export function onEvent(name, handler) {
  if (!listeners.has(name)) {
    listeners.set(name, new Set());
  }
  listeners.get(name).add(handler);
  return () => listeners.get(name)?.delete(handler);
}

// Hook into Wails v3 event dispatch callback.
window._wails = window._wails || {};
const prevDispatch = window._wails.dispatchWailsEvent;
window._wails.dispatchWailsEvent = function (event) {
  if (typeof prevDispatch === "function") {
    try { prevDispatch(event); } catch (_) { /* ignore */ }
  }
  if (!event || !event.name) return;
  const set = listeners.get(event.name);
  if (!set) return;
  const data = Array.isArray(event.data) ? event.data[0] : event.data;
  for (const fn of set) {
    try { fn(data); } catch (_) { /* ignore */ }
  }
};

let runtimeReadySent = false;

/**
 * Signals Wails v3 that the frontend event dispatcher is ready so buffered and
 * subsequent Go -> JS events (DispatchWailsEvent / ExecJS) are delivered.
 */
export function notifyRuntimeReady() {
  if (runtimeReadySent) return;
  const sendReady = () => {
    try {
      if (window.chrome?.webview?.postMessage) {
        window.chrome.webview.postMessage("wails:runtime:ready");
        return true;
      }
      if (window.webkit?.messageHandlers?.external?.postMessage) {
        window.webkit.messageHandlers.external.postMessage("wails:runtime:ready");
        return true;
      }
      if (typeof window._wails?.invoke === "function") {
        window._wails.invoke("wails:runtime:ready");
        return true;
      }
    } catch (_) { /* ignore */ }
    return false;
  };
  if (sendReady()) {
    runtimeReadySent = true;
    return;
  }
  window.addEventListener("wails:runtime-config-ready", () => {
    if (!runtimeReadySent && sendReady()) {
      runtimeReadySent = true;
    }
  }, { once: true });
}
