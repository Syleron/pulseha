package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/syleron/pulseha/packages/config"
)

// A ballot is totally ordered even when two proposers choose the same counter.
// Promises and acceptances are durable before their acknowledgements are sent.
type voteBallot struct {
	Number uint64
	Node   string
}

func (a voteBallot) less(b voteBallot) bool {
	return a.Number < b.Number || a.Number == b.Number && a.Node < b.Node
}

type acceptedVote struct {
	Promise  voteBallot
	Accepted voteBallot
	Subject  string
}
type persistentVotes struct {
	Version    int
	Identity   string
	Epoch      int64
	Electorate []string
	Counter    uint64
	Slots      map[string]acceptedVote
}

func voteIdentity(cfg *config.Config) string { return voteIdentityOf(cfg.Pulse.LocalNode) }

func voteIdentityOf(nodeID string) string {
	sum := sha256.Sum256([]byte(nodeID))
	return hex.EncodeToString(sum[:])
}

func votesFile(identity string) string { return "votes-" + identity + ".json" }

// loadVotesLocked is lazy so construction of a non-clustered daemon has no
// side effects. Test servers set voteStatePath to a file in t.TempDir().
//
// The local node's id changes under a running daemon when it leaves a cluster
// and joins again. Promises belong to the id that made them, so the new id loads
// its own file and the old one's stays on disk, to bind that id if it returns.
// Nothing is lost by dropping the copy in memory: every promise is on disk before
// it is acknowledged, and a failed write is reread just as a restart would.
func (s *Server) loadVotesLocked(cfg *config.Config) error {
	identity := voteIdentity(cfg)
	if s.voteStateID != identity {
		name := votesFile(identity)
		if s.voteStatePath == "" {
			s.voteStatePath = filepath.Join(config.CONFIG_DIR, name)
		} else if s.voteStateID != "" {
			s.voteStatePath = filepath.Join(filepath.Dir(s.voteStatePath), name)
		}
		s.voteStateID, s.voteState, s.voteStateErr = identity, nil, nil
	}
	if s.voteStateErr != nil {
		return s.voteStateErr
	}
	if s.voteState != nil {
		return nil
	}
	state, err := readVotes(s.voteStatePath, identity)
	if os.IsNotExist(err) {
		s.voteState = newVotes(identity)
		return nil
	}
	if err != nil {
		s.voteStateErr = err
		return err
	}
	s.voteState = state
	// Never lowered: an identity that last voted long ago must not take this
	// node back to an epoch it has already passed.
	s.voteEpochFloor.Store(max(s.voteEpochFloor.Load(), state.Epoch-1))
	return nil
}

func newVotes(identity string) *persistentVotes {
	return &persistentVotes{Version: 1, Identity: identity, Slots: map[string]acceptedVote{}}
}

