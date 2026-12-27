package transport

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Allow the protobuf tag and length prefix around each BytesValue.
const labMessage = labChunk + 4

func (l *Lab) startGRPC(ln net.Listener, server, client *tls.Config) error {
	cc, err := grpc.NewClient("passthrough:///"+ln.Addr().String(),
		grpc.WithTransportCredentials(credentials.NewTLS(client)), grpc.WithNoProxy(),
		grpc.WithDisableRetry(), grpc.WithDisableServiceConfig(),
		grpc.WithStaticStreamWindowSize(4*labChunk), grpc.WithStaticConnWindowSize(4*labChunk),
		grpc.WithMaxHeaderListSize(8192))
	if err != nil {
		return err
	}
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(server)), grpc.MaxRecvMsgSize(2),
		grpc.MaxSendMsgSize(labMessage), grpc.MaxHeaderListSize(8192),
		grpc.ConnectionTimeout(3*time.Second))
	desc := grpc.StreamDesc{StreamName: "Stream", ClientStreams: true, ServerStreams: true, Handler: l.serveGRPC}
	srv.RegisterService(&grpc.ServiceDesc{ServiceName: "lab.Result", Streams: []grpc.StreamDesc{desc}}, nil)
	l.open = func(ctx context.Context, truncate bool) (io.ReadCloser, error) {
		stream, err := cc.NewStream(ctx, &desc, "/lab.Result/Stream", grpc.MaxCallRecvMsgSize(labMessage), grpc.MaxCallSendMsgSize(2), grpc.MaxRetryRPCBufferSize(0))
		if err != nil {
			return nil, err
		}
		// WithDisableRetry alone permits transparent retries. Receiving headers
		// commits the attempt before any request data can be dispatched.
		md, err := stream.Header()
		if ready := md.Get("lab-ready"); err != nil || len(ready) != 1 || ready[0] != "1" {
			return nil, errLabStream
		}
		if err := stream.SendMsg(wrapperspb.Bool(truncate)); err != nil {
			return nil, err
		}
		if err := stream.CloseSend(); err != nil {
			return nil, err
		}
		return &labGRPCBody{stream: stream}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	l.stop = func() {
		cc.Close()
		srv.Stop()
		<-done
	}
	return nil
}

func (l *Lab) serveGRPC(_ any, s grpc.ServerStream) error {
	if err := s.SendHeader(metadata.Pairs("lab-ready", "1")); err != nil {
		return err
	}
	var flag wrapperspb.BoolValue
	if err := s.RecvMsg(&flag); err != nil {
		return status.Error(codes.InvalidArgument, "invalid request")
	}
	if err := s.RecvMsg(new(wrapperspb.BoolValue)); err != io.EOF {
		return status.Error(codes.InvalidArgument, "invalid request")
	}
	if err := l.send(s.Context(), flag.Value, func(chunk []byte) error {
		return s.SendMsg(wrapperspb.Bytes(chunk))
	}); err != nil {
		return status.Error(codes.DataLoss, "incomplete stream")
	}
	return nil
}

type labGRPCBody struct {
	stream  grpc.ClientStream
	pending []byte
}

// The enclosing reader cancels the RPC on close.
func (b *labGRPCBody) Close() error { return nil }

func (b *labGRPCBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(b.pending) == 0 {
		var msg wrapperspb.BytesValue
		if err := b.stream.RecvMsg(&msg); err != nil {
			return 0, err
		}
		if len(msg.Value) == 0 || len(msg.Value) > labChunk {
			return 0, errLabStream
		}
		b.pending = msg.Value
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}
