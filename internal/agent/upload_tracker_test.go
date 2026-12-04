package agent

import (
	"testing"

	"screwlogger/internal/protocol"
)

func TestUploadTrackerEmitsOnClose(t *testing.T) {
	var tr uploadTracker
	// Dialog opens on a sharing site; file not yet picked.
	if ev := tr.step(dialogState{open: true, site: "PairDrop"}); ev != nil {
		t.Fatalf("no event expected while dialog open without file, got %+v", ev)
	}
	// File selected while open: still no event (upload not begun).
	if ev := tr.step(dialogState{open: true, site: "PairDrop", file: `C:\work\secret.psd`}); ev != nil {
		t.Fatalf("no event expected while dialog still open, got %+v", ev)
	}
	// Dialog closes: the upload is reported.
	ev := tr.step(dialogState{open: false})
	if ev == nil {
		t.Fatal("expected a share event on close")
	}
	if ev.Medium != protocol.MediumWeb || ev.File != "secret.psd" || ev.Destination != "PairDrop" || ev.Path != `C:\work\secret.psd` {
		t.Fatalf("event = %+v", ev)
	}
	// After emit the tracker is reset: a further close produces nothing.
	if ev := tr.step(dialogState{open: false}); ev != nil {
		t.Fatalf("no event expected after reset, got %+v", ev)
	}
}

func TestUploadTrackerNoFileNoEvent(t *testing.T) {
	var tr uploadTracker
	tr.step(dialogState{open: true, site: "WeTransfer"}) // opened, nothing picked
	if ev := tr.step(dialogState{open: false}); ev != nil {
		t.Fatalf("cancel without a file must not emit, got %+v", ev)
	}
}

func TestUploadTrackerIgnoresNonSharingSite(t *testing.T) {
	var tr uploadTracker
	// A file-open dialog owned by a non-sharing page: never armed.
	tr.step(dialogState{open: true, site: "", file: `C:\x\a.psd`})
	if ev := tr.step(dialogState{open: false}); ev != nil {
		t.Fatalf("non-sharing dialog must not emit, got %+v", ev)
	}
}

func TestUploadTrackerKeepsLatestFile(t *testing.T) {
	var tr uploadTracker
	tr.step(dialogState{open: true, site: "Gmail", file: `C:\a.png`})
	tr.step(dialogState{open: true, site: "Gmail", file: `C:\b.png`}) // user changed selection
	ev := tr.step(dialogState{open: false})
	if ev == nil || ev.File != "b.png" {
		t.Fatalf("expected latest file b.png, got %+v", ev)
	}
}
