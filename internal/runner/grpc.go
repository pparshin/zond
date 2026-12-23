package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	_ "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	_ "google.golang.org/protobuf/types/known/durationpb"
	_ "google.golang.org/protobuf/types/known/emptypb"
	_ "google.golang.org/protobuf/types/known/fieldmaskpb"
	_ "google.golang.org/protobuf/types/known/structpb"
	_ "google.golang.org/protobuf/types/known/timestamppb"
	_ "google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/template"
)

func (e *Engine) executeGRPC(ctx context.Context, rc RunContext) domain.ExecutionResponse {
	start := time.Now()
	resp := domain.ExecutionResponse{
		CallID:    rc.Request.CallID,
		Protocol:  domain.ProtocolGRPC,
		Timestamp: start.UTC(),
	}

	// 1. Load protobuf descriptors for dynamic invocation.
	files, resolver, err := LoadDescriptorRegistry(rc.DescriptorSetB64)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = fmt.Sprintf("load protobuf descriptors: %v", err)
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	methodDesc, err := FindMethodDescriptor(files, rc.Request.FullMethod)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	if methodDesc.IsStreamingClient() || methodDesc.IsStreamingServer() {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = "streaming gRPC methods are not supported in v1 (unary only)"
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}

	// 2. Resolve auth (manual Bearer or auto-login).
	authRes, err := e.authMgr.Resolve(ctx, auth.ResolveInput{
		WorkspaceID:    rc.WorkspaceID,
		Environment:    rc.Environment,
		CollectionID:   rc.Request.CollectionID,
		ProfileID:      rc.Request.AuthProfileID,
		Protocol:       domain.ProtocolGRPC,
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

	scope := template.NewScope(rc.BaseVars, authRes.ExtractedVars)

	// 3. Interpolate gRPC target.
	targetRes, err := scope.Expand(rc.Request.URL)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = fmt.Sprintf("gRPC target: %v", err)
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	usedSecrets := targetRes.UsedSecrets

	target, err := netguard.ParseGRPCTarget(targetRes.Value)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindValidation
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	resp.ResolvedTarget = target.HostPort()

	// 4. Interpolate outgoing metadata.
	mdPairs := make([]string, 0, (len(rc.Request.Metadata)+1)*2)
	for _, m := range rc.Request.Metadata {
		if !m.Enabled || strings.TrimSpace(m.Key) == "" {
			continue
		}
		kRes, err := scope.ExpandHeader(m.Key)
		if err != nil {
			resp.ErrorKind = domain.ErrorKindValidation
			resp.ErrorMessage = fmt.Sprintf("metadata key %q: %v", m.Key, err)
			resp.DurationMs = time.Since(start).Milliseconds()
			return resp
		}
		vRes, err := scope.ExpandHeader(m.Value)
		if err != nil {
			resp.ErrorKind = domain.ErrorKindValidation
			resp.ErrorMessage = fmt.Sprintf("metadata %q: %v", m.Key, err)
			resp.DurationMs = time.Since(start).Milliseconds()
			return resp
		}
		usedSecrets = usedSecrets || kRes.UsedSecrets || vRes.UsedSecrets
		mdPairs = append(mdPairs, strings.ToLower(strings.TrimSpace(kRes.Value)), vRes.Value)
	}
	if authRes.UsedAuth {
		usedSecrets = true
		mdPairs = append(mdPairs, strings.ToLower(authRes.HeaderName), authRes.HeaderValue)
	}

	// 5. Interpolate and unmarshal ProtoJSON request body strictly.
	reqMsg := dynamicpb.NewMessage(methodDesc.Input())
	bodyText := strings.TrimSpace(rc.Request.Body)
	if bodyText != "" {
		bRes, err := scope.ExpandJSON(bodyText)
		if err != nil {
			resp.ErrorKind = domain.ErrorKindValidation
			resp.ErrorMessage = fmt.Sprintf("gRPC request JSON: %v", err)
			resp.DurationMs = time.Since(start).Milliseconds()
			return resp
		}
		usedSecrets = usedSecrets || bRes.UsedSecrets
		unmarshaler := protojson.UnmarshalOptions{
			DiscardUnknown: false,
			Resolver:       resolver,
		}
		if err := unmarshaler.Unmarshal([]byte(bRes.Value), reqMsg); err != nil {
			resp.ErrorKind = domain.ErrorKindValidation
			resp.ErrorMessage = fmt.Sprintf("parse ProtoJSON for %s: %v", methodDesc.Input().FullName(), err)
			resp.DurationMs = time.Since(start).Milliseconds()
			return resp
		}
	}

	// 6. Check TLS profile, proxy, and trusted recipient policy.
	tlsProfile := netguard.EffectiveTLSProfile(rc.Environment, target)
	target = target.WithPlaintext(tlsProfile.Mode == domain.TLSModePlaintext)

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

	tlsRes, err := netguard.BuildTLSConfig(netguard.TLSConfigInput{
		Profile:     tlsProfile,
		Bindings:    rc.Bindings,
		SecretStore: e.secretStore,
		WorkspaceID: rc.WorkspaceID,
		Environment: rc.Environment.Name,
		ServerName:  target.Host(),
	})
	if err != nil {
		resp.ErrorKind = domain.ErrorKindTLS
		resp.ErrorMessage = err.Error()
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	resp.InsecureTLS = tlsRes.Insecure

	creds := credentials.NewTLS(tlsRes.Config)
	if tlsRes.Plaintext {
		creds = insecure.NewCredentials()
	}

	dialTarget := "passthrough:///" + target.HostPort()
	maxRecv := int(e.limits.MaxResponseBytes)
	conn, err := grpc.NewClient(
		dialTarget,
		grpc.WithTransportCredentials(creds),
		grpc.WithContextDialer(netguard.NewGRPCDialer(policy, proxyURL)),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxRecv)),
	)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindNetwork
		resp.ErrorMessage = fmt.Sprintf("dial gRPC target: %v", err)
		resp.DurationMs = time.Since(start).Milliseconds()
		return resp
	}
	defer func() { _ = conn.Close() }()

	callCtx := ctx
	if len(mdPairs) > 0 {
		callCtx = metadata.NewOutgoingContext(ctx, metadata.Pairs(mdPairs...))
	}

	e.logger.Info("sending unary gRPC request",
		"callId", rc.Request.CallID,
		"method", rc.Request.FullMethod,
		"host", target.HostPort(),
		"env", rc.Environment.Name,
	)

	var headerMD, trailerMD metadata.MD
	respMsg := dynamicpb.NewMessage(methodDesc.Output())
	invokeErr := conn.Invoke(
		callCtx,
		rc.Request.FullMethod,
		reqMsg,
		respMsg,
		grpc.Header(&headerMD),
		grpc.Trailer(&trailerMD),
	)

	resp.DurationMs = time.Since(start).Milliseconds()
	resp.InitialMetadata = flattenMetadata(headerMD)
	resp.Trailers = flattenMetadata(trailerMD)

	marshaler := protojson.MarshalOptions{
		Multiline:       true,
		Indent:          "  ",
		EmitUnpopulated: true,
		Resolver:        resolver,
	}

	if invokeErr != nil {
		st, ok := status.FromError(invokeErr)
		if !ok {
			kind, _ := classifyTransportError(ctx, invokeErr)
			resp.ErrorKind = kind
			resp.ErrorMessage = invokeErr.Error()
			return resp
		}

		resp.GRPCCode = st.Code().String()
		if sp := st.Proto(); sp != nil {
			resp.GRPCCodeNumber = sp.GetCode()
		}
		resp.GRPCMessage = st.Message()
		resp.GRPCErrorDetails, resp.GRPCDetails = decodeStatusDetails(st, resolver)

		if statusJSON := buildGRPCStatusJSON(st, resp.GRPCErrorDetails); len(statusJSON) > 0 {
			resp.SizeBytes = int64(len(statusJSON))
			resp.IsJSON = true
			if int64(len(statusJSON)) > e.limits.MaxDisplayBytes {
				statusJSON = statusJSON[:e.limits.MaxDisplayBytes]
				resp.Truncated = true
			}
			resp.FormattedJSON = string(statusJSON)
			resp.RawBody = string(statusJSON)
		}

		if st.Code() == codes.Unauthenticated && authRes.CacheKey != "" {
			e.authMgr.InvalidateToken(authRes.CacheKey, authRes.Token)
		}

		switch st.Code() {
		case codes.Canceled:
			resp.ErrorKind = domain.ErrorKindCanceled
		case codes.DeadlineExceeded:
			resp.ErrorKind = domain.ErrorKindTimeout
		case codes.Unauthenticated, codes.PermissionDenied:
			resp.ErrorKind = domain.ErrorKindAuth
		case codes.Unavailable:
			resp.ErrorKind = domain.ErrorKindNetwork
			if kind, _ := classifyTransportError(ctx, invokeErr); kind == domain.ErrorKindTLS {
				resp.ErrorKind = domain.ErrorKindTLS
			}
		default:
			resp.ErrorKind = domain.ErrorKindServer
		}
		resp.ErrorMessage = st.Message()
		return resp
	}

	resp.GRPCCode = codes.OK.String()
	outBytes, err := marshaler.Marshal(respMsg)
	if err != nil {
		resp.ErrorKind = domain.ErrorKindServer
		resp.ErrorMessage = fmt.Sprintf("marshal ProtoJSON response: %v", err)
		return resp
	}
	resp.SizeBytes = int64(len(outBytes))
	resp.IsJSON = true
	if int64(len(outBytes)) > e.limits.MaxDisplayBytes {
		outBytes = outBytes[:e.limits.MaxDisplayBytes]
		resp.Truncated = true
	}
	resp.FormattedJSON = string(outBytes)
	resp.RawBody = string(outBytes)
	return resp
}

