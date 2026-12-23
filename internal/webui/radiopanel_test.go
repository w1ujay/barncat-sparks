package webui

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ujay/barncat-sparks/internal/cat"
	"github.com/ujay/barncat-sparks/internal/config"
	"github.com/ujay/barncat-sparks/internal/controls"
)

// panelRadio records what the panel sends. Any other Radio method panics (nil
// embedded interface), so an unexpected call fails loudly.
type panelRadio struct {
	cat.Radio
	mu       sync.Mutex
	aborts   int
	abortErr error
	stall    chan struct{} // SendAbort blocks until this closes
	ptt      []bool
	volume   []int
	nr       []bool
	bandUps  int
	filterBW []int
	raw      map[string]string
	rawErr   error
}

func (r *panelRadio) SendAbort() error {
	if r.stall != nil {
		<-r.stall
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.aborts++
	return r.abortErr
}

func (r *panelRadio) abortCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.aborts
}

func (r *panelRadio) SetPTT(on bool) error       { r.ptt = append(r.ptt, on); return nil }
func (r *panelRadio) SetVolume(_, lvl int) error { r.volume = append(r.volume, lvl); return nil }
func (r *panelRadio) SetNR(on bool) error        { r.nr = append(r.nr, on); return nil }
func (r *panelRadio) BandUp() error              { r.bandUps++; return nil }
func (r *panelRadio) SetFilterBW(hz int) error   { r.filterBW = append(r.filterBW, hz); return nil }
func (r *panelRadio) Raw(cmd string) (string, error) {
	return r.raw[cmd], r.rawErr
}

func panelUI(r *panelRadio) *WebUI {
	if r.raw == nil {
		r.raw = map[string]string{"TQ": "TQ0"}
	}
	w := &WebUI{running: true, cat: r, exec: controls.New(r)}
	w.panelRef.Store(&radioPanel{cat: r, volume: r, exec: w.exec})
	return w
}

// stuckKeyer never finishes stopping, like a keyer blocked on its logger port.
type stuckKeyer struct{ release chan struct{} }

func (k stuckKeyer) StopKeying() { <-k.release }

// shortUnkey cuts the unkey time limits for tests that run into them.
func shortUnkey(t *testing.T) {
	t.Helper()
	old := defaultUnkeyLimits
	defaultUnkeyLimits = unkeyLimits{cleanup: 50 * time.Millisecond, confirm: 50 * time.Millisecond, total: 200 * time.Millisecond}
	t.Cleanup(func() { defaultUnkeyLimits = old })
}

// TestRadioUnkeyDespiteStuckKeyer: RX goes out even if the keyer can't stop,
// and the operator is told that it may key again.
func TestRadioUnkeyDespiteStuckKeyer(t *testing.T) {
	shortUnkey(t)
	r := &panelRadio{}
	w := panelUI(r)
	k := stuckKeyer{make(chan struct{})}
	defer close(k.release)
	w.panelRef.Load().wk = k
	code, body := panelCall(w.handleRadioUnkey, http.MethodPost, "")
	if r.abortCount() == 0 {
		t.Error("no RX sent")
	}
	if code != http.StatusBadGateway || !strings.Contains(body, "may key again") {
		t.Errorf("got %d %s; want 502 saying it may key again", code, body)
	}
}

// TestRadioUnkeyStalledLink: a radio write that never returns must not hang
// the button.
func TestRadioUnkeyStalledLink(t *testing.T) {
	shortUnkey(t)
	r := &panelRadio{stall: make(chan struct{})}
	defer close(r.stall)
	code, body := panelCall(panelUI(r).handleRadioUnkey, http.MethodPost, "")
	if code != http.StatusGatewayTimeout || !strings.Contains(body, "radio itself") {
		t.Errorf("got %d %s; want 504 pointing at the radio", code, body)
	}
}

// TestRadioUnkeyWhileStopHoldsLock: a Stop or Start that is stuck holds w.mu.
func TestRadioUnkeyWhileStopHoldsLock(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	w.mu.Lock()
	defer w.mu.Unlock()
	done := make(chan int, 1)
	go func() {
		code, _ := panelCall(w.handleRadioUnkey, http.MethodPost, "")
		done <- code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("code %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Unkey waited for w.mu")
	}
}

