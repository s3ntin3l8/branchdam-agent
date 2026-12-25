package ingest

import (
	"fmt"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// maxNodeNotFound is how many NODE_NOT_FOUND answers in a row end a rebase.
// The server also gives that code while EVENT_NODE_CREATED is queued and
// unapplied, and itself retries a queued event up to 20 times; with
// backoffFor the same count here spans at least an hour.
const maxNodeNotFound = 20

const nodeNotFoundMark = " (" + branchdam.CodeNodeNotFound + " "

// countNodeNotFound returns the last_error to record for one more
// NODE_NOT_FOUND answer and whether the cap is reached. The count of
// consecutive answers lives in that text (queue.db has no column for it):
// any other failure overwrites it, and a row reset by ResetFailed starts
// over because its attempt counter is zero.
func countNodeNotFound(r queue.Record, msg string) (string, bool) {
	n := 0
	if r.RebaseAttempts > 0 {
		if _, after, ok := strings.Cut(r.RebaseLastError, nodeNotFoundMark); ok {
			_, _ = fmt.Sscanf(after, "%d", &n)
		}
	}
	n++
	return fmt.Sprintf("%s%s%d of %d)", msg, nodeNotFoundMark, n, maxNodeNotFound), n >= maxNodeNotFound
}
