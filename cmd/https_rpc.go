package cmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// rpcIdleLimit is how long the client waits for any frame before giving up.
var rpcIdleLimit = 60 * time.Second

// httpsRPC implements grpc.ClientConnInterface over plain HTTPS requests.
type httpsRPC struct {
	base  string
	token string
	hc    *http.Client
}

func mapRPCError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return status.Error(codes.Unavailable, "reply ended without a final status")
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, "cancelled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, "deadline")
	}
	return err
}

// rpcRequestContentType is what the HTTPS RPC client sends. Not a gRPC content type:
// some CDNs refuse those unless gRPC is enabled, and this framing is not gRPC.
const rpcRequestContentType = "application/octet-stream"

func (c *httpsRPC) Invoke(ctx context.Context, method string, args, reply any, _ ...grpc.CallOption) error {
	body, err := payloadOf(args)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, method, body)
	if err != nil {
		return mapRPCError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return status.Error(codes.Unauthenticated, "unauthorized")
	}
	if resp.StatusCode != http.StatusOK {
		return status.Errorf(codes.Unavailable, "rpc status %d", resp.StatusCode)
	}
	ir := &idleReader{r: resp.Body}
	defer ir.Close()
	return readRPCFrames(ir, reply)
}

func (c *httpsRPC) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	return &httpsStream{conn: c, ctx: ctx, method: method}, nil
}

func (c *httpsRPC) do(ctx context.Context, method string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/"+strings.TrimPrefix(method, "/"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", rpcRequestContentType)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		if v := md.Get("wackypub-bridge-hops"); len(v) > 0 {
			req.Header.Set("wackypub-bridge-hops", v[0])
		}
	}
	return c.hc.Do(req)
}

// httpsStream buffers sends until the first receive, then streams the reply.
type httpsStream struct {
	err     error
	conn    *httpsRPC
	ctx     context.Context
	method  string
	sent    bool
	payload []byte
	body    io.ReadCloser
}

func (s *httpsStream) SendMsg(m any) error {
	if s.sent {
		return status.Error(codes.Unimplemented, "client streaming is not supported on the RPC face")
	}
	b, err := payloadOf(m)
	if err != nil {
		return err
	}
	s.payload = append(s.payload, b...)
	return nil
}

func (s *httpsStream) RecvMsg(m any) error {
	if s.err != nil {
		return s.err
	}
	if !s.sent {
		s.sent = true
		resp, err := s.conn.do(s.ctx, s.method, s.payload)
		if err != nil {
			s.err = mapRPCError(err)
			return s.err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			_ = resp.Body.Close()
			s.err = status.Error(codes.Unauthenticated, "unauthorized")
			return s.err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			s.err = status.Errorf(codes.Unavailable, "rpc status %d", resp.StatusCode)
			return s.err
		}
		s.body = &idleReader{r: resp.Body}
	}
	err := readRPCFrame(s.body, m)
	if err != nil {
		_ = s.body.Close()
		s.err = err
	}
	return err
}

func (s *httpsStream) Header() (metadata.MD, error) { return nil, nil }
func (s *httpsStream) Trailer() metadata.MD         { return nil }
func (s *httpsStream) CloseSend() error             { return nil }
func (s *httpsStream) Context() context.Context     { return s.ctx }

// readRPCFrames consumes a unary reply: message frames then exactly one final status.
func readRPCFrames(r io.Reader, reply any) error {
	for {
		typ, data, err := nextRPCFrame(r)
		if err != nil {
			return mapRPCError(err)
		}
		switch typ {
		case rpcFrameMessage:
			if err := unmarshalInto(data, reply); err != nil {
				return err
			}
		case rpcFrameStatus:
			var st rpcstatus.Status
			if err := proto.Unmarshal(data, &st); err != nil {
				return err
			}
			if st.Code != 0 {
				return status.Error(codes.Code(st.Code), st.Message)
			}
			return nil
		case rpcFrameHeartbeat:
			continue
		default:
			return status.Error(codes.Internal, "unexpected frame type")
		}
	}
}

// readRPCFrame reads one frame for a streaming reply.
func readRPCFrame(r io.Reader, m any) error {
	for {
		typ, data, err := nextRPCFrame(r)
		if err != nil {
			return mapRPCError(err)
		}
		switch typ {
		case rpcFrameHeartbeat:
			continue
		case rpcFrameMessage:
			return unmarshalInto(data, m)
		case rpcFrameStatus:
			// The final status ends the stream: OK is a clean end, anything else is the error.
			var st rpcstatus.Status
			if err := proto.Unmarshal(data, &st); err != nil {
				return status.Error(codes.Internal, "malformed final status")
			}
			if st.Code != 0 {
				return status.Error(codes.Code(st.Code), st.Message)
			}
			return io.EOF
		default:
			return status.Error(codes.Internal, "unexpected frame type")
		}
	}
}

// nextRPCFrame reads one type+length+data frame; heartbeats are returned to the caller.
func nextRPCFrame(r io.Reader) (byte, []byte, error) {
	hdr := make([]byte, 5)
	if _, err := io.ReadFull(r, hdr); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, nil, status.Error(codes.Unavailable, "reply ended without a final status")
		}
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > maxRPCBody {
		return 0, nil, status.Error(codes.ResourceExhausted, "frame too large")
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, nil, status.Error(codes.Unavailable, "reply ended without a final status")
		}
		return 0, nil, mapRPCError(err)
	}
	return hdr[0], data, nil
}

// payloadOf returns the wire bytes of a message or an opaque raw payload.
func payloadOf(v any) ([]byte, error) {
	if r, ok := v.(*rawMsg); ok {
		return r.b, nil
	}
	return proto.Marshal(v.(proto.Message))
}

// unmarshalInto decodes wire bytes into a message or an opaque raw payload.
func unmarshalInto(data []byte, v any) error {
	if r, ok := v.(*rawMsg); ok {
		r.b = data
		return nil
	}
	return proto.Unmarshal(data, v.(proto.Message))
}

// idleReader gives up when no byte arrives for rpcIdleLimit.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	fired atomic.Bool
}

func (i *idleReader) Read(p []byte) (int, error) {
	if i.timer == nil {
		i.arm()
	}
	n, err := i.r.Read(p)
	if err != nil && i.fired.Load() {
		err = status.Error(codes.Unavailable, "no data for 60s")
	}
	if err == nil && n > 0 {
		i.arm()
	}
	return n, err
}

func (i *idleReader) arm() {
	if i.timer != nil {
		i.timer.Stop()
	}
	i.timer = time.AfterFunc(rpcIdleLimit, func() { i.fired.Store(true); _ = i.r.(interface{ Close() error }).Close() })
}

func (i *idleReader) Close() error {
	if i.timer != nil {
		i.timer.Stop()
	}
	if c, ok := i.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
