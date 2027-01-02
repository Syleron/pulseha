package server

import (
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/quorum"
)

// Finished votes are kept for a while, ten of them, and the one dropped to make room was picked
// at random. One time in eleven that was the one that had just finished, whose result is only
// read afterwards: an election that had passed counted as failed.
func TestAVoteThatHasJustFinishedKeepsItsResult(t *testing.T) {
	s := newVotingServer(t, "a")
	lost := 0
	for range 300 {
		id := startVote(t, s, 3*time.Second)
		for _, voter := range []string{"a", "b"} {
			if err := s.quorumManager.CastVote(id, voter, quorum.VoteDecisionYes); err != nil {
				t.Fatal(err)
			}
		}
		if session, err := s.quorumManager.GetVotingSession(id); err != nil || session.Result == nil || !session.Result.Passed {
			lost++
		}
	}
	if lost > 0 {
		t.Errorf("the result of %d of 300 votes was gone as soon as they had passed", lost)
	}
}
