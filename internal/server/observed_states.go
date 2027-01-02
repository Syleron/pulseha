package server

import (
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/pulselock"
)

// ownRole is when this node last took a role by a decision: it was promoted or
// demoted. Zero for a daemon that has only started.
//
// Peers broadcast what their health checks find with the role they last knew
// every other member to have, at a new epoch. One that is sent just before this
// node is demoted arrives just after, and made it Active again; the coordinator
// then saw two Actives and took the group back from the node it had been handed
// to. The same broadcast, sent just before a promotion, demoted the new Active.
//
// So what a peer has only observed does not change a role this node has just
// taken. After that it does, as before: a node that missed a decision still has
// to learn of it.
type ownRole struct {
	mu    pulselock.Mutex
	taken time.Time

	// decidedEpoch is the newest epoch this node knows from a decision. The one it holds can
	// be newer, from what somebody had seen. See takeDecision.
	decidedEpoch int64
}

// noteOwnRole records that this node takes a role now. Called before the role
// changes, so that no broadcast can come in between.
func (s *Server) noteOwnRole() {
	s.ownRole.mu.Lock()
	s.ownRole.taken = time.Now()
	s.ownRole.mu.Unlock()
}

// forgetOwnRole makes this node's role one that anybody can correct.
func (s *Server) forgetOwnRole() {
	s.ownRole.mu.Lock()
	s.ownRole.taken = time.Time{}
	s.ownRole.mu.Unlock()
}

// takeDecision reports whether a decision at epoch is news to this node, and records it. That is
// not whether the epoch is: nodes that broadcast at the same moment pick the same next epoch, and
// what one of them had seen may come first. When a handoff failed and the old Active had just
// refused such a view, the rollback was taken for a repeat, and nobody was Active until the
// handoff guard ran out.
func (s *Server) takeDecision(epoch int64) bool {
	s.ownRole.mu.Lock()
	defer s.ownRole.mu.Unlock()
	if epoch <= s.ownRole.decidedEpoch {
		return false
	}
	s.ownRole.decidedEpoch = epoch
	return true
}

// ownRoleIsNewerThan reports whether this node took its role less than window
// ago. Reads only ownRole, so it is safe under a member's lock.
func (s *Server) ownRoleIsNewerThan(window time.Duration) bool {
	s.ownRole.mu.Lock()
	defer s.ownRole.mu.Unlock()
	return !s.ownRole.taken.IsZero() && time.Since(s.ownRole.taken) < window
}

// BroadcastObservedStates is BroadcastClusterState for what this node has seen of
// the others, as opposed to what it has decided for them. An older build takes it
// for a decision.
//
// A payload always says which of the two it is. One that does not is from an older build, and
// may be either.
func (s *Server) BroadcastObservedStates(memberStates map[string]membership.MemberStatus, epoch int64, leaderID string) error {
	return s.broadcastStates(memberStates, epoch, leaderID, nil, true)
}

// broadcastObservedNextEpoch is broadcastNextEpoch for what this node has seen.
func (s *Server) broadcastObservedNextEpoch(memberStates map[string]membership.MemberStatus) error {
	epoch, electedNode := s.convergenceMetadata()
	return s.BroadcastObservedStates(memberStates, epoch+1, electedNode)
}
