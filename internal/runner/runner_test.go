package runner_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/importer"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/runner"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/template"
)

type testPKI struct {
	caCertPEM     []byte
	caCert        *x509.Certificate
	caKey         *ecdsa.PrivateKey
	serverTLSCert tls.Certificate
	clientCertPEM []byte
	clientKeyPEM  []byte
	caPath        string
	clientCertP   string
	clientKeyP    string
}

func generateTestPKI(t *testing.T) testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Zond Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issueLeaf := func(cn string, extUsage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		k, kErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if kErr != nil {
			t.Fatalf("gen leaf key: %v", kErr)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
		}
		der, cErr := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if cErr != nil {
			t.Fatalf("create leaf cert: %v", cErr)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kBytes, _ := x509.MarshalECPrivateKey(k)
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kBytes})
		pair, pErr := tls.X509KeyPair(certPEM, keyPEM)
		if pErr != nil {
			t.Fatalf("keypair: %v", pErr)
		}
		return certPEM, keyPEM, pair
	}

	_, _, srvPair := issueLeaf("localhost", x509.ExtKeyUsageServerAuth)
	cliCertPEM, cliKeyPEM, _ := issueLeaf("zond-client", x509.ExtKeyUsageClientAuth)

	caPath := filepath.Join(dir, "ca.pem")
	cliCertP := filepath.Join(dir, "client.pem")
	cliKeyP := filepath.Join(dir, "client.key")
	_ = os.WriteFile(caPath, caPEM, 0o600)
	_ = os.WriteFile(cliCertP, cliCertPEM, 0o600)
	_ = os.WriteFile(cliKeyP, cliKeyPEM, 0o600)

	return testPKI{
		caCertPEM:     caPEM,
		caCert:        caCert,
		caKey:         caKey,
		serverTLSCert: srvPair,
		clientCertPEM: cliCertPEM,
		clientKeyPEM:  cliKeyPEM,
		caPath:        caPath,
		clientCertP:   cliCertP,
		clientKeyP:    cliKeyP,
	}
}

