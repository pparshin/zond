// Structured renderer for gRPC google.rpc.Status errors and details.
// Supports all 10 standard google.rpc.* error detail messages (AIP-193),
// custom decoded protobuf messages, and wire-decoded unknown detail fallbacks.
// All DOM nodes are built via el() / textContent (strict CSP, zero HTML parsing).

import { el, iconButton } from "./ui.js";
import { renderJSONView } from "./jsonview.js";
import { t } from "./i18n.js";

const DETAIL_TITLE_KEYS = {
  "google.rpc.ErrorInfo": "grpcError.google.rpc.ErrorInfo",
  "google.rpc.BadRequest": "grpcError.google.rpc.BadRequest",
  "google.rpc.PreconditionFailure": "grpcError.google.rpc.PreconditionFailure",
  "google.rpc.QuotaFailure": "grpcError.google.rpc.QuotaFailure",
  "google.rpc.RetryInfo": "grpcError.google.rpc.RetryInfo",
  "google.rpc.DebugInfo": "grpcError.google.rpc.DebugInfo",
  "google.rpc.RequestInfo": "grpcError.google.rpc.RequestInfo",
  "google.rpc.ResourceInfo": "grpcError.google.rpc.ResourceInfo",
  "google.rpc.Help": "grpcError.google.rpc.Help",
  "google.rpc.LocalizedMessage": "grpcError.google.rpc.LocalizedMessage",
  "google.rpc.Status": "grpcError.google.rpc.Status",
};

function shortTypeName(typeURL) {
  if (!typeURL) return "";
  const idx = typeURL.lastIndexOf("/");
  return idx >= 0 ? typeURL.slice(idx + 1) : typeURL;
}

function shortMessageName(typeName) {
  if (!typeName) return t("grpcError.defaultDetailTitle");
  const idx = typeName.lastIndexOf(".");
  return idx >= 0 ? typeName.slice(idx + 1) : typeName;
}

function tryParseJSON(text) {
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch (_) {
    return null;
  }
}

/**
 * Normalizes gRPC error details from either structured resp.grpcErrorDetails
 * or legacy cached resp.grpcDetails strings.
 */
export function normalizeGRPCErrorDetails(resp) {
  if (Array.isArray(resp?.grpcErrorDetails) && resp.grpcErrorDetails.length > 0) {
    return resp.grpcErrorDetails;
  }
  if (Array.isArray(resp?.grpcDetails) && resp.grpcDetails.length > 0) {
    return resp.grpcDetails.map((raw) => {
      const parsed = tryParseJSON(raw);
      const typeUrl = typeof parsed?.["@type"] === "string" ? parsed["@type"] : "";
      const typeName = shortTypeName(typeUrl);
      return {
        typeUrl,
        typeName,
        json: raw,
        unknownType: !!(parsed && typeof parsed.valueBase64 === "string" && !parsed.unmarshalError && !parsed.marshalError),
        decodeError: parsed?.unmarshalError || parsed?.marshalError || "",
      };
    });
  }
  return [];
}

function kvRows(pairs) {
  const valid = pairs.filter(([, val]) => val !== undefined && val !== null && val !== "");
  if (valid.length === 0) return null;
  const tbody = el("tbody");
  for (const [label, val, cls] of valid) {
    tbody.appendChild(
      el(
        "tr",
        {},
        el("td", { class: "grpc-kv-key", text: label }),
        el("td", { class: cls ? `grpc-kv-val ${cls}` : "grpc-kv-val" }, typeof val === "string" ? val : val),
      ),
    );
  }
  return el("table", { class: "kv-table grpc-kv-table" }, tbody);
}

function renderMapTable(title, obj) {
  if (!obj || typeof obj !== "object") return null;
  const keys = Object.keys(obj).sort();
  if (keys.length === 0) return null;
  const tbody = el("tbody");
  for (const k of keys) {
    tbody.appendChild(el("tr", {}, el("td", { text: k }), el("td", { text: String(obj[k]) })));
  }
  return el(
    "div",
    { class: "grpc-subblock" },
    el("div", { class: "grpc-subblock-title", text: title }),
    el("table", { class: "kv-table" }, tbody),
  );
}

