package raft

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	consensuspb "github.com/makeshift-engineering/penguin-db/gen/go/consensus/v1"
)

const (
	snapshotChunkSize = 64 * 1024
)

func (r *RaftNode) TakeSnapshot() error {
	// Serialize against applyWorker, HandleInstallSnapshot, and sendSnapshotToPeer
	// so FSM state and lastApplied cannot diverge during snapshot capture.
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.mu.RLock()
	if r.stopped {
		r.mu.RUnlock()
		return ErrStopped
	}

	lastApplied := r.lastApplied
	if lastApplied == 0 {
		r.mu.RUnlock()
		return nil
	}

	firstIndex := r.log.FirstIndex()
	if lastApplied < firstIndex {
		r.mu.RUnlock()
		return nil
	}

	var lastTerm uint64
	if lastApplied == r.lastSnapshotIndex {
		lastTerm = r.lastSnapshotTerm
	} else {
		entry, err := r.log.GetEntry(lastApplied)
		if err != nil {
			slog.Error("Failed retrieving last applied entry for snapshot compaction", "index", lastApplied, "error", err)
			r.mu.RUnlock()
			return fmt.Errorf("failed retrieving log entry at index %d: %w", lastApplied, err)
		}
		lastTerm = entry.Term
	}
	r.mu.RUnlock()

	reader, err := r.fsm.Snapshot()
	if err != nil {
		slog.Error("Failed capturing state machine snapshot", "error", err)
		return fmt.Errorf("state machine snapshot creation failed: %w", err)
	}
	defer reader.Close()

	// Persist snapshot image and metadata durably to disk BEFORE truncating the log prefix.
	if err := r.log.SaveSnapshot(lastApplied, lastTerm, reader); err != nil {
		slog.Error("Failed persisting snapshot to disk", "lastApplied", lastApplied, "error", err)
		return fmt.Errorf("snapshot persistence failed: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.stopped {
		return ErrStopped
	}

	if err := r.log.TruncatePrefix(lastApplied); err != nil {
		slog.Error("Failed truncating log prefix after snapshot", "lastApplied", lastApplied, "error", err)
		return fmt.Errorf("log prefix truncation failed: %w", err)
	}

	r.lastSnapshotIndex = lastApplied
	r.lastSnapshotTerm = lastTerm

	slog.Info("Completed snapshot log compaction",
		"node", r.cfg.NodeID,
		"lastIncludedIndex", lastApplied,
		"lastIncludedTerm", lastTerm,
		"snapshotSizeBytes", reader.Size(),
	)

	return nil
}

func (r *RaftNode) maybeTriggerSnapshot() {
	if r.cfg.SnapshotThreshold == 0 {
		return
	}

	r.mu.RLock()
	if r.stopped {
		r.mu.RUnlock()
		return
	}
	lastApplied := r.lastApplied
	firstIndex := r.log.FirstIndex()
	shouldTrigger := lastApplied >= firstIndex && (lastApplied-firstIndex+1) >= r.cfg.SnapshotThreshold
	if shouldTrigger && r.snapshotInProgress.CompareAndSwap(false, true) {
		r.wg.Add(1)
		r.mu.RUnlock()
		go func() {
			defer r.wg.Done()
			defer r.snapshotInProgress.Store(false)
			if err := r.TakeSnapshot(); err != nil && !errors.Is(err, ErrStopped) {
				slog.Warn("Background snapshot compaction failed", "error", err)
			}
		}()
		return
	}
	r.mu.RUnlock()
}

// sendSnapshotToPeer must be called with r.mu held (via replicateToPeer).
func (r *RaftNode) sendSnapshotToPeer(peerID string) {
	peer, exists := r.peerTracker.GetPeer(peerID)
	if !exists || peer.Paused || peer.InFlight {
		return
	}

	if r.stopped {
		return
	}

	r.peerTracker.SetInFlight(peerID, true)
	r.wg.Add(1)

	go func(targetID string) {
		defer r.wg.Done()

		// Acquire applyMu before mu so (lastApplied, lastIncludedTerm, FSM snapshot)
		// are captured atomically with respect to applyWorker and TakeSnapshot.
		r.applyMu.Lock()

		r.mu.RLock()
		if r.role != RoleLeader || r.stopped {
			r.mu.RUnlock()
			r.applyMu.Unlock()
			r.peerTracker.SetInFlight(targetID, false)
			return
		}

		currentTerm := r.currentTerm
		leaderID := r.cfg.NodeID
		lastApplied := r.lastApplied
		lastSnapshotIndex := r.lastSnapshotIndex
		lastSnapshotTerm := r.lastSnapshotTerm

		if lastApplied == 0 {
			r.mu.RUnlock()
			r.applyMu.Unlock()
			r.peerTracker.SetInFlight(targetID, false)
			return
		}

		var lastIncludedTerm uint64
		if lastApplied == lastSnapshotIndex {
			lastIncludedTerm = lastSnapshotTerm
		} else {
			entry, err := r.log.GetEntry(lastApplied)
			if err != nil {
				slog.Error("Failed retrieving log term for snapshot transmission",
					"peer", targetID,
					"lastApplied", lastApplied,
					"lastSnapshotIndex", lastSnapshotIndex,
					"error", err,
				)
				r.mu.RUnlock()
				r.applyMu.Unlock()
				r.peerTracker.SetInFlight(targetID, false)
				return
			}
			lastIncludedTerm = entry.Term
		}
		r.mu.RUnlock()

		reader, err := r.fsm.Snapshot()
		r.applyMu.Unlock()

		if err != nil {
			slog.Error("Failed capturing snapshot for peer transmission", "peer", targetID, "error", err)
			r.peerTracker.SetInFlight(targetID, false)
			return
		}
		defer reader.Close()

		streamHandler := func(stream consensuspb.RaftService_InstallSnapshotClient) error {
			buf := make([]byte, snapshotChunkSize)
			var offset uint64
			sentDone := false

			for {
				n, readErr := reader.Read(buf)
				isEOF := errors.Is(readErr, io.EOF)
				if n > 0 || (isEOF && !sentDone) {
					chunk := make([]byte, n)
					copy(chunk, buf[:n])
					req := &consensuspb.InstallSnapshotRequest{
						Term:              currentTerm,
						LeaderId:          leaderID,
						LastIncludedIndex: lastApplied,
						LastIncludedTerm:  lastIncludedTerm,
						Offset:            offset,
						Data:              chunk,
						Done:              isEOF,
					}

					if sendErr := stream.Send(req); sendErr != nil {
						return fmt.Errorf("failed sending snapshot chunk to %s: %w", targetID, sendErr)
					}
					offset += uint64(n)
					if isEOF {
						sentDone = true
					}
				}
				if isEOF {
					break
				}
				if readErr != nil {
					return fmt.Errorf("error reading snapshot payload: %w", readErr)
				}
			}
			return nil
		}

		sendCtx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-r.stopChan:
				cancel()
			case <-sendCtx.Done():
			}
		}()
		defer cancel()

		resp, err := r.transport.SendInstallSnapshot(sendCtx, targetID, streamHandler)
		if err != nil {
			slog.Warn("Failed streaming snapshot to peer", "peer", targetID, "error", err)
			r.peerTracker.SetInFlight(targetID, false)
			return
		}
		r.handleSnapshotResponse(targetID, lastApplied, resp)
	}(peerID)
}

