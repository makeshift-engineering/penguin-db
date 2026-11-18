package consensus_server

import (
	"context"
	"testing"

	consensuspb "github.com/makeshift-engineering/penguin-db/gen/go/consensus/v1"
	"google.golang.org/grpc/metadata"
)

type stubReceiver struct {
	installCalled bool
}

func (s *stubReceiver) HandleRequestVote(ctx context.Context, req *consensuspb.RequestVoteRequest) (*consensuspb.RequestVoteResponse, error) {
	return &consensuspb.RequestVoteResponse{Term: req.Term, VoteGranted: true}, nil
}

func (s *stubReceiver) HandleAppendEntries(ctx context.Context, req *consensuspb.AppendEntriesRequest) (*consensuspb.AppendEntriesResponse, error) {
	return &consensuspb.AppendEntriesResponse{Term: req.Term, Success: true}, nil
}

func (s *stubReceiver) HandleInstallSnapshot(ctx context.Context, stream consensuspb.RaftService_InstallSnapshotServer) error {
	s.installCalled = true
	return nil
}

type noopSnapshotStream struct {
	ctx context.Context
}

func (n *noopSnapshotStream) SendAndClose(*consensuspb.InstallSnapshotResponse) error { return nil }
func (n *noopSnapshotStream) Recv() (*consensuspb.InstallSnapshotRequest, error)      { return nil, nil }
func (n *noopSnapshotStream) SetHeader(metadata.MD) error                             { return nil }
func (n *noopSnapshotStream) SendHeader(metadata.MD) error                            { return nil }
func (n *noopSnapshotStream) SetTrailer(metadata.MD)                                  {}
func (n *noopSnapshotStream) Context() context.Context                                { return n.ctx }
func (n *noopSnapshotStream) SendMsg(any) error                                       { return nil }
func (n *noopSnapshotStream) RecvMsg(any) error                                       { return nil }

// TestServer_InstallSnapshotDelegatesToReceiver verifies BUG-20: Server implements
// the gRPC RaftServiceServer.InstallSnapshot method instead of falling through to
// UnimplementedRaftServiceServer.
func TestServer_InstallSnapshotDelegatesToReceiver(t *testing.T) {
	recv := &stubReceiver{}
	srv := NewServer(recv)

	var grpcSrv consensuspb.RaftServiceServer = srv
	if err := grpcSrv.InstallSnapshot(&noopSnapshotStream{ctx: context.Background()}); err != nil {
		t.Fatalf("InstallSnapshot returned unexpected error: %v", err)
	}
	if !recv.installCalled {
		t.Fatal("BUG-20: Server.InstallSnapshot did not delegate to receiver.HandleInstallSnapshot")
	}
}
