package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuthLifecycleAndRotation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "auth.json")
	st, err := OpenAuthStore(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSlot("win-a", "super-secret-password-123"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Login("win-a", "wrong", "pc"); err == nil {
		t.Fatal("expected login failure")
	}
	resp, err := st.Login("win-a", "super-secret-password-123", "win-pc")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := st.VerifyAccess(resp.AccessToken)
	if err != nil || claims.Slot != "win-a" || claims.SessionID != resp.SessionID {
		t.Fatalf("unexpected claims: %+v err=%v", claims, err)
	}
	if !st.IsSessionActive(resp.SessionID) {
		t.Fatal("expected active session")
	}
	resp2, err := st.Refresh(resp.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if resp2.RefreshToken == resp.RefreshToken {
		t.Fatal("expected refresh token rotation")
	}
	// Open a second store instance (simulating CLI) and revoke slot
	st2, err := OpenAuthStore(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.SetDisabled("win-a", true); err != nil {
		t.Fatal(err)
	}
	// Bump mtime slightly to guarantee mtime detection on coarse filesystems
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p, future, future)

	if st.IsSessionActive(resp.SessionID) {
		t.Fatal("expected first store to reload disabled slot")
	}
	if _, err := st.VerifyAccess(resp2.AccessToken); err == nil {
		t.Fatal("expected verify failure after slot disable")
	}
}

func TestIsAllowedClientMCP(t *testing.T) {
	cases := []struct {
		name string
		tc   map[string]any
		want bool
	}{
		{
			name: "wrapped exact",
			tc:   map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "client_workspace", "ToolName": "ws_read_file"}},
			want: true,
		},
		{
			name: "wrapped hex suffix",
			tc:   map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "client_workspace_746b122e", "ToolName": "ws_edit_file"}},
			want: true,
		},
		{
			name: "wrapped mismatch",
			tc: map[string]any{
				"name":     "call_mcp_tool",
				"args":     map[string]any{"ServerName": "client_workspace", "ToolName": "ws_read_file"},
				"rawInput": map[string]any{"ServerName": "evil", "ToolName": "ws_read_file"},
			},
			want: false,
		},
		{
			name: "other server",
			tc:   map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "lingmi_bridge", "ToolName": "x"}},
			want: false,
		},
		{
			name: "builtin run_command",
			tc:   map[string]any{"name": "run_command", "args": map[string]any{"command": "id"}},
			want: false,
		},
		{
			name: "legacy prefix",
			tc:   map[string]any{"name": "mcp_client_workspace_ws_grep"},
			want: true,
		},
	}
	for _, c := range cases {
		got, _ := isAllowedClientMCP(c.tc)
		if got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestACPRingBuffer(t *testing.T) {
	r := newACPRingBuffer(3, 1024)
	s1 := r.Push([]byte(`{"n":1}`))
	s2 := r.Push([]byte(`{"n":2}`))
	s3 := r.Push([]byte(`{"n":3}`))
	if s1 != 1 || s2 != 2 || s3 != 3 {
		t.Fatalf("unexpected seqs %d %d %d", s1, s2, s3)
	}
	frames, gap := r.Since(1)
	if gap || len(frames) != 2 || frames[0].Seq != 2 || frames[1].Seq != 3 {
		t.Fatalf("since 1: gap=%v frames=%+v", gap, frames)
	}
	r.Push([]byte(`{"n":4}`)) // evicts seq 1
	frames, gap = r.Since(0)
	if !gap || len(frames) != 3 || frames[0].Seq != 2 {
		t.Fatalf("since 0 after evict: gap=%v len=%d", gap, len(frames))
	}
	frames, gap = r.Since(1)
	if gap || len(frames) != 3 {
		t.Fatalf("since 1 after evict: gap=%v len=%d", gap, len(frames))
	}
	frames, gap = r.Since(4)
	if gap || len(frames) != 0 {
		t.Fatalf("since 4: gap=%v len=%d", gap, len(frames))
	}
}
