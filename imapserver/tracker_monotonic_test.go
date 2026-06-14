package imapserver_test

import (
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2/imapserver"
)

// trackerCount probes the tracker's current message count without reaching into
// unexported fields. DecodeSeqNum(n) returns 0 iff n exceeds numMessages (with
// no pending expunges, which these tests never queue), so the largest n that
// still decodes non-zero is the count. Unlike EncodeSeqNum, DecodeSeqNum does
// not treat a pending (unpolled) EXISTS update as hiding that seqnum, so it
// reads the live count even while an EXISTS sits queued.
func trackerCount(st *imapserver.SessionTracker, max uint32) uint32 {
	var count uint32
	for n := uint32(1); n <= max; n++ {
		if st.DecodeSeqNum(n) == 0 {
			break
		}
		count = n
	}
	return count
}

// QueueNumMessagesMonotonic must apply a strictly-greater count and ignore a
// stale/equal one WITHOUT panicking (the non-monotonic QueueNumMessages would
// panic on a decrease).
func TestQueueNumMessagesMonotonic_IgnoresStale(t *testing.T) {
	mbox := imapserver.NewMailboxTracker(5)
	st := mbox.NewSession()

	// Higher count applies.
	mbox.QueueNumMessagesMonotonic(7)
	if got := trackerCount(st, 20); got != 7 {
		t.Fatalf("after monotonic(7), count = %d, want 7", got)
	}

	// Lower/stale count is ignored (must not panic, must not lower).
	mbox.QueueNumMessagesMonotonic(6)
	if got := trackerCount(st, 20); got != 7 {
		t.Fatalf("after stale monotonic(6), count = %d, want 7 (must not lower)", got)
	}

	// Equal count is a no-op.
	mbox.QueueNumMessagesMonotonic(7)
	if got := trackerCount(st, 20); got != 7 {
		t.Fatalf("after equal monotonic(7), count = %d, want 7", got)
	}

	// A further-higher count applies.
	mbox.QueueNumMessagesMonotonic(9)
	if got := trackerCount(st, 20); got != 9 {
		t.Fatalf("after monotonic(9), count = %d, want 9", got)
	}
}

// Two out-of-order EXISTS notifications to the same mailbox (the concurrent
// APPEND/LMTP reorder) must NOT panic and must leave the tracker at the HIGHER
// count. Run many iterations under the race detector.
func TestQueueNumMessagesMonotonic_ConcurrentOutOfOrder_NoPanic(t *testing.T) {
	for iter := 0; iter < 200; iter++ {
		mbox := imapserver.NewMailboxTracker(0)
		st := mbox.NewSession()

		// Two inserts committed in order produce absolute counts 1 then 2, but the
		// post-commit notifies race in arbitrary order. Neither order may panic.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); mbox.QueueNumMessagesMonotonic(1) }()
		go func() { defer wg.Done(); mbox.QueueNumMessagesMonotonic(2) }()
		wg.Wait()

		if got := trackerCount(st, 8); got != 2 {
			t.Fatalf("iter %d: count = %d, want 2 (must end at the higher count)", iter, got)
		}
	}
}