func (r *RaftNode) handleSnapshotResponse(peerID string, lastIncludedIndex uint64, resp *consensuspb.InstallSnapshotResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.stopped {
		r.peerTracker.SetInFlight(peerID, false)
		return
	}

	if resp.Term > r.currentTerm {
		r.peerTracker.SetInFlight(peerID, false)
		r.becomeFollower(resp.Term, "")
		return
	}

	if r.role != RoleLeader || resp.Term != r.currentTerm {
		r.peerTracker.SetInFlight(peerID, false)
		return
	}

	r.peerTracker.UpdateProgress(peerID, lastIncludedIndex)
	r.advanceCommitIndex()
	r.replicateToPeer(peerID)
}

func (r *RaftNode) HandleInstallSnapshot(ctx context.Context, stream consensuspb.RaftService_InstallSnapshotServer) error {
	firstReq, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("failed receiving initial snapshot chunk: %w", err)
	}

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return ErrStopped
	}
	if firstReq.Term < r.currentTerm {
		term := r.currentTerm
		r.mu.Unlock()
		return stream.SendAndClose(&consensuspb.InstallSnapshotResponse{Term: term})
	}

	if firstReq.Term > r.currentTerm || r.role != RoleFollower {
		r.becomeFollower(firstReq.Term, firstReq.LeaderId)
	} else {
		r.leaderID = firstReq.LeaderId
		r.resetElectionTimer()
	}
	r.mu.Unlock()

	// Buffer the complete snapshot payload before touching FSM or log so a partial
	// stream failure cannot corrupt local state.
	var snapBuf bytes.Buffer
	if len(firstReq.Data) > 0 {
		snapBuf.Write(firstReq.Data)
	}
	if !firstReq.Done {
		for {
			req, recvErr := stream.Recv()
			if errors.Is(recvErr, io.EOF) {
				break
			}
			if recvErr != nil {
				return fmt.Errorf("failed receiving snapshot chunk: %w", recvErr)
			}
			if len(req.Data) > 0 {
				snapBuf.Write(req.Data)
			}
			if req.Done {
				break
			}
		}
	}

	lastIncludedIndex := firstReq.LastIncludedIndex
	lastIncludedTerm := firstReq.LastIncludedTerm

	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return ErrStopped
	}
	if firstReq.Term < r.currentTerm {
		term := r.currentTerm
		r.mu.Unlock()
		return stream.SendAndClose(&consensuspb.InstallSnapshotResponse{Term: term})
	}
	if lastIncludedIndex <= r.lastSnapshotIndex || lastIncludedIndex <= r.lastApplied {
		term := r.currentTerm
		r.mu.Unlock()
		return stream.SendAndClose(&consensuspb.InstallSnapshotResponse{Term: term})
	}
	r.mu.Unlock()

	if restoreErr := r.fsm.Restore(bytes.NewReader(snapBuf.Bytes())); restoreErr != nil {
		slog.Error("Failed restoring state machine from snapshot stream", "error", restoreErr)
		return fmt.Errorf("state machine restore failed: %w", restoreErr)
	}

	// Persist snapshot image and metadata durably before mutating the log.
	if saveErr := r.log.SaveSnapshot(lastIncludedIndex, lastIncludedTerm, bytes.NewReader(snapBuf.Bytes())); saveErr != nil {
		slog.Error("Failed persisting installed snapshot", "index", lastIncludedIndex, "error", saveErr)
		return fmt.Errorf("failed persisting installed snapshot: %w", saveErr)
	}

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return ErrStopped
	}

	// Raft §7: If an existing log entry has the same index and term as the snapshot's
	// last included entry, retain log entries following it. Otherwise, discard the
	// entire conflicting log before advancing the prefix.
	firstIdx := r.log.FirstIndex()
	lastLogIdx, _ := r.log.LastIndexAndTerm()

	retainSuffix := false
	if lastIncludedIndex >= firstIdx && lastIncludedIndex <= lastLogIdx {
		existingEntry, getErr := r.log.GetEntry(lastIncludedIndex)
		if getErr == nil && existingEntry.Term == lastIncludedTerm {
			retainSuffix = true
		}
	}

	if !retainSuffix && lastLogIdx >= firstIdx {
		if err := r.log.TruncateSuffix(firstIdx); err != nil {
			slog.Error("Failed truncating conflicting log suffix before snapshot install", "firstIndex", firstIdx, "error", err)
			r.mu.Unlock()
			return fmt.Errorf("failed truncating conflicting log suffix: %w", err)
		}
	}

	if err := r.log.TruncatePrefix(lastIncludedIndex); err != nil {
		slog.Error("Failed truncating log prefix after snapshot install", "index", lastIncludedIndex, "error", err)
		r.mu.Unlock()
		return fmt.Errorf("failed truncating log prefix: %w", err)
	}

	if lastIncludedIndex > r.commitIndex {
		r.commitIndex = lastIncludedIndex
	}
	if lastIncludedIndex > r.lastApplied {
		r.lastApplied = lastIncludedIndex
	}
	r.lastSnapshotIndex = lastIncludedIndex
	r.lastSnapshotTerm = lastIncludedTerm

	currentTerm := r.currentTerm
	r.mu.Unlock()

	slog.Info("Successfully installed snapshot from leader",
		"node", r.cfg.NodeID,
		"leader", firstReq.LeaderId,
		"lastIncludedIndex", lastIncludedIndex,
		"lastIncludedTerm", lastIncludedTerm,
	)

	return stream.SendAndClose(&consensuspb.InstallSnapshotResponse{Term: currentTerm})
}
