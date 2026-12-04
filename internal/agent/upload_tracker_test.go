package agent

import (
	"testing"

	"screwlogger/internal/protocol"
)

func TestUploadTrackerEmitsOnClose(t *testing.T) {
	var tr uploadTracker
	// Dialog opens on a sharing site; file not yet picked.
	if evs := tr.step(dialogState{open: true, site: "PairDrop"}); evs != nil {
		t.Fatalf("no event expected while dialog open without file, got %+v", evs)
	}
	// File selected while open: still no event (upload not begun).
	if evs := tr.step(dialogState{open: true, site: "PairDrop", file: `C:\work\secret.psd`}); evs != nil {
		t.Fatalf("no event expected while dialog still open, got %+v", evs)
	}
	// Dialog closes: the upload is reported.
	evs := tr.step(dialogState{open: false})
	if len(evs) != 1 {
		t.Fatalf("expected 1 share event on close, got %d (%+v)", len(evs), evs)
	}
	ev := evs[0]
	if ev.Medium != protocol.MediumWeb || ev.File != "secret.psd" || ev.Destination != "PairDrop" {
		t.Fatalf("event = %+v", ev)
	}
	// After emit the tracker is reset: a further close produces nothing.
	if evs := tr.step(dialogState{open: false}); evs != nil {
		t.Fatalf("no event expected after reset, got %+v", evs)
	}
}

func TestUploadTrackerMultiSelect(t *testing.T) {
	var tr uploadTracker
	// Windows renders a multi-file selection as space-separated quoted names.
	tr.step(dialogState{open: true, site: "PairDrop", file: `"47189-DVS -VJ.tif" "1 Textile-designer ai.png"`})
	evs := tr.step(dialogState{open: false})
	if len(evs) != 2 {
		t.Fatalf("multi-select must yield 2 events, got %d (%+v)", len(evs), evs)
	}
	if evs[0].File != "47189-DVS -VJ.tif" || evs[1].File != "1 Textile-designer ai.png" {
		t.Fatalf("multi-select files = %q, %q", evs[0].File, evs[1].File)
	}
	for _, ev := range evs {
		if ev.Destination != "PairDrop" || ev.Medium != protocol.MediumWeb {
			t.Fatalf("event attribution wrong: %+v", ev)
		}
	}
}

func TestUploadTrackerNoFileNoEvent(t *testing.T) {
	var tr uploadTracker
	tr.step(dialogState{open: true, site: "WeTransfer"}) // opened, nothing picked
	if evs := tr.step(dialogState{open: false}); evs != nil {
		t.Fatalf("cancel without a file must not emit, got %+v", evs)
	}
}

func TestUploadTrackerIgnoresNonSharingSite(t *testing.T) {
	var tr uploadTracker
	// A file-open dialog owned by a non-sharing page: never armed.
	tr.step(dialogState{open: true, site: "", file: `C:\x\a.psd`})
	if evs := tr.step(dialogState{open: false}); evs != nil {
		t.Fatalf("non-sharing dialog must not emit, got %+v", evs)
	}
}

func TestUploadTrackerKeepsLatestFile(t *testing.T) {
	var tr uploadTracker
	tr.step(dialogState{open: true, site: "Gmail", file: `C:\a.png`})
	tr.step(dialogState{open: true, site: "Gmail", file: `C:\b.png`}) // user changed selection
	evs := tr.step(dialogState{open: false})
	if len(evs) != 1 || evs[0].File != "b.png" {
		t.Fatalf("expected latest file b.png, got %+v", evs)
	}
}

func TestParseDialogFiles(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`report.zip`, []string{"report.zip"}},
		{`C:\work\secret.psd`, []string{"secret.psd"}},
		{`"a.tif" "b.png"`, []string{"a.tif", "b.png"}},
		{`"only one.ai"`, []string{"only one.ai"}},
		{`  `, nil},
		{``, nil},
	}
	for _, c := range cases {
		got := parseDialogFiles(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("parseDialogFiles(%q)=%v, want %v", c.in, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("parseDialogFiles(%q)[%d]=%q, want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}
