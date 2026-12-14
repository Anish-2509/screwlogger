package agent

import "strings"

// shareSite maps a file-sharing web service to the substrings its browser tab
// title carries. Matching is on the window title (the only page signal the
// agent has without reading the URL), lowercased. Adding a service is one
// entry here; prefer distinctive multi-word keywords to limit false positives.
type shareSite struct {
	name     string
	keywords []string
}

var shareSites = []shareSite{
	{name: "PairDrop", keywords: []string{"pairdrop"}},
	{name: "Send Anywhere", keywords: []string{"send anywhere", "sendanywhere"}},
	{name: "WeTransfer", keywords: []string{"wetransfer", "we transfer"}},
	{name: "Gmail", keywords: []string{"gmail"}},
	{name: "Google Drive", keywords: []string{"google drive", "drive.google"}},
	{name: "Dropbox", keywords: []string{"dropbox"}},
	{name: "OneDrive", keywords: []string{"onedrive", "one drive"}},
	{name: "WhatsApp", keywords: []string{"whatsapp"}},
}

// matchShareSite returns the sharing-site name when app is a browser and title
// looks like one of the known services, else "". It is the attribution step for
// a browser upload: the file-open dialog belongs to the browser, and the site
// behind it is identified from the owning window's title.
func matchShareSite(app, title string) string {
	if !browserApps[strings.ToLower(app)] {
		return ""
	}
	lt := strings.ToLower(title)
	for _, s := range shareSites {
		for _, kw := range s.keywords {
			if strings.Contains(lt, kw) {
				return s.name
			}
		}
	}
	return ""
}
