package domain

import "time"

// SchemaVersion is the persisted JSON format version for workspaces, collections,
// environments, and portable exports.
const SchemaVersion = 1

// Protocol represents the transport protocol of an operation or request.
type Protocol string

const (
	ProtocolUnknown Protocol = ""
	ProtocolHTTP    Protocol = "http"
	ProtocolGRPC    Protocol = "grpc"
)

// SourceKind identifies how a collection source provides operations.
type SourceKind string

const (
	SourceKindUnknown    SourceKind = ""
	SourceKindProto      SourceKind = "proto"
	SourceKindReflection SourceKind = "reflection"
	SourceKindOpenAPI    SourceKind = "openapi"
)

// BodyMode identifies the HTTP request body encoding.
type BodyMode string

const (
	BodyModeNone       BodyMode = "none"
	BodyModeJSON       BodyMode = "json"
	BodyModeForm       BodyMode = "form-urlencoded"
	BodyModeMultipart  BodyMode = "multipart"
	BodyModeRaw        BodyMode = "raw"
	BodyModeBinaryFile BodyMode = "binary"
)

// AuthMode identifies how an auth profile authenticates requests.
type AuthMode string

const (
	AuthModeNone      AuthMode = "none"
	AuthModeBearer    AuthMode = "bearer"
	AuthModeAutoLogin AuthMode = "auto-login"
)

// TLSMode identifies certificate verification and transport encryption mode.
type TLSMode string

const (
	TLSModeSystem    TLSMode = "system"
	TLSModeCustomCA  TLSMode = "custom-ca"
	TLSModeMTLS      TLSMode = "mtls"
	TLSModeInsecure  TLSMode = "insecure"
	TLSModePlaintext TLSMode = "plaintext"
)

// KeyValue represents an ordered header, query param, form field, or metadata entry.
type KeyValue struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Enabled bool   `json:"enabled"`
}

// MultipartField represents a single field in a multipart/form-data HTTP request.
type MultipartField struct {
	Name          string `json:"name"`
	Value         string `json:"value,omitempty"`
	IsFile        bool   `json:"isFile,omitempty"`
	FileBindingID string `json:"fileBindingId,omitempty"`
	Enabled       bool   `json:"enabled"`
}

// WorkspaceMeta is stored in <workspace>/zond.json.
type WorkspaceMeta struct {
	SchemaVersion int             `json:"schemaVersion"`
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Collections   []CollectionRef `json:"collections"`
}

// CollectionRef links zond.json to collections/<id>.json.
type CollectionRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Collection is stored in <workspace>/collections/<id>.json.
type Collection struct {
	SchemaVersion  int             `json:"schemaVersion"`
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Revision       int64           `json:"revision"`
	Variables      []Variable      `json:"variables,omitempty"`
	Sources        []Source        `json:"sources,omitempty"`
	Operations     []Operation     `json:"operations,omitempty"`
	Variants       []Variant       `json:"variants,omitempty"`
	ManualRequests []ManualRequest `json:"manualRequests,omitempty"`
	Archive        []ArchivedOp    `json:"archive,omitempty"`
	// DescriptorSetB64 holds stripped FileDescriptorSet bytes encoded in base64
	// so gRPC operations remain runnable offline or after portable export.
	DescriptorSetB64 string `json:"descriptorSetB64,omitempty"`
}