// LoadDescriptorRegistry decodes a base64 FileDescriptorSet into a *protoregistry.Files
// and a composite TypeResolver that resolves both dynamic messages and compiled well-known types.
func LoadDescriptorRegistry(b64 string) (*protoregistry.Files, *CompositeResolver, error) {
	if strings.TrimSpace(b64) == "" {
		return nil, nil, errors.New("collection has no protobuf descriptors; sync proto or reflection first")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, nil, fmt.Errorf("decode descriptorSetB64: %w", err)
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &fds); err != nil {
		return nil, nil, fmt.Errorf("unmarshal FileDescriptorSet: %w", err)
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		return nil, nil, fmt.Errorf("build descriptor files: %w", err)
	}
	dynTypes := dynamicpb.NewTypes(files)
	return files, &CompositeResolver{dynamic: dynTypes, global: protoregistry.GlobalTypes}, nil
}

// FindMethodDescriptor looks up a gRPC method by "/package.Service/Method" in files.
func FindMethodDescriptor(files *protoregistry.Files, fullMethod string) (protoreflect.MethodDescriptor, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(fullMethod), "/")
	svcName, methodName, ok := strings.Cut(trimmed, "/")
	if !ok || svcName == "" || methodName == "" || strings.Contains(methodName, "/") {
		return nil, fmt.Errorf("invalid gRPC method path %q (expected /package.Service/Method)", fullMethod)
	}
	svcDesc, err := files.FindDescriptorByName(protoreflect.FullName(svcName))
	if err != nil {
		return nil, fmt.Errorf("gRPC service %q not found in descriptors: %w", svcName, err)
	}
	sd, ok := svcDesc.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("%q is not a gRPC service", svcName)
	}
	md := sd.Methods().ByName(protoreflect.Name(methodName))
	if md == nil {
		return nil, fmt.Errorf("method %q not found in service %q", methodName, svcName)
	}
	return md, nil
}

