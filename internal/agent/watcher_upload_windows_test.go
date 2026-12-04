//go:build windows

package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"screwlogger/internal/protocol"
)

// scriptedProbe returns a scripted sequence of dialog states, holding on the
// last one, so a test can drive the upload tracker through open -> close.
type scriptedProbe struct {
	mu     sync.Mutex
	states []dialogState
	i      int
}

func (p *scriptedProbe) Probe() dialogState {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[min(p.i, len(p.states)-1)]
	p.i++
	return st
}

func collectShares(conn *memConn) []protocol.ShareEvent {
	var out []protocol.ShareEvent
	for _, l := range conn.lines() {
		if _, ev, isShare, err := decodePipeLine([]byte(l)); err == nil && isShare {
			out = append(out, ev)
		}
	}
	return out
}

func TestWatcherWritesShareOnUpload(t *testing.T) {
	conn := &memConn{}
	deps := watcherDeps(conn)
	deps.CaptureShares = true
	deps.Upload = &scriptedProbe{states: []dialogState{
		{open: true, site: "PairDrop", file: `C:\work\secret.psd`}, // armed with file
		{open: false}, // closed -> emit
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunWatcher(ctx, 180, deps) }()

	deadline := time.Now().Add(6 * time.Second)
	var got []protocol.ShareEvent
	for time.Now().Before(deadline) {
		if got = collectShares(conn); len(got) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	if len(got) != 1 {
		t.Fatalf("want exactly 1 share line, got %d (%+v)", len(got), got)
	}
	ev := got[0]
	if ev.Medium != protocol.MediumWeb || ev.File != "secret.psd" || ev.Destination != "PairDrop" {
		t.Fatalf("share = %+v", ev)
	}
	if ev.TS == 0 {
		t.Fatal("watcher must stamp the share with an observation time")
	}
}