func readVotes(path, identity string) (*persistentVotes, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state persistentVotes
	err = json.Unmarshal(data, &state)
	if err == nil && (state.Version != 1 || state.Identity != identity || state.Epoch < 0 || state.Slots == nil) {
		err = fmt.Errorf("invalid voting state")
	}
	if err == nil {
		for _, slot := range state.Slots {
			if slot.Promise.less(slot.Accepted) || slot.Accepted.Number > 0 && (slot.Subject == "" || slot.Accepted.Node == "") {
				err = fmt.Errorf("invalid accepted ballot")
				break
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return &state, nil
}

// barEarlierVotes stops this machine voting as nodeID in an epoch it already
// voted in under another id. It is called when a join is accepted, before the
// daemon takes nodeID.
//
// Peers count ids, so without it a node that voted, left and joined again could
// give its second id's vote to another candidate in the same epoch, and two
// majorities could form. The new id's file is written to start one epoch past the
// last one used, which holds across a restart.
//
// members are the ids of the cluster being joined. A file whose electorate shares
// none of them belongs to another cluster, whose epochs mean nothing here. With no
// members known, every file counts.
//
// Only the file is written. Raising the epoch in memory here would make the join's
// own config sync look old, and its leader would not be adopted.
func (s *Server) barEarlierVotes(nodeID string, members []string) error {
	s.voteMu.Lock()
	defer s.voteMu.Unlock()
	dir := config.CONFIG_DIR
	if s.voteStatePath != "" {
		dir = filepath.Dir(s.voteStatePath)
	}
	identity := voteIdentityOf(nodeID)
	own := filepath.Join(dir, votesFile(identity))
	paths, err := filepath.Glob(filepath.Join(dir, votesFile("*")))
	if err != nil {
		return err
	}
	var last int64
	for _, path := range paths {
		if path == own {
			continue
		}
		earlier := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "votes-"), ".json")
		state, err := readVotes(path, earlier)
		if err != nil {
			s.logger.Warn("Cannot read the votes of an earlier node id; ignoring them", "file", path, "error", err)
			continue
		}
		sameCluster := len(members) == 0 || slices.ContainsFunc(state.Electorate, func(id string) bool {
			return id != nodeID && slices.Contains(members, id)
		})
		if sameCluster {
			last = max(last, state.Epoch)
		}
	}
	state, err := readVotes(own, identity)
	if os.IsNotExist(err) {
		state, err = newVotes(identity), nil
	}
	if err != nil {
		return err
	}
	if last < state.Epoch || last == 0 {
		return nil
	}
	// No electorate: nothing has been promised in this epoch yet.
	state.Epoch, state.Electorate, state.Slots = last+1, nil, map[string]acceptedVote{}
	if err := writeVotes(own, state); err != nil {
		return err
	}
	if s.voteStateID == identity {
		s.voteState, s.voteStateErr = nil, nil // reread what was just written
	}
	return nil
}

// persistVotesLocked saves the state in memory. Any ambiguous failure disables
// voting under this identity until its file is read again: at a restart, or if the
// node takes another id and later returns to this one.
func (s *Server) persistVotesLocked() error {
	err := writeVotes(s.voteStatePath, s.voteState)
	if err != nil {
		s.voteStateErr = err
	}
	return err
}

// writeVotes uses a same-directory replacement and syncs both the contents and
// the rename.
func writeVotes(path string, state *persistentVotes) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".votes-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *Server) votingEpoch(cfg *config.Config) (int64, error) {
	s.voteMu.Lock()
	err := s.loadVotesLocked(cfg)
	s.voteMu.Unlock()
	if err != nil {
		return 0, err
	}
	return s.GetClusterEpoch() + 1, nil
}

func (s *Server) nextVoteBallot(cfg *config.Config) (uint64, error) {
	s.voteMu.Lock()
	defer s.voteMu.Unlock()
	if err := s.loadVotesLocked(cfg); err != nil {
		return 0, err
	}
	n := s.voteState.Counter
	for _, slot := range s.voteState.Slots {
		n = max(n, slot.Promise.Number)
	}
	if n == ^uint64(0) {
		return 0, fmt.Errorf("voting ballot exhausted")
	}
	s.voteState.Counter = n + 1
	if err := s.persistVotesLocked(); err != nil {
		return 0, err
	}
	return n + 1, nil
}

func (s *Server) observeVoteBallot(cfg *config.Config, n uint64) error {
	s.voteMu.Lock()
	defer s.voteMu.Unlock()
	if err := s.loadVotesLocked(cfg); err != nil {
		return err
	}
	if n <= s.voteState.Counter {
		return nil
	}
	s.voteState.Counter = n
	return s.persistVotesLocked()
}

// voteSlotLocked does not discard promises on a timeout. A new prepare round
// recovers the highest accepted value from a majority instead.
func (s *Server) voteSlotLocked(epoch int64, ids []string) error {
	if epoch < s.voteState.Epoch {
		return fmt.Errorf("proposal predates durable voting epoch")
	}
	if epoch == s.voteState.Epoch && s.voteState.Electorate != nil && !slices.Equal(ids, s.voteState.Electorate) {
		return fmt.Errorf("electorate changed within voting epoch")
	}
	if epoch > s.voteState.Epoch || s.voteState.Electorate == nil {
		s.voteState.Epoch = epoch
		s.voteState.Electorate = slices.Clone(ids)
		s.voteState.Slots = map[string]acceptedVote{}
		s.voteEpochFloor.Store(epoch - 1)
	}
	return nil
}
