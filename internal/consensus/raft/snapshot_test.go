package raft

import (
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	consensuspb "github.com/makeshift-engineering/penguin-db/gen/go/consensus/v1"
)

// TestSnapshot_LocalCompaction verifies that capturing a point-in-time snapshot
// truncates the persistent consensus log prefix and advances the earliest retained log index.
func TestSnapshot_LocalCompaction(t *testing.T) {
	cluster := newTestCluster(t, 1, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 5
	})

	leaderID := cluster.WaitLeader(2 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Propose multiple writes to build log entries.
	for i := 1; i <= 8; i++ {
		key := fmt.Sprintf("metric_%d", i)
		val := fmt.Sprintf("val_%d", i)
		if err := cluster.Propose(ctx, leaderID, key, val); err != nil {
			t.Fatalf("failed proposing write %d: %v", i, err)
		}
	}

	leaderNode := cluster.nodes[leaderID]
	cluster.AssertCommitIndex(leaderID, 9, 2*time.Second)

	// Explicitly trigger snapshot compaction.
	if err := leaderNode.TakeSnapshot(); err != nil {
		t.Fatalf("TakeSnapshot failed: %v", err)
	}

	// Verify that the log prefix was truncated and FirstIndex advanced past 1.
	firstIndex := leaderNode.log.FirstIndex()
	if firstIndex <= 1 {
		t.Fatalf("expected log FirstIndex to advance past 1 after snapshot compaction, got %d", firstIndex)
	}

	// Verify all data remains readable in the underlying LSM storage engine.
	for i := 1; i <= 8; i++ {
		key := fmt.Sprintf("metric_%d", i)
		val := fmt.Sprintf("val_%d", i)
		cluster.AssertValue(leaderID, key, val, 2*time.Second)
	}
}

// TestSnapshot_StreamingToLaggingFollower verifies that when a follower falls behind
// the leader's earliest retained log entry, the leader streams an InstallSnapshot RPC,
// and the follower restores its state machine and resumes normal replication.
func TestSnapshot_StreamingToLaggingFollower(t *testing.T) {
	cluster := newTestCluster(t, 3, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 5
	})

	leaderID := cluster.WaitLeader(2 * time.Second)

	// Identify a follower to disconnect.
	var laggingFollower string
	for _, id := range cluster.nodeIDs {
		if id != leaderID {
			laggingFollower = id
			break
		}
	}

	cluster.Disconnect(laggingFollower)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Propose enough entries on the remaining majority to trigger snapshot compaction on the leader.
	for i := 1; i <= 10; i++ {
		key := fmt.Sprintf("item_%d", i)
		val := fmt.Sprintf("value_%d", i)
		if err := cluster.Propose(ctx, leaderID, key, val); err != nil {
			t.Fatalf("failed proposing key %d on majority: %v", i, err)
		}
	}

	leaderNode := cluster.nodes[leaderID]
	if err := leaderNode.TakeSnapshot(); err != nil {
		t.Fatalf("leader TakeSnapshot failed: %v", err)
	}

	firstIndex := leaderNode.log.FirstIndex()
	if firstIndex <= 1 {
		t.Fatalf("expected leader log FirstIndex to advance after snapshot compaction, got %d", firstIndex)
	}

	// Reconnect the lagging follower whose nextIndex is now behind the leader's earliest entry.
	cluster.Reconnect(laggingFollower)

	// Propose another write to stimulate replication and trigger InstallSnapshot streaming.
	_ = cluster.Propose(ctx, leaderID, "post_snapshot_key", "post_val")

	// Verify that the lagging follower installs the snapshot and synchronizes all keys.
	for i := 1; i <= 10; i++ {
		key := fmt.Sprintf("item_%d", i)
		val := fmt.Sprintf("value_%d", i)
		cluster.AssertValue(laggingFollower, key, val, 5*time.Second)
	}

	cluster.AssertValue(laggingFollower, "post_snapshot_key", "post_val", 5*time.Second)
}