function renderErrorInfo(data) {
  const frag = document.createDocumentFragment();
  const rows = kvRows([
    [t("grpcError.reason"), data.reason ? el("code", { class: "grpc-code-chip", text: String(data.reason) }) : ""],
    [t("grpcError.domain"), data.domain ? String(data.domain) : ""],
  ]);
  if (rows) frag.appendChild(rows);
  const meta = renderMapTable(t("grpcError.metadata"), data.metadata);
  if (meta) frag.appendChild(meta);
  return frag.childNodes.length ? frag : null;
}

function renderBadRequest(data) {
  const list = Array.isArray(data.fieldViolations) ? data.fieldViolations : [];
  if (list.length === 0) return null;
  const hasReason = list.some((v) => v?.reason);
  const thead = el(
    "thead",
    {},
    el(
      "tr",
      {},
      el("th", { text: t("grpcError.field") }),
      hasReason ? el("th", { text: t("grpcError.reason") }) : null,
      el("th", { text: t("grpcError.description") }),
    ),
  );
  const tbody = el("tbody");
  for (const v of list) {
    const descCell = el("td", { class: "grpc-viol-desc" });
    if (v?.description) descCell.appendChild(el("div", { text: String(v.description) }));
    if (v?.localizedMessage?.message) {
      const loc = v.localizedMessage.locale ? `[${v.localizedMessage.locale}] ` : "";
      descCell.appendChild(el("div", { class: "grpc-viol-loc muted", text: `${loc}${v.localizedMessage.message}` }));
    }
    if (!descCell.childNodes.length) descCell.textContent = "—";
    tbody.appendChild(
      el(
        "tr",
        {},
        el("td", { class: "grpc-viol-field" }, el("code", { text: v?.field ? String(v.field) : "—" })),
        hasReason
          ? el("td", { class: "grpc-viol-reason" }, v?.reason ? el("code", { class: "grpc-code-chip", text: String(v.reason) }) : "—")
          : null,
        descCell,
      ),
    );
  }
  return el("table", { class: "grpc-violations-table" }, thead, tbody);
}

function renderPreconditionFailure(data) {
  const list = Array.isArray(data.violations) ? data.violations : [];
  if (list.length === 0) return null;
  const thead = el(
    "thead",
    {},
    el("tr", {}, el("th", { text: t("grpcError.type") }), el("th", { text: t("grpcError.subject") }), el("th", { text: t("grpcError.description") })),
  );
  const tbody = el("tbody");
  for (const v of list) {
    tbody.appendChild(
      el(
        "tr",
        {},
        el("td", { class: "grpc-viol-reason" }, v?.type ? el("code", { class: "grpc-code-chip", text: String(v.type) }) : "—"),
        el("td", { class: "grpc-viol-field" }, v?.subject ? el("code", { text: String(v.subject) }) : "—"),
        el("td", { class: "grpc-viol-desc", text: v?.description ? String(v.description) : "—" }),
      ),
    );
  }
  return el("table", { class: "grpc-violations-table" }, thead, tbody);
}

function renderQuotaFailure(data) {
  const list = Array.isArray(data.violations) ? data.violations : [];
  if (list.length === 0) return null;
  const wrap = el("div", { class: "grpc-quota-list" });
  for (const v of list) {
    const item = el("div", { class: "grpc-quota-item" });
    const rows = kvRows([
      [t("grpcError.subject"), v?.subject ? String(v.subject) : ""],
      [t("grpcError.description"), v?.description ? String(v.description) : ""],
      [t("grpcError.apiService"), v?.apiService ? String(v.apiService) : ""],
      [t("grpcError.quotaMetric"), v?.quotaMetric ? String(v.quotaMetric) : ""],
      [t("grpcError.quotaId"), v?.quotaId ? String(v.quotaId) : ""],
      [t("grpcError.quotaValue"), v?.quotaValue !== undefined && v?.quotaValue !== null ? String(v.quotaValue) : ""],
      [t("grpcError.futureQuotaValue"), v?.futureQuotaValue !== undefined && v?.futureQuotaValue !== null ? String(v.futureQuotaValue) : ""],
    ]);
    if (rows) item.appendChild(rows);
    const dims = renderMapTable(t("grpcError.quotaDimensions"), v?.quotaDimensions);
    if (dims) item.appendChild(dims);
    if (item.childNodes.length) wrap.appendChild(item);
  }
  return wrap.childNodes.length ? wrap : null;
}

