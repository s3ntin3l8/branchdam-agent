package ingest

import (
	"fmt"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// maxNodeNotFound is how many NODE_NOT_FOUND answers in a row end a rebase.
// The server also gives that code while EVENT_NODE_CREATED is deferred, which
// it retries for about ten hours (20 attempts, 5s doubling to 1h) before
// giving up. With backoffFor this many answers span almost 12 hours.
const maxNodeNotFound = 150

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
