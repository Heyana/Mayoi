package bg

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestSetRecoverCatchesPanic(t *testing.T) {
	var caught atomic.Bool
	SetRecover(func() {
		if recover() != nil {
			caught.Store(true)
		}
	})
	defer SetRecover(nil)

	done := make(chan struct{})
	Go(func() {
		defer close(done)
		panic("boom")
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not finish")
	}
	if !caught.Load() {
		t.Fatal("SetRecover did not catch panic")
	}
}
