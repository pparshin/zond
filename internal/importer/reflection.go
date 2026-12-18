package importer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	refv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	refv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/template"
)

// ReflectionInput holds everything needed to discover services from a gRPC server.
type ReflectionInput struct {
	WorkspaceID    string
	SourceID       string
	TargetTemplate string
	Environment    domain.Environment
	AuthProfileID  string
	Bindings       domain.LocalBindings
	BaseVars       map[string]template.VarValue
	AllowLinkLocal bool
	SecretStore    secrets.Store
	AuthManager    *auth.Manager
}

// ImportGRPCReflection discovers unary gRPC services via Server Reflection (v1 first,
// falling back to v1alpha only on Unimplemented), passing TLS and auth metadata on stream open (§5).
func ImportGRPCReflection(ctx context.Context, in ReflectionInput) (ImportSnapshot, error) {
	// 1. Resolve auth metadata (manual Bearer or auto-login).
	var authRes auth.ResolvedAuth
	if in.AuthManager != nil {
		var err error
		authRes, err = in.AuthManager.Resolve(ctx, auth.ResolveInput{
			WorkspaceID:    in.WorkspaceID,
			Environment:    in.Environment,
			ProfileID:      in.AuthProfileID,
			Protocol:       domain.ProtocolGRPC,
			Bindings:       in.Bindings,
			BaseVars:       in.BaseVars,
			AllowLinkLocal: in.AllowLinkLocal,
		})
		if err != nil {
			return ImportSnapshot{}, fmt.Errorf("reflection auth: %w", err)
		}
	}

	scope := template.NewScope(in.BaseVars, authRes.ExtractedVars)
	targetRes, err := scope.Expand(in.TargetTemplate)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("expand reflection target: %w", err)
	}
	usedSecrets := targetRes.UsedSecrets || authRes.UsedAuth

	target, err := netguard.ParseGRPCTarget(targetRes.Value)
	if err != nil {
		return ImportSnapshot{}, err
	}

	tlsProfile := netguard.EffectiveTLSProfile(in.Environment, target)
	target = target.WithPlaintext(tlsProfile.Mode == domain.TLSModePlaintext)

	proxyCfg := netguard.ResolveProxyConfig(in.Environment.Name, in.Bindings)
	proxyURL, err := netguard.MatchProxy(proxyCfg, target)
	if err != nil {
		return ImportSnapshot{}, err
	}

	policy, err := netguard.CheckRequestPolicy(ctx, netguard.PolicyInput{
		Environment:    in.Environment.Name,
		Target:         target,
		HasSecrets:     usedSecrets,
		AllowLinkLocal: in.AllowLinkLocal,
		ViaProxy:       proxyURL != nil,
		Bindings:       in.Bindings,
	})
	if err != nil {
		return ImportSnapshot{}, err
	}

	tlsRes, err := netguard.BuildTLSConfig(netguard.TLSConfigInput{
		Profile:     tlsProfile,
		Bindings:    in.Bindings,
		SecretStore: in.SecretStore,
		WorkspaceID: in.WorkspaceID,
		Environment: in.Environment.Name,
		ServerName:  target.Host(),
	})
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("reflection TLS config: %w", err)
	}

	creds := credentials.NewTLS(tlsRes.Config)
	if tlsRes.Plaintext {
		creds = insecure.NewCredentials()
	}

	conn, err := grpc.NewClient(
		"passthrough:///"+target.HostPort(),
		grpc.WithTransportCredentials(creds),
		grpc.WithContextDialer(netguard.NewGRPCDialer(policy, proxyURL)),
	)
	if err != nil {
		return ImportSnapshot{}, fmt.Errorf("dial reflection server: %w", err)
	}
	defer func() { _ = conn.Close() }()

	callCtx := ctx
	if authRes.UsedAuth {
		callCtx = metadata.NewOutgoingContext(ctx, metadata.Pairs(
			strings.ToLower(authRes.HeaderName), authRes.HeaderValue,
		))
	}

	fds, err := fetchReflectionWithFallback(callCtx, conn, in.AuthManager, authRes)
	if err != nil {
		return ImportSnapshot{}, err
	}

	ops, descB64, hash, err := CatalogFromDescriptorSet(in.SourceID, fds)
	if err != nil {
		return ImportSnapshot{}, err
	}
	return ImportSnapshot{
		Operations:       ops,
		DescriptorSetB64: descB64,
		ContentHash:      hash,
	}, nil
}