// TestRadioUnkeyNeedsConfirmation: a write that succeeds proves nothing about
// a dead link, so only the radio's own TQ0 counts as unkeyed.
func TestRadioUnkeyNeedsConfirmation(t *testing.T) {
	shortUnkey(t)
	for reply, want := range map[string]string{"": "did not confirm", "TQ1": "still transmitting"} {
		r := &panelRadio{raw: map[string]string{"TQ": reply}}
		code, body := panelCall(panelUI(r).handleRadioUnkey, http.MethodPost, "")
		if code != http.StatusBadGateway || !strings.Contains(body, want) {
			t.Errorf("TQ reply %q: got %d %s; want 502 with %q", reply, code, body, want)
		}
	}
}

func panelCall(h http.HandlerFunc, method, body string) (int, string) {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, "/", strings.NewReader(body)))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestRadioUnkeySendsAbort(t *testing.T) {
	r := &panelRadio{}
	code, _ := panelCall(panelUI(r).handleRadioUnkey, http.MethodPost, "")
	if code != http.StatusOK || r.aborts == 0 {
		t.Errorf("code %d, aborts %d; want 200 and an abort", code, r.aborts)
	}
}

func TestRadioUnkeyReleasesHeldPTT(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	w.exec.Handle(controls.Event{Action: "ptt"})
	panelCall(w.handleRadioUnkey, http.MethodPost, "")
	if !slices.Equal(r.ptt, []bool{true, false}) || r.aborts == 0 {
		t.Errorf("ptt %v, aborts %d; want [true false] and an abort", r.ptt, r.aborts)
	}
}

func TestRadioUnkeyReportsAbortError(t *testing.T) {
	r := &panelRadio{abortErr: errors.New("link down")}
	code, body := panelCall(panelUI(r).handleRadioUnkey, http.MethodPost, "")
	if code != http.StatusBadGateway || !strings.Contains(body, "link down") {
		t.Errorf("got %d %s; want 502 with the error", code, body)
	}
}

func TestRadioUnkeyNotRunning(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	w.panelRef.Store(nil)
	code, _ := panelCall(w.handleRadioUnkey, http.MethodPost, "")
	if code != http.StatusConflict || r.aborts != 0 {
		t.Errorf("code %d, aborts %d; want 409, 0", code, r.aborts)
	}
}

func TestRadioPanelMethods(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	for name, c := range map[string]struct {
		h      http.HandlerFunc
		method string
	}{
		"unkey":  {w.handleRadioUnkey, http.MethodGet},
		"action": {w.handleRadioAction, http.MethodGet},
		"state":  {w.handleRadioState, http.MethodPost},
	} {
		if code, _ := panelCall(c.h, c.method, ""); code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: code %d, want 405", c.method, name, code)
		}
	}
	if r.aborts != 0 {
		t.Error("a GET unkeyed the radio")
	}
}

func TestRadioActionVolume(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	for _, v := range []int{45, 99} {
		body := fmt.Sprintf(`{"action":"volume","value":%d}`, v)
		if code, _ := panelCall(w.handleRadioAction, http.MethodPost, body); code != http.StatusOK {
			t.Errorf("volume %d: code %d", v, code)
		}
	}
	if !slices.Equal(r.volume, []int{45, 60}) {
		t.Errorf("volume = %v, want [45 60]", r.volume)
	}
}

func TestRadioActionToggles(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	panelCall(w.handleRadioAction, http.MethodPost, `{"action":"nr"}`)
	panelCall(w.handleRadioAction, http.MethodPost, `{"action":"band_up"}`)
	if !slices.Equal(r.nr, []bool{true}) || r.bandUps != 1 {
		t.Errorf("nr %v, bandUps %d; want [true], 1", r.nr, r.bandUps)
	}
}

