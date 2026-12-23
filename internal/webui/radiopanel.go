package webui

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ujay/barncat-sparks/internal/cat"
	"github.com/ujay/barncat-sparks/internal/controls"
)

// panelActions are the executor actions the Operate tab may run, besides
// volume and the filter steps. PTT is left out on purpose: the panel only ever
// unkeys.
var panelActions = map[string]bool{
	"nr": true, "nb": true, "notch": true,
	"band_up": true, "band_down": true,
}

const panelFilterStep = 50 // Hz

// unkeyLimits bounds each part of Unkey. The page waits longer than total.
type unkeyLimits struct {
	cleanup time.Duration // for the keyer and a held PTT to stop
	confirm time.Duration // for the radio to report receive
	total   time.Duration
}

var defaultUnkeyLimits = unkeyLimits{cleanup: time.Second, confirm: 1500 * time.Millisecond, total: 4 * time.Second}

// radioPanel is what the panel drives. Start publishes it in panelRef and Stop
// withdraws it last, so the panel never waits for w.mu, which a stuck Start or
// Stop holds.
type radioPanel struct {
	cat    cat.Radio
	volume cat.Radio // where volume commands go: QK4 when routed, else cat
	exec   *controls.Executor
	wk     interface{ StopKeying() } // nil without a WinKeyer port
}

func panelError(rw http.ResponseWriter, code int, msg string) {
	writeJSONCode(rw, code, map[string]string{"error": msg})
}

// handleRadioUnkey drops TX whatever is holding it, and says it worked only
// once the radio confirms.
func (w *WebUI) handleRadioUnkey(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		panelError(rw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p := w.panelRef.Load()
	if p == nil {
		panelError(rw, http.StatusConflict, "not running")
		return
	}
	limits := defaultUnkeyLimits
	var sent atomic.Bool
	done := make(chan error, 1)
	go func() { done <- p.unkey(limits, &sent) }()
	select {
	case err := <-done:
		if err != nil {
			panelError(rw, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(rw, map[string]string{"status": "unkeyed"})
	case <-time.After(limits.total):
		msg := "the radio link is stuck. Unkey at the radio itself"
		if sent.Load() {
			msg = "RX was sent, but the radio link is stuck. Check the radio itself"
		}
		panelError(rw, http.StatusGatewayTimeout, msg)
	}
}

// unkey sends RX before anything that could wait: the keyer may be blocked on
// its logger port, and the executor on another radio link. It then stops both,
// and sends RX again in case one of them keyed in between. sent is set once an
// RX has been written.
func (p *radioPanel) unkey(limits unkeyLimits, sent *atomic.Bool) error {
	if p.cat.SendAbort() == nil {
		sent.Store(true)
	}

	var stopping sync.WaitGroup
	if p.wk != nil {
		stopping.Go(p.wk.StopKeying)
	}
	if p.exec != nil {
		stopping.Go(func() { p.exec.ReleasePTT("unkey button") })
	}
	stopped := make(chan struct{})
	go func() {
		stopping.Wait()
		close(stopped)
	}()
	clean := true
	select {
	case <-stopped:
	case <-time.After(limits.cleanup):
		clean = false
	}

	if err := p.cat.SendAbort(); err != nil {
		return err
	}
	sent.Store(true)
	if err := confirmRX(p.cat, limits.confirm); err != nil {
		return err
	}
	if !clean {
		return errors.New("the radio is receiving, but Sparks couldn't stop its own keying and may key again. Stop the logger")
	}
	return nil
}

// confirmRX asks the radio until it reports receive. A write that succeeds
// proves little: a dead link takes writes for a while.
func confirmRX(r cat.Radio, limit time.Duration) error {
	err := errors.New("RX was sent, but the radio did not confirm. Check the radio itself")
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		switch reply, _ := r.Raw("TQ"); reply {
		case "TQ0":
			return nil
		case "TQ1":
			err = errors.New("RX was sent, but the radio says it is still transmitting. Unkey at the radio itself")
		}
	}
	return err
}

// handleRadioAction runs one panel control through the executor shared with
// MIDI and the knob.
func (w *WebUI) handleRadioAction(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		panelError(rw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Action string `json:"action"`
		Value  int    `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		panelError(rw, http.StatusBadRequest, err.Error())
		return
	}
	var run func(*controls.Executor) error
	switch {
	case req.Action == "volume":
		run = func(e *controls.Executor) error { return e.SetVolume(req.Value) }
	case req.Action == "filter_up":
		run = func(e *controls.Executor) error { return e.StepFilter(panelFilterStep) }
	case req.Action == "filter_down":
		run = func(e *controls.Executor) error { return e.StepFilter(-panelFilterStep) }
	case panelActions[req.Action]:
		run = func(e *controls.Executor) error {
			e.Handle(controls.Event{Action: req.Action})
			return nil
		}
	default:
		panelError(rw, http.StatusBadRequest, "unknown action")
		return
	}
	p := w.panelRef.Load()
	if p == nil || p.exec == nil {
		panelError(rw, http.StatusConflict, "not running")
		return
	}
	if err := run(p.exec); err != nil {
		panelError(rw, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(rw, map[string]string{"status": "ok"})
}

// radioPanelState is what the radio reports; null means it couldn't be read.
type radioPanelState struct {
	AF   *int `json:"af"`
	BWHz *int `json:"bw_hz"`
}

func (w *WebUI) handleRadioState(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		panelError(rw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p := w.panelRef.Load()
	if p == nil {
		panelError(rw, http.StatusConflict, "not running")
		return
	}
	var st radioPanelState
	if reply, err := p.volume.Raw("AG"); err == nil {
		if af, ok := parseAG(reply); ok {
			st.AF = &af
		}
	}
	if hz, err := controls.FilterWidth(p.cat); err == nil {
		st.BWHz = &hz
	}
	writeJSON(rw, st)
}

// parseAG reads the main volume from "AGnnn" (000-060).
func parseAG(reply string) (int, bool) {
	digits, ok := strings.CutPrefix(reply, "AG")
	n, err := strconv.ParseUint(digits, 10, 32) // refuses a sign
	return int(n), ok && err == nil && len(digits) == 3 && n <= 60
}