function renderRetryInfo(data) {
  if (!data.retryDelay) return null;
  return kvRows([[t("grpcError.retryDelay"), el("code", { class: "grpc-code-chip", text: String(data.retryDelay) })]]);
}

function renderRequestInfo(data) {
  return kvRows([
    ["Request ID", data.requestId ? el("code", { text: String(data.requestId) }) : ""],
    ["Serving data", data.servingData ? String(data.servingData) : ""],
  ]);
}

function renderResourceInfo(data) {
  return kvRows([
    [t("grpcError.resourceType"), data.resourceType ? String(data.resourceType) : ""],
    [t("grpcError.resourceName"), data.resourceName ? el("code", { text: String(data.resourceName) }) : ""],
    [t("grpcError.owner"), data.owner ? String(data.owner) : ""],
    [t("grpcError.description"), data.description ? String(data.description) : ""],
  ]);
}

function renderDebugInfo(data) {
  const frag = document.createDocumentFragment();
  if (data.detail) {
    frag.appendChild(el("div", { class: "grpc-debug-detail", text: String(data.detail) }));
  }
  if (Array.isArray(data.stackEntries) && data.stackEntries.length > 0) {
    frag.appendChild(
      el(
        "div",
        { class: "grpc-subblock" },
        el("div", { class: "grpc-subblock-title", text: t("grpcError.stackTrace") }),
        el("pre", { class: "code-out grpc-stack", text: data.stackEntries.map(String).join("\n") }),
      ),
    );
  }
  return frag.childNodes.length ? frag : null;
}

function renderHelp(data) {
  const links = Array.isArray(data.links) ? data.links : [];
  if (links.length === 0) return null;
  const tbody = el("tbody");
  for (const link of links) {
    tbody.appendChild(
      el(
        "tr",
        {},
        el("td", { class: "grpc-viol-desc", text: link?.description ? String(link.description) : "—" }),
        el("td", { class: "grpc-viol-field" }, link?.url ? el("code", { text: String(link.url) }) : "—"),
      ),
    );
  }
  return el(
    "table",
    { class: "grpc-violations-table" },
    el("thead", {}, el("tr", {}, el("th", { text: t("grpcError.description") }), el("th", { text: "URL" }))),
    tbody,
  );
}

function renderLocalizedMessage(data) {
  const frag = el("div", { class: "grpc-localized" });
  if (data.locale) frag.appendChild(el("span", { class: "badge badge-outline", text: String(data.locale) }));
  if (data.message) frag.appendChild(el("span", { text: String(data.message) }));
  return frag.childNodes.length ? frag : null;
}

const STANDARD_RENDERERS = {
  "google.rpc.ErrorInfo": renderErrorInfo,
  "google.rpc.BadRequest": renderBadRequest,
  "google.rpc.PreconditionFailure": renderPreconditionFailure,
  "google.rpc.QuotaFailure": renderQuotaFailure,
  "google.rpc.RetryInfo": renderRetryInfo,
  "google.rpc.RequestInfo": renderRequestInfo,
  "google.rpc.ResourceInfo": renderResourceInfo,
  "google.rpc.DebugInfo": renderDebugInfo,
  "google.rpc.Help": renderHelp,
  "google.rpc.LocalizedMessage": renderLocalizedMessage,
};

