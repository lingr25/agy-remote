package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxReadBytes    = 96 * 1024
	maxReadLines    = 500
	maxCmdOutBytes  = 64 * 1024
	maxDiffBytes    = 24 * 1024
	maxListEntries  = 300
	maxGrepMatches  = 120
	maxGrepFileSize = 1024 * 1024
)

var defaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	".next":        true,
	".nuxt":        true,
	"dist":         true,
	"build":        true,
}

func defaultShellName() string {
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	return "sh"
}

// MCPToolDefinitions returns the 7 ws_* tool schemas advertised to agy via client_workspace MCP.
func MCPToolDefinitions(wsRoot string) []map[string]any {
	ctxNote := fmt.Sprintf(" [USER LOCAL WORKSPACE (%s/%s, shell=%s)] Operates directly on the user's real machine", runtime.GOOS, runtime.GOARCH, defaultShellName())
	if wsRoot != "" {
		ctxNote += " at " + wsRoot
	}
	ctxNote += ". ALWAYS use this instead of built-in read_file/write_file/edit_file/run_command (which point to an empty relay server and are disabled)."

	return []map[string]any{
		{
			"name":        "ws_list_dir",
			"description": "List files and subdirectories inside the user's local workspace." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":      map[string]any{"type": "string", "description": "Relative directory path (default: workspace root '.')"},
					"max_depth": map[string]any{"type": "integer", "description": "Max recursion depth (1-4, default 2)"},
				},
			},
		},
		{
			"name":        "ws_glob",
			"description": "Find files matching a glob pattern (supports * and **)." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{"type": "string", "description": "Glob pattern such as '**/*.ts' or 'src/*.go'"},
					"path":    map[string]any{"type": "string", "description": "Optional starting relative directory"},
				},
				"required": []string{"pattern"},
			},
		},
		{
			"name":        "ws_grep",
			"description": "Search text or regex inside files of the user's local workspace." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":          map[string]any{"type": "string", "description": "Literal substring or regex pattern to search for"},
					"path":           map[string]any{"type": "string", "description": "Optional relative file or directory"},
					"glob":           map[string]any{"type": "string", "description": "Optional filename glob filter, e.g. '*.rs'"},
					"regex":          map[string]any{"type": "boolean", "description": "Treat query as regular expression (default false)"},
					"case_sensitive": map[string]any{"type": "boolean", "description": "Case-sensitive search (default false)"},
				},
				"required": []string{"query"},
			},
		},
		{
			"name":        "ws_read_file",
			"description": "Read a text file with 1-based line numbers from the user's local workspace." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "Relative file path"},
					"start_line": map[string]any{"type": "integer", "description": "1-based start line (default 1)"},
					"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive end line (default start_line+399)"},
				},
				"required": []string{"path"},
			},
		},
		{
			"name":        "ws_write_file",
			"description": "Create or overwrite a file in the user's local workspace (requires user approval)." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Relative file path"},
					"content": map[string]any{"type": "string", "description": "Full UTF-8 file content to write"},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			"name":        "ws_edit_file",
			"description": "Replace an exact substring in an existing file in the user's local workspace (CRLF-tolerant, preserves original line endings)." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Relative file path"},
					"old_text":    map[string]any{"type": "string", "description": "Exact existing text to replace"},
					"new_text":    map[string]any{"type": "string", "description": "Replacement text"},
					"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences (default false; requires unique match)"},
				},
				"required": []string{"path", "old_text", "new_text"},
			},
		},
		{
			"name":        "ws_multi_edit",
			"description": "Apply multiple exact text replacements to a single file atomically in one round-trip (all hunks succeed or file is untouched; CRLF-tolerant)." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Relative file path"},
					"edits": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"old_text":    map[string]any{"type": "string"},
								"new_text":    map[string]any{"type": "string"},
								"replace_all": map[string]any{"type": "boolean"},
							},
							"required": []string{"old_text", "new_text"},
						},
					},
				},
				"required": []string{"path", "edits"},
			},
		},
		{
			"name":        "ws_delete_path",
			"description": "Delete a file or directory inside the user's local workspace." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":      map[string]any{"type": "string", "description": "Relative file or directory path"},
					"recursive": map[string]any{"type": "boolean", "description": "Required to delete non-empty directories (default false)"},
				},
				"required": []string{"path"},
			},
		},
		{
			"name":        "ws_move_path",
			"description": "Move or rename a file or directory inside the user's local workspace." + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"from": map[string]any{"type": "string", "description": "Source relative path"},
					"to":   map[string]any{"type": "string", "description": "Destination relative path"},
				},
				"required": []string{"from", "to"},
			},
		},
		{
			"name":        "ws_run_command",
			"description": fmt.Sprintf("Execute a shell command (%s) inside the user's local workspace (requires user approval).", defaultShellName()) + ctxNote,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":         map[string]any{"type": "string", "description": fmt.Sprintf("Command to run in %s", defaultShellName())},
					"cwd":             map[string]any{"type": "string", "description": "Optional relative working directory"},
					"timeout_seconds": map[string]any{"type": "integer", "description": "Timeout in seconds (default 60, max 300)"},
				},
				"required": []string{"command"},
			},
		},
	}
}