// CompositeResolver resolves protobuf types from the dynamic descriptor set first,
// then falls back to protoregistry.GlobalTypes (e.g. google.protobuf.*, google.rpc.*).
type CompositeResolver struct {
	dynamic *dynamicpb.Types
	global  *protoregistry.Types
}

func (r *CompositeResolver) FindMessageByName(name protoreflect.FullName) (protoreflect.MessageType, error) {
	if mt, err := r.dynamic.FindMessageByName(name); err == nil {
		return mt, nil
	}
	return r.global.FindMessageByName(name)
}

func (r *CompositeResolver) FindMessageByURL(typeURL string) (protoreflect.MessageType, error) {
	if mt, err := r.dynamic.FindMessageByURL(typeURL); err == nil {
		return mt, nil
	}
	return r.global.FindMessageByURL(typeURL)
}

func (r *CompositeResolver) FindExtensionByName(field protoreflect.FullName) (protoreflect.ExtensionType, error) {
	if ext, err := r.dynamic.FindExtensionByName(field); err == nil {
		return ext, nil
	}
	return r.global.FindExtensionByName(field)
}

func (r *CompositeResolver) FindExtensionByNumber(message protoreflect.FullName, field protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	if ext, err := r.dynamic.FindExtensionByNumber(message, field); err == nil {
		return ext, nil
	}
	return r.global.FindExtensionByNumber(message, field)
}

