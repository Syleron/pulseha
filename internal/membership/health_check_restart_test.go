package membership

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/log"
)

type countingWriter struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text.Write(p)
}

func (w *countingWriter) count(what string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Count(w.text.Bytes(), []byte(what))
}

// A node that leaves and joins again stops its health checks and starts them. The loop of the
// first start must end, and the second stop must reach the loop of the second start.
func TestEveryHealthLoopEndsWithItsStop(t *testing.T) {
	out := &countingWriter{}
	logger := log.NewWithOptions(out, log.Options{Level: log.DebugLevel})
	h := NewHealthChecker(NewMemberList(nil, logger), logger)
	for start := 1; start <= 2; start++ {
		h.Start(time.Hour)
		h.Stop()
		for deadline := time.Now().Add(5 * time.Second); out.count("Health checker stopping") < start; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("after stop %d, %d loops had ended", start, out.count("Health checker stopping"))
			}
		}
	}
	if started := out.count("Health check loop started"); started != 2 {
		t.Errorf("%d loops started", started)
	}
}