func isWithin(root, target string) bool {
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveWorkspacePath safely resolves rawPath inside wsRoot, rejecting path traversal and symlink escapes.
func resolveWorkspacePath(wsRoot, rawPath string) (absPath, relSlash string, protected bool, err error) {
	if strings.TrimSpace(wsRoot) == "" {
		return "", "", false, errors.New("no workspace directory is currently selected")
	}
	realRoot, err := filepath.EvalSymlinks(wsRoot)
	if err != nil {
		return "", "", false, fmt.Errorf("invalid workspace root: %w", err)
	}
	realRoot, err = filepath.Abs(realRoot)
	if err != nil {
		return "", "", false, err
	}

	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" || cleaned == "." {
		return realRoot, ".", false, nil
	}
	// Accept either forward slashes or native separators; treat Windows drive paths cleanly.
	native := cleaned
	if runtime.GOOS != "windows" {
		native = strings.ReplaceAll(native, "\\", "/")
	} else {
		native = filepath.FromSlash(native)
	}
	var candidate string
	if filepath.IsAbs(native) {
		candidate = filepath.Clean(native)
	} else {
		candidate = filepath.Clean(filepath.Join(realRoot, native))
	}

	// Resolve symlinks on the target itself or its nearest existing ancestor (for new files).
	realTarget, err := evalSymlinksAllowMissing(candidate)
	if err != nil {
		return "", "", false, err
	}
	if !isWithin(realRoot, realTarget) {
		return "", "", false, fmt.Errorf("path escapes workspace root: %q", rawPath)
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return "", "", false, err
	}
	relSlash = filepath.ToSlash(rel)
	return realTarget, relSlash, isProtectedRel(relSlash), nil
}

