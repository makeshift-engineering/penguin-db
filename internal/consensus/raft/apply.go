package raft

import (
	"errors"
	"log/slog"

	"github.com/makeshift-engineering/penguin-db/internal/consensus/log"
)

func (r *RaftNode) advanceCommitIndex() {
	if r.role != RoleLeader {
		return
	}

	lastLogIndex, _ := r.log.LastIndexAndTerm()
	quorumMatch := r.peerTracker.QuorumMatchIndex(lastLogIndex)

	if quorumMatch > r.commitIndex {
		entry, err := r.log.GetEntry(quorumMatch)
		if err == nil && entry.Term == r.currentTerm {
			r.commitIndex = quorumMatch
			r.notifyApply()
		}
	}
}

func (r *RaftNode) notifyApply() {
	select {
	case r.applyChan <- struct{}{}:
	default:
	}
}

func (r *RaftNode) applyWorker() {
	defer r.wg.Done()

	for {
		select {
		case <-r.stopChan:
			return

		case <-r.applyChan:
			for {
				// Hold applyMu across FSM apply and lastApplied update so TakeSnapshot,
				// HandleInstallSnapshot, and sendSnapshotToPeer cannot observe a torn
				// (FSM state, lastApplied) pair.
				r.applyMu.Lock()

				r.mu.RLock()
				if r.stopped {
					r.mu.RUnlock()
					r.applyMu.Unlock()
					return
				}
				nextToApply := r.lastApplied + 1
				commitIndex := r.commitIndex
				firstIndex := r.log.FirstIndex()
				if nextToApply < firstIndex {
					r.mu.RUnlock()
					r.mu.Lock()
					if r.lastApplied < firstIndex-1 {
						r.lastApplied = firstIndex - 1
					}
					r.mu.Unlock()
					r.applyMu.Unlock()
					continue
				}
				if nextToApply > commitIndex {
					r.mu.RUnlock()
					r.applyMu.Unlock()
					break
				}
				entry, err := r.log.GetEntry(nextToApply)
				r.mu.RUnlock()

				if err != nil {
					if errors.Is(err, log.ErrCompactPrecedes) {
						r.mu.Lock()
						if fi := r.log.FirstIndex(); fi > 0 && r.lastApplied < fi-1 {
							r.lastApplied = fi - 1
						}
						r.mu.Unlock()
						r.applyMu.Unlock()
						continue
					}
					slog.Error("Failed reading committed log entry to apply", "index", nextToApply, "error", err)
					r.applyMu.Unlock()
					r.proposalsMu.Lock()
					if ch, exists := r.proposals[nextToApply]; exists {
						ch <- err
						close(ch)
						delete(r.proposals, nextToApply)
					}
					r.proposalsMu.Unlock()
					break
				}

				_, applyErr := r.fsm.Apply(entry)

				r.mu.Lock()
				if nextToApply > r.lastApplied {
					r.lastApplied = nextToApply
				}
				r.mu.Unlock()

				r.applyMu.Unlock()

				r.maybeTriggerSnapshot()

				r.proposalsMu.Lock()
				if ch, exists := r.proposals[nextToApply]; exists {
					ch <- applyErr
					close(ch)
					delete(r.proposals, nextToApply)
				}
				r.proposalsMu.Unlock()
			}
		}
	}
}
