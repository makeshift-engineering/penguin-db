package raft

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	consensuspb "github.com/makeshift-engineering/penguin-db/gen/go/consensus/v1"
	"github.com/makeshift-engineering/penguin-db/internal/config"
	"github.com/makeshift-engineering/penguin-db/internal/consensus/log"
	"github.com/makeshift-engineering/penguin-db/internal/consensus/statemachine"
)

type Role uint8

const (
	RoleFollower Role = iota
	RolePreCandidate
	RoleCandidate
	RoleLeader
)

func (r Role) String() string {
	switch r {
	case RoleFollower:
		return "Follower"
	case RolePreCandidate:
		return "PreCandidate"
	case RoleCandidate:
		return "Candidate"
	case RoleLeader:
		return "Leader"
	default:
		return fmt.Sprintf("UnknownRole(%d)", r)
	}
}

type electionTimeoutEvent struct {
	gen uint64
}
type heartbeatTickEvent struct{}

type voteResponseEvent struct {
	from      string
	reqTerm   uint64
	resp      *consensuspb.RequestVoteResponse
	isPreVote bool
}

type appendResponseEvent struct {
	from        string
	req         *consensuspb.AppendEntriesRequest
	resp        *consensuspb.AppendEntriesResponse
	entriesSent int
}

type clientProposalEvent struct {
	data   []byte
	result chan error
}

type NodeStatus struct {
	NodeID      string
	Role        Role
	CurrentTerm uint64
	LeaderID    string
	CommitIndex uint64
	LastApplied uint64
}

type RaftNode struct {
	applyMu sync.Mutex // serializes FSM apply, snapshot capture, and snapshot install (lock order: applyMu -> mu)
	mu      sync.RWMutex
	cfg     *config.RaftConfig

	currentTerm uint64
	votedFor    string
	log         log.RaftLog

	role        Role
	leaderID    string
	commitIndex uint64
	lastApplied uint64

	lastSnapshotIndex  uint64
	lastSnapshotTerm   uint64
	snapshotInProgress atomic.Bool

	fsm         statemachine.StateMachine
	transport   Transport
	peerTracker *PeerTracker

	votesGranted      map[string]bool
	lastHeartbeatTime time.Time
	electionTimer     *time.Timer
	electionTimerGen  uint64
	heartbeatTicker   *time.Ticker
	heartbeatStopChan chan struct{}
	rng               *rand.Rand

	eventChan chan any
	applyChan chan struct{}

	proposalsMu sync.RWMutex
	proposals   map[uint64]chan error

	stopChan chan struct{}
	wg       sync.WaitGroup
	stopped  bool
}
