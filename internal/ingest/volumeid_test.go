package ingest

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// TestDetectorReportsVolumeSwappedAtSamePath: the path never leaves the list,
// so only the volume identity shows the swap. An unreadable identity in
// between neither counts as one nor forgets the last card.
func TestDetectorReportsVolumeSwappedAtSamePath(t *testing.T) {
	ids := []VolumeID{
		{Device: "1", Serial: "A"},
		{},
		{Device: "1"},
		{Device: "1", Serial: "C"},
		{Device: "2"},
	}
	poll := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &Detector{
		Interval: time.Millisecond,
		List:     func() ([]string, error) { return []string{"/media/card"}, nil },
		Identity: func(string) VolumeID {
			id := ids[min(poll, len(ids)-1)]
			return id
		},
	}
	var swaps []int
	d.OnTick = func() {
		if poll++; poll == len(ids)+1 {
			cancel()
		}
	}
	_ = d.Watch(ctx, func(diff Diff) {
		if len(diff.Removed) == 1 && len(diff.Inserted) == 1 {
			swaps = append(swaps, poll)
		}
	})
	if want := []int{3, 4}; !reflect.DeepEqual(swaps, want) {
		t.Errorf("swaps at polls %v, want %v", swaps, want)
	}
}

func TestReadVolumeIDOfOrdinaryFolderIsZero(t *testing.T) {
	if id := ReadVolumeID(t.TempDir()); id != (VolumeID{}) {
		t.Errorf("ReadVolumeID = %+v, want zero", id)
	}
}
