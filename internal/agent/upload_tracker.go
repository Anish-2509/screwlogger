package agent

import (
	"path/filepath"
	"strings"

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

// step feeds one observation and returns the share events confirmed by this
// observation — one per selected file when the dialog closes after a selection
// on a sharing site, else nil. A multi-file selection ("a" "b" "c") yields one
// event per file. TS/ID are left zero for the agent to fill in.
func (t *uploadTracker) step(st dialogState) []protocol.ShareEvent {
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
	// Dialog is not frontmost: resolve any armed selection into events.
	defer t.reset()
	if !t.armed || t.file == "" {
		return nil
	}
	names := parseDialogFiles(t.file)
	out := make([]protocol.ShareEvent, 0, len(names))
	for _, n := range names {
		out = append(out, protocol.ShareEvent{
			Medium:      protocol.MediumWeb,
			File:        n,
			Path:        n,
			Destination: t.site,
		})
	}
	return out
}

// parseDialogFiles turns a file-open dialog's filename field into clean base
// file names. Windows shows a multi-file selection as space-separated quoted
// names ("a.tif" "b.png") and a single selection as a bare name or full path.
// Each result is reduced to its base name (the dialog's directory is not part
// of the field for a multi-select, so a bare name is the best we have).
func parseDialogFiles(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	if strings.Contains(raw, `"`) {
		for {
			i := strings.IndexByte(raw, '"')
			if i < 0 {
				break
			}
			rest := raw[i+1:]
			j := strings.IndexByte(rest, '"')
			if j < 0 {
				break
			}
			if name := cleanDialogName(rest[:j]); name != "" {
				out = append(out, name)
			}
			raw = rest[j+1:]
		}
		return out
	}
	if name := cleanDialogName(raw); name != "" {
		out = append(out, name)
	}
	return out
}

func cleanDialogName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return filepath.Base(s)
}

func (t *uploadTracker) reset() {
	t.armed = false
	t.site = ""
	t.file = ""
}