func flattenMetadata(md metadata.MD) []domain.KeyValue {
	if len(md) == 0 {
		return nil
	}
	out := make([]domain.KeyValue, 0, len(md))
	for _, k := range slices.Sorted(maps.Keys(md)) {
		for _, v := range md[k] {
			val := v
			if strings.HasSuffix(k, "-bin") {
				val = base64.StdEncoding.EncodeToString([]byte(v))
			}
			out = append(out, domain.KeyValue{Key: k, Value: val, Enabled: true})
		}
	}
	return out
}

func decodeStatusDetails(st *status.Status, resolver *CompositeResolver) ([]domain.GRPCErrorDetail, []string) {
	sp := st.Proto()
	if sp == nil || len(sp.Details) == 0 {
		return nil, nil
	}
	stdResolver := &globalFirstResolver{global: resolver.global, dynamic: resolver.dynamic}
	structured := make([]domain.GRPCErrorDetail, 0, len(sp.Details))
	legacy := make([]string, 0, len(sp.Details))
	for _, anyDetail := range sp.Details {
		if anyDetail == nil {
			continue
		}
		detail := decodeSingleDetail(anyDetail, resolver, stdResolver)
		structured = append(structured, detail)
		legacy = append(legacy, detail.JSON)
	}
	return structured, legacy
}

