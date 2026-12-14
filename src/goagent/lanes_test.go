package main

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestThirdUploadWaitsForASlot(t *testing.T) {
	prev := uploadLane
	uploadLane = newLane()
	t.Cleanup(func() { uploadLane = prev })
	c := &Config{UploadParallel: 2}
	hold := make(chan struct{})
	var n int32
	for i := 0; i < 2; i++ {
		go func() {
			acquireTransfer(c, "upload", "")
			atomic.AddInt32(&n, 1)
			<-hold
			releaseTransfer("upload")
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&n) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("slots were not taken")
		}
		time.Sleep(10 * time.Millisecond)
	}
	go func() {
		acquireTransfer(c, "upload", "third-up")
		atomic.AddInt32(&n, 1)
		releaseTransfer("upload")
	}()
	time.Sleep(80 * time.Millisecond)
	if atomic.LoadInt32(&n) != 2 {
		t.Fatalf("third entered the lane: %d", n)
	}
	view, ok := transferByID("third-up")
	if !ok || view.Message != "ждёт очередь" {
		t.Fatalf("%+v", view)
	}
	close(hold)
	deadline = time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&n) < 3 {
		if time.Now().After(deadline) {
			t.Fatal("third did not start after a slot freed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	transferMu.Lock()
	delete(transfers, "third-up")
	transferMu.Unlock()
}

func TestRenderHoldKeepsEncodeWorking(t *testing.T) {
	setRenderBusy(false)
	id := "hb-hold"
	p := &hbProc{}
	hbProcs.Store(id, p)
	t.Cleanup(func() {
		hbProcs.Delete(id)
		renderHeld.Delete(id)
		setRenderBusy(false)
		transferMu.Lock()
		delete(transfers, id)
		transferMu.Unlock()
	})
	setRenderBusy(true)
	if !p.held {
		t.Fatal("encode was not held")
	}
	view, ok := transferByID(id)
	if !ok || view.Status != "working" || view.Message != "ждёт рендер" {
		t.Fatalf("%+v %v", view, ok)
	}
	setRenderBusy(false)
	if p.held {
		t.Fatal("encode stayed held")
	}
}