// Source describes a contract source (proto files, Swagger/OpenAPI file/URL, or gRPC reflection).
type Source struct {
	ID             string       `json:"id"`
	Kind           SourceKind   `json:"kind"`
	Name           string       `json:"name"`
	Files          []string     `json:"files,omitempty"`          // relative to workspace or local binding IDs
	ImportRoots    []string     `json:"importRoots,omitempty"`    // relative to workspace or local binding IDs
	URL            string       `json:"url,omitempty"`            // OpenAPI URL template, e.g. {{baseURL}}/swagger.json
	Target         string       `json:"target,omitempty"`         // gRPC reflection target template, e.g. {{grpcTarget}}
	AuthProfileID  string       `json:"authProfileId,omitempty"`  // optional auth profile for URL/reflection
	ContentHash    string       `json:"contentHash,omitempty"`    // SHA-256 of normalized source snapshot
	ETag           string       `json:"etag,omitempty"`           // HTTP ETag for URL sources
	LastModified   string       `json:"lastModified,omitempty"`   // HTTP Last-Modified for URL sources
	SchemaOrigin   string       `json:"schemaOrigin,omitempty"`   // e.g. "fetched from dev, 12:30"
	Stale          bool         `json:"stale,omitempty"`          // true if last sync failed
	LastSyncError  string       `json:"lastSyncError,omitempty"`  // last parse/network error without losing snapshot
	LastSyncedAt   time.Time    `json:"lastSyncedAt,omitzero"`    // timestamp of last successful sync
	TrackedFiles   []TrackedRef `json:"trackedFiles,omitempty"`   // direct + transitive imports/$refs
	HasExternalRef bool         `json:"hasExternalRef,omitempty"` // local binding required outside workspace
}

// TrackedRef records file metadata for quick mtime/size change checks before hashing.
type TrackedRef struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	ModUnixNS int64  `json:"modUnixNs"`
	SHA256    string `json:"sha256"`
}

// Operation is a generated REST or unary gRPC contract entry inside a Collection.
type Operation struct {
	Key              string              `json:"key"`      // stable key: sourceId + ":" + fullMethod or operationId / method+positionalPath
	SourceID         string              `json:"sourceId"` // owning Source.ID
	Protocol         Protocol            `json:"protocol"`
	Group            string              `json:"group"` // gRPC service name or OpenAPI tag
	GroupDescription string              `json:"groupDescription,omitempty"`
	Name             string              `json:"name"`
	Description      string              `json:"description,omitempty"`
	Deprecated       bool                `json:"deprecated,omitempty"`
	Method           string              `json:"method"` // HTTP method (GET, POST...) or "UNARY"
	Path             string              `json:"path"`   // HTTP path template or gRPC full method "/pkg.Svc/Method"
	PathParams       []ParamSpec         `json:"pathParams,omitempty"`
	QueryParams      []ParamSpec         `json:"queryParams,omitempty"`
	HeaderParams     []ParamSpec         `json:"headerParams,omitempty"`
	ContentType      string              `json:"contentType,omitempty"`
	DefaultBody      string              `json:"defaultBody,omitempty"`
	RequestType      string              `json:"requestType,omitempty"`  // gRPC full message name
	ResponseType     string              `json:"responseType,omitempty"` // gRPC full message name
	RequiredFields   []string            `json:"requiredFields,omitempty"`
	FieldTypes       map[string]string   `json:"fieldTypes,omitempty"` // flat JSON path -> type name for breaking-change detection
	EnumValues       map[string][]string `json:"enumValues,omitempty"`
	OneofGroups      []OneofGroup        `json:"oneofGroups,omitempty"`      // mutually exclusive request body field groups
	DeprecatedFields []string            `json:"deprecatedFields,omitempty"` // canonical dotted paths of deprecated request body fields
	DeprecatedEnums  map[string][]string `json:"deprecatedEnums,omitempty"`  // canonical dotted field path -> deprecated enum value names
	FieldAliases     map[string]string   `json:"fieldAliases,omitempty"`     // parent-canonical + proto snake_case key -> canonical jsonName
	SuggestedBase    string              `json:"suggestedBase,omitempty"`
	SuggestsBearer   bool                `json:"suggestsBearer,omitempty"`
}

// OneofGroup describes a set of mutually exclusive request body fields under a parent object path.
type OneofGroup struct {
	ParentPath string       `json:"parentPath,omitempty"` // "" for root, or canonical dotted path (e.g. "filter")
	Name       string       `json:"name"`                 // protobuf oneof name or OpenAPI group label
	Fields     []OneofField `json:"fields"`
}