func decodeSingleDetail(
	anyDetail *anypb.Any,
	dynamicFirst *CompositeResolver,
	globalFirst *globalFirstResolver,
) domain.GRPCErrorDetail {
	typeURL := anyDetail.GetTypeUrl()
	typeName := shortProtoTypeName(typeURL)
	rawVal := anyDetail.GetValue()

	var detailResolver interface {
		protoregistry.MessageTypeResolver
		protoregistry.ExtensionTypeResolver
	} = dynamicFirst
	if strings.HasPrefix(typeName, "google.rpc.") {
		detailResolver = globalFirst
	}

	mt, err := detailResolver.FindMessageByURL(typeURL)
	if err != nil {
		b64 := base64.StdEncoding.EncodeToString(rawVal)
		payload := map[string]any{
			"@type":       typeURL,
			"valueBase64": b64,
		}
		if rawFields, ok := decodeUnknownWireFields(rawVal, 0); ok && len(rawFields) > 0 {
			payload["rawFields"] = rawFields
		}
		return domain.GRPCErrorDetail{
			TypeURL:     typeURL,
			TypeName:    typeName,
			JSON:        marshalIndentedJSON(payload),
			ValueBase64: b64,
			UnknownType: true,
		}
	}

	msg := mt.New().Interface()
	if err := proto.Unmarshal(rawVal, msg); err != nil {
		b64 := base64.StdEncoding.EncodeToString(rawVal)
		payload := map[string]any{
			"@type":          typeURL,
			"unmarshalError": err.Error(),
			"valueBase64":    b64,
		}
		return domain.GRPCErrorDetail{
			TypeURL:     typeURL,
			TypeName:    typeName,
			JSON:        marshalIndentedJSON(payload),
			ValueBase64: b64,
			DecodeError: err.Error(),
		}
	}

	marshaler := protojson.MarshalOptions{
		Multiline: true,
		Indent:    "  ",
		Resolver:  detailResolver,
	}
	b, err := marshaler.Marshal(anyDetail)
	if err != nil {
		b64 := base64.StdEncoding.EncodeToString(rawVal)
		payload := map[string]any{
			"@type":        typeURL,
			"marshalError": err.Error(),
			"valueBase64":  b64,
		}
		return domain.GRPCErrorDetail{
			TypeURL:     typeURL,
			TypeName:    typeName,
			JSON:        marshalIndentedJSON(payload),
			ValueBase64: b64,
			DecodeError: err.Error(),
		}
	}

	return domain.GRPCErrorDetail{
		TypeURL:  typeURL,
		TypeName: typeName,
		JSON:     normalizeIndentedJSON(b),
	}
}

type grpcStatusJSONDoc struct {
	Code       string            `json:"code"`
	CodeNumber int32             `json:"codeNumber"`
	Message    string            `json:"message"`
	Details    []json.RawMessage `json:"details,omitempty"`
}

func buildGRPCStatusJSON(st *status.Status, details []domain.GRPCErrorDetail) []byte {
	var codeNum int32
	if sp := st.Proto(); sp != nil {
		codeNum = sp.GetCode()
	}
	doc := grpcStatusJSONDoc{
		Code:       st.Code().String(),
		CodeNumber: codeNum,
		Message:    st.Message(),
	}
	if len(details) > 0 {
		doc.Details = make([]json.RawMessage, 0, len(details))
		for _, d := range details {
			if json.Valid([]byte(d.JSON)) {
				doc.Details = append(doc.Details, json.RawMessage(d.JSON))
			} else if fallback, err := json.Marshal(d.JSON); err == nil {
				doc.Details = append(doc.Details, json.RawMessage(fallback))
			}
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil
	}
	return b
}

func shortProtoTypeName(typeURL string) string {
	if idx := strings.LastIndexByte(typeURL, '/'); idx >= 0 {
		return typeURL[idx+1:]
	}
	return typeURL
}

func marshalIndentedJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}

func normalizeIndentedJSON(raw []byte) string {
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, raw); err != nil {
		return string(raw)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, compacted.Bytes(), "", "  "); err != nil {
		return string(raw)
	}
	return indented.String()
}

// globalFirstResolver checks protoregistry.GlobalTypes before dynamic descriptors
// so standard google.rpc.* messages always use compiled up-to-date definitions.
type globalFirstResolver struct {
	global  *protoregistry.Types
	dynamic *dynamicpb.Types
}

func (r *globalFirstResolver) FindMessageByName(name protoreflect.FullName) (protoreflect.MessageType, error) {
	if mt, err := r.global.FindMessageByName(name); err == nil {
		return mt, nil
	}
	return r.dynamic.FindMessageByName(name)
}

func (r *globalFirstResolver) FindMessageByURL(typeURL string) (protoreflect.MessageType, error) {
	if mt, err := r.global.FindMessageByURL(typeURL); err == nil {
		return mt, nil
	}
	return r.dynamic.FindMessageByURL(typeURL)
}