// TestSnapshot_StaleTermRejection verifies that incoming snapshots bearing a term older
// than the receiver current term are rejected without altering the log, commit index, or state machine.
func TestSnapshot_StaleTermRejection(t *testing.T) {
	cluster := newTestCluster(t, 2)
	cluster.WaitLeader(2 * time.Second)

	follower := cluster.nodes["node-2"]
	currentTerm := follower.CurrentTerm()
	if currentTerm == 0 {
		currentTerm = 1
	}

	stream := &mockSnapshotServerStream{
		reqChan:  make(chan *consensuspb.InstallSnapshotRequest, 2),
		respChan: make(chan *consensuspb.InstallSnapshotResponse, 1),
		ctx:      context.Background(),
	}

	// Send an InstallSnapshot request carrying a stale term.
	stream.reqChan <- &consensuspb.InstallSnapshotRequest{
		Term:              currentTerm - 1,
		LeaderId:          "node-stale",
		LastIncludedIndex: 50,
		LastIncludedTerm:  currentTerm - 1,
		Data:              []byte("dummy snapshot data"),
		Done:              true,
	}

	err := follower.HandleInstallSnapshot(context.Background(), stream)
	if err != nil {
		t.Fatalf("HandleInstallSnapshot returned unexpected error: %v", err)
	}

	select {
	case resp := <-stream.respChan:
		if resp.Term < currentTerm {
			t.Fatalf("expected response term >= %d, got %d", currentTerm, resp.Term)
		}
	default:
		t.Fatal("expected InstallSnapshotResponse on stream, got none")
	}

	// Verify that the follower status did not update its commit index to 50.
	status := follower.Status()
	if status.CommitIndex >= 50 {
		t.Fatalf("follower improperly accepted stale snapshot, commitIndex: %d", status.CommitIndex)
	}
}

// TestSnapshot_MultipleCompactionCycles verifies that continuous proposals across multiple
// threshold cycles repeatedly advance log prefix truncation while maintaining full state machine integrity.
func TestSnapshot_MultipleCompactionCycles(t *testing.T) {
	cluster := newTestCluster(t, 1, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 4
	})

	leaderID := cluster.WaitLeader(2 * time.Second)
	leader := cluster.nodes[leaderID]

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Propose entries across multiple compaction cycles.
	for i := 1; i <= 15; i++ {
		key := fmt.Sprintf("multi_%d", i)
		val := fmt.Sprintf("val_%d", i)
		if err := cluster.Propose(ctx, leaderID, key, val); err != nil {
			t.Fatalf("failed proposing write %d: %v", i, err)
		}
	}

	time.Sleep(100 * time.Millisecond)

	// Explicitly invoke snapshot to compact all up to current applied.
	_ = leader.TakeSnapshot()

	firstIndex := leader.log.FirstIndex()
	if firstIndex <= 1 {
		t.Fatalf("expected log FirstIndex to advance past 1 across multiple compaction cycles, got %d", firstIndex)
	}

	// Verify that all historical keys remain readable from the state machine.
	for i := 1; i <= 15; i++ {
		key := fmt.Sprintf("multi_%d", i)
		val := fmt.Sprintf("val_%d", i)
		cluster.AssertValue(leaderID, key, val, 2*time.Second)
	}
}

// TestSnapshot_DurablePersistenceAcrossRestart verifies BUG-1: TakeSnapshot durably
// persists both the snapshot image and snapshot metadata (index + term) before truncating
// the log prefix, and all snapshot metadata survives a node restart.
func TestSnapshot_DurablePersistenceAcrossRestart(t *testing.T) {
	cluster := newTestCluster(t, 1, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 0 // manual compaction only
	})

	leaderID := cluster.WaitLeader(2 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	for i := 1; i <= 5; i++ {
		if err := cluster.Propose(ctx, leaderID, fmt.Sprintf("durable_%d", i), fmt.Sprintf("v_%d", i)); err != nil {
			t.Fatalf("Propose %d failed: %v", i, err)
		}
	}

	leader := cluster.nodes[leaderID]
	cluster.AssertCommitIndex(leaderID, 6, 2*time.Second)

	if err := leader.TakeSnapshot(); err != nil {
		t.Fatalf("TakeSnapshot failed: %v", err)
	}

	// Verify durable snapshot image exists on disk.
	snapIdx, snapTerm, rc, err := leader.log.LoadSnapshot()
	if err != nil {
		t.Fatalf("expected persisted snapshot on disk, got error: %v", err)
	}
	snapBytes, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || len(snapBytes) == 0 {
		t.Fatalf("expected non-empty persisted snapshot payload, len=%d err=%v", len(snapBytes), readErr)
	}
	if snapIdx != 6 || snapTerm == 0 {
		t.Fatalf("expected persisted snapshot meta (index=6, term>0), got (%d, %d)", snapIdx, snapTerm)
	}

	// Restart node and verify snapshot index/term and log boundary recover accurately.
	cluster.RestartNode(leaderID)
	restarted := cluster.nodes[leaderID]

	restarted.mu.RLock()
	gotSnapIdx := restarted.lastSnapshotIndex
	gotSnapTerm := restarted.lastSnapshotTerm
	restarted.mu.RUnlock()

	if gotSnapIdx != snapIdx || gotSnapTerm != snapTerm {
		t.Fatalf("after restart expected snapshot meta (%d, %d), got (%d, %d)", snapIdx, snapTerm, gotSnapIdx, gotSnapTerm)
	}
	if restarted.log.FirstIndex() != snapIdx+1 {
		t.Fatalf("after restart expected FirstIndex=%d, got %d", snapIdx+1, restarted.log.FirstIndex())
	}
	for i := 1; i <= 5; i++ {
		cluster.AssertValue(leaderID, fmt.Sprintf("durable_%d", i), fmt.Sprintf("v_%d", i), 2*time.Second)
	}
}

