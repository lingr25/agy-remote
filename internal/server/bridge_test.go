package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"agy-remote/internal/proto"
)

func writeFakeAgy(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "fake-agy.sh")
	// Reads JSON lines from stdin and replies with HOME embedded in result.
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -nE 's/.*"id":("[^"]*"|[0-9]+).*/\1/p')
  if [ -n "$id" ]; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"home":"%s"}}\n' "$id" "$HOME"
  fi
done
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPerSlotConcurrencyIsolationAndReleases(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	homesDir := filepath.Join(tmp, "homes")
	relDir := filepath.Join(dataDir, "releases")
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(relDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeBin := writeFakeAgy(t, tmp)

	// Write release manifest & sample artifact.
	if err := os.WriteFile(filepath.Join(relDir, "agy-remote-windows-amd64.exe"), []byte("FAKE_EXE_PAYLOAD"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := ReleaseManifest{
		LatestVersion: "0.5.0",
		MinVersion:    "0.4.0",
		Notes:         "multi-slot + steering",
		Files: map[string]ReleaseFile{
			"windows-amd64": {Filename: "agy-remote-windows-amd64.exe", SHA256: "deadbeef", Size: 16},
		},
	}
	mb, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(relDir, "manifest.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := OpenAuthStore(filepath.Join(dataDir, "auth_state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, sl := range []string{"mac-dev", "win-dev", "linux-dev"} {
		if err := store.AddSlot(sl, "password_12345"); err != nil {
			t.Fatal(err)
		}
	}

	bridge, err := NewBridge(Config{
		DataDir:        dataDir,
		HomeDir:        filepath.Join(tmp, "base-home"),
		HomesDir:       homesDir,
		ReleasesDir:    relDir,
		WorkspaceDir:   wsDir,
		AgyBin:         fakeBin,
		GracePeriod:    2 * time.Minute,
		MaxActiveSlots: 2,
	}, store)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Shutdown()

	srv := httptest.NewServer(bridge.Handler())
	defer srv.Close()

	// 1. /health reports version & latest_client_version
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if health["latest_client_version"] != "0.5.0" || health["version"] != ServerVersion {
		t.Fatalf("unexpected health: %+v", health)
	}

	login := func(slot string) *proto.AuthResponse {
		t.Helper()
		ar, err := store.Login(slot, "password_12345", slot+"-dev")
		if err != nil {
			t.Fatalf("login %s: %v", slot, err)
		}
		return ar
	}
	macAuth := login("mac-dev")
	winAuth := login("win-dev")
	linuxAuth := login("linux-dev")

	// 2. /auth/download auth check + file payload
	rUnauth, _ := http.Get(srv.URL + "/auth/download?os=windows&arch=amd64")
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth download, got %d", rUnauth.StatusCode)
	}
	rUnauth.Body.Close()

	dlReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/auth/download?os=windows&arch=amd64", nil)
	dlReq.Header.Set("Authorization", "Bearer "+macAuth.AccessToken)
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || string(dlBytes) != "FAKE_EXE_PAYLOAD" || dlResp.Header.Get("X-Release-Version") != "0.5.0" {
		t.Fatalf("download failed: status=%d body=%q ver=%q", dlResp.StatusCode, string(dlBytes), dlResp.Header.Get("X-Release-Version"))
	}

	// 3. Connect mac-dev & win-dev concurrently via WS
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	dial := func(at string) (*websocket.Conn, proto.CtrlMessage) {
		t.Helper()
		hdr := http.Header{"Authorization": []string{"Bearer " + at}}
		c, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, raw, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read ready: %v", err)
		}
		var env proto.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		var cm proto.CtrlMessage
		_ = json.Unmarshal(env.Data, &cm)
		return c, cm
	}

	cMac, rMac := dial(macAuth.AccessToken)
	defer cMac.Close()
	if rMac.Type != "ready" || rMac.Slot != "mac-dev" || rMac.LatestClientVersion != "0.5.0" {
		t.Fatalf("unexpected mac-dev ready: %+v", rMac)
	}
	cWin, rWin := dial(winAuth.AccessToken)
	defer cWin.Close()
	if rWin.Type != "ready" || rWin.Slot != "win-dev" || rWin.ProcID == rMac.ProcID {
		t.Fatalf("expected distinct proc for win-dev, got mac=%+v win=%+v", rMac, rWin)
	}

	// Send ACP initialize on both simultaneously and verify isolated HOME directories!
	checkHome := func(c *websocket.Conn, wantSuffix string) {
		t.Helper()
		frame, _ := json.Marshal(proto.Envelope{
			Ch:   proto.ChannelACP,
			Data: json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		})
		if err := c.WriteMessage(websocket.TextMessage, frame); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, raw, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read acp reply: %v", err)
		}
		if !strings.Contains(string(raw), wantSuffix) {
			t.Fatalf("expected reply containing %q, got %s", wantSuffix, string(raw))
		}
	}
	checkHome(cMac, filepath.Join("homes", "mac-dev"))
	checkHome(cWin, filepath.Join("homes", "win-dev"))

	// 4. Verify /auth/sessions is scoped to caller's slot
	sReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/auth/sessions", nil)
	sReq.Header.Set("Authorization", "Bearer "+macAuth.AccessToken)
	sResp, _ := http.DefaultClient.Do(sReq)
	var sr proto.SessionsResponse
	_ = json.NewDecoder(sResp.Body).Decode(&sr)
	sResp.Body.Close()
	if len(sr.Sessions) != 1 || sr.Sessions[0].Slot != "mac-dev" || !sr.Sessions[0].ActiveWS {
		t.Fatalf("expected only mac-dev active session, got %+v", sr.Sessions)
	}

	// 5. MaxActiveSlots=2: 3rd slot fails while both mac-dev & win-dev are active
	c3, r3 := dial(linuxAuth.AccessToken)
	c3.Close()
	if r3.Type != "error" || !strings.Contains(r3.Message, "max concurrent active slots") {
		t.Fatalf("expected max slots error for 3rd slot, got %+v", r3)
	}

	// Disconnect mac-dev (moves into grace period) -> 3rd slot evicts idle mac-dev and succeeds!
	cMac.Close()
	time.Sleep(150 * time.Millisecond)
	c3b, r3b := dial(linuxAuth.AccessToken)
	defer c3b.Close()
	if r3b.Type != "ready" || r3b.Slot != "linux-dev" {
		t.Fatalf("expected 3rd slot ready after evicting idle mac-dev, got %+v", r3b)
	}
}
