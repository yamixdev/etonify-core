package libbox

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing-box/daemon"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

type groupModeTestClient struct {
	daemon.StartedServiceClient
	requested chan string
}

func (c groupModeTestClient) SubscribeGroups(ctx context.Context, _ *emptypb.Empty, _ ...grpc.CallOption) (grpc.ServerStreamingClient[daemon.Groups], error) {
	headers, _ := metadata.FromOutgoingContext(ctx)
	c.requested <- headers.Get(daemon.GroupSnapshotModeHeader)[0]
	return &groupModeTestStream{ctx: ctx}, nil
}

type groupModeTestStream struct {
	grpc.ServerStreamingClient[daemon.Groups]
	ctx  context.Context
	sent bool
}

func (s *groupModeTestStream) Recv() (*daemon.Groups, error) {
	if !s.sent {
		s.sent = true
		return &daemon.Groups{}, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

type groupModeTestHandler struct {
	CommandClientHandler
	frames       chan bool
	disconnected chan string
}

func (h groupModeTestHandler) WriteGroups(groups OutboundGroupIterator) {
	h.frames <- groups.Compact()
}

func (h groupModeTestHandler) Disconnected(message string) { h.disconnected <- message }

func TestCommandGroupModeRestartsOnlyTheGroupStream(t *testing.T) {
	requested, frames, disconnected := make(chan string, 4), make(chan bool, 4), make(chan string, 1)
	handler := groupModeTestHandler{frames: frames, disconnected: disconnected}
	client := NewCommandClient(handler, nil)
	client.SetCompactGroupSnapshots(false)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		client.handleGroupStream(groupModeTestClient{requested: requested}, ctx)
	}()
	await := func(ch <-chan bool, want bool) {
		t.Helper()
		select {
		case got := <-ch:
			require.Equal(t, want, got)
		case <-time.After(time.Second):
			t.Fatal("group stream did not deliver the requested snapshot")
		}
	}
	for _, mode := range []string{"changes", "compact", "changes"} {
		client.SetCompactGroupSnapshots(mode == "compact")
		select {
		case got := <-requested:
			require.Equal(t, mode, got)
		case <-time.After(time.Second):
			t.Fatal("group stream did not request the expected mode")
		}
		await(frames, mode == "compact")
	}
	client.RefreshGroupSnapshots()
	select {
	case got := <-requested:
		require.Equal(t, "changes", got)
	case <-time.After(time.Second):
		t.Fatal("group stream did not refresh for a newly attached UI")
	}
	await(frames, false)
	cancel()
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("group stream did not stop")
	}
	require.Empty(t, disconnected)
}