// TestSnapshot_InstallTruncatesConflictingSuffix verifies BUG-2: when a follower holds
// uncommitted log entries from an old term extending past LastIncludedIndex with a
// conflicting term, HandleInstallSnapshot discards the entire conflicting suffix so
// stale entries are never applied on top of the restored snapshot.
func TestSnapshot_InstallTruncatesConflictingSuffix(t *testing.T) {
	cluster := newTestCluster(t, 3, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 0
	})

	leaderID := cluster.WaitLeader(2 * time.Second)
	var followerID string
	for _, id := range cluster.nodeIDs {
		if id != leaderID {
			followerID = id
			break
		}
	}

	// Isolate the follower and inject conflicting uncommitted entries (indices 2..6, term 1).
	cluster.Disconnect(followerID)
	follower := cluster.nodes[followerID]

	staleEntries := make([]*consensuspb.LogEntry, 0, 5)
	for idx := uint64(2); idx <= 6; idx++ {
		staleEntries = append(staleEntries, &consensuspb.LogEntry{
			Index: idx,
			Term:  1,
			Type:  consensuspb.EntryType_ENTRY_TYPE_NORMAL,
			Data:  []byte(fmt.Sprintf("stale_val_%d", idx)),
		})
	}
	follower.mu.Lock()
	// Ensure base entry 1 exists or align start index after current last index.
	lastIdx, _ := follower.log.LastIndexAndTerm()
	if lastIdx < 1 {
		staleEntries = append([]*consensuspb.LogEntry{{
			Index: 1,
			Term:  1,
			Type:  consensuspb.EntryType_ENTRY_TYPE_NOOP,
		}}, staleEntries...)
	}
	if err := follower.log.Append(staleEntries); err != nil {
		follower.mu.Unlock()
		t.Fatalf("failed injecting stale entries: %v", err)
	}
	newTerm := follower.currentTerm + 2
	follower.mu.Unlock()

	// Send an InstallSnapshot at LastIncludedIndex=4, LastIncludedTerm=newTerm (conflicts with term 1 at index 4).
	stream := &mockSnapshotServerStream{
		reqChan:  make(chan *consensuspb.InstallSnapshotRequest, 2),
		respChan: make(chan *consensuspb.InstallSnapshotResponse, 1),
		ctx:      context.Background(),
	}
	stream.reqChan <- &consensuspb.InstallSnapshotRequest{
		Term:              newTerm,
		LeaderId:          leaderID,
		LastIncludedIndex: 4,
		LastIncludedTerm:  newTerm,
		Data:              nil,
		Done:              true,
	}
	close(stream.reqChan)

	if err := follower.HandleInstallSnapshot(context.Background(), stream); err != nil {
		t.Fatalf("HandleInstallSnapshot failed: %v", err)
	}

	// Conflicting suffix entries 5 and 6 MUST be truncated!
	afterLastIdx, afterLastTerm := follower.log.LastIndexAndTerm()
	if afterLastIdx != 4 || afterLastTerm != newTerm {
		t.Fatalf("expected conflicting suffix truncated to (4, %d), got (%d, %d)", newTerm, afterLastIdx, afterLastTerm)
	}
	if _, err := follower.log.GetEntry(5); err == nil {
		t.Fatal("expected stale conflicting entry at index 5 to be deleted after InstallSnapshot")
	}
	if _, err := follower.log.GetEntry(6); err == nil {
		t.Fatal("expected stale conflicting entry at index 6 to be deleted after InstallSnapshot")
	}
}

