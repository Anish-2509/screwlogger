package agent

import "testing"

func TestMatchShareSite(t *testing.T) {
	cases := []struct {
		app, title, want string
	}{
		{"chrome.exe", "PairDrop", "PairDrop"},
		{"chrome.exe", "Open PairDrop to share", "PairDrop"},
		{"msedge.exe", "WeTransfer - Send Files", "WeTransfer"},
		{"firefox.exe", "Send Anywhere (Send files instantly)", "Send Anywhere"},
		{"brave.exe", "Inbox (3) - me@x.com - Gmail", "Gmail"},
		{"chrome.exe", "Some random page - Google Search", ""}, // not a sharing site
		{"explorer.exe", "PairDrop", ""},                       // not a browser
		{"photoshop.exe", "banner.psd @ 100%", ""},             // not a browser
	}
	for _, c := range cases {
		if got := matchShareSite(c.app, c.title); got != c.want {
			t.Errorf("matchShareSite(%q,%q)=%q, want %q", c.app, c.title, got, c.want)
		}
	}
}
