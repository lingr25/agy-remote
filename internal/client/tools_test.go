package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveWorkspacePathAndProtection(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("nope"), 0o600)
	_ = os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("hi"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, ".env"), []byte("K=V"), 0o600)
	_ = os.Symlink(outsideFile, filepath.Join(ws, "escape.txt"))

	if _, rel, prot, err := resolveWorkspacePath(ws, "ok.txt"); err != nil || rel != "ok.txt" || prot {
		t.Fatalf("ok.txt: rel=%q prot=%v err=%v", rel, prot, err)
	}
	if _, _, prot, err := resolveWorkspacePath(ws, ".env"); err != nil || !prot {
		t.Fatalf(".env should be protected: prot=%v err=%v", prot, err)
	}
	if _, _, prot, err := resolveWorkspacePath(ws, ".git/config"); err != nil || !prot {
		t.Fatalf(".git/config should be protected: prot=%v err=%v", prot, err)
	}
	if _, _, _, err := resolveWorkspacePath(ws, "../secret.txt"); err == nil {
		t.Fatal("expected traversal error")
	}
	if _, _, _, err := resolveWorkspacePath(ws, "escape.txt"); err == nil {
		t.Fatal("expected symlink escape error")
	}
	if _, rel, _, err := resolveWorkspacePath(ws, "nested/newfile.txt"); err != nil || rel != "nested/newfile.txt" {
		t.Fatalf("new file in nested dir should resolve: rel=%q err=%v", rel, err)
	}
}

func TestWriteEditReadGrepGlob(t *testing.T) {
	ws := t.TempDir()
	ctx := context.Background()

	wp, err := PrepareToolCall(ws, "ask_writes", "ws_write_file", map[string]any{
		"path":    "src/main.go",
		"content": "package main\n\nfunc main() {\n\tprintln(\"old\")\n}\n",
	})
	if err != nil || !wp.NeedsApproval || !strings.Contains(wp.Diff, "+package main") {
		t.Fatalf("write plan: %+v err=%v", wp, err)
	}
	if _, err := wp.Execute(ctx); err != nil {
		t.Fatal(err)
	}

	ep, err := PrepareToolCall(ws, "ask_writes", "ws_edit_file", map[string]any{
		"path":     "src/main.go",
		"old_text": `"old"`,
		"new_text": `"new"`,
	})
	if err != nil || !ep.NeedsApproval || !strings.Contains(ep.Diff, `+"new"`) && !strings.Contains(ep.Diff, `"new"`) {
		t.Fatalf("edit plan: %+v err=%v", ep, err)
	}
	if _, err := ep.Execute(ctx); err != nil {
		t.Fatal(err)
	}

	rp, err := PrepareToolCall(ws, "ask_writes", "ws_read_file", map[string]any{"path": "src/main.go"})
	if err != nil || rp.NeedsApproval {
		t.Fatalf("read plan: %+v err=%v", rp, err)
	}
	out, err := rp.Execute(ctx)
	if err != nil || !strings.Contains(out, `"new"`) {
		t.Fatalf("read out: %q err=%v", out, err)
	}

	gp, err := PrepareToolCall(ws, "ask_writes", "ws_glob", map[string]any{"pattern": "**/*.go"})
	if err != nil {
		t.Fatal(err)
	}
	gout, _ := gp.Execute(ctx)
	if !strings.Contains(gout, "src/main.go") {
		t.Fatalf("glob out: %q", gout)
	}

	grp, err := PrepareToolCall(ws, "ask_writes", "ws_grep", map[string]any{"query": "println"})
	if err != nil {
		t.Fatal(err)
	}
	grout, _ := grp.Execute(ctx)
	if !strings.Contains(grout, "src/main.go:4:") {
		t.Fatalf("grep out: %q", grout)
	}
}

func TestAllowAllApprovalMode(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, ".env"), []byte("K=V"), 0o600)

	cp1, err := PrepareToolCall(ws, "ask_writes", "ws_run_command", map[string]any{"command": "echo hi"})
	if err != nil || !cp1.NeedsApproval {
		t.Fatalf("ask_writes cmd should ask: %+v err=%v", cp1, err)
	}
	cp2, err := PrepareToolCall(ws, "allow_all", "ws_run_command", map[string]any{"command": "echo hi"})
	if err != nil || cp2.NeedsApproval {
		t.Fatalf("allow_all cmd should not ask: %+v err=%v", cp2, err)
	}
	ep, err := PrepareToolCall(ws, "allow_all", "ws_read_file", map[string]any{"path": ".env"})
	if err != nil || ep.NeedsApproval {
		t.Fatalf("allow_all .env should not ask: %+v err=%v", ep, err)
	}
}

func TestCRLFEditMultiEditMoveDeleteAndCancel(t *testing.T) {
	ws := t.TempDir()
	ctx := context.Background()
	crlfPath := filepath.Join(ws, "win.txt")
	_ = os.WriteFile(crlfPath, []byte("line1\r\nline2\r\nline3\r\n"), 0o644)

	// Model sends LF old_text against CRLF file -> succeeds & preserves CRLF
	ep, err := PrepareToolCall(ws, "allow_all", "ws_edit_file", map[string]any{
		"path":     "win.txt",
		"old_text": "line1\nline2",
		"new_text": "LINE1\nLINE2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ep.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(crlfPath)
	if string(got) != "LINE1\r\nLINE2\r\nline3\r\n" {
		t.Fatalf("expected CRLF preserved, got %q", string(got))
	}

	// ws_multi_edit atomic failure leaves file untouched
	if _, err := PrepareToolCall(ws, "allow_all", "ws_multi_edit", map[string]any{
		"path": "win.txt",
		"edits": []any{
			map[string]any{"old_text": "LINE1", "new_text": "X"},
			map[string]any{"old_text": "NOPE", "new_text": "Y"},
		},
	}); err == nil {
		t.Fatal("expected atomic multi_edit failure")
	}

	// ws_multi_edit success
	mp, err := PrepareToolCall(ws, "allow_all", "ws_multi_edit", map[string]any{
		"path": "win.txt",
		"edits": []any{
			map[string]any{"old_text": "LINE1", "new_text": "A"},
			map[string]any{"old_text": "line3", "new_text": "C"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mp.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(crlfPath)
	if string(got) != "A\r\nLINE2\r\nC\r\n" {
		t.Fatalf("multi_edit got %q", string(got))
	}

	// ws_move_path
	mv, err := PrepareToolCall(ws, "allow_all", "ws_move_path", map[string]any{"from": "win.txt", "to": "sub/renamed.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mv.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, "sub/renamed.txt")); err != nil {
		t.Fatal("expected moved file")
	}

	// ws_delete_path refuses root
	if _, err := PrepareToolCall(ws, "allow_all", "ws_delete_path", map[string]any{"path": "."}); err == nil {
		t.Fatal("expected root delete refusal")
	}
	dl, err := PrepareToolCall(ws, "allow_all", "ws_delete_path", map[string]any{"path": "sub", "recursive": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dl.Execute(ctx); err != nil {
		t.Fatal(err)
	}

	// ws_run_command cancellation kills sleep promptly
	cctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	cp, err := PrepareToolCall(ws, "allow_all", "ws_run_command", map[string]any{"command": "echo start; sleep 10"})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	out, err := cp.Execute(cctx)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(t0) > 2*time.Second || !strings.Contains(out, "exit_code=124") && !strings.Contains(out, "exit_code=130") {
		t.Fatalf("expected prompt cancel, took %s out=%q", time.Since(t0), out)
	}
}
