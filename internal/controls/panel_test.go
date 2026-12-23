package controls

import (
	"errors"
	"slices"
	"testing"
)

func TestSetVolumeClampsAndSends(t *testing.T) {
	r := &fakeRadio{}
	e := New(r)
	e.SetVolume(30)
	e.SetVolume(75)
	e.SetVolume(-3)
	if want := []int{30, 60, 0}; !slices.Equal(r.volume, want) {
		t.Errorf("volume = %v, want %v", r.volume, want)
	}
}

func TestSetVolumeUsesVolumeTarget(t *testing.T) {
	main, other := &fakeRadio{}, &fakeRadio{}
	e := New(main)
	e.SetVolumeTarget(other)
	e.SetVolume(20)
	if want := []int{20}; !slices.Equal(other.volume, want) {
		t.Errorf("target volume = %v, want %v", other.volume, want)
	}
	if len(main.volume) != 0 {
		t.Errorf("main radio volume = %v, want none", main.volume)
	}
}

// TestStepFilterReadsWidthFirst: each step starts from the radio's own width,
// which a band or mode change may have moved.
func TestStepFilterReadsWidthFirst(t *testing.T) {
	r := &fakeRadio{rawBW: "BW0270"}
	e := New(r)
	if err := e.StepFilter(50); err != nil {
		t.Fatal(err)
	}
	r.rawBW = "BW0040"
	if err := e.StepFilter(-50); err != nil {
		t.Fatal(err)
	}
	if want := []int{2750, 350}; !slices.Equal(r.filterBW, want) {
		t.Errorf("filterBW = %v, want %v", r.filterBW, want)
	}
}

// TestStepFilterRefusesUnusableWidth: with no width to step from, or one
// outside the settable range (AM, FM), a step would jump the filter.
func TestStepFilterRefusesUnusableWidth(t *testing.T) {
	for _, reply := range []string{"", "BW?", "BW-240", "BW240", "BW0000", "BW0600"} {
		r := &fakeRadio{rawBW: reply}
		if err := New(r).StepFilter(50); err == nil {
			t.Errorf("reply %q: no error", reply)
		}
		if len(r.filterBW) != 0 {
			t.Errorf("reply %q: sent %v", reply, r.filterBW)
		}
	}
}

func TestStepFilterReportsWriteError(t *testing.T) {
	down := errors.New("link down")
	r := &fakeRadio{rawBW: "BW0240", bwErr: down}
	if err := New(r).StepFilter(50); !errors.Is(err, down) {
		t.Errorf("err = %v, want %v", err, down)
	}
}