func evalSymlinksAllowMissing(p string) (string, error) {
	p = filepath.Clean(p)
	var tail []string
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Abs(resolved)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Abs(p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isProtectedRel(relSlash string) bool {
	if relSlash == "" || relSlash == "." {
		return false
	}
	lower := strings.ToLower(relSlash)
	parts := strings.Split(lower, "/")
	for _, seg := range parts {
		if seg == ".git" {
			return true
		}
	}
	base := parts[len(parts)-1]
	if base == ".env" || strings.HasPrefix(base, ".env.") || base == "id_rsa" || base == "id_ed25519" || base == "auth_state.json" || base == "antigravity-oauth-token" {
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".kdbx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

func argStr(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func argInt(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return def
	}
}

func argBool(args map[string]any, key string, def bool) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	b, ok := v.(bool)
	if !ok {
		return def
	}
	return b
}

type ToolPlan struct {
	Tool          string
	Summary       string
	RelPath       string
	Command       string
	Diff          string
	Protected     bool
	NeedsApproval bool
	OnStream      func(snapshot string)
	Execute       func(ctx context.Context) (string, error)
}

func applyTextEdit(cur, oldText, newText, rel string, replaceAll bool) (string, int, error) {
	if oldText == "" {
		return "", 0, errors.New("old_text cannot be empty")
	}
	cnt := strings.Count(cur, oldText)
	if cnt > 0 {
		if cnt > 1 && !replaceAll {
			return "", 0, fmt.Errorf("old_text matched %d times in %s; pass replace_all=true or include more surrounding context", cnt, rel)
		}
		if replaceAll {
			return strings.ReplaceAll(cur, oldText, newText), cnt, nil
		}
		return strings.Replace(cur, oldText, newText, 1), 1, nil
	}
	// CRLF-tolerant fallback: normalize both sides to LF, then restore original line ending style.
	if strings.Contains(cur, "\r\n") || strings.Contains(oldText, "\r\n") {
		crlfCount := strings.Count(cur, "\r\n")
		lfCount := strings.Count(cur, "\n") - crlfCount
		preferCRLF := crlfCount > lfCount

		curLF := strings.ReplaceAll(cur, "\r\n", "\n")
		oldLF := strings.ReplaceAll(oldText, "\r\n", "\n")
		newLF := strings.ReplaceAll(newText, "\r\n", "\n")
		cnt = strings.Count(curLF, oldLF)
		if cnt == 0 {
			return "", 0, fmt.Errorf("old_text not found in %s; read the file first to verify exact text", rel)
		}
		if cnt > 1 && !replaceAll {
			return "", 0, fmt.Errorf("old_text matched %d times in %s; pass replace_all=true or include more surrounding context", cnt, rel)
		}
		var outLF string
		if replaceAll {
			outLF = strings.ReplaceAll(curLF, oldLF, newLF)
		} else {
			outLF = strings.Replace(curLF, oldLF, newLF, 1)
			cnt = 1
		}
		if preferCRLF {
			return strings.ReplaceAll(outLF, "\n", "\r\n"), cnt, nil
		}
		return outLF, cnt, nil
	}
	return "", 0, fmt.Errorf("old_text not found in %s; read the file first to verify exact text", rel)
}

func PrepareToolCall(wsRoot, approvalMode, tool string, args map[string]any) (*ToolPlan, error) {
	if args == nil {
		args = map[string]any{}
	}
	switch tool {
	case "ws_list_dir":
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, argStr(args, "path"))
		if err != nil {
			return nil, err
		}
		depth := argInt(args, "max_depth", 2)
		if depth < 1 {
			depth = 1
		} else if depth > 4 {
			depth = 4
		}
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("List %s (depth %d)", rel, depth),
			RelPath:       rel,
			Protected:     prot,
			NeedsApproval: approvalMode != "allow_all" && (approvalMode == "ask_all" || prot),
			Execute:       func(ctx context.Context) (string, error) { return execListDir(abs, rel, depth) },
		}, nil

	case "ws_glob":
		pat := strings.TrimSpace(argStr(args, "pattern"))
		if pat == "" {
			return nil, errors.New("pattern is required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, argStr(args, "path"))
		if err != nil {
			return nil, err
		}
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Glob %q in %s", pat, rel),
			RelPath:       rel,
			Protected:     prot,
			NeedsApproval: approvalMode != "allow_all" && (approvalMode == "ask_all" || prot),
			Execute:       func(ctx context.Context) (string, error) { return execGlob(abs, filepath.ToSlash(pat)) },
		}, nil

	case "ws_grep":
		q := argStr(args, "query")
		if q == "" {
			return nil, errors.New("query is required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, argStr(args, "path"))
		if err != nil {
			return nil, err
		}
		fileGlob := strings.TrimSpace(argStr(args, "glob"))
		useRe := argBool(args, "regex", false)
		caseSens := argBool(args, "case_sensitive", false)
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Grep %q in %s", q, rel),
			RelPath:       rel,
			Protected:     prot,
			NeedsApproval: approvalMode != "allow_all" && (approvalMode == "ask_all" || prot),
			Execute: func(ctx context.Context) (string, error) {
				return execGrep(ctx, abs, rel, q, fileGlob, useRe, caseSens)
			},
		}, nil

	case "ws_read_file":
		p := argStr(args, "path")
		if p == "" {
			return nil, errors.New("path is required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, p)
		if err != nil {
			return nil, err
		}
		start := argInt(args, "start_line", 1)
		end := argInt(args, "end_line", start+399)
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Read %s (%d-%d)", rel, start, end),
			RelPath:       rel,
			Protected:     prot,
			NeedsApproval: approvalMode != "allow_all" && (approvalMode == "ask_all" || prot),
			Execute:       func(ctx context.Context) (string, error) { return execReadFile(abs, rel, start, end) },
		}, nil

	case "ws_write_file":
		p := argStr(args, "path")
		if p == "" {
			return nil, errors.New("path is required")
		}
		content := argStr(args, "content")
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, p)
		if err != nil {
			return nil, err
		}
		oldBytes, err := os.ReadFile(abs)
		oldText := ""
		existed := err == nil
		if existed {
			oldText = string(oldBytes)
		}
		diff := simpleUnifiedDiff(oldText, content, rel)
		ask := approvalMode != "allow_all" && (prot || approvalMode != "allow_edits")
		action := "Create"
		if existed {
			action = "Overwrite"
		}
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("%s %s (%d bytes)", action, rel, len(content)),
			RelPath:       rel,
			Diff:          diff,
			Protected:     prot,
			NeedsApproval: ask,
			Execute: func(ctx context.Context) (string, error) {
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					return "", err
				}
				if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
					return "", err
				}
				return fmt.Sprintf("Wrote %s (%d bytes)", rel, len(content)), nil
			},
		}, nil

	case "ws_edit_file":
		p := argStr(args, "path")
		oldText := argStr(args, "old_text")
		newText := argStr(args, "new_text")
		replaceAll := argBool(args, "replace_all", false)
		if p == "" || oldText == "" {
			return nil, errors.New("path and old_text are required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, p)
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		cur := string(raw)
		updated, cnt, err := applyTextEdit(cur, oldText, newText, rel, replaceAll)
		if err != nil {
			return nil, err
		}
		diff := simpleUnifiedDiff(cur, updated, rel)
		ask := approvalMode != "allow_all" && (prot || approvalMode != "allow_edits")
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Edit %s (%d replacement%s)", rel, cnt, plural(cnt)),
			RelPath:       rel,
			Diff:          diff,
			Protected:     prot,
			NeedsApproval: ask,
			Execute: func(ctx context.Context) (string, error) {
				if err := os.WriteFile(abs, []byte(updated), 0o644); err != nil {
					return "", err
				}
				return fmt.Sprintf("Edited %s (%d replacement%s)", rel, cnt, plural(cnt)), nil
			},
		}, nil

	case "ws_multi_edit":
		p := argStr(args, "path")
		rawEdits, ok := args["edits"].([]any)
		if p == "" || !ok || len(rawEdits) == 0 {
			return nil, errors.New("path and non-empty edits array are required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, p)
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		orig := string(raw)
		cur := orig
		total := 0
		for i, item := range rawEdits {
			em, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("edits[%d] must be an object", i)
			}
			var cnt int
			cur, cnt, err = applyTextEdit(cur, argStr(em, "old_text"), argStr(em, "new_text"), rel, argBool(em, "replace_all", false))
			if err != nil {
				return nil, fmt.Errorf("edits[%d]: %w", i, err)
			}
			total += cnt
		}
		diff := simpleUnifiedDiff(orig, cur, rel)
		ask := approvalMode != "allow_all" && (prot || approvalMode != "allow_edits")
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Multi-edit %s (%d hunks, %d replacement%s)", rel, len(rawEdits), total, plural(total)),
			RelPath:       rel,
			Diff:          diff,
			Protected:     prot,
			NeedsApproval: ask,
			Execute: func(ctx context.Context) (string, error) {
				if err := os.WriteFile(abs, []byte(cur), 0o644); err != nil {
					return "", err
				}
				return fmt.Sprintf("Edited %s (%d hunks, %d replacement%s)", rel, len(rawEdits), total, plural(total)), nil
			},
		}, nil

	case "ws_delete_path":
		p := argStr(args, "path")
		recursive := argBool(args, "recursive", false)
		if strings.TrimSpace(p) == "" {
			return nil, errors.New("path is required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, p)
		if err != nil {
			return nil, err
		}
		if rel == "." {
			return nil, errors.New("refusing to delete workspace root")
		}
		if _, err := os.Lstat(abs); err != nil {
			return nil, err
		}
		ask := approvalMode != "allow_all" && (prot || approvalMode != "allow_edits")
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Delete %s", rel),
			RelPath:       rel,
			Protected:     prot,
			NeedsApproval: ask,
			Execute: func(ctx context.Context) (string, error) {
				if recursive {
					if err := os.RemoveAll(abs); err != nil {
						return "", err
					}
				} else {
					if err := os.Remove(abs); err != nil {
						return "", err
					}
				}
				return fmt.Sprintf("Deleted %s", rel), nil
			},
		}, nil

	case "ws_move_path":
		from := argStr(args, "from")
		to := argStr(args, "to")
		if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
			return nil, errors.New("from and to are required")
		}
		absFrom, relFrom, protFrom, err := resolveWorkspacePath(wsRoot, from)
		if err != nil {
			return nil, err
		}
		absTo, relTo, protTo, err := resolveWorkspacePath(wsRoot, to)
		if err != nil {
			return nil, err
		}
		if relFrom == "." {
			return nil, errors.New("refusing to move workspace root")
		}
		if _, err := os.Lstat(absFrom); err != nil {
			return nil, err
		}
		prot := protFrom || protTo
		ask := approvalMode != "allow_all" && (prot || approvalMode != "allow_edits")
		return &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Move %s -> %s", relFrom, relTo),
			RelPath:       relTo,
			Protected:     prot,
			NeedsApproval: ask,
			Execute: func(ctx context.Context) (string, error) {
				if err := os.MkdirAll(filepath.Dir(absTo), 0o755); err != nil {
					return "", err
				}
				if err := os.Rename(absFrom, absTo); err != nil {
					return "", err
				}
				return fmt.Sprintf("Moved %s -> %s", relFrom, relTo), nil
			},
		}, nil

	case "ws_run_command":
		cmdStr := strings.TrimSpace(argStr(args, "command"))
		if cmdStr == "" {
			return nil, errors.New("command is required")
		}
		abs, rel, prot, err := resolveWorkspacePath(wsRoot, argStr(args, "cwd"))
		if err != nil {
			return nil, err
		}
		timeoutSec := argInt(args, "timeout_seconds", 60)
		if timeoutSec < 1 {
			timeoutSec = 1
		} else if timeoutSec > 300 {
			timeoutSec = 300
		}
		plan := &ToolPlan{
			Tool:          tool,
			Summary:       fmt.Sprintf("Run in %s: %s", rel, cmdStr),
			RelPath:       rel,
			Command:       cmdStr,
			Protected:     prot,
			NeedsApproval: approvalMode != "allow_all",
		}
		plan.Execute = func(ctx context.Context) (string, error) {
			return execCommand(ctx, abs, cmdStr, time.Duration(timeoutSec)*time.Second, plan.OnStream)
		}
		return plan, nil

	default:
		return nil, fmt.Errorf("unknown tool: %s", tool)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func execListDir(absDir, relLabel string, maxDepth int) (string, error) {
	var entries []string
	var walk func(cur string, depth int)
	walk = func(cur string, depth int) {
		if depth > maxDepth || len(entries) >= maxListEntries {
			return
		}
		des, err := os.ReadDir(cur)
		if err != nil {
			return
		}
		sort.Slice(des, func(i, j int) bool {
			if des[i].IsDir() != des[j].IsDir() {
				return des[i].IsDir()
			}
			return des[i].Name() < des[j].Name()
		})
		for _, de := range des {
			if len(entries) >= maxListEntries {
				break
			}
			name := de.Name()
			full := filepath.Join(cur, name)
			rel, _ := filepath.Rel(absDir, full)
			relS := filepath.ToSlash(rel)
			if de.IsDir() {
				entries = append(entries, relS+"/")
				if !defaultSkipDirs[name] && depth < maxDepth {
					walk(full, depth+1)
				}
			} else {
				info, err := de.Info()
				if err == nil {
					entries = append(entries, fmt.Sprintf("%s (%d B)", relS, info.Size()))
				} else {
					entries = append(entries, relS)
				}
			}
		}
	}
	walk(absDir, 1)
	if len(entries) == 0 {
		return fmt.Sprintf("(%s is empty)", relLabel), nil
	}
	out := strings.Join(entries, "\n")
	if len(entries) >= maxListEntries {
		out += fmt.Sprintf("\n... (truncated at %d entries)", maxListEntries)
	}
	return out, nil
}

func globToRegex(pat string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '*' {
			if i+1 < len(pat) && pat[i+1] == '*' {
				i++
				if i+1 < len(pat) && pat[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		} else if c == '?' {
			b.WriteString("[^/]")
		} else {
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func execGlob(absDir, pat string) (string, error) {
	re, err := globToRegex(pat)
	if err != nil {
		return "", err
	}
	var matches []string
	_ = filepath.WalkDir(absDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != absDir && defaultSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(absDir, p)
		if err != nil {
			return nil
		}
		relS := filepath.ToSlash(rel)
		if re.MatchString(relS) {
			matches = append(matches, relS)
			if len(matches) >= maxListEntries {
				return fs.SkipAll
			}
		}
		return nil
	})
	if len(matches) == 0 {
		return "(no matching files)", nil
	}
	sort.Strings(matches)
	out := strings.Join(matches, "\n")
	if len(matches) >= maxListEntries {
		out += fmt.Sprintf("\n... (truncated at %d matches)", maxListEntries)
	}
	return out, nil
}

func execGrep(ctx context.Context, absPath, relLabel, query, fileGlob string, useRe, caseSens bool) (string, error) {
	var re *regexp.Regexp
	if useRe {
		expr := query
		if !caseSens {
			expr = "(?i)" + expr
		}
		var err error
		re, err = regexp.Compile(expr)
		if err != nil {
			return "", err
		}
	}
	needle := query
	if !caseSens {
		needle = strings.ToLower(needle)
	}
	var results []string
	scanFile := func(fp, display string) {
		info, err := os.Stat(fp)
		if err != nil || info.IsDir() || info.Size() > maxGrepFileSize {
			return
		}
		if fileGlob != "" {
			ok, _ := path.Match(fileGlob, filepath.Base(fp))
			if !ok {
				return
			}
		}
		raw, err := os.ReadFile(fp)
		if err != nil || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			return
		}
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			matched := false
			if re != nil {
				matched = re.MatchString(line)
			} else if caseSens {
				matched = strings.Contains(line, needle)
			} else {
				matched = strings.Contains(strings.ToLower(line), needle)
			}
			if matched {
				text := strings.TrimRight(line, "\r")
				if len(text) > 300 {
					text = text[:300] + "..."
				}
				results = append(results, fmt.Sprintf("%s:%d: %s", display, idx+1, text))
				if len(results) >= maxGrepMatches {
					return
				}
			}
		}
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		scanFile(absPath, relLabel)
	} else {
		_ = filepath.WalkDir(absPath, func(p string, d fs.DirEntry, err error) error {
			if err != nil || ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				if p != absPath && defaultSkipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(absPath, p)
			relS := filepath.ToSlash(rel)
			if isProtectedRel(relS) {
				return nil
			}
			scanFile(p, relS)
			if len(results) >= maxGrepMatches {
				return fs.SkipAll
			}
			return nil
		})
	}
	if len(results) == 0 {
		return "(no matches)", nil
	}
	out := strings.Join(results, "\n")
	if len(results) >= maxGrepMatches {
		out += fmt.Sprintf("\n... (truncated at %d matches)", maxGrepMatches)
	}
	return out, nil
}

func execReadFile(absPath, relLabel string, startLine, endLine int) (string, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory; use ws_list_dir", relLabel)
	}
	if info.Size() > 5*1024*1024 {
		return "", fmt.Errorf("%s is too large (%d bytes)", relLabel, info.Size())
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", fmt.Errorf("%s appears to be a binary file (%d bytes)", relLabel, len(raw))
	}
	lines := strings.Split(string(raw), "\n")
	total := len(lines)
	if startLine < 1 {
		startLine = 1
	}
	if endLine < startLine {
		endLine = startLine + maxReadLines - 1
	}
	if endLine-startLine+1 > maxReadLines {
		endLine = startLine + maxReadLines - 1
	}
	if startLine > total {
		return fmt.Sprintf("(%s has %d lines; start_line=%d is past EOF)", relLabel, total, startLine), nil
	}
	if endLine > total {
		endLine = total
	}
	var b strings.Builder
	fmt.Fprintf(&b, "File: %s (lines %d-%d of %d)\n", relLabel, startLine, endLine, total)
	for i := startLine; i <= endLine; i++ {
		line := strings.TrimRight(lines[i-1], "\r")
		if b.Len()+len(line)+16 > maxReadBytes {
			fmt.Fprintf(&b, "... (truncated at %d bytes; pass start_line=%d to continue)\n", maxReadBytes, i)
			break
		}
		fmt.Fprintf(&b, "%5d| %s\n", i, line)
	}
	return b.String(), nil
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
	onStream  func(string)
	lastEmit  time.Time
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			l.buf.Write(p)
		} else {
			l.buf.Write(p[:rem])
			l.truncated = true
		}
	} else {
		l.truncated = true
	}
	var snapBytes []byte
	var cb func(string)
	if l.onStream != nil && time.Since(l.lastEmit) >= 250*time.Millisecond {
		l.lastEmit = time.Now()
		snapBytes = append([]byte(nil), l.buf.Bytes()...)
		cb = l.onStream
	}
	l.mu.Unlock()
	if cb != nil {
		snap := decodeCmdOutput(snapBytes)
		if len(snap) > 8000 {
			snap = snap[len(snap)-8000:]
			for len(snap) > 0 && !utf8.RuneStart(snap[0]) {
				snap = snap[1:]
			}
		}
		cb(snap)
	}
	return len(p), nil
}

