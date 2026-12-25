package tray

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// heldIngester keeps the import of hold running until release is closed.
type heldIngester struct {
	recordingIngester
	hold    string
	release chan struct{}
}

func (h *heldIngester) IngestCard(ctx context.Context, root string) (ingest.CardResult, error) {
	res, err := h.recordingIngester.IngestCard(ctx, root)
	if root == h.hold {
		<-h.release
	}
	return res, err
}

// volumeList is a scripted set of mounted volumes that counts its polls.
type volumeList struct {
	mu    sync.Mutex
	paths []string
	polls atomic.Int64
}

func (v *volumeList) list() ([]string, error) {
	defer v.polls.Add(1)
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.paths), nil
}

// setAndWait changes the volumes and reports whether the detector went on to
// see it. It does not fail the test itself: it also runs off the test goroutine.
func (v *volumeList) setAndWait(t *testing.T, paths ...string) bool {
	t.Helper()
	v.mu.Lock()
	v.paths = paths
	v.mu.Unlock()
	seen := v.polls.Load() + 3
	return waitFor(t, func() bool { return v.polls.Load() >= seen })
}

func startSwapRunner(t *testing.T, r *Runner, vols *volumeList) {
	t.Helper()
	r.SetDetectorInterval(5 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)
	r.detectorListFn = vols.list
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.ReconfigureDetector(ctx, []string{"/r"})
	t.Cleanup(r.StopDetector)
}

// TestCardSwappedDuringAnotherImportIsOffered: card A finishes, card B
// imports, and A's slot gets a new card at the same path meanwhile.
func TestCardSwappedDuringAnotherImportIsOffered(t *testing.T) {
	a, b := filepath.Join("r", "A"), filepath.Join("r", "B")
	ing := &heldIngester{hold: b, release: make(chan struct{})}
	vols := &volumeList{paths: []string{a, b}}
	r := NewRunner(ing, []string{"/r"}, "")
	startSwapRunner(t, r, vols)
	release := sync.OnceFunc(func() { close(ing.release) })
	t.Cleanup(release)

	if !waitFor(t, func() bool { return ing.callsFor(b) == 1 }) {
		t.Fatal("card B was never imported")
	}
	if !vols.setAndWait(t, b) || !vols.setAndWait(t, a, b) {
		t.Fatal("the detector stopped polling")
	}
	release()

	if !waitFor(t, func() bool { return ing.callsFor(a) == 2 }) {
		t.Fatalf("new card at A's path not imported (calls=%d)", ing.callsFor(a))
	}
}

// TestCardSwappedBetweenPollsIsOffered: the path never leaves the list, and
// only the volume identity changes.
func TestCardSwappedBetweenPollsIsOffered(t *testing.T) {
	a := filepath.Join("r", "A")
	var serial atomic.Value
	serial.Store("first")
	ing := &recordingIngester{}
	r := NewRunner(ing, []string{"/r"}, "")
	r.detectorIdentityFn = func(string) ingest.VolumeID { return ingest.VolumeID{Serial: serial.Load().(string)} }
	startSwapRunner(t, r, &volumeList{paths: []string{a}})

	if !waitFor(t, func() bool { return ing.callsFor(a) == 1 }) {
		t.Fatal("card was never imported")
	}
	serial.Store("second")
	if !waitFor(t, func() bool { return ing.callsFor(a) == 2 }) {
		t.Fatal("swapped card was never imported")
	}
}

// blockedGate leaves the first prompt open until it is answered and counts
// every prompt. Later prompts are declined.
type blockedGate struct {
	answer chan bool
	asked  atomic.Int64
}

func (g *blockedGate) Confirm(context.Context, string, string) (bool, error) {
	if g.asked.Add(1) == 1 {
		return <-g.answer, nil
	}
	return false, nil
}

// TestAnswerForRemovedCardDoesNotApplyToItsReplacement: neither "import" nor
// "skip" on a prompt for a card that has gone may act on the next one.
func TestAnswerForRemovedCardDoesNotApplyToItsReplacement(t *testing.T) {
	for name, answer := range map[string]bool{"import": true, "skip": false} {
		t.Run(name, func(t *testing.T) {
			a := filepath.Join("r", "A")
			gate := &blockedGate{answer: make(chan bool)}
			ing := &recordingIngester{}
			vols := &volumeList{paths: []string{a}}
			r := NewRunner(ing, []string{"/r"}, "")
			r.SetIngestGate(gate)
			startSwapRunner(t, r, vols)

			if !waitFor(t, func() bool { return gate.asked.Load() == 1 }) {
				t.Fatal("card was never offered")
			}
			if !vols.setAndWait(t) || !vols.setAndWait(t, a) {
				t.Fatal("the detector stopped polling")
			}
			gate.answer <- answer

			if !waitFor(t, func() bool { return gate.asked.Load() == 2 }) {
				t.Fatal("replacement card was never offered")
			}
			if n := ing.callsFor(a); n != 0 {
				t.Errorf("ingest ran %d times, want 0", n)
			}
		})
	}
}

// TestFailedEjectDoesNotReofferCard: the card drops out of the listing while
// it is being ejected, and comes back when the eject fails.
func TestFailedEjectDoesNotReofferCard(t *testing.T) {
	a := filepath.Join("/r", "A") // under startSwapRunner's card root
	ing := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{{SourcePath: "IMG_0001.JPG"}}}}
	gate := &recordingGate{}
	vols := &volumeList{paths: []string{a}}
	r := NewRunner(ing, []string{"/r"}, "")
	r.SetAutoEject(true)
	var ejects atomic.Int64
	polled := make(chan bool, 1)
	r.ejectFn = func(string) error {
		ejects.Add(1)
		ok := vols.setAndWait(t) && vols.setAndWait(t, a)
		select {
		case polled <- ok:
		default:
		}
		return errors.New("eject failed")
	}
	r.SetIngestGate(acceptGate{gate})
	startSwapRunner(t, r, vols)

	if !waitFor(t, func() bool { return ejects.Load() == 1 }) {
		t.Fatal("card was never ejected")
	}
	if !<-polled {
		t.Fatal("the detector stopped polling during the eject")
	}
	time.Sleep(100 * time.Millisecond)
	if n := gate.count(a); n != 1 {
		t.Errorf("card offered %d times, want 1", n)
	}
}

// acceptGate records each prompt and answers yes.
type acceptGate struct{ rec *recordingGate }

func (g acceptGate) Confirm(ctx context.Context, path, name string) (bool, error) {
	_, _ = g.rec.Confirm(ctx, path, name)
	return true, nil
}

// TestOfferForRemovedCardIsDropped: the card went after the offer was made
// and before it was taken up.
func TestOfferForRemovedCardIsDropped(t *testing.T) {
	ing := &recordingIngester{}
	r := NewRunner(ing, nil, "")
	offer := r.detectedOffers([]string{"/r/A"})[0]
	r.forgetRemoved([]string{"/r/A"})

	r.TriggerDetectedIngest(offer.context(context.Background()), offer.path)

	if n := ing.callsFor("/r/A"); n != 0 {
		t.Errorf("ingest ran %d times for a removed card, want 0", n)
	}
}