func (r *globalFirstResolver) FindExtensionByName(field protoreflect.FullName) (protoreflect.ExtensionType, error) {
	if ext, err := r.global.FindExtensionByName(field); err == nil {
		return ext, nil
	}
	return r.dynamic.FindExtensionByName(field)
}

func (r *globalFirstResolver) FindExtensionByNumber(message protoreflect.FullName, field protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	if ext, err := r.global.FindExtensionByNumber(message, field); err == nil {
		return ext, nil
	}
	return r.dynamic.FindExtensionByNumber(message, field)
}

const (
	maxUnknownWireDepth  = 5
	maxUnknownWireFields = 128
	maxSafeJSInt         = (1 << 53) - 1
)

// decodeUnknownWireFields performs bounded best-effort decoding of an unknown protobuf
// wire payload so custom error details remain inspectable without compiled descriptors.
func decodeUnknownWireFields(data []byte, depth int) (map[string]any, bool) {
	if len(data) == 0 || depth > maxUnknownWireDepth {
		return nil, false
	}
	out := make(map[string]any)
	fieldCount := 0
	for len(data) > 0 {
		fieldCount++
		if fieldCount > maxUnknownWireFields {
			return nil, false
		}
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 || num <= 0 {
			return nil, false
		}
		data = data[n:]

		var val any
		switch typ {
		case protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return nil, false
			}
			data = data[m:]
			if v > maxSafeJSInt {
				val = strconv.FormatUint(v, 10)
			} else {
				val = v
			}
		case protowire.Fixed32Type:
			v, m := protowire.ConsumeFixed32(data)
			if m < 0 {
				return nil, false
			}
			data = data[m:]
			val = v
		case protowire.Fixed64Type:
			v, m := protowire.ConsumeFixed64(data)
			if m < 0 {
				return nil, false
			}
			data = data[m:]
			if v > maxSafeJSInt {
				val = strconv.FormatUint(v, 10)
			} else {
				val = v
			}
		case protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return nil, false
			}
			data = data[m:]
			val = decodeUnknownBytesValue(v, depth)
		case protowire.StartGroupType:
			v, m := protowire.ConsumeGroup(num, data)
			if m < 0 {
				return nil, false
			}
			data = data[m:]
			if depth < maxUnknownWireDepth {
				if sub, ok := decodeUnknownWireFields(v, depth+1); ok && len(sub) > 0 {
					val = sub
				} else {
					val = "base64:" + base64.StdEncoding.EncodeToString(v)
				}
			} else {
				val = "base64:" + base64.StdEncoding.EncodeToString(v)
			}
		default:
			return nil, false
		}

		key := strconv.Itoa(int(num))
		if existing, ok := out[key]; ok {
			if list, isSlice := existing.([]any); isSlice {
				out[key] = append(list, val)
			} else {
				out[key] = []any{existing, val}
			}
		} else {
			out[key] = val
		}
	}
	return out, len(out) > 0
}

func decodeUnknownBytesValue(v []byte, depth int) any {
	if len(v) == 0 {
		return ""
	}
	if isCleanPrintableUTF8(v, false) {
		return string(v)
	}
	if depth < maxUnknownWireDepth {
		if sub, ok := decodeUnknownWireFields(v, depth+1); ok && len(sub) > 0 {
			return sub
		}
	}
	if isCleanPrintableUTF8(v, true) {
		return string(v)
	}
	return "base64:" + base64.StdEncoding.EncodeToString(v)
}

func isCleanPrintableUTF8(b []byte, allowLeadingControl bool) bool {
	if !utf8.Valid(b) {
		return false
	}
	first := true
	for _, r := range string(b) {
		if first && !allowLeadingControl && r < 0x20 {
			return false
		}
		first = false
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
		if r == 0x7f {
			return false
		}
	}
	return true
}