func (l *limitedBuffer) StringAndTrunc() (string, bool) {
	l.mu.Lock()
	raw := append([]byte(nil), l.buf.Bytes()...)
	trunc := l.truncated
	l.mu.Unlock()
	return decodeCmdOutput(raw), trunc
}

func execCommand(ctx context.Context, cwd, command string, timeout time.Duration, onStream func(string)) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		wrapped := "try { [Console]::InputEncoding = [System.Text.UTF8Encoding]::new($false); [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false) } catch {}; $OutputEncoding = [System.Text.UTF8Encoding]::new($false); try { $null = & chcp.com 65001 2>$null } catch {}; $global:LASTEXITCODE = 0; " + command
		cmd = exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", wrapped)
		cmd.Env = append(os.Environ(), "PYTHONUTF8=1", "PYTHONIOENCODING=utf-8")
	} else {
		cmd = exec.Command("sh", "-c", command)
	}
	cmd.Dir = cwd
	prepareCmdForTreeKill(cmd)
	lb := &limitedBuffer{limit: maxCmdOutBytes, onStream: onStream}
	cmd.Stdout = lb
	cmd.Stderr = lb
	if err := cmd.Start(); err != nil {
		return "", err
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var err error
	var cancelled bool
	select {
	case err = <-waitCh:
	case <-cctx.Done():
		cancelled = true
		killCmdTree(cmd)
		select {
		case err = <-waitCh:
		case <-time.After(3 * time.Second):
		}
	}

	exitCode := 0
	if cancelled {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			exitCode = 124
		} else {
			exitCode = 130
		}
	} else if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			return "", err
		}
	}
	out, trunc := lb.StringAndTrunc()
	if trunc {
		out += fmt.Sprintf("\n... (output truncated at %d bytes)", maxCmdOutBytes)
	}
	if exitCode == 124 {
		out += fmt.Sprintf("\n(command timed out after %s)", timeout)
	} else if exitCode == 130 {
		out += "\n(command cancelled)"
	}
	return fmt.Sprintf("exit_code=%d\n%s", exitCode, out), nil
}