func TestRadioActionRejects(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	for _, body := range []string{`{"action":"ptt"}`, `{"action":"bogus"}`, `{not json`} {
		if code, _ := panelCall(w.handleRadioAction, http.MethodPost, body); code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", body, code)
		}
	}
	if len(r.ptt) != 0 {
		t.Error("the panel keyed the radio")
	}
}

func TestRadioActionNotRunning(t *testing.T) {
	r := &panelRadio{}
	stopped, noExec := panelUI(r), panelUI(r)
	stopped.panelRef.Store(nil)
	noExec.panelRef.Load().exec = nil
	for _, w := range []*WebUI{stopped, noExec} {
		if code, _ := panelCall(w.handleRadioAction, http.MethodPost, `{"action":"nr"}`); code != http.StatusConflict {
			t.Errorf("code %d, want 409", code)
		}
	}
	if len(r.nr) != 0 {
		t.Error("action sent while not running")
	}
}

func TestRadioStateNotRunning(t *testing.T) {
	if code, _ := panelCall((&WebUI{}).handleRadioState, http.MethodGet, ""); code != http.StatusConflict {
		t.Errorf("code %d, want 409", code)
	}
}

func TestRadioStateParses(t *testing.T) {
	r := &panelRadio{raw: map[string]string{"AG": "AG041", "BW": "BW0240"}}
	code, body := panelCall(panelUI(r).handleRadioState, http.MethodGet, "")
	if want := `{"af":41,"bw_hz":2400}`; code != http.StatusOK || body != want {
		t.Errorf("got %d %s, want 200 %s", code, body, want)
	}
}

func TestRadioActionFilter(t *testing.T) {
	r := &panelRadio{raw: map[string]string{"BW": "BW0240"}}
	w := panelUI(r)
	panelCall(w.handleRadioAction, http.MethodPost, `{"action":"filter_up"}`)
	panelCall(w.handleRadioAction, http.MethodPost, `{"action":"filter_down"}`)
	if !slices.Equal(r.filterBW, []int{2450, 2350}) {
		t.Errorf("filterBW = %v, want [2450 2350]", r.filterBW)
	}
	r.raw["BW"] = "BW0600"
	if code, body := panelCall(w.handleRadioAction, http.MethodPost, `{"action":"filter_up"}`); code != http.StatusBadGateway || !strings.Contains(body, "6000") {
		t.Errorf("from 6000 Hz: got %d %s; want 502 naming the width", code, body)
	}
}

func TestRadioStateUnreadable(t *testing.T) {
	for name, r := range map[string]*panelRadio{
		"read failure": {rawErr: errors.New("timeout")},
		"bad reply":    {raw: map[string]string{"AG": "AG?", "BW": ""}},
		"signed":       {raw: map[string]string{"AG": "AG+41", "BW": "BW-240"}},
		"out of range": {raw: map[string]string{"AG": "AG061", "BW": "BW240"}},
	} {
		code, body := panelCall(panelUI(r).handleRadioState, http.MethodGet, "")
		if want := `{"af":null,"bw_hz":null}`; code != http.StatusOK || body != want {
			t.Errorf("%s: got %d %s, want 200 %s", name, code, body, want)
		}
	}
}

