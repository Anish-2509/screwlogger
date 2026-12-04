package agent

import (
	"path/filepath"

	"screwlogger/internal/protocol"
)

// dialogState is one observation of the foreground file-open dialog, produced by
// the platform probe. open is whether a file-open dialog is currently frontmost;
// site is the sharing service of the browser that owns it ("" if the owner is
// not a browser on a known sharing site); file is the path currently selected in
// the dialog ("" until the user picks one).
type dialogState struct {
	open bool
	site string
	file string
}

// uploadTracker turns a stream of dialogState observations into share events. It
// arms when a file-open dialog owned by a sharing site is seen, remembers the
// most recent selected file, and emits one ShareEvent when the dialog closes
// having had a file selected — the moment the browser begins the upload.
//
// This is a heuristic: from outside the browser we cannot see the dialog's
// OK-vs-Cancel result, so "closed with a file selected" stands in for "uploaded"
// (a Cancel after selecting a name over-reports, which is rare). A file picked
// and the dialog closed within a single poll interval is missed. The logic is
// kept pure so these trade-offs are unit tested; the Win32 reading lives in the
// platform probe.
type uploadTracker struct {
	armed bool
	site  string
	file  string
}

// step feeds one observation and returns a share event when an upload is
// confirmed (dialog closed after a file was selected on a sharing site), else
// nil. TS/ID are left zero for the agent to fill in.
func (t *uploadTracker) step(st dialogState) *protocol.ShareEvent {
	if st.open {
		if st.site != "" {
			t.armed = true
			t.site = st.site
			if st.file != "" {
				t.file = st.file
			}
		}
		return nil
	}
	// Dialog is not frontmost: resolve any armed selection into an event.
	defer t.reset()
	if t.armed && t.file != "" {
		return &protocol.ShareEvent{
			Medium:      protocol.MediumWeb,
			File:        filepath.Base(t.file),
			Path:        t.file,
			Destination: t.site,
		}
	}
	return nil
}

func (t *uploadTracker) reset() {
	t.armed = false
	t.site = ""
	t.file = ""
}