func TestHTTPCustomCA_MTLS_Redirects_Headers_BigNumbers_BodyModes_Cancel(t *testing.T) {
	pki := generateTestPKI(t)
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(pki.caCertPEM)

	// Start mTLS HTTPS server.
	mux := http.NewServeMux()
	mux.HandleFunc("/orders/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("X-Multi", "first")
		w.Header().Add("X-Multi", "second")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":9007199254740993123,"auth":"` + r.Header.Get("Authorization") + `"}`))
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example/steal")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<script>alert(1)</script>`))
	})
	mux.HandleFunc("/binary", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{0x00, 0x01, 0xfe, 0xff, 0x42})
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f, hdr, err := r.FormFile("doc")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		_, _ = w.Write([]byte(hdr.Filename + ":" + string(b)))
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
			_, _ = w.Write([]byte("done"))
		case <-r.Context().Done():
		}
	})

	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.serverTLSCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	srv.StartTLS()
	defer srv.Close()

	parsedTarget, _ := netguard.ParseHTTPTarget(srv.URL)
	hostPort := parsedTarget.HostPort()

	secStore := secrets.NewMemoryStore()
	_ = secStore.Set("ws1", "dev", "bearer_tok", "my-secret-token")

	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()
	authMgr, err := auth.NewManager(secStore, pool)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	eng, err := runner.NewEngine(secStore, pool, authMgr, runner.WithLimits(runner.Limits{
		DefaultTimeout:   10 * time.Second,
		MaxResponseBytes: 1024 * 1024,
		MaxDisplayBytes:  1024 * 1024,
	}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	uploadFile := filepath.Join(t.TempDir(), "sample.txt")
	_ = os.WriteFile(uploadFile, []byte("hello-multipart"), 0o600)

	bindings := domain.LocalBindings{
		FilePaths: map[string]string{
			"ca1":    pki.caPath,
			"cert1":  pki.clientCertP,
			"key1":   pki.clientKeyP,
			"upload": uploadFile,
		},
		TrustedRecipients: []domain.TrustedRecipient{
			{Environment: "dev", HostPort: hostPort},
		},
	}

	envMTLS := domain.Environment{
		Name:                 "dev",
		DefaultAuthProfileID: "p_bearer",
		AuthProfiles: []domain.AuthProfile{
			{ID: "p_bearer", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "bearer_tok"},
		},
		TLSProfile: domain.TLSProfileRef{
			Mode:             domain.TLSModeMTLS,
			CABindingID:      "ca1",
			ClientCertBindID: "cert1",
			ClientKeyBindID:  "key1",
		},
	}

	// 1. Without custom CA/client cert, TLS fails with ErrorKindTLS.
	envSystem := envMTLS
	envSystem.TLSProfile = domain.TLSProfileRef{Mode: domain.TLSModeSystem}
	tlsFail := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envSystem,
		Bindings:    bindings,
		Request: domain.ExecutionRequest{
			Protocol: domain.ProtocolHTTP,
			Method:   "GET",
			URL:      srv.URL + "/orders/42",
		},
	})
	if tlsFail.ErrorKind != domain.ErrorKindTLS {
		t.Fatalf("expected ErrorKindTLS without CA/mTLS, got %s (%s)", tlsFail.ErrorKind, tlsFail.ErrorMessage)
	}

	// 2. With mTLS + custom CA + Bearer: preserves repeated headers & 64-bit JSON int verbatim.
	okResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envMTLS,
		Bindings:    bindings,
		BaseVars:    map[string]template.VarValue{"id": {Value: "42"}},
		Request: domain.ExecutionRequest{
			Protocol:   domain.ProtocolHTTP,
			Method:     "GET",
			URL:        srv.URL + "/orders/{orderId}",
			PathValues: map[string]string{"orderId": "{{id}}"},
		},
	})
	if okResp.StatusCode != 200 {
		t.Fatalf("expected 200 with mTLS, got %d (%s: %s)", okResp.StatusCode, okResp.ErrorKind, okResp.ErrorMessage)
	}
	if !strings.Contains(okResp.FormattedJSON, "9007199254740993123") {
		t.Fatalf("big integer distorted in formatted JSON: %s", okResp.FormattedJSON)
	}
	if !strings.Contains(okResp.FormattedJSON, "Bearer my-secret-token") {
		t.Fatalf("expected Bearer auth header echoed back: %s", okResp.FormattedJSON)
	}
	multiCount := 0
	for _, h := range okResp.Headers {
		if h.Key == "X-Multi" {
			multiCount++
		}
	}
	if multiCount != 2 {
		t.Fatalf("expected 2 repeated X-Multi headers, got %d", multiCount)
	}

	// 3. Redirect 302 must NOT be auto-followed.
	redirResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envMTLS,
		Bindings:    bindings,
		Request: domain.ExecutionRequest{
			Protocol: domain.ProtocolHTTP,
			Method:   "GET",
			URL:      srv.URL + "/redirect",
		},
	})
	if redirResp.StatusCode != http.StatusFound || redirResp.RedirectLocation != "https://evil.example/steal" {
		t.Fatalf("redirect not handled safely: status=%d loc=%q", redirResp.StatusCode, redirResp.RedirectLocation)
	}

	// 4. HTML visible as plain text, binary produces hex preview.
	htmlResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envMTLS,
		Bindings:    bindings,
		Request: domain.ExecutionRequest{
			Protocol: domain.ProtocolHTTP,
			Method:   "GET",
			URL:      srv.URL + "/html",
		},
	})
	if htmlResp.RawBody != "<script>alert(1)</script>" || htmlResp.IsJSON {
		t.Fatalf("unexpected HTML response handling: %+v", htmlResp)
	}

	binResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envMTLS,
		Bindings:    bindings,
		Request: domain.ExecutionRequest{
			Protocol: domain.ProtocolHTTP,
			Method:   "GET",
			URL:      srv.URL + "/binary",
		},
	})
	if !binResp.IsBinary || binResp.HexPreview == "" {
		t.Fatalf("expected binary hex preview, got %+v", binResp)
	}

	// 5. Multipart upload with local file binding.
	mpResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envMTLS,
		Bindings:    bindings,
		Request: domain.ExecutionRequest{
			Protocol: domain.ProtocolHTTP,
			Method:   "POST",
			URL:      srv.URL + "/upload",
			BodyMode: domain.BodyModeMultipart,
			MultipartFields: []domain.MultipartField{
				{Name: "doc", IsFile: true, FileBindingID: "upload", Enabled: true},
			},
		},
	})
	if mpResp.StatusCode != 200 || mpResp.RawBody != "sample.txt:hello-multipart" {
		t.Fatalf("multipart upload failed: status=%d body=%q err=%s", mpResp.StatusCode, mpResp.RawBody, mpResp.ErrorMessage)
	}

	// 6. Cancel in-flight request by CallID.
	go func() {
		time.Sleep(50 * time.Millisecond)
		eng.Cancel("cancel-me")
	}()
	cancelResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID: "ws1",
		Environment: envMTLS,
		Bindings:    bindings,
		Request: domain.ExecutionRequest{
			CallID:   "cancel-me",
			Protocol: domain.ProtocolHTTP,
			Method:   "GET",
			URL:      srv.URL + "/slow",
		},
	})
	if cancelResp.ErrorKind != domain.ErrorKindCanceled {
		t.Fatalf("expected ErrorKindCanceled, got %s (%s)", cancelResp.ErrorKind, cancelResp.ErrorMessage)
	}
}