// OneofField describes a single branch inside a OneofGroup.
type OneofField struct {
	JSONName   string `json:"jsonName"`
	ProtoName  string `json:"protoName,omitempty"`
	Deprecated bool   `json:"deprecated,omitempty"`
	SampleJSON string `json:"sampleJson,omitempty"`
}

// ParamSpec describes an operation parameter from OpenAPI.
type ParamSpec struct {
	Name        string   `json:"name"`
	Required    bool     `json:"required,omitempty"`
	Deprecated  bool     `json:"deprecated,omitempty"`
	Type        string   `json:"type,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Default     string   `json:"default,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Variant is a user-saved request attached to an Operation.
type Variant struct {
	ID              string            `json:"id"`
	OperationKey    string            `json:"operationKey"`
	Name            string            `json:"name"`
	Variables       []Variable        `json:"variables,omitempty"`
	AuthProfileID   string            `json:"authProfileId,omitempty"` // empty = inherit environment default
	URLOverride     string            `json:"urlOverride,omitempty"`
	PathValues      map[string]string `json:"pathValues,omitempty"`
	QueryParams     []KeyValue        `json:"queryParams,omitempty"`
	Headers         []KeyValue        `json:"headers,omitempty"`
	Metadata        []KeyValue        `json:"metadata,omitempty"`
	BodyMode        BodyMode          `json:"bodyMode,omitempty"`
	Body            string            `json:"body,omitempty"`
	FormFields      []KeyValue        `json:"formFields,omitempty"`
	MultipartFields []MultipartField  `json:"multipartFields,omitempty"`
	BinaryBindingID string            `json:"binaryBindingId,omitempty"`
	ContentType     string            `json:"contentType,omitempty"`
	TimeoutSeconds  int               `json:"timeoutSeconds,omitempty"`
	NeedsReview     bool              `json:"needsReview,omitempty"`
	ReviewReasons   []string          `json:"reviewReasons,omitempty"`
	UpdatedAt       time.Time         `json:"updatedAt,omitzero"`
}

// ManualRequest is a user-created HTTP request that does not belong to any Source.
type ManualRequest struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Method          string           `json:"method"`
	URL             string           `json:"url"`
	AuthProfileID   string           `json:"authProfileId,omitempty"`
	Variables       []Variable       `json:"variables,omitempty"`
	QueryParams     []KeyValue       `json:"queryParams,omitempty"`
	Headers         []KeyValue       `json:"headers,omitempty"`
	BodyMode        BodyMode         `json:"bodyMode,omitempty"`
	Body            string           `json:"body,omitempty"`
	FormFields      []KeyValue       `json:"formFields,omitempty"`
	MultipartFields []MultipartField `json:"multipartFields,omitempty"`
	BinaryBindingID string           `json:"binaryBindingId,omitempty"`
	ContentType     string           `json:"contentType,omitempty"`
	TimeoutSeconds  int              `json:"timeoutSeconds,omitempty"`
	UpdatedAt       time.Time        `json:"updatedAt,omitzero"`
}

// ArchivedOp keeps an operation that disappeared from its source together with its variants
// so the user can inspect or rebind them to a new operation.
type ArchivedOp struct {
	Operation  Operation `json:"operation"`
	Variants   []Variant `json:"variants"`
	ArchivedAt time.Time `json:"archivedAt,omitzero"`
}

// Variable is a named variable in a collection, environment, or variant.
// When Secret is true, Value is never persisted to workspace JSON or exports.
type Variable struct {
	Name   string `json:"name"`
	Value  string `json:"value,omitempty"`
	Secret bool   `json:"secret,omitempty"`
}

// Environment is stored in <workspace>/environments/<name>.json.
type Environment struct {
	SchemaVersion        int                      `json:"schemaVersion"`
	Name                 string                   `json:"name"`
	Variables            []Variable               `json:"variables,omitempty"`
	CollectionVars       map[string][]Variable    `json:"collectionVars,omitempty"` // colID -> collection-scoped overrides
	CollectionAuth       map[string]string        `json:"collectionAuth,omitempty"` // colID -> auth profile ID override ("none" disables auth)
	DefaultAuthProfileID string                   `json:"defaultAuthProfileId,omitempty"`
	AuthProfiles         []AuthProfile            `json:"authProfiles,omitempty"`
	TLSProfile           TLSProfileRef            `json:"tlsProfile"`
	HostTLSOverrides     map[string]TLSProfileRef `json:"hostTlsOverrides,omitempty"`
}

