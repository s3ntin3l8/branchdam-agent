package tray

import (
	"context"
	"slices"
	"sync"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// detectionQueue hands the volumes one detector reports to the worker that
// offers them. push never blocks, so polling never waits for an import.
type detectionQueue struct {
	mu     sync.Mutex
	items  []detectedOffer
	closed bool
	wake   chan struct{}
}

type detectedOffer struct {
	path     string
	position CardPosition
	// removals is removalCount(path) when the volume was reported.
	removals uint64
}

func newDetectionQueue() *detectionQueue {
	return &detectionQueue{wake: make(chan struct{}, 1)}
}

// push queues one batch of detected volumes.
func (q *detectionQueue) push(batch []detectedOffer) {
	q.mu.Lock()
	q.items = append(q.items, batch...)
	q.mu.Unlock()
	q.signal()
}

// drop discards the queued offers for volumes that have gone.
func (q *detectionQueue) drop(paths []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = slices.DeleteFunc(q.items, func(o detectedOffer) bool { return slices.Contains(paths, o.path) })
}

// close lets next report the end once the queued offers are taken.
func (q *detectionQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *detectionQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// next blocks until an offer is queued, or returns false once the queue is
// closed and empty. One consumer only.
func (q *detectionQueue) next() (detectedOffer, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			o := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			return o, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return detectedOffer{}, false
		}
		<-q.wake
	}
}

// detectedOffers stamps a batch with each volume's position and removal
// count, both as of now.
func (r *Runner) detectedOffers(paths []string) []detectedOffer {
	batch := make([]detectedOffer, 0, len(paths))
	for i, path := range paths {
		batch = append(batch, detectedOffer{path, CardPosition{Index: i + 1, Count: len(paths)}, r.removalCount(path)})
	}
	return batch
}

type removalsKey struct{}

// context is the context the offer's ingest runs on.
func (o detectedOffer) context(ctx context.Context) context.Context {
	return context.WithValue(WithCardPosition(ctx, o.position.Index, o.position.Count), removalsKey{}, o.removals)
}

// offeredRemovals is the removal count of the volume a detection is for: the
// one stamped on its offer, else path's count now.
func (r *Runner) offeredRemovals(ctx context.Context, path string) uint64 {
	if n, ok := ctx.Value(removalsKey{}).(uint64); ok {
		return n
	}
	return r.removalCount(path)
}

// ejectHoldingPath ejects path while the detector goes on listing it: an
// eject that dismounts the card and then fails must not read as a removal and
// a new insertion.
func (r *Runner) ejectHoldingPath(path string, eject func(string) error) error {
	r.mu.Lock()
	r.ejecting = path
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.ejecting = ""
		r.mu.Unlock()
	}()
	return eject(path)
}

// listKeepingEjected is list plus the volume being ejected, if list no longer
// has it.
func (r *Runner) listKeepingEjected(list ingest.ListVolumesFunc) ingest.ListVolumesFunc {
	return func() ([]string, error) {
		vols, err := list()
		r.mu.Lock()
		defer r.mu.Unlock()
		if err == nil && r.ejecting != "" && !slices.Contains(vols, r.ejecting) {
			vols = append(slices.Clip(vols), r.ejecting)
		}
		return vols, err
	}
}

// offerDetected runs a detection-triggered ingest for each queued volume, one
// at a time.
func (r *Runner) offerDetected(ctx context.Context, queue *detectionQueue) {
	for {
		o, ok := queue.next()
		if !ok {
			return
		}
		r.TriggerDetectedIngest(o.context(ctx), o.path)
		r.mu.Lock()
		cb := r.onCardIngested
		r.mu.Unlock()
		if cb != nil {
			cb()
		}
	}
}

// forgetRemoved drops what is remembered about volumes that have gone, and
// counts the removal so that an offer made for one of them cannot act on
// whatever is mounted at its path next.
func (r *Runner) forgetRemoved(paths []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.removals == nil {
		r.removals = map[string]uint64{}
	}
	for _, path := range paths {
		r.removals[path]++
		r.removeSettling(path)
		delete(r.skipped, path)
	}
}

// removalCount is how often the detector has seen path's volume go.
func (r *Runner) removalCount(path string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.removals[path]
}