func fetchReflectionWithFallback(ctx context.Context, conn *grpc.ClientConn, authMgr *auth.Manager, authRes auth.ResolvedAuth) (*descriptorpb.FileDescriptorSet, error) {
	fds, err := fetchReflectionV1(ctx, conn)
	if err == nil {
		return fds, nil
	}

	st, ok := status.FromError(err)
	if !ok {
		return nil, fmt.Errorf("reflection v1 failed: %w", err)
	}
	if authErr := handleReflectionAuthError(st, authMgr, authRes); authErr != nil {
		return nil, authErr
	}
	if st.Code() != codes.Unimplemented {
		return nil, fmt.Errorf("reflection v1 failed: %w", err)
	}

	fds, err = fetchReflectionV1Alpha(ctx, conn)
	if err == nil {
		return fds, nil
	}
	st2, ok2 := status.FromError(err)
	if !ok2 {
		return nil, fmt.Errorf("reflection v1alpha failed: %w", err)
	}
	if authErr := handleReflectionAuthError(st2, authMgr, authRes); authErr != nil {
		return nil, authErr
	}
	if st2.Code() == codes.Unimplemented {
		return nil, errors.New("gRPC Reflection is disabled on server; select local .proto files instead")
	}
	return nil, fmt.Errorf("reflection v1alpha failed: %w", err)
}

func handleReflectionAuthError(st *status.Status, authMgr *auth.Manager, authRes auth.ResolvedAuth) error {
	if st.Code() != codes.Unauthenticated && st.Code() != codes.PermissionDenied {
		return nil
	}
	if st.Code() == codes.Unauthenticated && authMgr != nil && authRes.CacheKey != "" {
		authMgr.InvalidateToken(authRes.CacheKey, authRes.Token)
	}
	return fmt.Errorf("reflection authorization error (%s): %s", st.Code(), st.Message())
}

func fetchReflectionV1(ctx context.Context, conn *grpc.ClientConn) (*descriptorpb.FileDescriptorSet, error) {
	client := refv1.NewServerReflectionClient(conn)
	stream, err := client.ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.CloseSend() }()

	if err := stream.Send(&refv1.ServerReflectionRequest{
		MessageRequest: &refv1.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
	}
	listResp := resp.GetListServicesResponse()
	if listResp == nil {
		return nil, errors.New("unexpected empty reflection list_services response")
	}

	filesByName := make(map[string]*descriptorpb.FileDescriptorProto)
	var pendingDeps []string

	recordBytes := func(rawList [][]byte) error {
		for _, b := range rawList {
			var fdp descriptorpb.FileDescriptorProto
			if err := proto.Unmarshal(b, &fdp); err != nil {
				return fmt.Errorf("unmarshal reflected descriptor: %w", err)
			}
			if _, ok := filesByName[fdp.GetName()]; !ok {
				filesByName[fdp.GetName()] = &fdp
				pendingDeps = append(pendingDeps, fdp.GetDependency()...)
			}
		}
		return nil
	}

	for _, svc := range listResp.GetService() {
		name := svc.GetName()
		if strings.HasPrefix(name, "grpc.reflection.") {
			continue
		}
		if err := stream.Send(&refv1.ServerReflectionRequest{
			MessageRequest: &refv1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: name},
		}); err != nil {
			return nil, err
		}
		r, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if errResp := r.GetErrorResponse(); errResp != nil {
			return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
		}
		if fdResp := r.GetFileDescriptorResponse(); fdResp != nil {
			if err := recordBytes(fdResp.GetFileDescriptorProto()); err != nil {
				return nil, err
			}
		}
	}

	// Fetch any missing transitive dependencies by filename.
	for i := 0; i < len(pendingDeps); i++ {
		dep := pendingDeps[i]
		if _, ok := filesByName[dep]; ok {
			continue
		}
		if err := stream.Send(&refv1.ServerReflectionRequest{
			MessageRequest: &refv1.ServerReflectionRequest_FileByFilename{FileByFilename: dep},
		}); err != nil {
			return nil, err
		}
		r, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if fdResp := r.GetFileDescriptorResponse(); fdResp != nil {
			if err := recordBytes(fdResp.GetFileDescriptorProto()); err != nil {
				return nil, err
			}
		}
	}

	fds := &descriptorpb.FileDescriptorSet{
		File: make([]*descriptorpb.FileDescriptorProto, 0, len(filesByName)),
	}
	for _, f := range filesByName {
		fds.File = append(fds.File, f)
	}
	return fds, nil
}

