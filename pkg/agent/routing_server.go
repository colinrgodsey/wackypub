package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// RoutingServer is a reflection-based dynamic gRPC routing proxy.
// It intercepts all incoming RPCs via a grpc.UnknownServiceHandler, routing
// bridged agents (defined in REMOTE_MANIFEST) to their configured bridge process
// via gRPC client conn forwarding (conn.Invoke / conn.NewStream), and native agents
// directly to the local in-process AgentSDK via Go reflection.
type RoutingServer struct {
	sdk *AgentSDK
	// Boundary makes the served workspace the only legal WorkspaceDir (tcp-serve).
	Boundary bool
}

// NewRoutingServer creates a dynamic routing proxy for sdk.
func NewRoutingServer(sdk *AgentSDK) *RoutingServer {
	return &RoutingServer{sdk: sdk}
}

// UnknownServiceHandler returns a grpc.ServerOption registering StreamHandler
// as the unknown service handler for the gRPC server.
func (s *RoutingServer) UnknownServiceHandler() grpc.ServerOption {
	return grpc.UnknownServiceHandler(s.StreamHandler)
}

func (s *RoutingServer) sdkFor(wsDir string) *AgentSDK {
	if wsDir == "" || s.Boundary || resolvedPath(wsDir) == resolvedPath(s.sdk.WorkspaceDir) {
		return s.sdk
	}
	target := NewSDK(wsDir)
	target.MaxToolTurns = s.sdk.MaxToolTurns
	target.CommandTimeoutSeconds = s.sdk.CommandTimeoutSeconds
	return target
}

// resolvedPath compares two paths ignoring trailing slashes and symlinks.
func resolvedPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	cur := abs
	for {
		if st, err := os.Lstat(cur); err == nil && st.Mode()&os.ModeSymlink != 0 {
			if ev, err := filepath.EvalSymlinks(cur); err == nil {
				rel, _ := filepath.Rel(cur, abs)
				return filepath.Join(ev, rel)
			}
			return cur
		}
		if ev, err := filepath.EvalSymlinks(cur); err == nil {
			rel, _ := filepath.Rel(cur, abs)
			return filepath.Join(ev, rel)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		cur = parent
	}
}

// checkBoundary refuses a WorkspaceDir outside the served workspace.
func (s *RoutingServer) checkBoundary(wsDir string) error {
	if !s.Boundary || wsDir == "" {
		return nil
	}
	if resolvedPath(wsDir) == resolvedPath(s.sdk.WorkspaceDir) {
		return nil
	}
	return status.Errorf(codes.InvalidArgument, "WorkspaceDir %q is outside the served workspace", wsDir)
}

// checkAgentID refuses an agent id that is not a bare name.
func checkAgentID(agentID string) error {
	if agentID == "" {
		return nil
	}
	if agentID == "." || agentID == ".." || strings.ContainsAny(agentID, "/\\") {
		return status.Errorf(codes.InvalidArgument, "agent_id %q is not a bare agent name", agentID)
	}
	return nil
}

// checkAgentIDIn also asserts the agent dir stays inside the served workspace.
func (s *RoutingServer) checkAgentIDIn(agentID string) error {
	if err := checkAgentID(agentID); err != nil {
		return err
	}
	if !s.Boundary || agentID == "" {
		return nil
	}
	if !insideServed(s, filepath.Join(resolvedPath(s.sdk.WorkspaceDir), agentID)) {
		return status.Errorf(codes.InvalidArgument, "agent_id %q escapes the served workspace", agentID)
	}
	return nil
}

// insideServed reports whether p resolves under the served workspace root.
func insideServed(s *RoutingServer, p string) bool {
	root := resolvedPath(s.sdk.WorkspaceDir)
	r := resolvedPath(p)
	return r == root || strings.HasPrefix(r, root+string(filepath.Separator))
}

// genericServerStream adapts grpc.ServerStream to grpc.ServerStreamingServer[T].
type genericServerStream[T any] struct {
	grpc.ServerStream
}

func (s *genericServerStream[T]) Send(m *T) error {
	return s.ServerStream.SendMsg(m)
}

