package client

import (
	"testing"
	"time"
)

func TestHighPriorityRequestDoesNotDeadlockWhenNormalQueueIdle(t *testing.T) {
	b := &BinanceClient{
		maxRequests:       10,
		interval:          time.Millisecond,
		highPriorityQueue: make(chan BinanceRequest, 4),
		normalQueue:       make(chan BinanceRequest, 4),
		workerDone:        make(chan struct{}),
	}
	b.startWorker()
	// Give requestWorker time to enter the idle select before enqueuing high-priority work.
	time.Sleep(10 * time.Millisecond)

	done := make(chan any, 1)
	go func() {
		res, err := b.enqueueRequest(func() (any, error) {
			return "ok", nil
		}, true)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		done <- res
	}()

	select {
	case res := <-done:
		if res != "ok" {
			t.Fatalf("got %v, want ok", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("high-priority request deadlocked while normalQueue was empty")
	}

	// Shut down worker cleanly.
	b.highPriorityQueue <- BinanceRequest{}
	<-b.workerDone
}
