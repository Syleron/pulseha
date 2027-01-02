package membership

import (
	"io"
	"testing"

	"github.com/charmbracelet/log"
	"github.com/syleron/pulseha/packages/config"
)

// A config sync can rename a member while an operator names one. For the race detector.
func TestFindingAMemberByHostnameWhileOneIsRenamed(t *testing.T) {
	ml := NewMemberList(&config.Config{}, log.New(io.Discard))
	if err := ml.AddMember("id-1", "one", "127.0.0.1", "1"); err != nil {
		t.Fatal(err)
	}
	member := ml.GetMemberByID("id-1")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 1000 {
			member.SetEndpoint("127.0.0.1", "1", []string{"two", "one"}[i%2])
		}
	}()
	for range 1000 {
		ml.GetMemberByIdentifier("one")
	}
	<-done
	if ml.GetMemberByIdentifier("one") != member || ml.GetMemberByIdentifier("id-1") != member || ml.GetMemberByIdentifier("two") != nil {
		t.Error("not found by the name it ended with")
	}
}