//nolint:staticcheck // SA1019: grpc_reflection_v1alpha fallback is explicitly required by PLAN.md §3 & §5
func fetchReflectionV1Alpha(ctx context.Context, conn *grpc.ClientConn) (*descriptorpb.FileDescriptorSet, error) {
	client := refv1alpha.NewServerReflectionClient(conn)
	stream, err := client.ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.CloseSend() }()

	if err := stream.Send(&refv1alpha.ServerReflectionRequest{
		MessageRequest: &refv1alpha.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
	}
	listResp := resp.GetListServicesResponse()
	if listResp == nil {
		return nil, errors.New("unexpected empty reflection v1alpha list_services response")
	}

	filesByName := make(map[string]*descriptorpb.FileDescriptorProto)
	var pendingDeps []string

	recordBytes := func(rawList [][]byte) error {
		for _, b := range rawList {
			var fdp descriptorpb.FileDescriptorProto
			if err := proto.Unmarshal(b, &fdp); err != nil {
				return fmt.Errorf("unmarshal reflected descriptor: %w", err)
			}
			if _, ok := filesByName[fdp.GetName()]; !ok {
				filesByName[fdp.GetName()] = &fdp
				pendingDeps = append(pendingDeps, fdp.GetDependency()...)
			}
		}
		return nil
	}

	for _, svc := range listResp.GetService() {
		name := svc.GetName()
		if strings.HasPrefix(name, "grpc.reflection.") {
			continue
		}
		if err := stream.Send(&refv1alpha.ServerReflectionRequest{
			MessageRequest: &refv1alpha.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: name},
		}); err != nil {
			return nil, err
		}
		r, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if errResp := r.GetErrorResponse(); errResp != nil {
			return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
		}
		if fdResp := r.GetFileDescriptorResponse(); fdResp != nil {
			if err := recordBytes(fdResp.GetFileDescriptorProto()); err != nil {
				return nil, err
			}
		}
	}

	for i := 0; i < len(pendingDeps); i++ {
		dep := pendingDeps[i]
		if _, ok := filesByName[dep]; ok {
			continue
		}
		if err := stream.Send(&refv1alpha.ServerReflectionRequest{
			MessageRequest: &refv1alpha.ServerReflectionRequest_FileByFilename{FileByFilename: dep},
		}); err != nil {
			return nil, err
		}
		r, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if fdResp := r.GetFileDescriptorResponse(); fdResp != nil {
			if err := recordBytes(fdResp.GetFileDescriptorProto()); err != nil {
				return nil, err
			}
		}
	}

	fds := &descriptorpb.FileDescriptorSet{
		File: make([]*descriptorpb.FileDescriptorProto, 0, len(filesByName)),
	}
	for _, f := range filesByName {
		fds.File = append(fds.File, f)
	}
	return fds, nil
}
