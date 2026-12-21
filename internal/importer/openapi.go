package importer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/getkin/kin-openapi/openapi3"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/template"
)

const (
	maxOpenAPIDocBytes = 16 * 1024 * 1024
	maxOpenAPIRefs     = 128
	maxSchemaDepth     = 8
)

var pathParamBraceRe = regexp.MustCompile(`\{[^/}]+\}`)

// OpenAPIURLInput holds parameters for loading an OpenAPI/Swagger specification over HTTP(S).
type OpenAPIURLInput struct {
	WorkspaceID       string
	SourceID          string
	URLTemplate       string
	Environment       domain.Environment
	AuthProfileID     string
	Bindings          domain.LocalBindings
	BaseVars          map[string]template.VarValue
	AllowLinkLocal    bool
	AllowExternalHost bool
	PrevETag          string
	PrevLastModified  string
	SecretStore       secrets.Store
	ClientPool        *netguard.ClientPool
	AuthManager       *auth.Manager
}

// ImportOpenAPIFile loads a Swagger 2.0 or OpenAPI 3.0/3.1 JSON/YAML file from disk.
// All local $ref files are read strictly through os.Root within rootDir (§7).
func ImportOpenAPIFile(
	ctx context.Context,
	sourceID string,
	filePath string,
	rootDir string,
) (ImportSnapshot, error) {
	absFile, err := filepath.Abs(filePath)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("resolve OpenAPI file path: %w", err)
	}
	if rootDir == "" {
		rootDir = filepath.Dir(absFile)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("resolve OpenAPI root dir: %w", err)
	}

	relFile, err := filepath.Rel(absRoot, absFile)
	if err != nil || relFile == ".." || strings.HasPrefix(relFile, ".."+string(filepath.Separator)) {
		// Fall back to the file's own parent directory as the root if file sits outside workspace.
		absRoot = filepath.Dir(absFile)
		relFile = filepath.Base(absFile)
	}

	osRoot, err := os.OpenRoot(absRoot)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("open OpenAPI root %q: %w", absRoot, err)
	}
	defer func() { _ = osRoot.Close() }()

	var mu sync.Mutex
	tracked := make(map[string]domain.TrackedRef)
	refCount := 0

	readContained := func(rel string) ([]byte, error) {
		clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(rel), "/"))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("OpenAPI $ref escapes allowed root: %q", rel)
		}
		mu.Lock()
		refCount++
		count := refCount
		mu.Unlock()
		if count > maxOpenAPIRefs {
			return nil, fmt.Errorf("OpenAPI exceeded maximum reference count (%d)", maxOpenAPIRefs)
		}

		f, err := osRoot.Open(clean)
		if err != nil {
			return nil, fmt.Errorf("open OpenAPI ref %q: %w", clean, err)
		}
		info, statErr := f.Stat()
		data, readErr := io.ReadAll(io.LimitReader(f, maxOpenAPIDocBytes+1))
		_ = f.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read OpenAPI ref %q: %w", clean, readErr)
		}
		if len(data) > maxOpenAPIDocBytes {
			return nil, fmt.Errorf("OpenAPI document %q exceeds size limit", clean)
		}
		sum := sha256.Sum256(data)
		var sz, mod int64
		if statErr == nil {
			sz = info.Size()
			mod = info.ModTime().UnixNano()
		}
		absPath := filepath.Join(absRoot, filepath.FromSlash(clean))
		mu.Lock()
		tracked[absPath] = domain.TrackedRef{
			Path:      absPath,
			Size:      sz,
			ModUnixNS: mod,
			SHA256:    hex.EncodeToString(sum[:]),
		}
		mu.Unlock()
		return data, nil
	}

	mainRel := filepath.ToSlash(relFile)
	rawMain, err := readContained(mainRel)
	if err != nil {
		return ImportSnapshot{}, err
	}

	rootURLPath := filePathToURLPath(absRoot)
	loader := openapi3.NewLoader()
	loader.Context = ctx
	loader.IsExternalRefsAllowed = true
	loader.ReadFromURIFunc = func(_ *openapi3.Loader, location *url.URL) ([]byte, error) {
		if location.Scheme != "" && location.Scheme != "file" {
			return nil, fmt.Errorf("remote $ref %q is not allowed when loading a local OpenAPI file", location.String())
		}
		rel, err := resolveLocalOpenAPIRefPath(location.Path, rootURLPath, runtime.GOOS == "windows")
		if err != nil {
			return nil, err
		}
		return readContained(rel)
	}

	docURI := &url.URL{Path: filePathToURLPath(absFile)}
	doc, err := parseOpenAPIDocument(rawMain, loader, docURI)
	if err != nil {
		return ImportSnapshot{}, err
	}

	ops, contentHash := buildOpenAPICatalog(sourceID, doc, rawMain, tracked)
	trackedList := make([]domain.TrackedRef, 0, len(tracked))
	for _, t := range tracked {
		trackedList = append(trackedList, t)
	}
	slices.SortFunc(trackedList, func(a, b domain.TrackedRef) int { return cmp.Compare(a.Path, b.Path) })

	return ImportSnapshot{
		Operations:   ops,
		ContentHash:  contentHash,
		TrackedFiles: trackedList,
	}, nil
}

