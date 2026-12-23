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

// stuckPort is a logger port nobody drains: writes block until released.
type stuckPort struct {
	*testPort
	release chan struct{}
}

func (p *stuckPort) Write(b []byte) (int, error) {
	<-p.release
	return len(b), nil
}

// TestStopKeyingUnkeysWithStuckLoggerPort: the status byte owed to the logger
// must not hold up the RX.
func TestStopKeyingUnkeysWithStuckLoggerPort(t *testing.T) {
	wk, tp, cmds := newTestWK(t)
	wk.processByte(0x0B)
	wk.processByte(0x01)
	expectCmd(t, cmds, "TX")

	stuck := &stuckPort{testPort: tp, release: make(chan struct{})}
	defer close(stuck.release)
	wk.writeMu.Lock()
	wk.port = stuck
	wk.writeMu.Unlock()
	go wk.StopKeying()
	expectCmdTimeout(t, cmds, "RX", 500*time.Millisecond)
}

func feed(wk *Winkeyer, s string) {
	for _, b := range []byte(s) {
		wk.processByte(b)
	}
}

// stopMidMessage stops keying while the host is still sending a CW message.
func stopMidMessage(t *testing.T) (*Winkeyer, chan string) {
	t.Helper()
	wk, _, cmds := newTestWK(t)
	feed(wk, "CQ TEST DE")
	select {
	case <-cmds:
	case <-time.After(2 * time.Second):
		t.Fatal("no KY sent")
	}
	wk.StopKeying()
	expectCmdTimeout(t, cmds, "RX", 500*time.Millisecond)
	return wk, cmds
}

// TestStopKeyingDropsRestOfMessage: the part of the message the host sends
// after the stop must not key the radio again, however it asks to.
func TestStopKeyingDropsRestOfMessage(t *testing.T) {
	for name, rest := range map[string]string{
		"text":         " W1AW W1AW",
		"merge":        "\x1bAR",
		"buffered PTT": "\x18\x01",
		"tune":         "\x0b\x01",
		"rtty":         "TEST] [MORE]",
	} {
		t.Run(name, func(t *testing.T) {
			wk, cmds := stopMidMessage(t)
			feed(wk, rest)
			expectNoCmd(t, cmds, 300*time.Millisecond)
		})
	}
}

// TestStopKeyingThenNewMessage: the host's clear buffer, which it sends
// before a new message, ends the hold at once.
func TestStopKeyingThenNewMessage(t *testing.T) {
	wk, cmds := stopMidMessage(t)
	feed(wk, " W1AW\x0aTU")
	select {
	case cmd := <-cmds:
		if !strings.HasPrefix(cmd, "KY") || !strings.Contains(cmd, "T") || strings.Contains(cmd, "W1AW") {
			t.Errorf("first command = %q, want KY with only the new message", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("new message never keyed")
	}
}

// TestStopKeyingHoldEndsWhenQuiet: a logger that never clears can still send
// once the old message has stopped arriving. A pointer command from the old
// message must not make stale characters go out with the new one.
func TestStopKeyingHoldEndsWhenQuiet(t *testing.T) {
	wk, cmds := stopMidMessage(t)
	feed(wk, " W1AW\x16\x02\x05")
	wk.mu.Lock()
	wk.heldAt = time.Now().Add(-stopQuiet - time.Millisecond)
	wk.mu.Unlock()
	feed(wk, "E")
	expectCmd(t, cmds, "KY E")
}

// stopMidRTTY stops keying inside an open RTTY bracket.
func stopMidRTTY(t *testing.T) (*Winkeyer, chan string) {
	t.Helper()
	wk, _, cmds := newTestWK(t)
	feed(wk, "\x00\x13\x80\x00[FIRST")
	expectCmd(t, cmds, "TX")
	wk.StopKeying()
	for {
		select {
		case cmd := <-cmds:
			if cmd == "RX" {
				// Abort and PTT release are both RX; take whatever follows at once.
				for {
					select {
					case <-cmds:
						continue
					case <-time.After(100 * time.Millisecond):
					}
					return wk, cmds
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no RX after StopKeying")
		}
	}
}

// TestStopKeyingDropsRestOfRTTY: a line end inside the stopped bracket is
// text, not the clear buffer command that ends the hold, even after a second
// press.
func TestStopKeyingDropsRestOfRTTY(t *testing.T) {
	for name, rest := range map[string]string{
		"LF":              "\n[REST]",
		"CR LF":           "\r\nMORE\r\n[REST]",
		"in next bracket": " A] [B\nC]",
	} {
		for presses := 1; presses <= 2; presses++ {
			wk, cmds := stopMidRTTY(t)
			if presses == 2 {
				wk.StopKeying()
			}
			feed(wk, rest)
			select {
			case cmd := <-cmds:
				t.Errorf("%s, %d presses: unexpected CAT command %q", name, presses, cmd)
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
}

// TestStopKeyingClearAfterRTTYBracket: once the stopped bracket has closed, a
// clear buffer is a command again and the next message goes out.
func TestStopKeyingClearAfterRTTYBracket(t *testing.T) {
	wk, cmds := stopMidRTTY(t)
	feed(wk, " REST]\x0a[NEW]")
	expectCmd(t, cmds, "TX")
}
