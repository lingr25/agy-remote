package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	fullArgs := make([]string, 0, len(args)+4)
	fullArgs = append(fullArgs, "-c", "core.quotepath=false", "-c", "i18n.logOutputEncoding=utf-8")
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(cctx, "git", fullArgs...)
	cmd.Dir = dir
	prepareCmdForTreeKill(cmd)
	out, err := cmd.CombinedOutput()
	return decodeCmdOutput(out), err
}

func (a *App) handleGitStatus(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	ws := a.saved.Workspace
	a.mu.Unlock()
	if ws == "" {
		writeLocalJSON(w, http.StatusOK, map[string]any{"is_repo": false, "files": []any{}})
		return
	}
	if out, err := runGit(r.Context(), ws, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		writeLocalJSON(w, http.StatusOK, map[string]any{"is_repo": false, "files": []any{}})
		return
	}
	branchOut, _ := runGit(r.Context(), ws, "rev-parse", "--abbrev-ref", "HEAD")
	branch := strings.TrimSpace(branchOut)

	stOut, err := runGit(r.Context(), ws, "status", "--porcelain=v1", "-uall")
	if err != nil {
		writeLocalJSON(w, http.StatusOK, map[string]any{"is_repo": true, "branch": branch, "files": []any{}, "error": stOut})
		return
	}
	type gitFile struct {
		Path   string `json:"path"`
		Status string `json:"status"`
		Code   string `json:"code"`
	}
	files := make([]gitFile, 0)
	for _, line := range strings.Split(stOut, "\n") {
		if len(line) < 4 {
			continue
		}
		code := line[:2]
		p := strings.TrimSpace(line[3:])
		// Handle rename "old -> new"
		if idx := strings.Index(p, " -> "); idx >= 0 {
			p = p[idx+4:]
		}
		p = strings.Trim(p, `"`)
		label := "M"
		switch {
		case code == "??":
			label = "U"
		case strings.Contains(code, "A"):
			label = "A"
		case strings.Contains(code, "D"):
			label = "D"
		case strings.Contains(code, "R"):
			label = "R"
		}
		files = append(files, gitFile{Path: filepath.ToSlash(p), Status: label, Code: strings.TrimSpace(code)})
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{"is_repo": true, "branch": branch, "files": files})
}

func (a *App) handleGitDiff(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	ws := a.saved.Workspace
	a.mu.Unlock()
	relReq := strings.TrimSpace(r.URL.Query().Get("path"))
	if relReq == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "path required"})
		return
	}
	abs, rel, _, err := resolveWorkspacePath(ws, relReq)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Check if tracked vs untracked
	stOut, _ := runGit(r.Context(), ws, "status", "--porcelain=v1", "--", rel)
	if strings.HasPrefix(stOut, "??") {
		raw, err := os.ReadFile(abs)
		if err != nil {
			writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(raw) > 512*1024 {
			writeLocalJSON(w, http.StatusOK, map[string]any{"path": rel, "diff": "(untracked file too large to diff)"})
			return
		}
		writeLocalJSON(w, http.StatusOK, map[string]any{"path": rel, "diff": simpleUnifiedDiff("", string(raw), rel)})
		return
	}
	diffOut, _ := runGit(r.Context(), ws, "diff", "HEAD", "--", rel)
	if strings.TrimSpace(diffOut) == "" {
		diffOut, _ = runGit(r.Context(), ws, "diff", "--cached", "--", rel)
	}
	if strings.TrimSpace(diffOut) == "" {
		diffOut, _ = runGit(r.Context(), ws, "diff", "--", rel)
	}
	if strings.TrimSpace(diffOut) == "" {
		diffOut = "(no diff)"
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{"path": rel, "diff": diffOut})
}

func (a *App) handleFSWrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeLocalJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024)).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	a.mu.Lock()
	ws := a.saved.Workspace
	a.mu.Unlock()
	abs, rel, _, err := resolveWorkspacePath(ws, req.Path)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		writeLocalJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := os.WriteFile(abs, []byte(req.Content), 0o644); err != nil {
		writeLocalJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{"ok": true, "path": rel, "size": len(req.Content)})
}

func (a *App) handleFSFiles(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	ws := a.saved.Workspace
	a.mu.Unlock()
	q := r.URL.Query().Get("q")
	files, err := ListWorkspaceFiles(ws, q, 40)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if files == nil {
		files = []string{}
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{"files": files})
}
