package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSingleInstanceLifecycle(t *testing.T) {
	dir := t.TempDir()
	if _, alive := CheckExistingInstance(dir); alive {
		t.Fatalf("expected no instance initially")
	}
	app, err := NewApp(dir)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	launchURL, err := app.Start(0, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	gotURL, alive := CheckExistingInstance(dir)
	if !alive || gotURL != launchURL {
		t.Fatalf("expected alive instance with url=%q, got alive=%v url=%q", launchURL, alive, gotURL)
	}
	app.Close()
	if _, alive := CheckExistingInstance(dir); alive {
		t.Fatalf("expected instance cleaned up after Close")
	}
}

func TestPendingRPCTransientVsRestart(t *testing.T) {
	app, err := NewApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	chList := make(chan rpcResult, 1)
	chPrompt := make(chan rpcResult, 1)
	app.rpcPendMu.Lock()
	app.rpcPending["c_1"] = pendingRPC{method: "session/list", procID: "p1", ch: chList}
	app.rpcPending["c_2"] = pendingRPC{method: "session/prompt", procID: "p1", ch: chPrompt}
	app.rpcPendMu.Unlock()

	// Transient disconnect should fail session/list but preserve session/prompt.
	app.failPendingRPC("connection closed", true)
	select {
	case r := <-chList:
		if r.Err != "connection closed" {
			t.Fatalf("unexpected list err: %+v", r)
		}
	default:
		t.Fatalf("expected session/list to fail on transient disconnect")
	}
	select {
	case r := <-chPrompt:
		t.Fatalf("session/prompt should survive transient disconnect, got %+v", r)
	default:
	}

	// Reconnect to same proc p1 keeps prompt alive.
	app.failPendingRPCNotProc("p1", "remote agy restarted")
	select {
	case r := <-chPrompt:
		t.Fatalf("session/prompt on same proc p1 should stay alive, got %+v", r)
	default:
	}

	// Reconnect to different proc p2 fails stale p1 prompt.
	app.failPendingRPCNotProc("p2", "remote agy restarted")
	select {
	case r := <-chPrompt:
		if r.Err != "remote agy restarted" {
			t.Fatalf("unexpected prompt err: %+v", r)
		}
	default:
		t.Fatalf("expected stale prompt to fail when proc changed")
	}
}

func TestGitChineseFilenameUnquoted(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = ws
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "Test")
	name := "中文测试.txt"
	if err := os.WriteFile(filepath.Join(ws, name), []byte("第一行\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(ws, name), []byte("第一行\n第二行\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app, err := NewApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.mu.Lock()
	app.saved.Workspace = ws
	app.mu.Unlock()

	rec := httptest.NewRecorder()
	app.handleGitStatus(rec, httptest.NewRequest(http.MethodGet, "/api/git/status", nil))
	var st struct {
		IsRepo bool `json:"is_repo"`
		Files  []struct {
			Path   string `json:"path"`
			Status string `json:"status"`
		} `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.IsRepo || len(st.Files) != 1 || st.Files[0].Path != name {
		t.Fatalf("expected unquoted Chinese path %q, got %+v", name, st)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/git/diff?path=%E4%B8%AD%E6%96%87%E6%B5%8B%E8%AF%95.txt", nil)
	app.handleGitDiff(rec2, req2)
	if !strings.Contains(rec2.Body.String(), "+第二行") {
		t.Fatalf("expected Chinese diff line, got %s", rec2.Body.String())
	}
	_ = context.Background()
}

func TestCompareSemverAndQueueOperations(t *testing.T) {
	cases := [][3]any{
		{"0.4.0", "0.5.0", -1},
		{"v0.5.0", "0.5.0", 0},
		{"0.10.0", "0.9.9", 1},
		{"0.5.0-rc1", "0.5.0", 0},
	}
	for _, tc := range cases {
		if got := compareSemver(tc[0].(string), tc[1].(string)); got != tc[2].(int) {
			t.Fatalf("compareSemver(%q, %q) = %d, want %d", tc[0], tc[1], got, tc[2])
		}
	}

	app, err := NewApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	app.mu.Lock()
	app.activeTurns = 1
	app.currentChatID = "chat_1"
	app.latestClientVersion = "0.6.0"
	app.minClientVersion = "0.4.0"
	app.mu.Unlock()

	snap := app.snapshot()
	if !snap.UpdateAvailable || snap.UpdateRequired {
		t.Fatalf("unexpected update flags: avail=%v req=%v", snap.UpdateAvailable, snap.UpdateRequired)
	}

	// Queue a prompt while busy.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/chats/prompt", strings.NewReader(`{"text":"follow up","mode":"queue"}`))
	app.handleChatPrompt(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("queue prompt failed: %d %s", rec.Code, rec.Body.String())
	}
	snap = app.snapshot()
	if len(snap.QueuedPrompts) != 1 || snap.QueuedPrompts[0].Text != "follow up" {
		t.Fatalf("expected 1 queued prompt, got %+v", snap.QueuedPrompts)
	}

	// Remove queued prompt.
	qid := snap.QueuedPrompts[0].ID
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/chats/queue/remove", strings.NewReader(`{"id":"`+qid+`"}`))
	app.handleQueueRemove(rec2, req2)
	if rec2.Code != http.StatusOK || len(app.snapshot().QueuedPrompts) != 0 {
		t.Fatalf("queue remove failed: %d %+v", rec2.Code, app.snapshot().QueuedPrompts)
	}
}
