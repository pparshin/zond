// Synchronous pre-paint theme bootstrap (same-origin external script for strict CSP).
(function () {
  var pref = "system";
  try {
    var prefs = JSON.parse(localStorage.getItem("zond.ui.v1") || "{}") || {};
    if (prefs.theme === "light" || prefs.theme === "dark" || prefs.theme === "system") {
      pref = prefs.theme;
    }
  } catch (_) {
    // Storage unavailable; fall back to system preference.
  }
  var isDark = pref === "dark" || (
    pref === "system" &&
    typeof window.matchMedia === "function" &&
    window.matchMedia("(prefers-color-scheme: dark)").matches
  );
  var resolved = isDark ? "dark" : "light";
  document.documentElement.dataset.theme = resolved;
  var meta = document.querySelector('meta[name="color-scheme"]');
  if (meta) meta.setAttribute("content", resolved);
})();
