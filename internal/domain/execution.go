package domain

import "time"

// ErrorKind categorizes execution failures clearly for the UI (§5).
type ErrorKind string

const (
	ErrorKindNone          ErrorKind = ""
	ErrorKindValidation    ErrorKind = "validation"
	ErrorKindTrustRequired ErrorKind = "trust_required"
	ErrorKindAuth          ErrorKind = "auth"
	ErrorKindTLS           ErrorKind = "tls"
	ErrorKindNetwork       ErrorKind = "network"
	ErrorKindTimeout       ErrorKind = "timeout"
	ErrorKindCanceled      ErrorKind = "canceled"
	ErrorKindServer        ErrorKind = "server"
)

// TrustPrompt carries details when user confirmation is needed before sending
// secrets to a new host:port or connecting to a link-local/metadata address.
type TrustPrompt struct {
	Environment    string `json:"environment"`
	HostPort       string `json:"hostPort"`
	ResolvedIP     string `json:"resolvedIp,omitempty"`
	Reason         string `json:"reason"` // "secret_host", "link_local", "plaintext_loopback", "external_ref"
	AllowPlaintext bool   `json:"allowPlaintext,omitempty"`
	ViaProxy       bool   `json:"viaProxy,omitempty"`
}

// ExecutionRequest is a frozen snapshot sent from UI/app to the HTTP or gRPC runner.
type ExecutionRequest struct {
	CallID          string            `json:"callId"`
	CollectionID    string            `json:"collectionId,omitempty"`
	OperationKey    string            `json:"operationKey,omitempty"`
	VariantID       string            `json:"variantId,omitempty"`
	ManualRequestID string            `json:"manualRequestId,omitempty"`
	Protocol        Protocol          `json:"protocol"`
	EnvironmentName string            `json:"environmentName,omitempty"`
	AuthProfileID   string            `json:"authProfileId,omitempty"`
	Method          string            `json:"method"`
	URL             string            `json:"url"` // HTTP URL or gRPC target (host:port)
	FullMethod      string            `json:"fullMethod,omitempty"`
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
	SendAnyway      bool              `json:"sendAnyway,omitempty"` // bypass "needs review" warning
	AllowLinkLocal  bool              `json:"allowLinkLocal,omitempty"`
	Variables       []Variable        `json:"variables,omitempty"`
}

// ExecutionResponse holds normalized HTTP or gRPC output.
// All large numeric values and JSON bodies are transferred as strings to avoid JS Number precision loss.
type ExecutionResponse struct {
	CallID         string   `json:"callId"`
	Protocol       Protocol `json:"protocol"`
	ResolvedTarget string   `json:"resolvedTarget,omitempty"`
	InsecureTLS    bool     `json:"insecureTls,omitempty"`
	DurationMs     int64    `json:"durationMs"`
	SizeBytes      int64    `json:"sizeBytes"`
	Truncated      bool     `json:"truncated,omitempty"`
	// HTTP fields
	StatusCode       int        `json:"statusCode,omitempty"`
	StatusText       string     `json:"statusText,omitempty"`
	Headers          []KeyValue `json:"headers,omitempty"` // preserves repeated headers
	RedirectLocation string     `json:"redirectLocation,omitempty"`
	ContentType      string     `json:"contentType,omitempty"`
	IsJSON           bool       `json:"isJson,omitempty"`
	IsBinary         bool       `json:"isBinary,omitempty"`
	RawBody          string     `json:"rawBody,omitempty"`
	FormattedJSON    string     `json:"formattedJson,omitempty"`
	HexPreview       string     `json:"hexPreview,omitempty"`
	// gRPC fields
	GRPCCode         string            `json:"grpcCode,omitempty"`
	GRPCCodeNumber   int32             `json:"grpcCodeNumber,omitempty"`
	GRPCMessage      string            `json:"grpcMessage,omitempty"`
	GRPCDetails      []string          `json:"grpcDetails,omitempty"` // ProtoJSON formatted google.rpc.Status details
	GRPCErrorDetails []GRPCErrorDetail `json:"grpcErrorDetails,omitempty"`
	InitialMetadata  []KeyValue        `json:"initialMetadata,omitempty"`
	Trailers         []KeyValue        `json:"trailers,omitempty"`
	// Error classification
	ErrorKind    ErrorKind    `json:"errorKind,omitempty"`
	ErrorMessage string       `json:"errorMessage,omitempty"`
	TrustPrompt  *TrustPrompt `json:"trustPrompt,omitempty"`
	Timestamp    time.Time    `json:"timestamp,omitzero"`
}