// filePathToURLPath converts an OS filesystem path into a slash-prefixed URL path
// so Windows drive letters (e.g. C:\api\spec.yaml -> /C:/api/spec.yaml) stay valid
// across url.URL.ResolveReference and url.URL.String without scheme/./ ambiguity.
func filePathToURLPath(p string) string {
	slashed := strings.ReplaceAll(p, `\`, "/")
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return slashed
}

func resolveLocalOpenAPIRefPath(rawPath, rootURLPath string, caseInsensitive bool) (string, error) {
	p := strings.ReplaceAll(rawPath, `\`, "/")
	if after, ok := trimOpenAPIRootPrefix(p, rootURLPath, caseInsensitive); ok {
		return after, nil
	}
	if after, ok := trimOpenAPIRootPrefix(filePathToURLPath(p), rootURLPath, caseInsensitive); ok {
		return after, nil
	}
	if strings.HasPrefix(p, "/") || isWindowsDrivePath(p) {
		return "", fmt.Errorf("OpenAPI $ref escapes allowed root: %q", rawPath)
	}
	return p, nil
}

func trimOpenAPIRootPrefix(p, rootURLPath string, caseInsensitive bool) (string, bool) {
	prefix := strings.TrimSuffix(rootURLPath, "/") + "/"
	if len(p) < len(prefix) {
		return "", false
	}
	if caseInsensitive {
		if strings.EqualFold(p[:len(prefix)], prefix) {
			return p[len(prefix):], true
		}
		return "", false
	}
	return strings.CutPrefix(p, prefix)
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	return (p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')
}

// ImportOpenAPIURL downloads and parses Swagger 2.0 or OpenAPI 3.0/3.1 from a URL template,
// using environment TLS/proxy/auth, conditional GET (ETag/If-Modified-Since), and same-origin $ref checks (§4.2).
func ImportOpenAPIURL(ctx context.Context, in OpenAPIURLInput) (ImportSnapshot, error) {
	var authRes auth.ResolvedAuth
	if in.AuthManager != nil {
		var err error
		authRes, err = in.AuthManager.Resolve(ctx, auth.ResolveInput{
			WorkspaceID:    in.WorkspaceID,
			Environment:    in.Environment,
			ProfileID:      in.AuthProfileID,
			Protocol:       domain.ProtocolHTTP,
			Bindings:       in.Bindings,
			BaseVars:       in.BaseVars,
			AllowLinkLocal: in.AllowLinkLocal,
		})
		if err != nil {
			return ImportSnapshot{}, fmt.Errorf("OpenAPI URL auth: %w", err)
		}
	}

	scope := template.NewScope(in.BaseVars, authRes.ExtractedVars)
	urlRes, err := scope.Expand(in.URLTemplate)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("expand OpenAPI URL: %w", err)
	}
	usedSecrets := urlRes.UsedSecrets || authRes.UsedAuth

	baseURL, err := url.Parse(urlRes.Value)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("parse OpenAPI URL: %w", err)
	}
	baseOrigin := urlOrigin(baseURL)

	fetchURL := func(target *url.URL, allowConditional bool) ([]byte, int, string, string, error) {
		netTarget, normErr := netguard.ParseHTTPTarget(target.String())
		if normErr != nil {
			return nil, 0, "", "", normErr
		}
		targetOrigin := urlOrigin(target)
		isCrossOrigin := targetOrigin != baseOrigin
		if isCrossOrigin && !in.AllowExternalHost {
			return nil, 0, "", "", &netguard.TrustRequiredError{
				Prompt: domain.TrustPrompt{
					Environment: in.Environment.Name,
					HostPort:    netTarget.HostPort(),
					Reason:      "external_ref",
				},
			}
		}

		// Never send auth secrets to a cross-origin $ref host (§7).
		sendSecrets := usedSecrets && !isCrossOrigin

		proxyCfg := netguard.ResolveProxyConfig(in.Environment.Name, in.Bindings)
		proxyURL, pErr := netguard.MatchProxy(proxyCfg, netTarget)
		if pErr != nil {
			return nil, 0, "", "", pErr
		}
		policy, polErr := netguard.CheckRequestPolicy(ctx, netguard.PolicyInput{
			Environment:    in.Environment.Name,
			Target:         netTarget,
			HasSecrets:     sendSecrets,
			AllowLinkLocal: in.AllowLinkLocal,
			ViaProxy:       proxyURL != nil,
			Bindings:       in.Bindings,
		})
		if polErr != nil {
			return nil, 0, "", "", polErr
		}

		tlsProfile := netguard.EffectiveTLSProfile(in.Environment, netTarget)
		if netTarget.IsPlaintext() {
			tlsProfile = domain.TLSProfileRef{Mode: domain.TLSModePlaintext}
		}
		client, _, cErr := in.ClientPool.Get(netguard.ClientOptions{
			WorkspaceID: in.WorkspaceID,
			Environment: in.Environment.Name,
			ServerName:  netTarget.Host(),
			TLSProfile:  tlsProfile,
			Bindings:    in.Bindings,
			SecretStore: in.SecretStore,
			Policy:      policy,
			ProxyURL:    proxyURL,
		})
		if cErr != nil {
			return nil, 0, "", "", cErr
		}

		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if rErr != nil {
			return nil, 0, "", "", rErr
		}
		if sendSecrets && authRes.UsedAuth {
			req.Header.Set(authRes.HeaderName, authRes.HeaderValue)
		}
		if allowConditional {
			if in.PrevETag != "" {
				req.Header.Set("If-None-Match", in.PrevETag)
			}
			if in.PrevLastModified != "" {
				req.Header.Set("If-Modified-Since", in.PrevLastModified)
			}
		}

		resp, doErr := client.Do(req)
		if doErr != nil {
			return nil, 0, "", "", doErr
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode == http.StatusUnauthorized && sendSecrets && in.AuthManager != nil && authRes.CacheKey != "" {
			in.AuthManager.InvalidateToken(authRes.CacheKey, authRes.Token)
		}
		if resp.StatusCode == http.StatusNotModified {
			return nil, http.StatusNotModified, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, resp.StatusCode, "", "", fmt.Errorf("fetch OpenAPI %s failed with HTTP %d", netTarget.HostPort(), resp.StatusCode)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxOpenAPIDocBytes+1))
		if readErr != nil {
			return nil, resp.StatusCode, "", "", readErr
		}
		if len(data) > maxOpenAPIDocBytes {
			return nil, resp.StatusCode, "", "", errors.New("OpenAPI response exceeds maximum size limit")
		}
		return data, resp.StatusCode, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), nil
	}

	rawMain, statusCode, etag, lastMod, err := fetchURL(baseURL, true)
	if err != nil {
		return ImportSnapshot{}, err
	}
	if statusCode == http.StatusNotModified {
		return ImportSnapshot{
			NotModified:  true,
			ETag:         etag,
			LastModified: lastMod,
		}, nil
	}

	refCount := 0
	var mu sync.Mutex
	extraHashes := make(map[string]domain.TrackedRef)

	loader := openapi3.NewLoader()
	loader.Context = ctx
	loader.IsExternalRefsAllowed = true
	loader.ReadFromURIFunc = func(_ *openapi3.Loader, location *url.URL) ([]byte, error) {
		mu.Lock()
		refCount++
		cnt := refCount
		mu.Unlock()
		if cnt > maxOpenAPIRefs {
			return nil, fmt.Errorf("OpenAPI exceeded maximum reference count (%d)", maxOpenAPIRefs)
		}
		resolved := location
		if !resolved.IsAbs() {
			resolved = baseURL.ResolveReference(location)
		}
		data, _, _, _, fErr := fetchURL(resolved, false)
		if fErr != nil {
			return nil, fErr
		}
		sum := sha256.Sum256(data)
		mu.Lock()
		extraHashes[resolved.String()] = domain.TrackedRef{
			Path:   resolved.String(),
			SHA256: hex.EncodeToString(sum[:]),
		}
		mu.Unlock()
		return data, nil
	}

	doc, err := parseOpenAPIDocument(rawMain, loader, baseURL)
	if err != nil {
		return ImportSnapshot{}, err
	}

	ops, contentHash := buildOpenAPICatalog(in.SourceID, doc, rawMain, extraHashes)
	return ImportSnapshot{
		Operations:   ops,
		ContentHash:  contentHash,
		ETag:         etag,
		LastModified: lastMod,
	}, nil
}

func parseOpenAPIDocument(data []byte, loader *openapi3.Loader, location *url.URL) (*openapi3.T, error) {
	if looksLikeSwagger2(data) {
		var doc2 openapi2.T
		if err := openapi2.UnmarshalFromData(data, &doc2); err != nil {
			return nil, fmt.Errorf("parse Swagger 2.0: %w", err)
		}
		doc3, err := openapi2conv.ToV3WithLoader(&doc2, loader, location)
		if err != nil {
			return nil, fmt.Errorf("convert Swagger 2.0 to OpenAPI 3: %w", err)
		}
		return doc3, nil
	}

	doc3, err := loader.LoadFromDataWithPath(data, location)
	if err != nil {
		return nil, fmt.Errorf("parse OpenAPI 3: %w", err)
	}
	return doc3, nil
}

func looksLikeSwagger2(data []byte) bool {
	head := data
	if len(head) > 2048 {
		head = head[:2048]
	}
	s := string(head)
	return strings.Contains(s, `"swagger"`) || strings.Contains(s, "\nswagger:") || strings.HasPrefix(strings.TrimSpace(s), "swagger:")
}

func buildOpenAPICatalog(sourceID string, doc *openapi3.T, rawMain []byte, refs map[string]domain.TrackedRef) ([]domain.Operation, string) {
	suggestedBase := ""
	if len(doc.Servers) > 0 && doc.Servers[0] != nil {
		suggestedBase = strings.TrimRight(doc.Servers[0].URL, "/")
	}
	suggestsBearer := hasBearerSecurityScheme(doc)

	tagDescriptions := make(map[string]string, len(doc.Tags))
	for _, tag := range doc.Tags {
		if tag == nil {
			continue
		}
		if name := strings.TrimSpace(tag.Name); name != "" {
			if desc := strings.TrimSpace(tag.Description); desc != "" {
				tagDescriptions[name] = desc
			}
		}
	}

	// Count operationId occurrences to ensure we only use operationId as stable key when unique (§4).
	pathCount := 0
	if doc.Paths != nil {
		pathCount = doc.Paths.Len()
	}
	opIDCount := make(map[string]int, pathCount)
	if doc.Paths != nil {
		for _, pathItem := range doc.Paths.Map() {
			if pathItem == nil {
				continue
			}
			for _, op := range pathItem.Operations() {
				if op != nil && strings.TrimSpace(op.OperationID) != "" {
					opIDCount[strings.TrimSpace(op.OperationID)]++
				}
			}
		}
	}

	ops := make([]domain.Operation, 0, pathCount)
	if doc.Paths != nil {
		for _, rawPath := range slices.Sorted(maps.Keys(doc.Paths.Map())) {
			pathItem := doc.Paths.Find(rawPath)
			if pathItem == nil {
				continue
			}
			itemOps := pathItem.Operations()
			for _, method := range slices.Sorted(maps.Keys(itemOps)) {
				oaOp := itemOps[method]
				if oaOp == nil {
					continue
				}
				upperMethod := strings.ToUpper(method)
				opKey := buildOpenAPIOpKey(sourceID, upperMethod, rawPath, oaOp.OperationID, opIDCount)

				group := "default"
				if len(oaOp.Tags) > 0 && strings.TrimSpace(oaOp.Tags[0]) != "" {
					group = oaOp.Tags[0]
				}
				name := oaOp.Summary
				if strings.TrimSpace(name) == "" {
					name = oaOp.OperationID
				}
				if strings.TrimSpace(name) == "" {
					name = upperMethod + " " + rawPath
				}

				pathParams, queryParams, headerParams := extractOpenAPIParams(pathItem.Parameters, oaOp.Parameters)
				bodyMeta := extractOpenAPIBody(oaOp.RequestBody)

				ops = append(ops, domain.Operation{
					Key:              opKey,
					SourceID:         sourceID,
					Protocol:         domain.ProtocolHTTP,
					Group:            group,
					GroupDescription: tagDescriptions[group],
					Name:             name,
					Description:      oaOp.Description,
					Deprecated:       oaOp.Deprecated,
					Method:           upperMethod,
					Path:             rawPath,
					PathParams:       pathParams,
					QueryParams:      queryParams,
					HeaderParams:     headerParams,
					ContentType:      bodyMeta.contentType,
					DefaultBody:      bodyMeta.defaultBody,
					RequiredFields:   bodyMeta.requiredFields,
					FieldTypes:       bodyMeta.fieldTypes,
					EnumValues:       bodyMeta.enumValues,
					OneofGroups:      bodyMeta.oneofGroups,
					DeprecatedFields: bodyMeta.deprecatedFields,
					SuggestedBase:    suggestedBase,
					SuggestsBearer:   suggestsBearer,
				})
			}
		}
	}

	slices.SortFunc(ops, func(a, b domain.Operation) int { return cmp.Compare(a.Key, b.Key) })

	h := sha256.New()
	h.Write(rawMain)
	for _, k := range slices.Sorted(maps.Keys(refs)) {
		h.Write([]byte(k))
		h.Write([]byte(refs[k].SHA256))
	}
	return ops, hex.EncodeToString(h.Sum(nil))
}

// buildOpenAPIOpKey builds a stable key per §4:
// unique operationId if present, else HTTP method + path with positional parameters
// so /orders/{id} and /orders/{orderId} produce the exact same key.
func buildOpenAPIOpKey(sourceID, method, rawPath, operationID string, opIDCount map[string]int) string {
	id := strings.TrimSpace(operationID)
	if id != "" && opIDCount[id] == 1 {
		return sourceID + ":op:" + id
	}
	positional := pathParamBraceRe.ReplaceAllString(rawPath, "{}")
	return sourceID + ":" + method + " " + positional
}

func extractOpenAPIParams(pathLevel, opLevel openapi3.Parameters) (pathP, queryP, headerP []domain.ParamSpec) {
	merged := make(map[string]domain.ParamSpec, len(pathLevel)+len(opLevel))
	add := func(list openapi3.Parameters) {
		for _, ref := range list {
			if ref == nil || ref.Value == nil {
				continue
			}
			p := ref.Value
			spec := domain.ParamSpec{
				Name:        p.Name,
				Required:    p.Required,
				Deprecated:  p.Deprecated,
				Description: p.Description,
			}
			if p.Schema != nil && p.Schema.Value != nil {
				spec.Type = schemaTypeString(p.Schema.Value)
				if p.Schema.Value.Default != nil {
					spec.Default = fmt.Sprint(p.Schema.Value.Default)
				}
				if len(p.Schema.Value.Enum) > 0 {
					spec.Enum = make([]string, 0, len(p.Schema.Value.Enum))
					for _, ev := range p.Schema.Value.Enum {
						spec.Enum = append(spec.Enum, fmt.Sprint(ev))
					}
				}
			}
			merged[p.In+":"+p.Name] = spec
		}
	}
	add(pathLevel)
	add(opLevel)

	for _, k := range slices.Sorted(maps.Keys(merged)) {
		in, _, _ := strings.Cut(k, ":")
		switch in {
		case "path":
			pathP = append(pathP, merged[k])
		case "query":
			queryP = append(queryP, merged[k])
		case "header":
			headerP = append(headerP, merged[k])
		}
	}
	return pathP, queryP, headerP
}

type openAPIBodyMeta struct {
	contentType      string
	defaultBody      string
	requiredFields   []string
	fieldTypes       map[string]string
	enumValues       map[string][]string
	oneofGroups      []domain.OneofGroup
	deprecatedFields []string
}

func extractOpenAPIBody(rbRef *openapi3.RequestBodyRef) openAPIBodyMeta {
	if rbRef == nil || rbRef.Value == nil || len(rbRef.Value.Content) == 0 {
		return openAPIBodyMeta{}
	}

	var contentType string
	var media *openapi3.MediaType
	preferred := []string{"application/json", "application/x-www-form-urlencoded", "multipart/form-data", "text/plain"}
	for _, ct := range preferred {
		if mt, ok := rbRef.Value.Content[ct]; ok && mt != nil {
			contentType = ct
			media = mt
			break
		}
	}
	if media == nil {
		cts := slices.Sorted(maps.Keys(rbRef.Value.Content))
		contentType = cts[0]
		media = rbRef.Value.Content[contentType]
	}

	meta := openAPIBodyMeta{
		contentType: contentType,
		fieldTypes:  make(map[string]string),
		enumValues:  make(map[string][]string),
	}

	if media.Example != nil {
		if b, err := json.MarshalIndent(media.Example, "", "  "); err == nil {
			meta.defaultBody = string(b)
		}
	}
	if media.Schema != nil && media.Schema.Value != nil {
		s := media.Schema.Value
		col := openAPISchemaCollector{
			fieldTypes:     meta.fieldTypes,
			enumValues:     meta.enumValues,
			seenDeprecated: make(map[string]struct{}),
			seenOneof:      make(map[string]struct{}),
		}
		col.collect(s, "", true, 0, make(map[*openapi3.Schema]int))
		meta.requiredFields = col.required
		meta.oneofGroups = col.oneofGroups
		meta.deprecatedFields = col.deprecatedFields
		if meta.defaultBody == "" && strings.Contains(strings.ToLower(contentType), "json") {
			sample := sampleOpenAPISchema(s, 0, make(map[*openapi3.Schema]int))
			if b, err := json.MarshalIndent(sample, "", "  "); err == nil {
				meta.defaultBody = string(b)
			}
		}
	}
	slices.Sort(meta.requiredFields)
	slices.Sort(meta.deprecatedFields)
	slices.SortFunc(meta.oneofGroups, func(a, b domain.OneofGroup) int {
		if c := cmp.Compare(a.ParentPath, b.ParentPath); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return meta
}

type openAPISchemaCollector struct {
	required         []string
	fieldTypes       map[string]string
	enumValues       map[string][]string
	oneofGroups      []domain.OneofGroup
	deprecatedFields []string
	seenDeprecated   map[string]struct{}
	seenOneof        map[string]struct{}
}

func (c *openAPISchemaCollector) collect(
	s *openapi3.Schema,
	prefix string,
	collectRequired bool,
	depth int,
	seen map[*openapi3.Schema]int,
) {
	if s == nil || depth > maxSchemaDepth || seen[s] > 0 {
		return
	}
	seen[s]++
	defer func() { seen[s]-- }()

	reqSet := make(map[string]struct{}, len(s.Required))
	if collectRequired {
		for _, r := range s.Required {
			reqSet[r] = struct{}{}
		}
	}

	for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
		ref := s.Properties[name]
		if ref == nil || ref.Value == nil {
			continue
		}
		prop := ref.Value
		full := name
		if prefix != "" {
			full = prefix + "." + name
		}
		if _, isReq := reqSet[name]; isReq {
			c.required = append(c.required, full)
		}
		if prop.Deprecated {
			if _, ok := c.seenDeprecated[full]; !ok {
				c.seenDeprecated[full] = struct{}{}
				c.deprecatedFields = append(c.deprecatedFields, full)
			}
		}
		c.fieldTypes[full] = schemaTypeString(prop)
		if len(prop.Enum) > 0 {
			vals := make([]string, 0, len(prop.Enum))
			for _, ev := range prop.Enum {
				vals = append(vals, fmt.Sprint(ev))
			}
			c.enumValues[full] = vals
		}
		if len(prop.Properties) > 0 || len(prop.AllOf) > 0 || len(prop.OneOf) > 0 {
			c.collect(prop, full, collectRequired, depth+1, seen)
		} else if prop.Items != nil && prop.Items.Value != nil {
			c.collect(prop.Items.Value, full, false, depth+1, seen)
		}
	}

	for _, sub := range s.AllOf {
		if sub != nil && sub.Value != nil {
			c.collect(sub.Value, prefix, collectRequired, depth+1, seen)
		}
	}

	if len(s.OneOf) > 0 {
		c.collectOneOfGroup(s, prefix, depth, seen)
		for _, sub := range s.OneOf {
			if sub != nil && sub.Value != nil {
				c.collect(sub.Value, prefix, false, depth+1, seen)
			}
		}
	}
}

func (c *openAPISchemaCollector) collectOneOfGroup(
	s *openapi3.Schema,
	prefix string,
	depth int,
	seen map[*openapi3.Schema]int,
) {
	fields := extractOpenAPIOneOfFields(s, depth, seen)
	if len(fields) < 2 {
		return
	}
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.JSONName)
	}
	key := prefix + ":" + strings.Join(names, ",")
	if _, exists := c.seenOneof[key]; exists {
		return
	}
	c.seenOneof[key] = struct{}{}
	c.oneofGroups = append(c.oneofGroups, domain.OneofGroup{
		ParentPath: prefix,
		Name:       "oneOf",
		Fields:     fields,
	})
}

func extractOpenAPIOneOfFields(
	s *openapi3.Schema,
	depth int,
	seen map[*openapi3.Schema]int,
) []domain.OneofField {
	// Pattern A: required-selector branches referencing s.Properties (e.g. oneOf: [{required: ["a"]}, {required: ["b"]}]).
	allRequiredSelectors := len(s.OneOf) >= 2
	reqNames := make([]string, 0, len(s.OneOf))
	reqSeen := make(map[string]struct{}, len(s.OneOf))
	for _, sub := range s.OneOf {
		if sub == nil || sub.Value == nil || len(sub.Value.Properties) > 0 || len(sub.Value.Required) != 1 {
			allRequiredSelectors = false
			break
		}
		name := sub.Value.Required[0]
		if _, dup := reqSeen[name]; dup {
			allRequiredSelectors = false
			break
		}
		reqSeen[name] = struct{}{}
		reqNames = append(reqNames, name)
	}
	if allRequiredSelectors && len(reqNames) >= 2 {
		fields := make([]domain.OneofField, 0, len(reqNames))
		for _, name := range reqNames {
			var prop *openapi3.Schema
			if ref := s.Properties[name]; ref != nil {
				prop = ref.Value
			}
			fields = append(fields, buildOpenAPIOneofField(name, prop, depth, seen))
		}
		return fields
	}

	// Pattern B: branches define mutually exclusive properties directly.
	propCount := make(map[string]int)
	propSchema := make(map[string]*openapi3.Schema)
	orderedNames := make([]string, 0)
	for _, sub := range s.OneOf {
		if sub == nil || sub.Value == nil {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(sub.Value.Properties)) {
			if _, ok := propCount[name]; !ok {
				orderedNames = append(orderedNames, name)
			}
			propCount[name]++
			if ref := sub.Value.Properties[name]; ref != nil && ref.Value != nil {
				propSchema[name] = ref.Value
			}
		}
	}
	fields := make([]domain.OneofField, 0, len(orderedNames))
	for _, name := range orderedNames {
		if propCount[name] == 1 {
			fields = append(fields, buildOpenAPIOneofField(name, propSchema[name], depth, seen))
		}
	}
	return fields
}

func buildOpenAPIOneofField(
	name string,
	prop *openapi3.Schema,
	depth int,
	seen map[*openapi3.Schema]int,
) domain.OneofField {
	var sample any = ""
	deprecated := false
	if prop != nil {
		deprecated = prop.Deprecated
		sample = sampleOpenAPISchema(prop, depth+1, maps.Clone(seen))
	}
	return domain.OneofField{
		JSONName:   name,
		Deprecated: deprecated,
		SampleJSON: marshalSampleValueJSON(sample),
	}
}

func sampleOpenAPISchema(s *openapi3.Schema, depth int, seen map[*openapi3.Schema]int) any {
	if s == nil || depth > maxSchemaDepth || seen[s] > 0 {
		return map[string]any{}
	}
	if s.Example != nil {
		return s.Example
	}
	if s.Default != nil {
		return s.Default
	}
	if len(s.Enum) > 0 {
		return s.Enum[0]
	}

	seen[s]++
	defer func() { seen[s]-- }()

	if len(s.AllOf) > 0 {
		merged := make(map[string]any)
		for _, sub := range s.AllOf {
			if sub != nil && sub.Value != nil {
				if m, ok := sampleOpenAPISchema(sub.Value, depth+1, seen).(map[string]any); ok {
					maps.Copy(merged, m)
				}
			}
		}
		if len(merged) > 0 {
			return merged
		}
	}

	if len(s.OneOf) > 0 && len(s.Properties) == 0 {
		var chosen *openapi3.Schema
		for _, sub := range s.OneOf {
			if sub != nil && sub.Value != nil && !sub.Value.Deprecated {
				chosen = sub.Value
				break
			}
		}
		if chosen == nil {
			for _, sub := range s.OneOf {
				if sub != nil && sub.Value != nil {
					chosen = sub.Value
					break
				}
			}
		}
		if chosen != nil {
			return sampleOpenAPISchema(chosen, depth+1, seen)
		}
	}

	t := schemaTypeString(s)
	switch t {
	case "boolean":
		return false
	case "integer":
		return 0
	case "number":
		return 0.0
	case "string":
		switch s.Format {
		case "date-time":
			return "2026-01-01T00:00:00Z"
		case "date":
			return "2026-01-01"
		case "uuid":
			return "00000000-0000-0000-0000-000000000000"
		default:
			return ""
		}
	case "array":
		if s.Items != nil && s.Items.Value != nil {
			return []any{sampleOpenAPISchema(s.Items.Value, depth+1, seen)}
		}
		return []any{}
	default:
		reqSet := make(map[string]struct{}, len(s.Required))
		for _, r := range s.Required {
			reqSet[r] = struct{}{}
		}
		// If s.OneOf selects among s.Properties, keep only the first non-deprecated branch.
		excludedOneof := make(map[string]struct{})
		if len(s.OneOf) > 0 && len(s.Properties) > 0 {
			oneofFields := extractOpenAPIOneOfFields(s, depth, seen)
			if len(oneofFields) >= 2 {
				chosenName := ""
				for _, f := range oneofFields {
					if !f.Deprecated {
						chosenName = f.JSONName
						break
					}
				}
				for _, f := range oneofFields {
					if f.JSONName != chosenName {
						excludedOneof[f.JSONName] = struct{}{}
					}
				}
			}
		}

		obj := make(map[string]any, len(s.Properties))
		for name, ref := range s.Properties {
			if ref == nil || ref.Value == nil {
				continue
			}
			if _, skip := excludedOneof[name]; skip {
				continue
			}
			if _, isReq := reqSet[name]; !isReq && ref.Value.Deprecated {
				continue
			}
			obj[name] = sampleOpenAPISchema(ref.Value, depth+1, seen)
		}
		return obj
	}
}

func schemaTypeString(s *openapi3.Schema) string {
	if s == nil || s.Type == nil {
		if len(s.Properties) > 0 {
			return "object"
		}
		return "any"
	}
	for _, t := range s.Type.Slice() {
		if t != "null" {
			return t
		}
	}
	return "any"
}

func hasBearerSecurityScheme(doc *openapi3.T) bool {
	if doc == nil || doc.Components == nil {
		return false
	}
	for _, ref := range doc.Components.SecuritySchemes {
		if ref == nil || ref.Value == nil {
			continue
		}
		if strings.EqualFold(ref.Value.Type, "http") && strings.EqualFold(ref.Value.Scheme, "bearer") {
			return true
		}
	}
	return false
}

func urlOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, port)
}