// TestSnapshot_ConcurrentApplyAndTakeSnapshot verifies BUG-3: concurrent applyWorker
// execution and repeated TakeSnapshot invocations never race or corrupt FSM/log state.
func TestSnapshot_ConcurrentApplyAndTakeSnapshot(t *testing.T) {
	cluster := newTestCluster(t, 1, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 3
	})

	leaderID := cluster.WaitLeader(2 * time.Second)
	leader := cluster.nodes[leaderID]

	const totalWrites = 40
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	stopSnap := make(chan struct{})

	// Concurrently hammer TakeSnapshot while writes are being applied.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopSnap:
				return
			default:
				_ = leader.TakeSnapshot()
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	for i := 1; i <= totalWrites; i++ {
		if err := cluster.Propose(ctx, leaderID, fmt.Sprintf("race_%d", i), fmt.Sprintf("val_%d", i)); err != nil {
			close(stopSnap)
			wg.Wait()
			t.Fatalf("Propose %d failed: %v", i, err)
		}
	}

	close(stopSnap)
	wg.Wait()

	for i := 1; i <= totalWrites; i++ {
		cluster.AssertValue(leaderID, fmt.Sprintf("race_%d", i), fmt.Sprintf("val_%d", i), 2*time.Second)
	}

	leader.mu.RLock()
	snapIdx := leader.lastSnapshotIndex
	snapTerm := leader.lastSnapshotTerm
	lastApplied := leader.lastApplied
	leader.mu.RUnlock()

	if snapIdx > lastApplied {
		t.Fatalf("invariant violated: lastSnapshotIndex (%d) > lastApplied (%d)", snapIdx, lastApplied)
	}
	if snapIdx > 0 && snapTerm == 0 {
		t.Fatalf("invariant violated: lastSnapshotTerm == 0 when lastSnapshotIndex == %d", snapIdx)
	}
}

// TestSnapshot_SendSnapshotPreservesLastIncludedTerm verifies BUG-4: when the leader's
// log is fully compacted (lastApplied == lastSnapshotIndex), sendSnapshotToPeer sends
// the real non-zero LastIncludedTerm rather than defaulting to 0.
func TestSnapshot_SendSnapshotPreservesLastIncludedTerm(t *testing.T) {
	cluster := newTestCluster(t, 3, func(opts *ClusterConfigOptions) {
		opts.SnapshotThreshold = 0 // control snapshot timing explicitly
	})

	leaderID := cluster.WaitLeader(2 * time.Second)
	var laggingFollower string
	for _, id := range cluster.nodeIDs {
		if id != leaderID {
			laggingFollower = id
			break
		}
	}

	cluster.Disconnect(laggingFollower)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for i := 1; i <= 6; i++ {
		if err := cluster.Propose(ctx, leaderID, fmt.Sprintf("term_key_%d", i), fmt.Sprintf("v_%d", i)); err != nil {
			t.Fatalf("Propose %d failed: %v", i, err)
		}
	}

	leader := cluster.nodes[leaderID]
	// Compact ALL entries up to lastApplied so GetEntry(lastApplied) returns ErrCompactPrecedes.
	if err := leader.TakeSnapshot(); err != nil {
		t.Fatalf("leader TakeSnapshot failed: %v", err)
	}

	leader.mu.RLock()
	expectedSnapIdx := leader.lastSnapshotIndex
	expectedSnapTerm := leader.lastSnapshotTerm
	leader.mu.RUnlock()

	if expectedSnapTerm == 0 {
		t.Fatalf("expected non-zero leader lastSnapshotTerm, got 0")
	}

	// Reconnect lagging follower WITHOUT proposing any new entries first, so leader
	// MUST send snapshot directly from lastApplied == lastSnapshotIndex.
	cluster.Reconnect(laggingFollower)

	follower := cluster.nodes[laggingFollower]
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		follower.mu.RLock()
		fIdx := follower.lastSnapshotIndex
		fTerm := follower.lastSnapshotTerm
		follower.mu.RUnlock()
		if fIdx >= expectedSnapIdx {
			if fTerm != expectedSnapTerm {
				t.Fatalf("BUG-4: follower installed snapshot with LastIncludedTerm=%d, want %d", fTerm, expectedSnapTerm)
			}
			// Also verify all data arrived cleanly.
			for i := 1; i <= 6; i++ {
				cluster.AssertValue(laggingFollower, fmt.Sprintf("term_key_%d", i), fmt.Sprintf("v_%d", i), 2*time.Second)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for lagging follower %s to install snapshot up to %d", laggingFollower, expectedSnapIdx)
}