// catStub is a TCP radio that answers AG and records nothing else.
func catStub(t *testing.T, ag string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					cmd, err := br.ReadString(';')
					if err != nil {
						return
					}
					if cmd == "AG;" {
						fmt.Fprint(c, ag+";")
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// TestRadioStateReadsVolumeTarget: with volume routed to QK4, the slider must
// show the level it sets, not the main radio's.
func TestRadioStateReadsVolumeTarget(t *testing.T) {
	qk4 := cat.NewCATClient()
	if err := qk4.ConnectTCP(catStub(t, "AG012")); err != nil {
		t.Fatal(err)
	}
	defer qk4.Close()
	w := panelUI(&panelRadio{raw: map[string]string{"AG": "AG041", "BW": "BW0240"}})
	w.panelRef.Load().volume = qk4
	if _, body := panelCall(w.handleRadioState, http.MethodGet, ""); body != `{"af":12,"bw_hz":2400}` {
		t.Errorf("body = %s, want QK4's af 12", body)
	}
}

// TestStartWithoutInputsServesPanel: the panel needs no MIDI or knob.
func TestStartWithoutInputsServesPanel(t *testing.T) {
	cfg := config.DefaultAppConfig()
	cfg.CATTransport, cfg.CATPassword, cfg.CATAddress = "tcp", "", catStub(t, "AG020")
	cfg.SerialPort, cfg.KnobEnabled, cfg.MIDIDevice, cfg.MIDIDevices = "", false, "", nil
	w := &WebUI{config: cfg, cfgPath: filepath.Join(t.TempDir(), "c.json")}
	defer panelCall(w.handleStop, http.MethodPost, "")
	if _, body := panelCall(w.handleStart, http.MethodPost, ""); !strings.Contains(body, `"running":true`) {
		t.Fatalf("start: %s", body)
	}
	if code, body := panelCall(w.handleRadioAction, http.MethodPost, `{"action":"volume","value":20}`); code != http.StatusOK {
		t.Errorf("volume: %d %s", code, body)
	}
}

// TestIndexWiresRadioPanel guards the Operate tab's radio panel.
func TestIndexWiresRadioPanel(t *testing.T) {
	_, body := panelCall((&WebUI{}).handleIndex, http.MethodGet, "")
	for _, want := range []string{
		`id="radioPanel"`, `id="unkeyBtn"`, `id="afSlider"`, `id="bwValue"`, `id="radioPanelMsg"`,
		`'/api/radio/unkey'`, `'/api/radio/action'`, `'/api/radio/state'`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("webui.html missing %s", want)
		}
	}
}

// panelPage stands in for the page: elements by id, and a radioFetch the test
// controls.
const panelPage = `
const els = {};
const document = {getElementById: id => els[id] ||= {disabled: true, value: '', textContent: '', className: ''}};
const $ = id => document.getElementById(id);
const PANEL_BUTTONS = ['nrBtn', 'nbBtn', 'notchBtn', 'bandDownBtn', 'bandUpBtn'];
const AF_SEND_MS = 1;
let sparksRunning = true, panelRadio = 'off', afKnown = false, bwKnown = false, afNext = null, afSending = false, afEdits = 0, panelReads = 0, sparksStarting = false;
`

func runPanelJS(t *testing.T, fns []string, body string, out any) {
	t.Helper()
	if err := json.Unmarshal(runJS(t, fns, panelPage+body, nil), out); err != nil {
		t.Fatal(err)
	}
}

// TestPanelVolumeSendsInOrder: sends never overlap, steps in between are
// skipped, and the last position always goes out.
func TestPanelVolumeSendsInOrder(t *testing.T) {
	var got struct {
		Sent    []int
		Overlap bool
	}
	runPanelJS(t, []string{"sendVolume"}, `
const sent = []; let busy = false, overlap = false;
function radioAction(a, v) {
  if (busy) overlap = true;
  busy = true; sent.push(v);
  return new Promise(r => setTimeout(() => { busy = false; r(true); }, 5));
}
(async () => {
  for (const v of [10, 11, 12, 13]) sendVolume(v);
  await new Promise(r => setTimeout(r, 60));
  sendVolume(20);
  await new Promise(r => setTimeout(r, 60));
  console.log(JSON.stringify({Sent: sent, Overlap: overlap}));
})();`, &got)
	if !slices.Equal(got.Sent, []int{10, 13, 20}) || got.Overlap {
		t.Errorf("sent %v, overlap %v; want [10 13 20], false", got.Sent, got.Overlap)
	}
}

// TestPanelControlsWaitForReadback: volume and filter stay off until their
// values are known, so the first touch can't jump the radio's setting. Unkey
// only needs Sparks running.
func TestPanelControlsWaitForReadback(t *testing.T) {
	var got []map[string]any
	runPanelJS(t, []string{"renderPanelControls", "showPanelState"}, `
const out = [];
const snap = () => out.push({unkey: $('unkeyBtn').disabled, nr: $('nrBtn').disabled, af: $('afSlider').disabled,
  bw: $('bwUpBtn').disabled, afText: $('afValue').textContent, bwText: $('bwValue').textContent, slider: $('afSlider').value});
showPanelState({af: null, bw_hz: null}); snap();
showPanelState({af: 41, bw_hz: 2400}); snap();
showPanelState({af: 5, bw_hz: null}, true); snap();
sparksRunning = false; renderPanelControls(); snap();
console.log(JSON.stringify(out));`, &got)
	want := []map[string]any{
		{"unkey": false, "nr": false, "af": true, "bw": true, "afText": "—", "bwText": "—", "slider": ""},
		{"unkey": false, "nr": false, "af": false, "bw": false, "afText": "41", "bwText": "2400 Hz", "slider": 41.0},
		// Mid-drag, a reply must not pull the slider back.
		{"unkey": false, "nr": false, "af": false, "bw": false, "afText": "41", "bwText": "—", "slider": 41.0},
		{"unkey": true, "nr": true, "af": true, "bw": true, "afText": "41", "bwText": "—", "slider": 41.0},
	}
	for i := range want {
		for k, v := range want[i] {
			if got[i][k] != v {
				t.Errorf("step %d: %s = %v, want %v", i, k, got[i][k], v)
			}
		}
	}
}

// TestPanelIgnoresOutdatedReads: a slow read must not undo a newer one, a
// volume change made meanwhile, or a Stop.
func TestPanelIgnoresOutdatedReads(t *testing.T) {
	var got []string
	runPanelJS(t, []string{"renderPanelControls", "showPanelState", "refreshPanel", "updatePanel"}, `
const PANEL_TIMEOUT_MS = 1000, replies = [], out = [];
const setPanelMsg = () => {}, setUnkeyMsg = () => {};
const fetch = () => new Promise(r => replies.push(st => r({ok: true, json: async () => st})));
const tick = () => new Promise(r => setTimeout(r, 2));
const snap = () => out.push([$('afValue').textContent, $('bwValue').textContent, $('afSlider').disabled].join(' '));
(async () => {
  refreshPanel(); refreshPanel();
  replies[1]({af: 20, bw_hz: 500}); await tick();
  replies[0]({af: 10, bw_hz: 400}); await tick(); snap();
  refreshPanel(); afEdits++; replies[2]({af: 1, bw_hz: 600}); await tick(); snap();
  panelRadio = 'connected'; refreshPanel();
  sparksRunning = false; updatePanel({running: false});
  sparksRunning = true; replies[3]({af: 30, bw_hz: 700}); await tick(); renderPanelControls(); snap();
  console.log(JSON.stringify(out));
})();`, &got)
	if want := []string{"20 500 Hz false", "20 600 Hz false", "— — true"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestUnkeyEnabledWhileStarting: the keyer can key before Start replies, and a
// stuck Start may never reply. A failed Start turns the button off again.
func TestUnkeyEnabledWhileStarting(t *testing.T) {
	var got []bool
	runPanelJS(t, []string{"renderPanelControls", "doStart"}, `
sparksRunning = false;
const out = [], replies = [];
const gatherConfig = () => ({}), startHearth = () => {}, applyStatus = s => { sparksRunning = s.running; renderPanelControls(); };
const fetch = () => new Promise((res, rej) => replies.push({res, rej}));
const tick = () => new Promise(r => setTimeout(r, 2));
const snap = () => out.push($('unkeyBtn').disabled, $('nrBtn').disabled);
(async () => {
  renderPanelControls();
  doStart(); await tick(); replies[0].res({}); await tick(); snap();
  replies[1].res({json: async () => ({running: false})}); await tick(); snap();
  doStart().catch(() => {}); await tick(); replies[2].rej(new Error('gone')); await tick(); snap();
  console.log(JSON.stringify(out));
})();`, &got)
	if want := []bool{false, true, true, true, true, true}; !slices.Equal(got, want) {
		t.Errorf("unkey, nr disabled = %v, want %v", got, want)
	}
}