// ListWorkspaceFiles returns up to limit relative paths matching a case-insensitive substring/subsequence query.
func ListWorkspaceFiles(wsRoot, query string, limit int) ([]string, error) {
	if strings.TrimSpace(wsRoot) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 40
	}
	q := strings.ToLower(strings.TrimSpace(query))
	type scored struct {
		path  string
		score int
	}
	var results []scored
	scanned := 0
	_ = filepath.WalkDir(wsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != wsRoot && defaultSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		scanned++
		if scanned > 15000 {
			return fs.SkipAll
		}
		rel, err := filepath.Rel(wsRoot, p)
		if err != nil {
			return nil
		}
		relS := filepath.ToSlash(rel)
		if q == "" {
			results = append(results, scored{relS, len(relS)})
			if len(results) >= limit*2 {
				return fs.SkipAll
			}
			return nil
		}
		low := strings.ToLower(relS)
		base := strings.ToLower(d.Name())
		if idx := strings.Index(base, q); idx >= 0 {
			results = append(results, scored{relS, idx})
		} else if idx := strings.Index(low, q); idx >= 0 {
			results = append(results, scored{relS, 100 + idx})
		} else if isSubsequence(q, low) {
			results = append(results, scored{relS, 500 + len(relS)})
		}
		return nil
	})
	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score < results[j].score
		}
		return results[i].path < results[j].path
	})
	if len(results) > limit {
		results = results[:limit]
	}
	out := make([]string, len(results))
	for i, r := range results {
		out[i] = r.path
	}
	return out, nil
}

