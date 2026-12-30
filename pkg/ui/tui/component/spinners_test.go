package component

import (
	"reflect"
	"testing"
)

func TestStatusPulseBarIsUnidirectional(t *testing.T) {
	want := []string{"▰▱▱", "▱▰▱", "▱▱▰"}
	if !reflect.DeepEqual(StatusPulseBar.Frames, want) {
		t.Fatalf("StatusPulseBar.Frames = %v, want %v", StatusPulseBar.Frames, want)
	}
}
