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
	"testing"

	"github.com/ujay/barncat-sparks/internal/cat"
	"github.com/ujay/barncat-sparks/internal/config"
	"github.com/ujay/barncat-sparks/internal/controls"
)

// panelRadio records what the panel sends. Any other Radio method panics (nil
// embedded interface), so an unexpected call fails loudly.
type panelRadio struct {
	cat.Radio
	aborts   int
	abortErr error
	ptt      []bool
	volume   []int
	nr       []bool
	bandUps  int
	filterBW []int
	raw      map[string]string
	rawErr   error
}

func (r *panelRadio) SendAbort() error           { r.aborts++; return r.abortErr }
func (r *panelRadio) SetPTT(on bool) error       { r.ptt = append(r.ptt, on); return nil }
func (r *panelRadio) SetVolume(_, lvl int) error { r.volume = append(r.volume, lvl); return nil }
func (r *panelRadio) SetNR(on bool) error        { r.nr = append(r.nr, on); return nil }
func (r *panelRadio) BandUp() error              { r.bandUps++; return nil }
func (r *panelRadio) SetFilterBW(hz int) error   { r.filterBW = append(r.filterBW, hz); return nil }
func (r *panelRadio) Raw(cmd string) (string, error) {
	return r.raw[cmd], r.rawErr
}

func panelUI(r *panelRadio) *WebUI {
	return &WebUI{running: true, cat: r, exec: controls.New(r)}
}

func panelCall(h http.HandlerFunc, method, body string) (int, string) {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, "/", strings.NewReader(body)))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestRadioUnkeySendsAbort(t *testing.T) {
	r := &panelRadio{}
	code, _ := panelCall(panelUI(r).handleRadioUnkey, http.MethodPost, "")
	if code != http.StatusOK || r.aborts != 1 {
		t.Errorf("code %d, aborts %d; want 200, 1", code, r.aborts)
	}
}

func TestRadioUnkeyReleasesHeldPTT(t *testing.T) {
	r := &panelRadio{}
	w := panelUI(r)
	w.exec.Handle(controls.Event{Action: "ptt"})
	panelCall(w.handleRadioUnkey, http.MethodPost, "")
	if !slices.Equal(r.ptt, []bool{true, false}) || r.aborts != 1 {
		t.Errorf("ptt %v, aborts %d; want [true false], 1", r.ptt, r.aborts)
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
	w.running = false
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
	stopped.running = false
	noExec.exec = nil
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
	w := panelUI(r)
	code, body := panelCall(w.handleRadioState, http.MethodGet, "")
	if want := `{"af":41,"bw_hz":2400}`; code != http.StatusOK || body != want {
		t.Errorf("got %d %s, want 200 %s", code, body, want)
	}
	w.exec.Handle(controls.Event{Action: "filter_up"})
	if !slices.Equal(r.filterBW, []int{2450}) {
		t.Errorf("filterBW = %v, want [2450]", r.filterBW)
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
	w.qk4VolumeCat = qk4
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
let sparksRunning = true, panelRadio = 'off', afKnown = false, bwKnown = false, afNext = null, afSending = false;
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
afSending = true; showPanelState({af: 5, bw_hz: null}); snap();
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
