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
}

// noteOwnRole records that this node takes a role now. Called before the role
// changes, so that no broadcast can come in between.
func (s *Server) noteOwnRole() {
	s.ownRole.mu.Lock()
	s.ownRole.taken = time.Now()
	s.ownRole.mu.Unlock()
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
func (s *Server) BroadcastObservedStates(memberStates map[string]membership.MemberStatus, epoch int64, leaderID string) error {
	return s.broadcastStates(memberStates, epoch, leaderID, nil, true)
}

// broadcastObservedNextEpoch is broadcastNextEpoch for what this node has seen.
func (s *Server) broadcastObservedNextEpoch(memberStates map[string]membership.MemberStatus) error {
	epoch, electedNode := s.convergenceMetadata()
	return s.BroadcastObservedStates(memberStates, epoch+1, electedNode)
}
