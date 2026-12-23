package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/template"
)

const hexPreviewMaxBytes = 4096

func (e *Engine) executeHTTP(ctx context.Context, rc RunContext) domain.ExecutionResponse {
	start := time.Now()
	resp := domain.ExecutionResponse{
		CallID:    rc.Request.CallID,
		Protocol:  domain.ProtocolHTTP,
		Timestamp: start.UTC(),
	}

	// 1. Resolve authentication (manual Bearer or auto-login) before building final request
	// so runtime extracted variables (e.g. {{userID}}) are available in the request template.
	authRes, err := e.authMgr.Resolve(ctx, auth.ResolveInput{
		WorkspaceID:    rc.WorkspaceID,
		Environment:    rc.Environment,
		CollectionID:   rc.Request.CollectionID,
		ProfileID:      rc.Request.AuthProfileID,
		Protocol:       domain.ProtocolHTTP,
		Bindings:       rc.Bindings,
		BaseVars:       rc.BaseVars,
		AllowLinkLocal: rc.Request.AllowLinkLocal,
	})
	if err != nil {
		kind, prompt := classifyTransportError(ctx, err)
		if kind == domain.ErrorKindNetwork {
			kind = domain.ErrorKindAuth
		}
		resp.ErrorKind = kind
		resp.TrustPrompt = prompt
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	// Build merged variable scope: BaseVars (collection + env + variant) + auth extracted vars.
	scope := template.NewScope(rc.BaseVars, authRes.ExtractedVars)

	// 2. Interpolate URL, path parameters, and query parameters.
	rawURL, usedSecrets, err := buildHTTPURL(scope, rc.Request)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	resp.ResolvedTarget = rawURL

	target, err := netguard.ParseHTTPTarget(rawURL)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	// 3. Interpolate headers.
	headers := make([]domain.KeyValue, 0, len(rc.Request.Headers)+1)
	hasCustomContentType := false
	for _, h := range rc.Request.Headers {
		if !h.Enabled || strings.TrimSpace(h.Key) == "" {
			continue
		}
		kRes, err := scope.ExpandHeader(h.Key)
		if err != nil {
			resp.ErrorKind = domain.ErrorKindValidation
			resp.ErrorMessage = fmt.Sprintf("header name %q: %v", h.Key, err)
			resp.DurationMs = time.Since(start).Milliseconds()
			return resp
		}
		vRes, err := scope.ExpandHeader(h.Value)
		if err != nil {
			resp.ErrorKind = domain.ErrorKindValidation
			resp.ErrorMessage = fmt.Sprintf("header %q: %v", h.Key, err)
			resp.DurationMs = time.Since(start).Milliseconds()
			return resp
		}
		usedSecrets = usedSecrets || kRes.UsedSecrets || vRes.UsedSecrets
		if strings.EqualFold(kRes.Value, "content-type") {
			hasCustomContentType = true
		}
		headers = append(headers, domain.KeyValue{Key: kRes.Value, Value: vRes.Value, Enabled: true})
	}
	if authRes.UsedAuth {
		usedSecrets = true
		headers = append(headers, domain.KeyValue{Key: authRes.HeaderName, Value: authRes.HeaderValue, Enabled: true})
	}

	// 4. Build body according to BodyMode.
	bodyReader, autoContentType, bodySecrets, err := buildHTTPBody(scope, rc.Request, rc.Bindings)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	usedSecrets = usedSecrets || bodySecrets

	// 5. Check proxy and trusted recipient policy AFTER all substitutions (§5 & §7).
	proxyCfg := netguard.ResolveProxyConfig(rc.Environment.Name, rc.Bindings)
	proxyURL, err := netguard.MatchProxy(proxyCfg, target)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	policy, err := netguard.CheckRequestPolicy(ctx, netguard.PolicyInput{
		Environment:    rc.Environment.Name,
		Target:         target,
		HasSecrets:     usedSecrets,
		AllowLinkLocal: rc.Request.AllowLinkLocal,
		ViaProxy:       proxyURL != nil,
		Bindings:       rc.Bindings,
	})
	if err != nil {
		kind, prompt := classifyTransportError(ctx, err)
		if kind == domain.ErrorKindNetwork {
			kind = domain.ErrorKindValidation
		}
		resp.ErrorKind = kind
		resp.TrustPrompt = prompt
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	tlsProfile := netguard.EffectiveTLSProfile(rc.Environment, target)
	if target.IsPlaintext() {
		tlsProfile = domain.TLSProfileRef{Mode: domain.TLSModePlaintext}
	}
	client, insecureTLS, err := e.clientPool.Get(netguard.ClientOptions{
		WorkspaceID: rc.WorkspaceID,
		Environment: rc.Environment.Name,
		ServerName:  target.Host(),
		TLSProfile:  tlsProfile,
		Bindings:    rc.Bindings,
		SecretStore: e.secretStore,
		Policy:      policy,
		ProxyURL:    proxyURL,
	})
	if err != nil {
		resp.ErrorKind = domain.ErrorKindTLS
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	resp.InsecureTLS = insecureTLS

	method := strings.ToUpper(strings.TrimSpace(rc.Request.Method))
	if method == "" {
		method = http.MethodGet
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = fmt.Sprintf("build HTTP request: %v", err)
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	for _, h := range headers {
		httpReq.Header.Add(h.Key, h.Value)
	}
	if !hasCustomContentType {
		ct := rc.Request.ContentType
		if ct == "" {
			ct = autoContentType
		}
		if ct != "" {
			httpReq.Header.Set("Content-Type", ct)
		}
	}

	// Log only safe fields: never URL query, headers, body, or secrets (§7).
	e.logger.Info("sending HTTP request",
		"callId", rc.Request.CallID,
		"method", method,
		"host", target.HostPort(),
		"env", rc.Environment.Name,
	)

	httpResp, err := client.Do(httpReq)
	if err != nil {
		kind, prompt := classifyTransportError(ctx, err)
		resp.ErrorKind = kind
		resp.TrustPrompt = prompt
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Read response up to MaxResponseBytes+1 to detect truncation accurately.
	rawBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, e.limits.MaxResponseBytes+1))
	if err != nil {
		kind, _ := classifyTransportError(ctx, err)
		resp.ErrorKind = kind
		resp.ErrorMessage = fmt.Sprintf("read HTTP response: %v", err)
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	if int64(len(rawBytes)) > e.limits.MaxResponseBytes {
		rawBytes = rawBytes[:e.limits.MaxResponseBytes]
		resp.Truncated = true
	}

	resp.DurationMs = time.Since(start).Milliseconds()
	resp.StatusCode = httpResp.StatusCode
	resp.StatusText = httpResp.Status
	resp.SizeBytes = int64(len(rawBytes))
	resp.ContentType = httpResp.Header.Get("Content-Type")
	resp.Headers = flattenHeaders(httpResp.Header)

	if httpResp.StatusCode >= 300 && httpResp.StatusCode < 400 {
		resp.RedirectLocation = httpResp.Header.Get("Location")
	}

	// On 401, invalidate the used auto-login token without retrying the business call (§5).
	if httpResp.StatusCode == http.StatusUnauthorized && authRes.CacheKey != "" {
		e.authMgr.InvalidateToken(authRes.CacheKey, authRes.Token)
	}

	populateHTTPBody(&resp, rawBytes, e.limits.MaxDisplayBytes)
	return resp
}

func buildHTTPURL(scope *template.Scope, req domain.ExecutionRequest) (string, bool, error) {
	urlStr := strings.TrimSpace(req.URL)
	if urlStr == "" {
		return "", false, errors.New("request URL is empty")
	}
	usedSecrets := false

	// Replace OpenAPI-style {param} placeholders deterministically using sorted keys.
	for _, name := range slices.Sorted(maps.Keys(req.PathValues)) {
		valTmpl := req.PathValues[name]
		placeholder := "{" + name + "}"
		if !strings.Contains(urlStr, placeholder) {
			continue
		}
		expanded, err := scope.ExpandPathParam(valTmpl)
		if err != nil {
			return "", false, fmt.Errorf("path param %q: %w", name, err)
		}
		usedSecrets = usedSecrets || expanded.UsedSecrets
		urlStr = strings.ReplaceAll(urlStr, placeholder, expanded.Value)
	}

	res, err := scope.Expand(urlStr)
	if err != nil {
		return "", false, fmt.Errorf("URL: %w", err)
	}
	usedSecrets = usedSecrets || res.UsedSecrets

	u, err := url.Parse(res.Value)
	if err != nil {
		return "", false, fmt.Errorf("invalid URL: %w", err)
	}

	if len(req.QueryParams) > 0 {
		q := u.Query()
		for _, qp := range req.QueryParams {
			if !qp.Enabled || strings.TrimSpace(qp.Key) == "" {
				continue
			}
			kRes, err := scope.ExpandQueryValue(qp.Key)
			if err != nil {
				return "", false, fmt.Errorf("query param name %q: %w", qp.Key, err)
			}
			vRes, err := scope.ExpandQueryValue(qp.Value)
			if err != nil {
				return "", false, fmt.Errorf("query param %q: %w", qp.Key, err)
			}
			usedSecrets = usedSecrets || kRes.UsedSecrets || vRes.UsedSecrets
			q.Add(kRes.Value, vRes.Value)
		}
		u.RawQuery = q.Encode()
	}

	return u.String(), usedSecrets, nil
}

func buildHTTPBody(scope *template.Scope, req domain.ExecutionRequest, bindings domain.LocalBindings) (io.Reader, string, bool, error) {
	switch req.BodyMode {
	case domain.BodyModeNone, "":
		if strings.TrimSpace(req.Body) == "" {
			return nil, "", false, nil
		}
		res, err := scope.Expand(req.Body)
		if err != nil {
			return nil, "", false, fmt.Errorf("body: %w", err)
		}
		return strings.NewReader(res.Value), "", res.UsedSecrets, nil

	case domain.BodyModeJSON:
		if strings.TrimSpace(req.Body) == "" {
			return nil, "application/json", false, nil
		}
		res, err := scope.ExpandJSON(req.Body)
		if err != nil {
			return nil, "", false, fmt.Errorf("JSON body: %w", err)
		}
		return strings.NewReader(res.Value), "application/json", res.UsedSecrets, nil

	case domain.BodyModeForm:
		form := url.Values{}
		usedSecrets := false
		for _, f := range req.FormFields {
			if !f.Enabled || strings.TrimSpace(f.Key) == "" {
				continue
			}
			kRes, err := scope.Expand(f.Key)
			if err != nil {
				return nil, "", false, fmt.Errorf("form key %q: %w", f.Key, err)
			}
			vRes, err := scope.Expand(f.Value)
			if err != nil {
				return nil, "", false, fmt.Errorf("form value %q: %w", f.Key, err)
			}
			usedSecrets = usedSecrets || kRes.UsedSecrets || vRes.UsedSecrets
			form.Add(kRes.Value, vRes.Value)
		}
		return strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", usedSecrets, nil

	case domain.BodyModeMultipart:
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		usedSecrets := false
		for _, f := range req.MultipartFields {
			if !f.Enabled || strings.TrimSpace(f.Name) == "" {
				continue
			}
			nameRes, err := scope.Expand(f.Name)
			if err != nil {
				return nil, "", false, fmt.Errorf("multipart field name %q: %w", f.Name, err)
			}
			usedSecrets = usedSecrets || nameRes.UsedSecrets

			if f.IsFile {
				path, ok := bindings.FilePaths[f.FileBindingID]
				if !ok || path == "" {
					return nil, "", false, fmt.Errorf("multipart file binding %q not found", f.FileBindingID)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return nil, "", false, fmt.Errorf("read multipart file %q: %w", filepath.Base(path), err)
				}
				part, err := w.CreateFormFile(nameRes.Value, filepath.Base(path))
				if err != nil {
					return nil, "", false, fmt.Errorf("create multipart file field: %w", err)
				}
				if _, err := part.Write(data); err != nil {
					return nil, "", false, fmt.Errorf("write multipart file field: %w", err)
				}
			} else {
				valRes, err := scope.Expand(f.Value)
				if err != nil {
					return nil, "", false, fmt.Errorf("multipart field %q: %w", f.Name, err)
				}
				usedSecrets = usedSecrets || valRes.UsedSecrets
				if err := w.WriteField(nameRes.Value, valRes.Value); err != nil {
					return nil, "", false, fmt.Errorf("write multipart field: %w", err)
				}
			}
		}
		if err := w.Close(); err != nil {
			return nil, "", false, fmt.Errorf("close multipart writer: %w", err)
		}
		return &buf, w.FormDataContentType(), usedSecrets, nil

	case domain.BodyModeRaw:
		res, err := scope.Expand(req.Body)
		if err != nil {
			return nil, "", false, fmt.Errorf("raw body: %w", err)
		}
		ct := req.ContentType
		if ct == "" {
			ct = "text/plain; charset=utf-8"
		}
		return strings.NewReader(res.Value), ct, res.UsedSecrets, nil

	case domain.BodyModeBinaryFile:
		path, ok := bindings.FilePaths[req.BinaryBindingID]
		if !ok || path == "" {
			return nil, "", false, fmt.Errorf("binary file binding %q not found", req.BinaryBindingID)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, "", false, fmt.Errorf("read binary body file: %w", err)
		}
		ct := req.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		return bytes.NewReader(data), ct, false, nil

	default:
		return nil, "", false, fmt.Errorf("unsupported body mode %q", req.BodyMode)
	}
}

func flattenHeaders(h http.Header) []domain.KeyValue {
	out := make([]domain.KeyValue, 0, len(h))
	for _, k := range slices.Sorted(maps.Keys(h)) {
		for _, v := range h[k] {
			out = append(out, domain.KeyValue{Key: k, Value: v, Enabled: true})
		}
	}
	return out
}

func populateHTTPBody(resp *domain.ExecutionResponse, raw []byte, maxDisplay int64) {
	if len(raw) == 0 {
		return
	}
	ctLower := strings.ToLower(resp.ContentType)
	isBinary := isLikelyBinary(ctLower, raw)
	resp.IsBinary = isBinary

	if isBinary {
		previewLen := len(raw)
		if previewLen > hexPreviewMaxBytes {
			previewLen = hexPreviewMaxBytes
			resp.Truncated = true
		}
		resp.HexPreview = hex.Dump(raw[:previewLen])
		return
	}

	// Format JSON using json.Indent in Go so large integers never pass through JS Number (§5).
	trimmed := bytes.TrimSpace(raw)
	if (strings.Contains(ctLower, "json") || (len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '['))) && json.Valid(trimmed) {
		resp.IsJSON = true
		var indented bytes.Buffer
		if err := json.Indent(&indented, trimmed, "", "  "); err == nil {
			formatted := indented.Bytes()
			if int64(len(formatted)) > maxDisplay {
				formatted = formatted[:maxDisplay]
				resp.Truncated = true
			}
			resp.FormattedJSON = string(formatted)
		}
	}

	display := raw
	if int64(len(display)) > maxDisplay {
		display = display[:maxDisplay]
		resp.Truncated = true
	}
	resp.RawBody = string(display)
}

func isLikelyBinary(ctLower string, raw []byte) bool {
	if strings.HasPrefix(ctLower, "image/") ||
		strings.HasPrefix(ctLower, "audio/") ||
		strings.HasPrefix(ctLower, "video/") ||
		strings.Contains(ctLower, "octet-stream") ||
		strings.Contains(ctLower, "application/pdf") ||
		strings.Contains(ctLower, "application/zip") ||
		strings.Contains(ctLower, "application/protobuf") {
		return true
	}
	sample := raw
	if len(sample) > 512 {
		sample = sample[:512]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	return !utf8.Valid(sample)
}
