package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"screwlogger/internal/protocol"
	"screwlogger/internal/server"
)

func shareEvt(id string, ts int64, medium, file, dest string) protocol.ShareEvent {
	return protocol.ShareEvent{ID: id, TS: ts, Medium: medium, File: file, Destination: dest, Path: dest + file, SizeBytes: 42}
}

func insertShares(t *testing.T, s *server.Store, devID string, evs ...protocol.ShareEvent) int64 {
	t.Helper()
	n, err := s.InsertShareEvents(devID, 1700000000, evs)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type apiShares struct {
	Medium string `json:"medium"`
	Shares []struct {
		ID          string `json:"id"`
		TS          int64  `json:"ts"`
		Medium      string `json:"medium"`
		File        string `json:"file"`
		Path        string `json:"path"`
		Destination string `json:"destination"`
		SizeBytes   int64  `json:"size_bytes"`
	} `json:"shares"`
}

func TestInsertShareEventsIdempotent(t *testing.T) {
	s := openTestStore(t)
	devID, _, err := s.CreateDevice("PC-1")
	if err != nil {
		t.Fatal(err)
	}
	if n := insertShares(t, s, devID, shareEvt("s1", 1000, protocol.MediumUSB, "a.psd", `E:\`)); n != 1 {
		t.Fatalf("first insert accepted=%d, want 1", n)
	}
	// Replay of the same UUID is accepted but writes nothing (idempotency key).
	if n := insertShares(t, s, devID, shareEvt("s1", 1000, protocol.MediumUSB, "a.psd", `E:\`)); n != 0 {
		t.Fatalf("replay accepted=%d, want 0", n)
	}
}

func TestListShareEventsFilterAndOrder(t *testing.T) {
	s := openTestStore(t)
	devID, _, _ := s.CreateDevice("PC-1")
	insertShares(t, s, devID,
		shareEvt("s1", 1000, protocol.MediumUSB, "a.psd", `E:\`),
		shareEvt("s2", 3000, "web", "b.png", "pairdrop.net"),
		shareEvt("s3", 2000, protocol.MediumUSB, "c.ai", `F:\`),
	)
	// No medium filter: newest-first across media.
	all, err := s.ListShareEvents(devID, "", 0, 9999, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].ID != "s2" || all[2].ID != "s1" {
		t.Fatalf("order wrong: %+v", all)
	}
	// Medium filter restricts to usb.
	usb, err := s.ListShareEvents(devID, protocol.MediumUSB, 0, 9999, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(usb) != 2 {
		t.Fatalf("usb count=%d, want 2", len(usb))
	}
	for _, e := range usb {
		if e.Medium != protocol.MediumUSB {
			t.Fatalf("leaked medium %q", e.Medium)
		}
	}
	// Window excludes s1 (ts 1000) when from=1500.
	win, _ := s.ListShareEvents(devID, "", 1500, 9999, 0)
	if len(win) != 2 {
		t.Fatalf("windowed count=%d, want 2", len(win))
	}
}

func TestShareIngestEndToEnd(t *testing.T) {
	s, err := server.OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	devID, token, err := s.CreateDevice("PC-TEST")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.ShareIngestHandler(s))
	t.Cleanup(srv.Close)

	batch := protocol.ShareBatch{
		SchemaVersion: protocol.SchemaVersion,
		DeviceSentAt:  1700000001,
		Shares:        []protocol.ShareEvent{shareEvt("s1", 1700000000, protocol.MediumUSB, "secret.psd", `E:\`)},
	}
	body, _ := json.Marshal(batch)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/ingest/shares", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var ir protocol.IngestResponse
	json.NewDecoder(resp.Body).Decode(&ir)
	if ir.Accepted != 1 {
		t.Fatalf("accepted=%d, want 1", ir.Accepted)
	}
	rows, _ := s.ListShareEvents(devID, "", 0, 9e9, 0)
	if len(rows) != 1 || rows[0].File != "secret.psd" || rows[0].Destination != `E:\` {
		t.Fatalf("stored row wrong: %+v", rows)
	}
}

func TestShareIngestRejectsBadToken(t *testing.T) {
	s, _ := server.OpenStore(filepath.Join(t.TempDir(), "t.db"))
	t.Cleanup(func() { s.Close() })
	srv := httptest.NewServer(server.ShareIngestHandler(s))
	t.Cleanup(srv.Close)
	body, _ := json.Marshal(protocol.ShareBatch{SchemaVersion: protocol.SchemaVersion})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/ingest/shares", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer sl_nope")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: want 401, got %d", resp.StatusCode)
	}
}

func TestAdminAPIShares(t *testing.T) {
	s, auth, h := adminAPI(t)
	cookie := adminLogin(t, auth, "s3cret")
	devID, _, _ := s.CreateDevice("PC-1")
	insertShares(t, s, devID,
		shareEvt("s1", 1000, protocol.MediumUSB, "a.psd", `E:\`),
		shareEvt("s2", 2000, protocol.MediumWeb, "b.png", "PairDrop"),
	)
	w := adminReq(h, "GET", "/admin/api/shares?medium=web", cookie, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("admin shares: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var out apiShares
	decodeJSON(t, w, &out)
	if len(out.Shares) != 1 || out.Shares[0].File != "b.png" || out.Shares[0].Destination != "PairDrop" {
		t.Fatalf("admin web filter wrong: %+v", out)
	}
}

func TestQueryAPIShares(t *testing.T) {
	s, h := queryAPIHandler(t)
	devID, _, _ := s.CreateDevice("PC-1")
	insertShares(t, s, devID,
		shareEvt("s1", 1000, protocol.MediumUSB, "a.psd", `E:\`),
		shareEvt("s2", 2000, "web", "b.png", "pairdrop.net"),
	)
	key, _ := s.CreateAPIKey("t")

	w := doReq(h, "GET", "/api/v1/shares", key)
	if w.Code != http.StatusOK {
		t.Fatalf("shares: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var out apiShares
	decodeJSON(t, w, &out)
	if len(out.Shares) != 2 {
		t.Fatalf("want 2 shares, got %d", len(out.Shares))
	}

	w = doReq(h, "GET", "/api/v1/shares?medium=usb", key)
	var usb apiShares
	decodeJSON(t, w, &usb)
	if len(usb.Shares) != 1 || usb.Shares[0].File != "a.psd" || usb.Shares[0].SizeBytes != 42 {
		t.Fatalf("usb filter wrong: %+v", usb)
	}

	if w := doReq(h, "GET", "/api/v1/shares", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no key: want 401, got %d", w.Code)
	}
}
