package main

import (
	"sync"
	"sync/atomic"
)

// Полосы не дают кодированию идти рядом с собой или с рендером,
// а выгрузкам и загрузкам — ехать больше, чем разрешено в настройках.

var (
	encodeMu     sync.Mutex
	encodeCond   = sync.NewCond(&encodeMu)
	encodeHolder string

	uploadLane   = newLane()
	downloadLane = newLane()

	renderBusy atomic.Bool
)

func setRenderBusy(on bool) {
	prev := renderBusy.Swap(on)
	if prev == on {
		return
	}
	holdHandbrakeForRender(on)
}

type lane struct {
	mu   sync.Mutex
	cond *sync.Cond
	used int
}

func newLane() *lane {
	l := &lane{}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func acquireEncodeTurn(id string) {
	encodeMu.Lock()
	defer encodeMu.Unlock()
	for encodeHolder != "" && encodeHolder != id {
		encodeCond.Wait()
	}
	encodeHolder = id
}

func releaseEncodeTurn(id string) {
	encodeMu.Lock()
	defer encodeMu.Unlock()
	if encodeHolder == id {
		encodeHolder = ""
		encodeCond.Broadcast()
	}
}

func (l *lane) acquire(limit int, wait func()) {
	if limit < 1 {
		limit = 2
	}
	l.mu.Lock()
	notified := false
	for l.used >= limit {
		if !notified && wait != nil {
			notified = true
			l.mu.Unlock()
			wait()
			l.mu.Lock()
			continue
		}
		l.cond.Wait()
	}
	l.used++
	l.mu.Unlock()
}

func (l *lane) release() {
	l.mu.Lock()
	if l.used > 0 {
		l.used--
	}
	l.cond.Signal()
	l.mu.Unlock()
}

func transferLimit(c *Config, op string) int {
	if op == "download" {
		if c != nil && c.DownloadParallel >= 1 {
			return c.DownloadParallel
		}
		return 2
	}
	if c != nil && c.UploadParallel >= 1 {
		return c.UploadParallel
	}
	return 2
}

func transferLane(op string) *lane {
	if op == "download" {
		return downloadLane
	}
	return uploadLane
}

func acquireTransfer(c *Config, op, id string) {
	transferLane(op).acquire(transferLimit(c, op), func() {
		if id != "" {
			noteTransfer(id, "", "", "", "working", "ждёт очередь", 0, 0)
		}
	})
}

func releaseTransfer(op string) {
	transferLane(op).release()
}

func maxChainStepsOf(c *Config) int {
	if c == nil || c.MaxChainSteps < 1 {
		return 128
	}
	return c.MaxChainSteps
}