// StreamHandler handles all incoming RPCs dynamically without per-method maintenance.
func (s *RoutingServer) StreamHandler(srv any, stream grpc.ServerStream) (err error) {
	fullMethod, ok := grpc.Method(stream.Context())
	if !ok {
		return status.Errorf(codes.Internal, "no method in context")
	}

	defer s.recoverRPC(fullMethod, &err)
	return s.dispatch(stream.Context(), fullMethod, stream)
}

// Dispatch runs one RPC for fullMethod over stream; the exported entry point for non-gRPC transports.
func (s *RoutingServer) Dispatch(ctx context.Context, fullMethod string, stream grpc.ServerStream) (err error) {
	defer s.recoverRPC(fullMethod, &err)
	return s.dispatch(ctx, fullMethod, stream)
}

// dispatch runs one RPC for fullMethod over stream.
func (s *RoutingServer) dispatch(ctx context.Context, fullMethod string, stream grpc.ServerStream) error {
	parts := strings.Split(strings.TrimPrefix(fullMethod, "/"), "/")
	if len(parts) != 2 {
		return status.Errorf(codes.Unimplemented, "unrecognized method %q", fullMethod)
	}
	serviceName := parts[0]
	methodName := parts[1]

	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(serviceName + "." + methodName))
	if err != nil {
		return status.Errorf(codes.Unimplemented, "unknown method %q: %v", fullMethod, err)
	}
	methodDesc, ok := desc.(protoreflect.MethodDescriptor)
	if !ok {
		return status.Errorf(codes.Unimplemented, "descriptor %q is not a method", fullMethod)
	}

	inputType := methodDesc.Input()
	inputMsgType, err := protoregistry.GlobalTypes.FindMessageByName(inputType.FullName())
	if err != nil {
		return status.Errorf(codes.Internal, "unknown input message type %q: %v", inputType.FullName(), err)
	}
	req := inputMsgType.New().Interface()
	if err := stream.RecvMsg(req); err != nil {
		return err
	}

	var agentID, wsDir string
	val := reflect.ValueOf(req)
	if m := val.MethodByName("GetAgentId"); m.IsValid() {
		res := m.Call(nil)
		if len(res) > 0 {
			agentID = res[0].String()
		}
	}
	var runtimePath string
	if m := val.MethodByName("GetRuntimePath"); m.IsValid() {
		res := m.Call(nil)
		if len(res) > 0 {
			runtimePath = res[0].String()
		}
	}
	if m := val.MethodByName("GetWorkspaceDir"); m.IsValid() {
		res := m.Call(nil)
		if len(res) > 0 {
			wsDir = res[0].String()
		}
	}

	if err := s.checkBoundary(wsDir); err != nil {
		return err
	}
	if err := s.checkAgentIDIn(agentID); err != nil {
		return err
	}
	if s.Boundary && runtimePath != "" && !insideServed(s, runtimePath) {
		return status.Errorf(codes.InvalidArgument, "runtime_path %q is outside the served workspace", runtimePath)
	}
	targetSDK := s.sdkFor(wsDir)

	if testHookRoutingPreDispatch != nil {
		testHookRoutingPreDispatch(methodName, req)
	}
	if os.Getenv("WACKYPUB_FAULT_INJECT") == "unary_panic" {
		if agentID == "__PANIC_AGENT__" || methodName == "FaultInjectPanic" {
			panic("fault injected: simulated unary panic")
		}
	}

	// Special case: InspectAgentLocks stays local (workspace-level query)
	if methodName == "InspectAgentLocks" {
		locksReq, ok := req.(*agentv1.InspectAgentLocksRequest)
		if !ok {
			return status.Errorf(codes.InvalidArgument, "expected InspectAgentLocksRequest")
		}
		resp, err := targetSDK.InspectAgentLocks(stream.Context(), locksReq)
		if err != nil {
			return err
		}
		return stream.SendMsg(resp)
	}

	// Special case: ListAgents merges native and bridged agents
	if methodName == "ListAgents" {
		listReq, ok := req.(*agentv1.ListAgentsRequest)
		if !ok {
			return status.Errorf(codes.InvalidArgument, "expected ListAgentsRequest")
		}
		resp, err := targetSDK.ListAgents(stream.Context(), listReq)
		if err != nil {
			return err
		}
		manifest, err := LoadRemoteManifest(targetSDK.WorkspaceDir)
		if err != nil {
			return fmt.Errorf("loading %s: %w", RemoteManifestFile, err)
		}
		if manifest != nil && len(manifest.Routes) > 0 {
			seen := make(map[string]bool)
			for _, id := range resp.GetAgentIds() {
				seen[id] = true
			}
			ids := resp.GetAgentIds()
			for id := range manifest.Routes {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			resp.AgentIds = ids
		}
		return stream.SendMsg(resp)
	}

	// CancelTurn is control-plane: it cancels a turn in THIS process's
	// in-flight registry (native turns, and bridged turn streams proxied
	// through this server - see the registration in the bridged streaming
	// branch below). Only when no local turn is registered for the agent
	// does it fall through to bridged forwarding, so a cancel aimed at a
	// turn owned by another server still reaches it.
	if methodName == "CancelTurn" {
		if registered, _ := describeInFlightTurn(agentID); registered {
			cancelReq, ok := req.(*agentv1.CancelTurnRequest)
			if !ok {
				return status.Errorf(codes.InvalidArgument, "expected CancelTurnRequest")
			}
			resp, err := targetSDK.CancelTurn(stream.Context(), cancelReq)
			if err != nil {
				return err
			}
			return stream.SendMsg(resp)
		}
	}

	// All other methods: check REMOTE_MANIFEST for bridged routing
	manifest, err := LoadRemoteManifest(targetSDK.WorkspaceDir)
	if err != nil {
		return fmt.Errorf("loading REMOTE_MANIFEST: %w", err)
	}

	route, bridged := manifest.Lookup(agentID)
	if bridged {
		// Bridged path: forward transparently over the bridge subprocess gRPC connection.
		// A derived cancellable context threads CancelTurn (turn streams) and
		// server shutdown (watch streams) through the dial and the forward.
		fwdCtx, fwdCancel := context.WithCancel(stream.Context())
		defer fwdCancel()
		// Turn streams take session.lock first, exactly as a CLI dispatch
		// does, so a server caller and a CLI caller stand in the same
		// wait line and arrival order is decided there; only the holder
		// ever spawns a bridge. CancelTurn and SubscribeSession never
		// take it, so cancellation and watchers still work during a turn.
		switch methodName {
		case "AddAndGenerateTurnStream", "GenerateTurnStream":
			// The server waits in session.lock before the bridge even
			// exists, so dispatch reports the wait itself when the
			// client opted in (native turns report from the impl).
			reportWaiting := false
			if ar, ok := req.(*agentv1.AddAndGenerateTurnStreamRequest); ok {
				reportWaiting = ar.GetReportWaiting()
			}
			lockCtx, lockCancel := context.WithCancel(fwdCtx)
			defer lockCancel()
			lock, err := AcquireSessionLockContext(lockCtx, targetSDK.AgentDir(agentID), func(ahead int) {
				if reportWaiting {
					// Sent from inside the callback, at the moment the
					// wait begins. A failed send stops the wait.
					if err := stream.SendMsg(&agentv1.AddAndGenerateTurnStreamResponse{Waiting: true, Position: int32(ahead)}); err != nil {
						lockCancel()
					}
				}
			})
			if err != nil {
				return err
			}
			defer lock.Release()
			if reportWaiting {
				if err := stream.SendMsg(&agentv1.AddAndGenerateTurnStreamResponse{Started: true}); err != nil {
					return err
				}
			}
		}
		conn, cleanup, err := dialBridgeConn(fwdCtx, targetSDK.WorkspaceDir, agentID, route)
		if err != nil {
			return err
		}
		defer cleanup()

		outputType := methodDesc.Output()
		outputMsgType, err := protoregistry.GlobalTypes.FindMessageByName(outputType.FullName())
		if err != nil {
			return status.Errorf(codes.Internal, "unknown output message type %q: %v", outputType.FullName(), err)
		}

		if methodDesc.IsStreamingServer() {
			// Register the forwarded stream so CancelTurn on this server can
			// end it, without overwriting a turn already in flight.
			switch methodName {
			case "AddAndGenerateTurnStream", "GenerateTurnStream":
				defer registerInFlightTurn(agentID, fwdCancel)()
			case "SubscribeSession":
				defer targetSDK.registerWatchCancel(fwdCancel)()
			}
			cs, err := conn.NewStream(fwdCtx, &grpc.StreamDesc{
				ServerStreams: true,
			}, fullMethod)
			if err != nil {
				return err
			}
			if err := cs.SendMsg(req); err != nil {
				return err
			}
			if err := cs.CloseSend(); err != nil {
				return err
			}
			for {
				chunk := outputMsgType.New().Interface()
				if err := cs.RecvMsg(chunk); err != nil {
					if errors.Is(err, io.EOF) {
						return nil
					}
					return err
				}
				if err := stream.SendMsg(chunk); err != nil {
					return err
				}
			}
		}

		// Unary bridged RPC
		resp := outputMsgType.New().Interface()
		if err := conn.Invoke(stream.Context(), fullMethod, req, resp); err != nil {
			return err
		}
		return stream.SendMsg(resp)
	}

	// Native hot path: dispatch directly against local in-process AgentSDK via reflection
	if methodDesc.IsStreamingServer() {
		switch methodName {
		case "GenerateTurnStream":
			reqTyped, ok := req.(*agentv1.GenerateTurnStreamRequest)
			if !ok {
				return status.Errorf(codes.InvalidArgument, "expected GenerateTurnStreamRequest, got %T", req)
			}
			st := &genericServerStream[agentv1.GenerateTurnStreamResponse]{ServerStream: stream}
			return targetSDK.GenerateTurnStream(reqTyped, st)
		case "AddAndGenerateTurnStream":
			reqTyped, ok := req.(*agentv1.AddAndGenerateTurnStreamRequest)
			if !ok {
				return status.Errorf(codes.InvalidArgument, "expected AddAndGenerateTurnStreamRequest, got %T", req)
			}
			st := &genericServerStream[agentv1.AddAndGenerateTurnStreamResponse]{ServerStream: stream}
			return targetSDK.AddAndGenerateTurnStream(reqTyped, st)
		case "SubscribeSession":
			reqTyped, ok := req.(*agentv1.SubscribeSessionRequest)
			if !ok {
				return status.Errorf(codes.InvalidArgument, "expected SubscribeSessionRequest, got %T", req)
			}
			st := &genericServerStream[agentv1.SubscribeSessionResponse]{ServerStream: stream}
			return targetSDK.SubscribeSession(reqTyped, st)
		default:
			return status.Errorf(codes.Unimplemented, "streaming method %q not implemented on AgentSDK", methodName)
		}
	}

	sdkVal := reflect.ValueOf(targetSDK)
	m := sdkVal.MethodByName(methodName)
	if !m.IsValid() {
		return status.Errorf(codes.Unimplemented, "method %q not implemented on AgentSDK", methodName)
	}

	mType := m.Type()
	if mType.NumIn() != 2 || mType.NumOut() != 2 {
		return status.Errorf(codes.Internal, "method %q has unexpected signature", methodName)
	}

	inArgs := []reflect.Value{
		reflect.ValueOf(stream.Context()),
		reflect.ValueOf(req),
	}
	if !inArgs[1].Type().AssignableTo(mType.In(1)) {
		return status.Errorf(codes.InvalidArgument, "request type %s not assignable to %s for method %s", inArgs[1].Type(), mType.In(1), methodName)
	}

	results := m.Call(inArgs)
	if !results[1].IsNil() {
		if errVal, ok := results[1].Interface().(error); ok {
			return errVal
		}
		return status.Errorf(codes.Internal, "method %q returned non-error in second position", methodName)
	}
	return stream.SendMsg(results[0].Interface())
}

// recoverRPC applies the shared panic and domain-error handling to an RPC.
func (s *RoutingServer) recoverRPC(fullMethod string, err *error) {
	if r := recover(); r != nil {
		if IsUnrecoverable(r) {
			fmt.Fprintf(os.Stderr, "wackypub stdio-serve: fatal unrecoverable panic in RPC %s: %v\n", fullMethod, r)
			panic(r)
		}
		stack := debug.Stack()
		fmt.Fprintf(os.Stderr, "wackypub stdio-serve: recovered panic in RPC %s: %v\n%s\n", fullMethod, r, stack)
		*err = status.Errorf(codes.Internal, "internal server error: %v", r)
	} else if *err != nil {
		if IsUnrecoverable(*err) {
			fmt.Fprintf(os.Stderr, "wackypub stdio-serve: fatal unrecoverable state in RPC %s: %v\n", fullMethod, *err)
			panic(*err)
		}
		*err = ToGRPCError(*err)
	}
}
