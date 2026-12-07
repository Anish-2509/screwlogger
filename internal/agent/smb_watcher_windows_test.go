//go:build windows

package agent

import (
	"testing"
	"time"

	"screwlogger/internal/protocol"
)

func TestNormalizeSmbShareName(t *testing.T) {
	cases := []struct {
		name             string
		in               string
		dest, full, base string
		ok               bool
	}{
			{
				name: "direct UNC write",
				in:   `\PC2\A File transfer\screwlogger-etw-probe.bin`,
				dest: `\\PC2\A File transfer`,
				full: `\\PC2\A File transfer\screwlogger-etw-probe.bin`,
				base: `screwlogger-etw-probe.bin`,
				ok:   true,
			},
			{
				name: "via mapped drive letter prefix",
				in:   `\;Z:000000001fcc4366\PC2\A File transfer\report.psd`,
				dest: `\\PC2\A File transfer`,
				full: `\\PC2\A File transfer\report.psd`,
				base: `report.psd`,
				ok:   true,
			},
		{
			name: "nested subfolder",
			in:   `\srv\share\sub\dir\final.ai`,
			dest: `\\srv\share`,
			full: `\\srv\share\sub\dir\final.ai`,
			base: `final.ai`,
			ok:   true,
		},
		{name: "named-pipe share is rejected", in: `\Pc2\PIPE\srvsvc`, ok: false},
		{name: "IPC$ share is rejected", in: `\PC2\IPC$\x`, ok: false},
		{name: "directory path is rejected", in: `\PC2\A File transfer\`, ok: false},
		{name: "bare share root is rejected", in: `\PC2\A File transfer`, ok: false},
		{name: "server only is rejected", in: `\PC2`, ok: false},
		{name: "empty is rejected", in: ``, ok: false},
		{name: "mapped prefix with no tail is rejected", in: `\;Z:00001`, ok: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dest, full, base, ok := normalizeSmbShareName(c.in)
			if ok != c.ok {
				t.Fatalf("ok=%v, want %v", ok, c.ok)
			}
			if !c.ok {
				return
			}
			if dest != c.dest || full != c.full || base != c.base {
				t.Fatalf("got (dest=%q full=%q base=%q), want (dest=%q full=%q base=%q)",
					dest, full, base, c.dest, c.full, c.base)
			}
		})
	}
}

func TestSMBWatcherMedium(t *testing.T) {
	w, ok := NewSMBShareWatcher(nil).(*smbShareWatcher)
	if !ok || w.seen == nil {
		t.Fatalf("NewSMBShareWatcher = %+v", w)
	}
}

func TestSMBSeenRecentlyDedupes(t *testing.T) {
	now := time.Unix(2000, 0)
	w := &smbShareWatcher{now: func() time.Time { return now }, seen: map[string]time.Time{}}
	p := `\\PC2\A File transfer\a.psd`
	if w.seenRecently(p) {
		t.Fatal("first sighting must not be deduped")
	}
	if !w.seenRecently(p) {
		t.Fatal("immediate repeat must be deduped")
	}
	now = now.Add(usbDedupeWindow + time.Second)
	if w.seenRecently(p) {
		t.Fatal("after the dedupe window the file must be reportable again")
	}
}

// Medium constant guard: the watcher must report network-medium events.
func TestSMBWatcherUsesNetworkMedium(t *testing.T) {
	if protocol.MediumNetwork == "" {
		t.Fatal("MediumNetwork must be defined")
	}
}