// AuthProfile defines authentication settings for requests in an environment.
type AuthProfile struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	Mode         AuthMode         `json:"mode"`
	BearerSecret string           `json:"bearerSecret,omitempty"` // secret variable name for manual Bearer
	HeaderName   string           `json:"headerName,omitempty"`   // default: Authorization (HTTP) / authorization (gRPC)
	HeaderPrefix string           `json:"headerPrefix,omitempty"` // default: "Bearer" (space added automatically after scheme prefixes)
	Login        *AutoLoginConfig `json:"login,omitempty"`
}

// AutoLoginConfig describes an HTTP login request and JSON Pointer variable extraction.
type AutoLoginConfig struct {
	Method          string        `json:"method"` // POST by default
	URL             string        `json:"url"`
	BodyMode        BodyMode      `json:"bodyMode"` // json or form-urlencoded
	Headers         []KeyValue    `json:"headers,omitempty"`
	Body            string        `json:"body,omitempty"`
	FormFields      []KeyValue    `json:"formFields,omitempty"`
	Extractions     []JSONExtract `json:"extractions"`
	TokenVar        string        `json:"tokenVar"`                  // extracted variable name used as token
	ExpiresInPtr    string        `json:"expiresInPtr,omitempty"`    // optional JSON Pointer to TTL in seconds
	FallbackTTLSecs int           `json:"fallbackTtlSecs,omitempty"` // optional fixed TTL in seconds
}

// JSONExtract maps a JSON Pointer (RFC 6901) to a runtime variable name.
type JSONExtract struct {
	Variable    string `json:"variable"`
	JSONPointer string `json:"jsonPointer"`
	Secret      bool   `json:"secret"` // defaults to true for extracted values
}

// TLSProfileRef holds shareable TLS settings; local file paths live in LocalBindings.
type TLSProfileRef struct {
	Mode              TLSMode `json:"mode"`
	CABindingID       string  `json:"caBindingId,omitempty"`
	ClientCertBindID  string  `json:"clientCertBindingId,omitempty"`
	ClientKeyBindID   string  `json:"clientKeyBindingId,omitempty"`
	KeyPassSecretName string  `json:"keyPassSecretName,omitempty"`
}

// ProxyConfig configures optional HTTP(S) proxy settings (stored locally, never exported).
type ProxyConfig struct {
	URL     string   `json:"url,omitempty"`
	NoProxy []string `json:"noProxy,omitempty"`
}

// TrustedRecipient authorizes sending secrets/tokens of a specific environment to host:port.
type TrustedRecipient struct {
	Environment    string    `json:"environment"`
	HostPort       string    `json:"hostPort"`
	AllowPlaintext bool      `json:"allowPlaintext,omitempty"` // loopback only
	ResolvedIP     string    `json:"resolvedIp,omitempty"`
	TrustedAt      time.Time `json:"trustedAt,omitzero"`
}

// LocalBindings is stored in os.UserConfigDir()/zond/bindings/<workspaceID>.json.
// It keeps machine-local absolute paths, TLS files, proxy settings, and trusted hosts.
type LocalBindings struct {
	SchemaVersion     int                    `json:"schemaVersion"`
	WorkspaceID       string                 `json:"workspaceId"`
	FilePaths         map[string]string      `json:"filePaths,omitempty"` // bindingID -> absolute local path
	TrustedRecipients []TrustedRecipient     `json:"trustedRecipients,omitempty"`
	Proxy             ProxyConfig            `json:"proxy"`
	EnvProxies        map[string]ProxyConfig `json:"envProxies,omitempty"`
}