// GRPCErrorDetail represents a single google.protobuf.Any entry from google.rpc.Status.details.
type GRPCErrorDetail struct {
	TypeURL     string `json:"typeUrl"`
	TypeName    string `json:"typeName"`
	JSON        string `json:"json,omitempty"`
	ValueBase64 string `json:"valueBase64,omitempty"`
	DecodeError string `json:"decodeError,omitempty"`
	UnknownType bool   `json:"unknownType,omitempty"`
}

// SyncResult describes what changed during a source synchronization.
type SyncResult struct {
	SourceID         string           `json:"sourceId"`
	Changed          bool             `json:"changed"`
	AddedOps         []string         `json:"addedOps,omitempty"`
	UpdatedOps       []string         `json:"updatedOps,omitempty"`
	ArchivedOps      []string         `json:"archivedOps,omitempty"`
	AffectedVariants []VariantWarning `json:"affectedVariants,omitempty"`
	SchemaOrigin     string           `json:"schemaOrigin,omitempty"`
	Error            string           `json:"error,omitempty"`
	TrustPrompt      *TrustPrompt     `json:"trustPrompt,omitempty"`
}

// VariantWarning reports why a saved variant was marked "needs review".
type VariantWarning struct {
	VariantID    string   `json:"variantId"`
	VariantName  string   `json:"variantName"`
	OperationKey string   `json:"operationKey"`
	Reasons      []string `json:"reasons"`
}

// Draft persists unsaved user edits in os.UserCacheDir().
type Draft struct {
	WorkspaceID  string           `json:"workspaceId"`
	Key          string           `json:"key"` // variantId, manualRequestId, or operationKey
	CollectionID string           `json:"collectionId,omitempty"`
	Request      ExecutionRequest `json:"request"`
	Dirty        bool             `json:"dirty"`
	SavedAt      time.Time        `json:"savedAt,omitzero"`
}

// ExportBundle is the portable Zond JSON export format (§6).
// Whitelist-only: never contains secret values, login results, response history,
// local file bindings, TLS files, proxy settings, or trusted recipients.
type ExportBundle struct {
	SchemaVersion int           `json:"schemaVersion"`
	Format        string        `json:"format"` // "zond-export"
	ExportedAt    time.Time     `json:"exportedAt"`
	Collection    Collection    `json:"collection"`
	Environments  []Environment `json:"environments,omitempty"`
}

// ImportReport summarizes what happened on import and what user action remains.
type ImportReport struct {
	CollectionID    string          `json:"collectionId"`
	CollectionName  string          `json:"collectionName"`
	BackupPath      string          `json:"backupPath,omitempty"`
	MissingSecrets  []MissingSecret `json:"missingSecrets,omitempty"`
	SourcesToRebind []SourceRebind  `json:"sourcesToRebind,omitempty"`
	EnvsImported    []string        `json:"envsImported,omitempty"`
	ConflictExists  bool            `json:"conflictExists,omitempty"`
}

// MissingSecret identifies a secret variable name that needs a value after import.
type MissingSecret struct {
	Environment string `json:"environment"`
	Name        string `json:"name"`
}

// SourceRebind identifies an imported source that can be rebound to local files.
type SourceRebind struct {
	SourceID string     `json:"sourceId"`
	Name     string     `json:"name"`
	Kind     SourceKind `json:"kind"`
}
