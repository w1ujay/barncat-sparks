package controls

import (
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

func TestSeedFilterBWThenUp(t *testing.T) {
	r := &fakeRadio{}
	e := New(r)
	e.SeedFilterBW(2400)
	e.Handle(Event{Action: "filter_up"})
	if want := []int{2450}; !slices.Equal(r.filterBW, want) {
		t.Errorf("filterBW = %v, want %v", r.filterBW, want)
	}
}

func TestSeedFilterBWIgnoresOutOfRange(t *testing.T) {
	for _, hz := range []int{0, 49, 4001} {
		r := &fakeRadio{}
		e := New(r)
		e.SeedFilterBW(hz)
		e.Handle(Event{Action: "filter_up"})
		if want := []int{550}; !slices.Equal(r.filterBW, want) {
			t.Errorf("after seed %d: filterBW = %v, want %v", hz, r.filterBW, want)
		}
	}
}
