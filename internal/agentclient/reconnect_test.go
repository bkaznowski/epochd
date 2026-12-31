package agentclient

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"

	"google.golang.org/grpc"
)

// downListener hangs up on the first connections, as if the agent were down.
type downListener struct {
	net.Listener
	left int
}

func (l *downListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil || l.left == 0 {
			return conn, err
		}
		l.left--
		conn.Close()
	}
}

type resetAgent struct {
	agentpb.UnimplementedAgentServiceServer
}

func (resetAgent) Reset(context.Context, *agentpb.ResetRequest) (*agentpb.ResetResponse, error) {
	return &agentpb.ResetResponse{}, nil
}

// The wait between attempts to connect must stay short however many have failed, or
// calls go on failing long after the agent is back.
func TestPoolReconnectsSoonAfterALongOutage(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	srv := grpc.NewServer()
	agentpb.RegisterAgentServiceServer(srv, resetAgent{})
	// With the backoff of gRPC, a dozen failures take minutes.
	go srv.Serve(&downListener{Listener: lis, left: 12}) //nolint:errcheck
	t.Cleanup(srv.Stop)

	pool := NewPool(port)
	t.Cleanup(pool.Close)
	if d := pool.reconnect.MaxDelay; d <= 0 || d > 5*time.Second {
		t.Errorf("waits up to %v between attempts to connect", d)
	}
	// The same shape, but quicker, so that the test does not have to wait.
	pool.reconnect.BaseDelay, pool.reconnect.MaxDelay = time.Millisecond, 5*time.Millisecond

	deadline := time.Now().Add(30 * time.Second)
	for {
		err := pool.Reset(t.Context(), "127.0.0.1", "h")
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("calls still fail: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}
