package keyer

import (
	"strings"
	"testing"
	"time"
)

func TestStopKeyingStopsTune(t *testing.T) {
	wk, _, cmds := newTestWK(t)
	wk.processByte(0x0B) // key immediate
	wk.processByte(0x01) // tune on
	expectCmd(t, cmds, "TX")

	wk.StopKeying()
	expectCmdTimeout(t, cmds, "RX", 500*time.Millisecond)

	wk.mu.Lock()
	tuning := wk.tuning
	wk.mu.Unlock()
	if tuning {
		t.Error("tuning still set after StopKeying")
	}
}

// TestStopKeyingDropsBufferedCW: keying must not resume after the RX.
func TestStopKeyingDropsBufferedCW(t *testing.T) {
	wk, _, cmds := newTestWK(t)
	for _, b := range []byte("TEST TEST TEST") {
		wk.processByte(b)
	}
	select {
	case cmd := <-cmds:
		if !strings.HasPrefix(cmd, "KY") {
			t.Fatalf("first command = %q, want KY", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no KY sent")
	}

	wk.StopKeying()
	expectCmdTimeout(t, cmds, "RX", 500*time.Millisecond)
	expectNoCmd(t, cmds, 300*time.Millisecond)
}

func TestStopKeyingAfterCloseIsSafe(t *testing.T) {
	wk, _, _ := newTestWK(t)
	wk.Close()
	done := make(chan struct{})
	go func() {
		wk.StopKeying()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StopKeying hung after Close")
	}
}