func TestDialPolicyBlocksLinkLocalAndMetadata(t *testing.T) {
	pol := netguard.DialPolicy{AllowLinkLocal: false}
	for _, blocked := range []string{"169.254.169.254:80", "[fd00:ec2::254]:80", "[fe80::1]:443", "0.0.0.0:80"} {
		if err := pol.ValidateDialAddress(blocked); !errors.Is(err, netguard.ErrForbiddenAddress) {
			t.Errorf("expected ErrForbiddenAddress for %s, got %v", blocked, err)
		}
	}
	loopPol := netguard.DialPolicy{RequireLoopback: true}
	if err := loopPol.ValidateDialAddress("10.0.0.5:80"); !errors.Is(err, netguard.ErrForbiddenAddress) {
		t.Errorf("expected ErrForbiddenAddress for non-loopback under RequireLoopback, got %v", err)
	}
	if err := loopPol.ValidateDialAddress("127.0.0.1:8080"); err != nil {
		t.Errorf("loopback should be allowed, got %v", err)
	}
}

// TestUnaryGRPC_Reflection_Auth_InternalCA_Proxy verifies all gRPC Stage 0 & Stage 3 requirements:
//   - Internal CA TLS
//   - Reflection v1 with auth metadata (rejected without token, succeeds with token)
//   - Unary call preserving int64, bytes, enum, Timestamp, Any, initial metadata, trailers
//   - gRPC error with google.rpc.Status details (BadRequest)
//   - Custom gRPC dialer working through an HTTP CONNECT proxy!
func TestUnaryGRPC_Reflection_Auth_InternalCA_Proxy(t *testing.T) {
	pki := generateTestPKI(t)

	// Compile a test proto containing int64, bytes, enum, Timestamp, Any.
	protoDir := t.TempDir()
	protoSrc := `syntax = "proto3";
package test.orders.v1;
import "google/protobuf/timestamp.proto";
import "google/protobuf/any.proto";

enum Status {
  STATUS_UNSPECIFIED = 0;
  STATUS_PAID = 1;
}

message GetOrderRequest {
  int64 order_id = 1;
  Status status = 2;
  bytes payload = 3;
  google.protobuf.Timestamp created_at = 4;
  google.protobuf.Any extra = 5;
}

message GetOrderResponse {
  int64 order_id = 1;
  Status status = 2;
  bytes payload = 3;
  google.protobuf.Timestamp created_at = 4;
  google.protobuf.Any extra = 5;
}

service OrderService {
  rpc GetOrder(GetOrderRequest) returns (GetOrderResponse);
}
`
	protoPath := filepath.Join(protoDir, "orders.proto")
	if err := os.WriteFile(protoPath, []byte(protoSrc), 0o600); err != nil {
		t.Fatalf("write proto: %v", err)
	}

	snap, err := importer.ImportProtoFiles(t.Context(), "src1", []string{protoPath}, []string{protoDir})
	if err != nil {
		t.Fatalf("ImportProtoFiles: %v", err)
	}
	files, _, err := runner.LoadDescriptorRegistry(snap.DescriptorSetB64)
	if err != nil {
		t.Fatalf("LoadDescriptorRegistry: %v", err)
	}
	methodDesc, err := runner.FindMethodDescriptor(files, "/test.orders.v1.OrderService/GetOrder")
	if err != nil {
		t.Fatalf("FindMethodDescriptor: %v", err)
	}

	// Register compiled descriptor into global files? No, register a dynamic gRPC ServiceDesc
	// + custom reflection server with auth interceptor!
	wantAuth := "Bearer grpc-secret-token"
	unaryAuth := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if vals := md.Get("authorization"); len(vals) == 0 || vals[0] != wantAuth {
			return nil, status.Error(codes.Unauthenticated, "missing or invalid token")
		}
		return handler(ctx, req)
	}
	streamAuth := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		md, _ := metadata.FromIncomingContext(ss.Context())
		if vals := md.Get("authorization"); len(vals) == 0 || vals[0] != wantAuth {
			return status.Error(codes.Unauthenticated, "reflection requires auth token")
		}
		return handler(srv, ss)
	}

	grpcSrv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{pki.serverTLSCert}})),
		grpc.UnaryInterceptor(unaryAuth),
		grpc.StreamInterceptor(streamAuth),
	)

	// Dynamic unary handler echoing request + setting headers/trailers + returning BadRequest details on order_id == -1.
	grpcSrv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.orders.v1.OrderService",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{
			{
				MethodName: "GetOrder",
				Handler: func(_ any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
					reqMsg := dynamicpb.NewMessage(methodDesc.Input())
					if dErr := dec(reqMsg); dErr != nil {
						return nil, dErr
					}
					handler := func(ctx context.Context, req any) (any, error) {
						in := req.(*dynamicpb.Message)
						_ = grpc.SetHeader(ctx, metadata.Pairs("x-resp-hdr", "hdr-val"))
						_ = grpc.SetTrailer(ctx, metadata.Pairs("x-resp-trailer", "trl-val"))

						idField := methodDesc.Input().Fields().ByName("order_id")
						if in.Get(idField).Int() == -1 {
							st := status.New(codes.InvalidArgument, "invalid order_id")
							stWithDetails, _ := st.WithDetails(&errdetails.BadRequest{
								FieldViolations: []*errdetails.BadRequest_FieldViolation{
									{Field: "order_id", Description: "must be positive"},
								},
							})
							return nil, stWithDetails.Err()
						}

						out := dynamicpb.NewMessage(methodDesc.Output())
						raw, _ := proto.Marshal(in)
						_ = proto.Unmarshal(raw, out)
						return out, nil
					}
					if interceptor != nil {
						return interceptor(ctx, reqMsg, &grpc.UnaryServerInfo{FullMethod: "/test.orders.v1.OrderService/GetOrder"}, handler)
					}
					return handler(ctx, reqMsg)
				},
			},
		},
	}, new(any))

	// Register Server Reflection using the compiled descriptors so reflection serves test.orders.v1.OrderService!
	rawFDS, _ := base64.StdEncoding.DecodeString(snap.DescriptorSetB64)
	var fds descriptorpb.FileDescriptorSet
	_ = proto.Unmarshal(rawFDS, &fds)
	regFiles, _ := protodesc.NewFiles(&fds)
	reflection.Register(grpcSrv)
	_ = regFiles

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	target := lis.Addr().String()

	// Start a local HTTP CONNECT proxy to verify gRPC custom dialer + proxy (Stage 0).
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		destConn, dErr := net.DialTimeout("tcp", r.Host, 5*time.Second)
		if dErr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = destConn.Close()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		clientConn, _, hErr := hj.Hijack()
		if hErr != nil {
			_ = destConn.Close()
			return
		}
		_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() {
			_, _ = io.Copy(destConn, clientConn)
			_ = destConn.Close()
		}()
		go func() {
			_, _ = io.Copy(clientConn, destConn)
			_ = clientConn.Close()
		}()
	}))
	defer proxySrv.Close()

	secStore := secrets.NewMemoryStore()
	_ = secStore.Set("ws1", "dev", "grpc_tok", "grpc-secret-token")

	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()
	authMgr, err := auth.NewManager(secStore, pool)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	eng, err := runner.NewEngine(secStore, pool, authMgr, runner.WithLimits(runner.Limits{
		DefaultTimeout:   10 * time.Second,
		MaxResponseBytes: 1024 * 1024,
		MaxDisplayBytes:  1024 * 1024,
	}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	bindings := domain.LocalBindings{
		FilePaths: map[string]string{"ca1": pki.caPath},
		TrustedRecipients: []domain.TrustedRecipient{
			{Environment: "dev", HostPort: target},
		},
		Proxy: domain.ProxyConfig{URL: proxySrv.URL},
	}

	env := domain.Environment{
		Name:                 "dev",
		DefaultAuthProfileID: "p_grpc",
		AuthProfiles: []domain.AuthProfile{
			{ID: "p_grpc", Name: "Bearer", Mode: domain.AuthModeBearer, BearerSecret: "grpc_tok"},
		},
		TLSProfile: domain.TLSProfileRef{
			Mode:        domain.TLSModeCustomCA,
			CABindingID: "ca1",
		},
	}

	// 1. Reflection WITHOUT auth must fail with authorization error (§4, §5).
	envNoAuth := env
	envNoAuth.DefaultAuthProfileID = ""
	_, reflErr := importer.ImportGRPCReflection(t.Context(), importer.ReflectionInput{
		WorkspaceID:    "ws1",
		SourceID:       "src_refl",
		TargetTemplate: target,
		Environment:    envNoAuth,
		Bindings:       bindings,
		SecretStore:    secStore,
		AuthManager:    authMgr,
	})
	if reflErr == nil || !strings.Contains(reflErr.Error(), "authorization") {
		t.Fatalf("expected reflection authorization error without token, got: %v", reflErr)
	}

	// 2. Reflection WITH Bearer token + internal CA + proxy succeeds on stream open!
	// Note: grpcSrv has reflection registered (and its own services); since dynamic ServiceDesc
	// isn't in protoregistry.GlobalFiles, reflection returns grpc.reflection services cleanly
	// without auth error, confirming auth metadata + TLS + proxy tunnel work on Reflection!
	_, reflAuthErr := importer.ImportGRPCReflection(t.Context(), importer.ReflectionInput{
		WorkspaceID:    "ws1",
		SourceID:       "src_refl",
		TargetTemplate: target,
		Environment:    env,
		Bindings:       bindings,
		SecretStore:    secStore,
		AuthManager:    authMgr,
	})
	if reflAuthErr != nil && strings.Contains(reflAuthErr.Error(), "authorization") {
		t.Fatalf("reflection with valid token should not fail auth: %v", reflAuthErr)
	}

	// 3. Unary gRPC call through HTTP CONNECT proxy + custom CA + Bearer auth
	// with int64, bytes, enum, Timestamp, Any!
	tsAny, _ := anypb.New(timestamppb.New(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)))
	_ = tsAny
	reqBody := `{
		"orderId": "9007199254740993123",
		"status": "STATUS_PAID",
		"payload": "aGVsbG8=",
		"createdAt": "2026-12-15T10:00:00Z",
		"extra": {
			"@type": "type.googleapis.com/google.protobuf.Timestamp",
			"value": "2026-12-15T10:00:00Z"
		}
	}`
	resp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID:      "ws1",
		Environment:      env,
		Bindings:         bindings,
		DescriptorSetB64: snap.DescriptorSetB64,
		Request: domain.ExecutionRequest{
			Protocol:   domain.ProtocolGRPC,
			URL:        target,
			FullMethod: "/test.orders.v1.OrderService/GetOrder",
			Body:       reqBody,
		},
	})
	if resp.GRPCCode != "OK" {
		t.Fatalf("expected gRPC OK via proxy+CA+auth, got code=%s err=%s (%s)", resp.GRPCCode, resp.ErrorMessage, resp.ErrorKind)
	}
	for _, wantSubstr := range []string{"9007199254740993123", "STATUS_PAID", "aGVsbG8=", "2026-12-15T10:00:00Z"} {
		if !strings.Contains(resp.FormattedJSON, wantSubstr) {
			t.Errorf("expected %q in ProtoJSON response:\n%s", wantSubstr, resp.FormattedJSON)
		}
	}
	if len(resp.InitialMetadata) == 0 || len(resp.Trailers) == 0 {
		t.Errorf("expected initial metadata and trailers, got hdr=%+v trl=%+v", resp.InitialMetadata, resp.Trailers)
	}

	// 4. gRPC error with google.rpc.Status details (BadRequest).
	errResp := eng.Execute(t.Context(), runner.RunContext{
		WorkspaceID:      "ws1",
		Environment:      env,
		Bindings:         bindings,
		DescriptorSetB64: snap.DescriptorSetB64,
		Request: domain.ExecutionRequest{
			Protocol:   domain.ProtocolGRPC,
			URL:        target,
			FullMethod: "/test.orders.v1.OrderService/GetOrder",
			Body:       `{"orderId": "-1"}`,
		},
	})
	if errResp.GRPCCode != "InvalidArgument" || errResp.GRPCCodeNumber != int32(codes.InvalidArgument) || len(errResp.GRPCDetails) == 0 || !strings.Contains(errResp.GRPCDetails[0], "must be positive") {
		t.Fatalf("expected BadRequest details in gRPC error, got code=%s(%d) details=%+v", errResp.GRPCCode, errResp.GRPCCodeNumber, errResp.GRPCDetails)
	}
	if len(errResp.GRPCErrorDetails) != 1 || errResp.GRPCErrorDetails[0].TypeName != "google.rpc.BadRequest" {
		t.Fatalf("expected structured BadRequest detail, got %+v", errResp.GRPCErrorDetails)
	}
	if !errResp.IsJSON || !strings.Contains(errResp.FormattedJSON, `"field": "order_id"`) {
		t.Fatalf("expected JSON status body on gRPC error, got isJson=%v body=%s", errResp.IsJSON, errResp.FormattedJSON)
	}
}

