package stats

import (
	"testing"
	"time"
)

// TestRebuildTokenLedgerKeepsFlusherBoundaryAttribution pins how the boot-time
// requests repair reads a minute whose live count differs from the index by
// exactly the flusher's attribution window.
//
// The live ledger and the request-log index bucket the same commit
// differently. The stats flusher runs 200 ms after every minute boundary
// (UntilNextMinute) and assigns everything observed since the previous flush
// to the minute that just completed, so live bucket M holds the commits in
// [M+0.2s, M+60.2s). The index only has the completion second (ts), so index
// minute M holds [M, M+60s): a request completing in [M, M+0.2s) is in live
// bucket M-1 and index minute M. Every such request made a CORRECT committed
// bucket look off by one to the repair, which rewrote requests to the index
// count and left it disagreeing with the same bucket's token_requests /
// first_byte_count / latency sums (2026-12-01: 706 of 4182 provider buckets
// after one restart; the never-rebuilt buckets and agent_buckets — whose
// requests the rebuild never touches — were 2373/2373 and 4026/4026
// consistent).
//
// The repair must treat a difference no larger than the 2xx rows sharing the
// boundary seconds as attribution, not drift — and still repair a mismatch
// the window cannot explain.
func TestRebuildTokenLedgerKeepsFlusherBoundaryAttribution(t *testing.T) {
	// A post-cutoff minute: only the requests repair applies (tokens stay as committed).
	minute := time.Date(2026, 11, 30, 10, 5, 0, 0, time.UTC).Unix()
	const inBucket = "2026-11-30T10:05:10Z"       // mid-minute: unambiguous, index minute == live bucket
	const atNextBoundary = "2026-11-30T10:06:00Z" // the next minute's first second
	const atOwnBoundary = "2026-11-30T10:05:00Z"  // this minute's first second

	t.Run("a request in the next minute's first 200ms is already in the live bucket: keep it", func(t *testing.T) {
		store, idxPath := openLedgerRebuildFixture(t)
		insertLedgerRecords(t, idxPath, inBucket, 50, ledgerRecordRow{input: 100, output: 10})
		insertLedgerRecords(t, idxPath, atNextBoundary, 1, ledgerRecordRow{input: 100, output: 10})
		// Live: the 10:06:00 row completed before the 10:06:00.200 flush, so the
		// flusher counted it in 10:05 — requests agrees with token_requests and
		// first_byte_count, and the tokens cover all fifty-one (51 is inside the
		// ±10% defense band around the index's 50, so the band alone does not
		// protect it).
		seedLedgerBucket(t, store, minute,
			Counters{Requests: 51, Input: 5100, Output: 510, TokenRequests: 51, FirstByteCount: 51},
			AgentCounters{Requests: 51, Input: 5100, Output: 510, FirstByteCount: 51})

		rebuilt, _, err := store.RebuildTokenLedger(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		assertMinuteLedger(t, store, minute, 51, ledgerTotals{input: 5100, output: 510})
		if rebuilt != 0 {
			t.Errorf("rebuilt = %d, want 0: a bucket consistent under the flusher's window is not a repair", rebuilt)
		}
	})

	t.Run("a request in this minute's first 200ms belongs to the previous live bucket: do not add it", func(t *testing.T) {
		store, idxPath := openLedgerRebuildFixture(t)
		insertLedgerRecords(t, idxPath, atOwnBoundary, 1, ledgerRecordRow{input: 100, output: 10})
		insertLedgerRecords(t, idxPath, inBucket, 50, ledgerRecordRow{input: 100, output: 10})
		// Live: the 10:05:00 row completed before the 10:05:00.200 flush, so the
		// flusher counted it in 10:04; this bucket holds the other fifty (50 is
		// inside the ±10% band around the index's 51).
		seedLedgerBucket(t, store, minute,
			Counters{Requests: 50, Input: 5000, Output: 500, TokenRequests: 50, FirstByteCount: 50},
			AgentCounters{Requests: 50, Input: 5000, Output: 500, FirstByteCount: 50})

		rebuilt, _, err := store.RebuildTokenLedger(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		assertMinuteLedger(t, store, minute, 50, ledgerTotals{input: 5000, output: 500})
		if rebuilt != 0 {
			t.Errorf("rebuilt = %d, want 0: a bucket consistent under the flusher's window is not a repair", rebuilt)
		}
	})

	t.Run("a committed 4xx still counts as a repair when no boundary row can explain it", func(t *testing.T) {
		store, idxPath := openLedgerRebuildFixture(t)
		insertLedgerRecords(t, idxPath, inBucket, 50, ledgerRecordRow{input: 100, output: 10})
		insertLedgerRecords(t, idxPath, "2026-11-30T10:05:30Z", 1, ledgerRecordRow{status: 400})
		// Live: a bucket written before the 2xx-only counter counted the 400 too.
		seedLedgerBucket(t, store, minute,
			Counters{Requests: 51, Input: 5000, Output: 500, TokenRequests: 50, FirstByteCount: 50},
			AgentCounters{Requests: 51, Input: 5000, Output: 500, FirstByteCount: 50})

		rebuilt, _, err := store.RebuildTokenLedger(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		assertMinuteLedger(t, store, minute, 50, ledgerTotals{input: 5000, output: 500})
		if rebuilt != 1 {
			t.Errorf("rebuilt = %d, want 1: an unexplained committed 4xx is the repair's purpose", rebuilt)
		}
	})

	t.Run("a difference larger than the boundary rows is drift: repair it", func(t *testing.T) {
		store, idxPath := openLedgerRebuildFixture(t)
		insertLedgerRecords(t, idxPath, inBucket, 50, ledgerRecordRow{input: 100, output: 10})
		insertLedgerRecords(t, idxPath, atNextBoundary, 1, ledgerRecordRow{input: 100, output: 10})
		// Live: four more than the window can account for (one boundary row), still
		// inside the ±10% defense band (54 <= 55).
		seedLedgerBucket(t, store, minute,
			Counters{Requests: 54, Input: 5100, Output: 510, TokenRequests: 51, FirstByteCount: 51},
			AgentCounters{Requests: 54, Input: 5100, Output: 510, FirstByteCount: 51})

		rebuilt, _, err := store.RebuildTokenLedger(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		assertMinuteLedger(t, store, minute, 50, ledgerTotals{input: 5100, output: 510})
		if rebuilt != 1 {
			t.Errorf("rebuilt = %d, want 1", rebuilt)
		}
	})
}
