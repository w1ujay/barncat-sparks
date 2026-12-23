package webui

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/ujay/barncat-sparks/internal/cat"
	"github.com/ujay/barncat-sparks/internal/controls"
	"github.com/ujay/barncat-sparks/internal/keyer"
)

// panelActions are the executor actions the Operate tab may run, besides
// volume. PTT is left out on purpose: the panel only ever unkeys.
var panelActions = map[string]bool{
	"nr": true, "nb": true, "notch": true,
	"band_up": true, "band_down": true,
	"filter_up": true, "filter_down": true,
}

// radioPanel is what the panel drives, copied out so that no request holds
// w.mu while it talks to the radio.
type radioPanel struct {
	cat    cat.Radio
	volume cat.Radio // where volume commands go: QK4 when routed, else cat
	exec   *controls.Executor
	wk     *keyer.Winkeyer
}

// panel returns the running radio, or false while stopped.
func (w *WebUI) panel() (radioPanel, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.running || w.cat == nil {
		return radioPanel{}, false
	}
	p := radioPanel{cat: w.cat, volume: w.cat, exec: w.exec, wk: w.wk}
	if w.qk4VolumeCat != nil {
		p.volume = w.qk4VolumeCat
	}
	return p, true
}

func panelError(rw http.ResponseWriter, code int, msg string) {
	writeJSONCode(rw, code, map[string]string{"error": msg})
}

// handleRadioUnkey drops TX whatever is holding it. The keyer and a held PTT
// go first so nothing keys again after the final abort.
func (w *WebUI) handleRadioUnkey(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		panelError(rw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := w.panel()
	if !ok {
		panelError(rw, http.StatusConflict, "not running")
		return
	}
	if p.wk != nil {
		p.wk.StopKeying()
	}
	if p.exec != nil {
		p.exec.ReleasePTT("unkey button")
	}
	if err := p.cat.SendAbort(); err != nil {
		panelError(rw, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(rw, map[string]string{"status": "unkeyed"})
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
	if req.Action != "volume" && !panelActions[req.Action] {
		panelError(rw, http.StatusBadRequest, "unknown action")
		return
	}
	p, ok := w.panel()
	if !ok || p.exec == nil {
		panelError(rw, http.StatusConflict, "not running")
		return
	}
	if req.Action == "volume" {
		p.exec.SetVolume(req.Value)
	} else {
		p.exec.Handle(controls.Event{Action: req.Action})
	}
	writeJSON(rw, map[string]string{"status": "ok"})
}

// radioPanelState is what the radio reports; null means it couldn't be read.
type radioPanelState struct {
	AF   *int `json:"af"`
	BWHz *int `json:"bw_hz"`
}

// handleRadioState reads the panel's values, and gives the executor the filter
// width so the next step starts from it.
func (w *WebUI) handleRadioState(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		panelError(rw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := w.panel()
	if !ok {
		panelError(rw, http.StatusConflict, "not running")
		return
	}
	var st radioPanelState
	if reply, err := p.volume.Raw("AG"); err == nil {
		if af, ok := parseAG(reply); ok {
			st.AF = &af
		}
	}
	if reply, err := p.cat.Raw("BW"); err == nil {
		if hz, ok := parseBW(reply); ok {
			st.BWHz = &hz
			if p.exec != nil {
				p.exec.SeedFilterBW(hz)
			}
		}
	}
	writeJSON(rw, st)
}

// parseAG reads the main volume from "AGnnn" (000-060).
func parseAG(reply string) (int, bool) {
	n, ok := parseDigits(reply, "AG", 3)
	return n, ok && n <= 60
}

// parseBW reads the filter width in Hz from "BWnnnn", in 10 Hz units.
func parseBW(reply string) (int, bool) {
	n, ok := parseDigits(reply, "BW", 4)
	return n * 10, ok
}

// parseDigits reads a reply of exactly prefix plus width digits.
func parseDigits(reply, prefix string, width int) (int, bool) {
	s, ok := strings.CutPrefix(reply, prefix)
	if !ok || len(s) != width {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 32) // refuses a sign
	return int(n), err == nil
}
