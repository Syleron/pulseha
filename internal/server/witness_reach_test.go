package server

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/connectivity"

	"github.com/syleron/pulseha/internal/client"
)

// askedWitness is newWitnessTrio with a having asked the Witness once, and the
// connection it keeps for the next time.
func askedWitness(t *testing.T) (a, w *Server, conn *client.Client) {
	t.Helper()
	a, _, w = newWitnessTrio(t, "")
	if _, err := a.askWitness(context.Background()); err != nil {
		t.Fatalf("the Witness did not answer to begin with: %v", err)
	}
	if conn = a.witnessClients[witnessClientKey("c", a.config.Nodes["c"].WitnessAddress)]; conn == nil {
		t.Fatal("no connection kept to the Witness")
	}
	return a, w, conn
}

func assertClosed(t *testing.T, conn *client.Client, when string) {
	t.Helper()
	if state := conn.Connection.GetState(); state != connectivity.Shutdown {
		t.Errorf("%s: the connection to the Witness is %s, want it closed", when, state)
	}
}

// A Witness that is switched off is not asked, so a failover does not wait for it.
// It takes several failures to be judged so, and it is asked again the moment it is
// back, without waiting for a tick to notice.
func TestAWitnessThatIsDownIsNotAsked(t *testing.T) {
	if witnessDownAfter < 2 {
		t.Fatal("one lost packet would be enough to stop asking the Witness")
	}
	a, w, conn := askedWitness(t)
	w.stopWitnessListener()

	for i := 1; i < witnessDownAfter; i++ {
		a.noteWitnessReach(a.config)
		if _, err := a.askWitness(context.Background()); err == nil || errors.Is(err, errWitnessDown) {
			t.Fatalf("after %d missed ticks askWitness = %v; want it asked, and to fail", i, err)
		}
	}
	a.noteWitnessReach(a.config)
	if _, err := a.askWitness(context.Background()); !errors.Is(err, errWitnessDown) {
		t.Fatalf("after %d missed ticks askWitness = %v, want errWitnessDown", witnessDownAfter, err)
	}
	assertClosed(t, conn, "a Witness judged down")
	if got := a.witnessAnswerFor(context.Background(), "b"); got != witnessSilent {
		t.Errorf("a Witness that is down answers %s, want silent", got)
	}

	w.reconcileWitnessListener()
	if _, err := a.askWitness(context.Background()); err != nil {
		t.Errorf("the Witness is back and askWitness = %v", err)
	}
}

// Only failures in a row count: a link that drops the odd packet is not a Witness
// that is down.
func TestAnAnswerForgetsEarlierMisses(t *testing.T) {
	a, w, _ := askedWitness(t)
	for i := 0; i < witnessDownAfter; i++ {
		w.stopWitnessListener()
		a.noteWitnessReach(a.config)
		w.reconcileWitnessListener()
		a.noteWitnessReach(a.config)
	}
	if got := a.witnessMisses.Load(); got != 0 {
		t.Errorf("%d misses held against a Witness that has just accepted a connection", got)
	}
}

// The tick is what keeps the count.
func TestTheTickNoticesAWitnessGoingDown(t *testing.T) {
	a, w, _ := askedWitness(t)
	w.stopWitnessListener()
	for i := 0; i < witnessDownAfter; i++ {
		a.witnessLoopTick()
	}
	if _, err := a.askWitness(context.Background()); !errors.Is(err, errWitnessDown) {
		t.Errorf("after %d ticks askWitness = %v, want errWitnessDown", witnessDownAfter, err)
	}
}

// Stop closes the connections, and a Report still being answered cannot open more.
func TestStoppingClosesTheWitnessConnections(t *testing.T) {
	a, _, conn := askedWitness(t)
	a.Stop()
	assertClosed(t, conn, "after Stop")
	if _, err := a.askWitness(context.Background()); err == nil {
		t.Error("the Witness was asked after Stop")
	}
	if n := len(a.witnessClients); n != 0 {
		t.Errorf("%d connections open after Stop", n)
	}
}

// A connection to a member that has left, or moved, has nothing to be kept for.
func TestTheTickClosesConnectionsNobodyNeeds(t *testing.T) {
	t.Run("still wanted", func(t *testing.T) {
		a, _, conn := askedWitness(t)
		a.witnessLoopTick()
		if conn.Connection.GetState() == connectivity.Shutdown || len(a.witnessClients) != 1 {
			t.Error("a tick closed the connection to a Witness still in the cluster")
		}
	})
	t.Run("moved", func(t *testing.T) {
		a, _, conn := askedWitness(t)
		a.config.Nodes["c"].WitnessAddress = freeAddr(t)
		a.witnessLoopTick()
		assertClosed(t, conn, "a Witness that moved")
	})
	t.Run("left", func(t *testing.T) {
		a, _, conn := askedWitness(t)
		delete(a.config.Nodes, "c")
		a.witnessLoopTick()
		assertClosed(t, conn, "a Witness that left")
	})
}
