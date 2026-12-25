package tray

import (
	"errors"

	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
)

// EditInbox is what the tray reads of the edit inbox watcher.
type EditInbox interface {
	Snapshot() editinbox.Status
}

type editInboxState struct {
	watcher EditInbox
	// dir is ingest.editInboxFolder: its volume is never offered as a card.
	dir     string
	pageURL string
	open    func(url string) error
}

// SetEditInbox wires (or re-wires, after a settings reload) the edit inbox:
// its watcher, folder, the server's inbox page and how to open it.
func (r *Runner) SetEditInbox(w EditInbox, dir, pageURL string, open func(string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inbox = editInboxState{watcher: w, dir: dir, pageURL: pageURL, open: open}
}

// EditInboxStatus returns the watcher's snapshot, or the zero value.
func (r *Runner) EditInboxStatus() editinbox.Status {
	r.mu.Lock()
	w := r.inbox.watcher
	r.mu.Unlock()
	if w == nil {
		return editinbox.Status{}
	}
	return w.Snapshot()
}

// OpenInboxPage opens the server's inbox page in the browser.
func (r *Runner) OpenInboxPage() error {
	r.mu.Lock()
	url, open := r.inbox.pageURL, r.inbox.open
	r.mu.Unlock()
	if url == "" || open == nil {
		return errors.New("tray: no server inbox page configured")
	}
	return open(url)
}