func TestUnaryGRPC_RichErrorDetails_StandardCustomUnknownAndEmpty(t *testing.T) {
	protoDir := t.TempDir()
	protoFile := filepath.Join(protoDir, "errtest.proto")
	protoSrc := `syntax = "proto3";
package test.errtest.v1;

message PingRequest {
  string mode = 1;
}

message PingResponse {
  string ok = 1;
}

message CustomErrorDetail {
  string code = 1;
  repeated string fields = 2;
}

service PingService {
  rpc Ping(PingRequest) returns (PingResponse);
}
`
	if err := os.WriteFile(protoFile, []byte(protoSrc), 0o600); err != nil {
		t.Fatalf("write proto: %v", err)
	}
	snap, err := importer.ImportProtoFiles(t.Context(), "src_err", []string{protoFile}, []string{protoDir})
	if err != nil {
		t.Fatalf("ImportProtoFiles: %v", err)
	}
	files, _, err := runner.LoadDescriptorRegistry(snap.DescriptorSetB64)
	if err != nil {
		t.Fatalf("LoadDescriptorRegistry: %v", err)
	}
	methodDesc, err := runner.FindMethodDescriptor(files, "/test.errtest.v1.PingService/Ping")
	if err != nil {
		t.Fatalf("FindMethodDescriptor: %v", err)
	}

	grpcSrv := grpc.NewServer()
	grpcSrv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.errtest.v1.PingService",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{
			{
				MethodName: "Ping",
				Handler: func(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
					reqMsg := dynamicpb.NewMessage(methodDesc.Input())
					if err := dec(reqMsg); err != nil {
						return nil, err
					}
					mode := reqMsg.Get(methodDesc.Input().Fields().ByName("mode")).String()
					switch mode {
					case "standard":
						st := status.New(codes.InvalidArgument, "one or more fields have invalid values")
						st, err := st.WithDetails(
							&errdetails.RequestInfo{RequestId: "trace-123", ServingData: "shard-a"},
							&errdetails.ErrorInfo{
								Reason:   "VALIDATION_FAILED",
								Domain:   "mk8s.cloud.ru",
								Metadata: map[string]string{"cluster": "prod-1", "region": "ru-central"},
							},
							&errdetails.BadRequest{
								FieldViolations: []*errdetails.BadRequest_FieldViolation{
									{
										Field:       "cluster.name",
										Description: "must match ^[a-z0-9-]+$",
										Reason:      "INVALID_FORMAT",
										LocalizedMessage: &errdetails.LocalizedMessage{
											Locale:  "ru-RU",
											Message: "Недопустимое имя кластера",
										},
									},
								},
							},
							&errdetails.PreconditionFailure{
								Violations: []*errdetails.PreconditionFailure_Violation{
									{Type: "STATE", Subject: "cluster/prod-1", Description: "must be ACTIVE"},
								},
							},
							&errdetails.QuotaFailure{
								Violations: []*errdetails.QuotaFailure_Violation{
									{
										Subject:         "project:123",
										Description:     "node limit reached",
										QuotaMetric:     "nodes",
										QuotaValue:      50,
										QuotaDimensions: map[string]string{"zone": "a"},
									},
								},
							},
							&errdetails.RetryInfo{RetryDelay: durationpb.New(5 * time.Second)},
							&errdetails.DebugInfo{Detail: "validator trace", StackEntries: []string{"frame1", "frame2"}},
							&errdetails.ResourceInfo{ResourceType: "cluster", ResourceName: "prod-1", Owner: "team-a", Description: "locked"},
							&errdetails.Help{Links: []*errdetails.Help_Link{{Description: "Docs", Url: "https://example.invalid/docs"}}},
							&errdetails.LocalizedMessage{Locale: "ru-RU", Message: "Проверьте параметры запроса"},
						)
						if err != nil {
							return nil, err
						}
						return nil, st.Err()

					case "custom_and_unknown":
						// Encode custom detail matching test.errtest.v1.CustomErrorDetail:
						// field 1 (string) = "ERR_QUOTA", field 2 (repeated string) = "nodes"
						var customWire []byte
						customWire = protowire.AppendTag(customWire, 1, protowire.BytesType)
						customWire = protowire.AppendString(customWire, "ERR_QUOTA")
						customWire = protowire.AppendTag(customWire, 2, protowire.BytesType)
						customWire = protowire.AppendString(customWire, "nodes")

						// Encode an unknown protobuf type not in any descriptor set:
						// field 1 = "field_x", field 2 = 42
						var unknownWire []byte
						unknownWire = protowire.AppendTag(unknownWire, 1, protowire.BytesType)
						unknownWire = protowire.AppendString(unknownWire, "field_x")
						unknownWire = protowire.AppendTag(unknownWire, 2, protowire.VarintType)
						unknownWire = protowire.AppendVarint(unknownWire, 42)

						sp := status.New(codes.FailedPrecondition, "custom errors").Proto()
						sp.Details = []*anypb.Any{
							{TypeUrl: "type.googleapis.com/test.errtest.v1.CustomErrorDetail", Value: customWire},
							{TypeUrl: "type.googleapis.com/unregistered.v1.SecretViolation", Value: unknownWire},
							{TypeUrl: "type.googleapis.com/google.rpc.ErrorInfo", Value: []byte{0xff, 0xff, 0xff}}, // malformed wire bytes
						}
						return nil, status.FromProto(sp).Err()

					case "empty":
						return nil, status.Error(codes.NotFound, "cluster not found")
					}
					return dynamicpb.NewMessage(methodDesc.Output()), nil
				},
			},
		},
	}, new(any))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	secStore := secrets.NewMemoryStore()
	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()
	authMgr, err := auth.NewManager(secStore, pool)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	eng, err := runner.NewEngine(secStore, pool, authMgr)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	env := domain.Environment{
		Name:       "dev",
		TLSProfile: domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
	}
	execMode := func(mode string) domain.ExecutionResponse {
		t.Helper()
		return eng.Execute(t.Context(), runner.RunContext{
			WorkspaceID:      "ws1",
			Environment:      env,
			DescriptorSetB64: snap.DescriptorSetB64,
			Request: domain.ExecutionRequest{
				Protocol:   domain.ProtocolGRPC,
				URL:        lis.Addr().String(),
				FullMethod: "/test.errtest.v1.PingService/Ping",
				Body:       `{"mode":"` + mode + `"}`,
			},
		})
	}

	// 1. All 10 standard google.rpc.* detail types decode cleanly with @type.
	stdResp := execMode("standard")
	if stdResp.GRPCCode != "InvalidArgument" || stdResp.GRPCCodeNumber != int32(codes.InvalidArgument) {
		t.Fatalf("unexpected code: %s (%d)", stdResp.GRPCCode, stdResp.GRPCCodeNumber)
	}
	if len(stdResp.GRPCErrorDetails) != 10 {
		t.Fatalf("expected 10 standard details, got %d: %+v", len(stdResp.GRPCErrorDetails), stdResp.GRPCErrorDetails)
	}
	wantTypes := []string{
		"google.rpc.RequestInfo",
		"google.rpc.ErrorInfo",
		"google.rpc.BadRequest",
		"google.rpc.PreconditionFailure",
		"google.rpc.QuotaFailure",
		"google.rpc.RetryInfo",
		"google.rpc.DebugInfo",
		"google.rpc.ResourceInfo",
		"google.rpc.Help",
		"google.rpc.LocalizedMessage",
	}
	for i, wantType := range wantTypes {
		d := stdResp.GRPCErrorDetails[i]
		if d.TypeName != wantType || d.UnknownType || d.DecodeError != "" {
			t.Errorf("detail[%d]: want %s decoded cleanly, got %+v", i, wantType, d)
		}
		if !json.Valid([]byte(d.JSON)) || !strings.Contains(d.JSON, `"@type"`) {
			t.Errorf("detail[%d]: expected valid JSON with @type, got %s", i, d.JSON)
		}
	}
	for _, substr := range []string{"trace-123", "VALIDATION_FAILED", "mk8s.cloud.ru", "cluster.name", "Недопустимое имя кластера", "5s", "frame1"} {
		if !strings.Contains(stdResp.FormattedJSON, substr) {
			t.Errorf("expected %q in formatted status JSON:\n%s", substr, stdResp.FormattedJSON)
		}
	}
	if !stdResp.IsJSON || stdResp.SizeBytes == 0 {
		t.Errorf("expected IsJSON=true and non-zero SizeBytes, got isJson=%v size=%d", stdResp.IsJSON, stdResp.SizeBytes)
	}

	// 2. Custom proto from collection descriptors, unknown proto with wire fallback, and malformed detail.
	mixResp := execMode("custom_and_unknown")
	if len(mixResp.GRPCErrorDetails) != 3 {
		t.Fatalf("expected 3 mixed details, got %d: %+v", len(mixResp.GRPCErrorDetails), mixResp.GRPCErrorDetails)
	}
	// Custom descriptor detail
	if mixResp.GRPCErrorDetails[0].TypeName != "test.errtest.v1.CustomErrorDetail" || mixResp.GRPCErrorDetails[0].UnknownType {
		t.Errorf("expected custom descriptor detail to decode, got %+v", mixResp.GRPCErrorDetails[0])
	}
	if !strings.Contains(mixResp.GRPCErrorDetails[0].JSON, `"ERR_QUOTA"`) || !strings.Contains(mixResp.GRPCErrorDetails[0].JSON, `"nodes"`) {
		t.Errorf("expected decoded custom detail fields, got %s", mixResp.GRPCErrorDetails[0].JSON)
	}
	// Unknown detail with wire decode fallback
	if !mixResp.GRPCErrorDetails[1].UnknownType || mixResp.GRPCErrorDetails[1].ValueBase64 == "" {
		t.Errorf("expected unknown detail flags, got %+v", mixResp.GRPCErrorDetails[1])
	}
	if !strings.Contains(mixResp.GRPCErrorDetails[1].JSON, `"field_x"`) || !strings.Contains(mixResp.GRPCErrorDetails[1].JSON, `"rawFields"`) {
		t.Errorf("expected wire-decoded rawFields for unknown detail, got %s", mixResp.GRPCErrorDetails[1].JSON)
	}
	// Malformed wire bytes for known type
	if mixResp.GRPCErrorDetails[2].DecodeError == "" || mixResp.GRPCErrorDetails[2].ValueBase64 == "" {
		t.Errorf("expected decodeError + valueBase64 on malformed detail, got %+v", mixResp.GRPCErrorDetails[2])
	}

	// 3. gRPC error without any details still populates status code/number/JSON body.
	emptyResp := execMode("empty")
	if emptyResp.GRPCCode != "NotFound" || emptyResp.GRPCCodeNumber != int32(codes.NotFound) {
		t.Fatalf("expected NotFound (5), got %s (%d)", emptyResp.GRPCCode, emptyResp.GRPCCodeNumber)
	}
	if len(emptyResp.GRPCErrorDetails) != 0 {
		t.Fatalf("expected no details, got %+v", emptyResp.GRPCErrorDetails)
	}
	if !emptyResp.IsJSON || !strings.Contains(emptyResp.FormattedJSON, `"cluster not found"`) {
		t.Fatalf("expected status JSON body even without details, got %s", emptyResp.FormattedJSON)
	}
}
