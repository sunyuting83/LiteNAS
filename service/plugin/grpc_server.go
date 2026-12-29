package plugin

import (
	"LiteNAS/database"
	"LiteNAS/proto/pluginpb"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

const (
	// Metadata keys sent by plugins on CoreService gRPC calls.
	MetaPluginID     = "x-plugin-id"
	MetaPluginSecret = "x-plugin-secret"

	// CoreVersion reported via GetSystemInfo RPC.
	CoreVersion = "1.0.0"
)

// TokenVerifier validates a LiteNAS user token and returns user metadata.
type TokenVerifier func(token string) (valid bool, userID uint64, username, role string)

// EventEmitter pushes a plugin event onto Core's WebSocket broadcast hub.
type EventEmitter func(eventType, payloadJSON string)

// HostnameProvider returns the current Core hostname (DB override or OS hostname).
type HostnameProvider func() string

// CoreServerConfig configures the CoreService gRPC server over Unix Domain Socket.
type CoreServerConfig struct {
	SocketPath       string
	DB               *gorm.DB
	SecretVerifier   func(pluginID, secret string) bool
	TokenVerifier    TokenVerifier
	EventEmitter     EventEmitter
	HostnameProvider HostnameProvider
}

// CoreServer wraps the gRPC server and Unix listener for clean lifecycle management.
type CoreServer struct {
	server     *grpc.Server
	listener   net.Listener
	socketPath string
	cfg        CoreServerConfig
	pluginpb.UnimplementedCoreServiceServer
}

// StartCoreGRPCServer starts the CoreService gRPC server on a Unix Domain Socket
// protected by the plugin identity and permission interceptor.
func StartCoreGRPCServer(cfg CoreServerConfig) (*CoreServer, error) {
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(DefaultSocketsDir, "core.sock")
	}
	if cfg.SecretVerifier == nil {
		cfg.SecretVerifier = DefaultManager().VerifySecret
	}
	if cfg.DB == nil {
		cfg.DB = database.DB
	}

	if err := os.MkdirAll(filepath.Dir(cfg.SocketPath), 0755); err != nil {
		return nil, fmt.Errorf("create core socket dir: %w", err)
	}
	_ = os.Remove(cfg.SocketPath)

	lis, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("listen on core socket %s: %w", cfg.SocketPath, err)
	}
	_ = os.Chmod(cfg.SocketPath, 0600)

	cs := &CoreServer{
		listener:   lis,
		socketPath: cfg.SocketPath,
		cfg:        cfg,
	}
	cs.server = grpc.NewServer(
		grpc.UnaryInterceptor(cs.permissionInterceptor),
	)
	pluginpb.RegisterCoreServiceServer(cs.server, cs)

	go func() {
		_ = cs.server.Serve(lis)
	}()
	return cs, nil
}

// SocketPath returns the Unix Domain Socket path the server listens on.
func (s *CoreServer) SocketPath() string {
	return s.socketPath
}

// Stop gracefully stops the gRPC server and removes the socket file.
func (s *CoreServer) Stop() {
	if s.server != nil {
		s.server.GracefulStop()
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
	if s.socketPath != "" {
		_ = os.Remove(s.socketPath)
	}
}

func (s *CoreServer) permissionInterceptor(
	ctx context.Context,
	req any,
	info *grpc.UnaryServerInfo,
	handler grpc.UnaryHandler,
) (any, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing plugin metadata")
	}

	pluginID := firstMeta(md, MetaPluginID)
	pluginSecret := firstMeta(md, MetaPluginSecret)
	if err := ValidatePluginID(pluginID); err != nil || pluginSecret == "" {
		return nil, status.Error(codes.Unauthenticated, "invalid plugin identity metadata")
	}

	if !s.cfg.SecretVerifier(pluginID, pluginSecret) {
		return nil, status.Error(codes.Unauthenticated, "invalid plugin secret")
	}

	requiredScope, known := MethodRequiredScope[info.FullMethod]
	if !known {
		return nil, status.Error(codes.PermissionDenied, "unknown CoreService method")
	}

	db := s.cfg.DB
	if db == nil {
		db = database.DB
	}
	if db == nil {
		return nil, status.Error(codes.Internal, "database not initialized")
	}

	var rec database.InstalledPlugin
	if err := db.First(&rec, "id = ?", pluginID).Error; err != nil {
		return nil, status.Error(codes.PermissionDenied, "plugin is not registered")
	}
	if !rec.Enabled {
		return nil, status.Error(codes.PermissionDenied, "plugin is disabled")
	}
	if !HasScope(rec.GetPermissions(), requiredScope) {
		return nil, status.Errorf(codes.PermissionDenied, "plugin %q lacks required permission %q", pluginID, requiredScope)
	}

	return handler(ctx, req)
}

func firstMeta(md metadata.MD, key string) string {
	vals := md.Get(key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// VerifyToken validates a user token (requires scope auth:verify).
func (s *CoreServer) VerifyToken(ctx context.Context, req *pluginpb.TokenRequest) (*pluginpb.TokenResponse, error) {
	if s.cfg.TokenVerifier == nil || req == nil || req.Token == "" {
		return &pluginpb.TokenResponse{Valid: false}, nil
	}
	valid, uid, username, role := s.cfg.TokenVerifier(req.Token)
	return &pluginpb.TokenResponse{
		Valid:    valid,
		UserId:   uid,
		Username: username,
		Role:     role,
	}, nil
}

// GetSystemInfo returns read-only host metadata (requires scope sys:info).
func (s *CoreServer) GetSystemInfo(ctx context.Context, _ *pluginpb.Empty) (*pluginpb.SystemInfoResponse, error) {
	hostname := ""
	if s.cfg.HostnameProvider != nil {
		hostname = s.cfg.HostnameProvider()
	}
	if hostname == "" {
		hostname, _ = os.Hostname()
	}
	return &pluginpb.SystemInfoResponse{
		Hostname: hostname,
		Arch:     runtime.GOARCH,
		Version:  CoreVersion,
	}, nil
}

// EmitEvent broadcasts a plugin event through Core's WebSocket hub (requires scope ws:push).
func (s *CoreServer) EmitEvent(ctx context.Context, req *pluginpb.EventRequest) (*pluginpb.Empty, error) {
	if req == nil || req.Type == "" {
		return nil, status.Error(codes.InvalidArgument, "event type is required")
	}
	if req.PayloadJson != "" && !json.Valid([]byte(req.PayloadJson)) {
		return nil, status.Error(codes.InvalidArgument, "payload_json must be valid JSON")
	}
	if s.cfg.EventEmitter != nil {
		s.cfg.EventEmitter(req.Type, req.PayloadJson)
	}
	return &pluginpb.Empty{}, nil
}