function renderDetailCard(detail, { onCopy, onToggleView }) {
  const typeName = detail.typeName || shortTypeName(detail.typeUrl) || "";
  const title = DETAIL_TITLE_KEYS[typeName] ? t(DETAIL_TITLE_KEYS[typeName]) : shortMessageName(typeName);
  const parsed = !detail.unknownType && !detail.decodeError ? tryParseJSON(detail.json) : null;
  const stdRenderer = parsed ? STANDARD_RENDERERS[typeName] : null;
  const structuredNode = stdRenderer ? stdRenderer(parsed) : null;

  const body = el("div", { class: "grpc-detail-body" });
  const jsonWrap = el("div", { class: "json-view" });
  if (detail.json) renderJSONView(jsonWrap, detail.json);

  const structWrap = structuredNode ? el("div", { class: "grpc-detail-structured" }, structuredNode) : null;
  let showingJSON = !structWrap;
  if (structWrap) {
    body.appendChild(structWrap);
  } else {
    if (detail.unknownType) {
      const parsedRaw = tryParseJSON(detail.json);
      const hasWireFields = !!(parsedRaw && parsedRaw.rawFields && Object.keys(parsedRaw.rawFields).length > 0);
      const hint = hasWireFields ? t("grpcError.unknownWire") : t("grpcError.unknownRaw");
      body.appendChild(el("div", { class: "grpc-detail-notice muted", text: hint }));
    } else if (detail.decodeError) {
      body.appendChild(el("div", { class: "grpc-detail-notice danger", text: t("grpcError.decodeError", { error: detail.decodeError }) }));
    }
    body.appendChild(jsonWrap);
  }

  const actions = el("div", { class: "grpc-detail-actions" });
  if (structWrap) {
    const toggleBtn = el("button", {
      type: "button",
      class: "btn btn-ghost btn-xs grpc-json-toggle",
      text: "JSON",
      title: t("grpcError.toggleJsonTitle"),
      onclick: () => {
        showingJSON = !showingJSON;
        body.textContent = "";
        body.appendChild(showingJSON ? jsonWrap : structWrap);
        toggleBtn.classList.toggle("active", showingJSON);
        onToggleView?.();
      },
    });
    actions.appendChild(toggleBtn);
  }
  if (detail.json && onCopy) {
    actions.appendChild(
      iconButton("copy", t("grpcError.copyJsonTitle"), () => onCopy(detail.json), "icon-btn xs", 13),
    );
  }

  const head = el(
    "div",
    { class: "grpc-detail-head" },
    el(
      "div",
      { class: "grpc-detail-titles" },
      el("span", { class: "grpc-detail-title", text: title }),
      typeName ? el("code", { class: "grpc-detail-type", text: typeName, title: detail.typeUrl || typeName }) : null,
      detail.unknownType ? el("span", { class: "badge badge-warn", text: t("grpcError.unknownTypeBadge") }) : null,
      detail.decodeError ? el("span", { class: "badge badge-danger", text: t("grpcError.parseErrorBadge") }) : null,
    ),
    actions,
  );

  return el("article", { class: "grpc-detail-card" }, head, body);
}

/**
 * Renders a gRPC non-OK status response (and all its google.rpc.Status.details) into container.
 */
export function renderGRPCErrorView(container, resp, { onCopy, onToggleView } = {}) {
  container.textContent = "";
  const details = normalizeGRPCErrorDetails(resp);

  if (details.length === 0) {
    const codeLabel = resp.grpcCodeNumber
      ? `${resp.grpcCode} (${resp.grpcCodeNumber})`
      : (resp.grpcCode || t("common.error"));
    const summaryRows = kvRows([
      [t("grpcError.grpcStatus"), el("code", { class: "grpc-code-chip danger", text: codeLabel })],
      [t("grpcError.message"), resp.grpcMessage || resp.errorMessage || "—"],
    ]);
    container.appendChild(
      el(
        "article",
        { class: "grpc-detail-card" },
        el("div", { class: "grpc-detail-head" }, el("span", { class: "grpc-detail-title", text: t("grpcError.statusTitle") })),
        el(
          "div",
          { class: "grpc-detail-body" },
          summaryRows,
          el("div", {
            class: "grpc-detail-notice muted",
            text: t("grpcError.noDetails"),
          }),
        ),
      ),
    );
    return;
  }

  for (const detail of details) {
    container.appendChild(renderDetailCard(detail, { onCopy, onToggleView }));
  }
}
