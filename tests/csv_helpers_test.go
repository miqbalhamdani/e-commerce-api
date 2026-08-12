package tests

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/auth"
)

// authRef builds the tenant slice of a worker task payload.
func authRef(orgID, userID uuid.UUID) auth.TenantRef {
	return auth.TenantRef{OrganizationID: orgID, UserID: userID}
}

// measurePeakHeap samples the process heap while fn runs and returns the peak.
//
// This is the observable half of IMP-T05's memory argument. It cannot measure
// RSS portably from inside the test process, and it deliberately does not try:
// what it CAN prove is the thing that actually breaks the requirement, which is
// a read path that retains the file. A design that ReadAlls a 25 MB object and
// csv.ReadAlls it retains 250-350 MB of Go heap, and that shows up here
// immediately.
func measurePeakHeap(t *testing.T, fn func()) uint64 {
	t.Helper()

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			for {
				cur := peak.Load()
				if m.HeapAlloc <= cur || peak.CompareAndSwap(cur, m.HeapAlloc) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	fn()

	close(stop)
	<-done

	got := peak.Load()
	if got < base.HeapAlloc {
		return 0
	}
	return got - base.HeapAlloc
}