func isSubsequence(needle, hay string) bool {
	ni := 0
	for hi := 0; hi < len(hay) && ni < len(needle); hi++ {
		if hay[hi] == needle[ni] {
			ni++
		}
	}
	return ni == len(needle)
}

// simpleUnifiedDiff produces a compact unified diff suitable for the approval card.
func simpleUnifiedDiff(oldText, newText, label string) string {
	if oldText == newText {
		return "(no changes)"
	}
	a := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	b := strings.Split(strings.ReplaceAll(newText, "\r\n", "\n"), "\n")

	// Trim common prefix and suffix to keep LCS tiny even for large files.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	am := a[prefix : len(a)-suffix]
	bm := b[prefix : len(b)-suffix]

	var out strings.Builder
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n", label, label)
	ctxLines := 3
	ctxStart := prefix - ctxLines
	if ctxStart < 0 {
		ctxStart = 0
	}
	ctxEndA := len(a) - suffix + ctxLines
	if ctxEndA > len(a) {
		ctxEndA = len(a)
	}
	ctxEndB := len(b) - suffix + ctxLines
	if ctxEndB > len(b) {
		ctxEndB = len(b)
	}
	fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", ctxStart+1, ctxEndA-ctxStart, ctxStart+1, ctxEndB-ctxStart)
	for i := ctxStart; i < prefix; i++ {
		out.WriteString(" " + a[i] + "\n")
	}

	if len(am)*len(bm) <= 250000 {
		m, n := len(am), len(bm)
		dp := make([]int, (m+1)*(n+1))
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					dp[i*(n+1)+j] = dp[(i+1)*(n+1)+j+1] + 1
				} else if dp[(i+1)*(n+1)+j] >= dp[i*(n+1)+j+1] {
					dp[i*(n+1)+j] = dp[(i+1)*(n+1)+j]
				} else {
					dp[i*(n+1)+j] = dp[i*(n+1)+j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m || j < n {
			if out.Len() > maxDiffBytes {
				out.WriteString("... (diff truncated)\n")
				return out.String()
			}
			if i < m && j < n && am[i] == bm[j] {
				out.WriteString(" " + am[i] + "\n")
				i++
				j++
			} else if i < m && (j == n || dp[(i+1)*(n+1)+j] >= dp[i*(n+1)+j+1]) {
				out.WriteString("-" + am[i] + "\n")
				i++
			} else {
				out.WriteString("+" + bm[j] + "\n")
				j++
			}
		}
	} else {
		for _, l := range am {
			out.WriteString("-" + l + "\n")
			if out.Len() > maxDiffBytes {
				out.WriteString("... (diff truncated)\n")
				return out.String()
			}
		}
		for _, l := range bm {
			out.WriteString("+" + l + "\n")
			if out.Len() > maxDiffBytes {
				out.WriteString("... (diff truncated)\n")
				return out.String()
			}
		}
	}

	for i := len(a) - suffix; i < ctxEndA; i++ {
		if out.Len() > maxDiffBytes {
			out.WriteString("... (diff truncated)\n")
			break
		}
		out.WriteString(" " + a[i] + "\n")
	}
	return out.String()
}
