package grpc

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	proto "github.com/drand/drand/v2/protobuf/drand"
	"google.golang.org/grpc"
)

// groupNode serves the default chain with a group of size nodes, and fails ChainInfo when err is set.
type groupNode struct {
	proto.PublicClient
	size  uint32
	err   error
	calls int
}

func (n *groupNode) ChainInfo(context.Context, *proto.ChainInfoRequest, ...grpc.CallOption) (*proto.ChainInfoPacket, error) {
	n.calls++
	if n.err != nil {
		return nil, n.err
	}
	return &proto.ChainInfoPacket{
		Period:    fakePeriod,
		Hash:      fakeChainHash,
		GroupSize: n.size,
		Metadata:  &proto.Metadata{BeaconID: "default", ChainHash: fakeChainHash},
	}, nil
}

func TestFreshChainInfo(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	saved := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = saved })

	tests := []struct {
		name      string
		advance   time.Duration
		err       error
		wantSize  uint32
		wantCalls int
	}{
		{"cached", groupSizeTTL - time.Second, nil, 7, 1},
		{"refreshed", groupSizeTTL, nil, 9, 2},
		{"stale on error", groupSizeTTL, errors.New("node down"), 7, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now = time.Unix(1_700_000_000, 0)
			node := &groupNode{size: 7}
			c := newClient(node, slog.New(slog.DiscardHandler))
			m := &proto.Metadata{BeaconID: "default"}
			if _, err := c.FreshChainInfo(context.Background(), m); err != nil {
				t.Fatalf("FreshChainInfo() = %v", err)
			}

			node.size, node.err = 9, tt.err
			now = now.Add(tt.advance)
			info, err := c.FreshChainInfo(context.Background(), m)
			if err != nil {
				t.Fatalf("FreshChainInfo() = %v", err)
			}
			if info.GroupSize != tt.wantSize {
				t.Errorf("GroupSize = %d, want %d", info.GroupSize, tt.wantSize)
			}
			if node.calls != tt.wantCalls {
				t.Errorf("ChainInfo calls = %d, want %d", node.calls, tt.wantCalls)
			}
		})
	}
}
