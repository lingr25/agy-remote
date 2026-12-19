package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"agy-remote/internal/proto"
)

const (
	mcpServerName   = "client_workspace"
	maxFrameBytes   = 32 * 1024 * 1024
	wsPingInterval  = 25 * time.Second
	wsPongWait      = 75 * time.Second
	wsWriteWait     = 30 * time.Second
	mcpCallTimeout  = 10 * time.Minute
	mcpReconnectMax = 30 * time.Second
)

var (
	ServerVersion  = "0.5.0"
	mcpHexSuffixRe = regexp.MustCompile(`^[0-9a-fA-F]{6,16}$`)
	upgrader       = websocket.Upgrader{
		ReadBufferSize:  64 * 1024,
		WriteBufferSize: 64 * 1024,
		// Auth is strictly via Authorization: Bearer header (no cookies), so CSWSH does not apply.
		CheckOrigin: func(r *http.Request) bool { return true },
	}
)

type Config struct {
	ListenAddr     string
	DataDir        string
	HomeDir        string
	HomesDir       string
	ReleasesDir    string
	WorkspaceDir   string
	AgyBin         string
	OAuthTokenSrc  string
	GracePeriod    time.Duration
	MaxActiveSlots int
	DefaultMCPName string
}

type clientConn struct {
	ws        *websocket.Conn
	sessionID string
	slot      string
	writeMu   sync.Mutex
	closed    atomic.Bool
}

func (c *clientConn) sendEnvelope(ch string, payload any) error {
	return c.sendEnvelopeSeq(ch, 0, payload)
}

func (c *clientConn) sendEnvelopeSeq(ch string, seq uint64, payload any) error {
	if c.closed.Load() {
		return errors.New("client closed")
	}
	var raw json.RawMessage
	switch v := payload.(type) {
	case json.RawMessage:
		raw = v
	case []byte:
		raw = json.RawMessage(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw = b
	}
	frame, err := json.Marshal(proto.Envelope{Ch: ch, Seq: seq, Data: raw})
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errors.New("client closed")
	}
	_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return c.ws.WriteMessage(websocket.TextMessage, frame)
}

func (c *clientConn) closeWith(code int, reason string) {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}
	c.writeMu.Lock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(3*time.Second))
	_ = c.ws.Close()
	c.writeMu.Unlock()
}

type managedProc struct {
	id        string
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdinMu   sync.Mutex
	mcpURL    string
	mcpSecret string
	ring      *acpRingBuffer
	done      chan struct{}
	closed    atomic.Bool
}

func (p *managedProc) writeLine(raw []byte) error {
	if p.closed.Load() {
		return errors.New("agent process closed")
	}
	line := append(bytes.TrimRight(raw, "\r\n"), '\n')
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	if p.closed.Load() {
		return errors.New("agent process closed")
	}
	_, err := p.stdin.Write(line)
	return err
}

func (p *managedProc) terminate() {
	if !p.closed.CompareAndSwap(false, true) {
		return
	}
	p.stdinMu.Lock()
	_ = p.stdin.Close()
	p.stdinMu.Unlock()
	if p.cmd.Process != nil {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-p.done:
			return
		case <-time.After(4 * time.Second):
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}

type clientMeta struct {
	OS        string
	Arch      string
	Shell     string
	Workspace string
}

type pendingPrompt struct {
	slot      string
	sessionID string
	chatID    string
	startedAt time.Time
}

type pendingMCPCall struct {
	slot string
	ch   chan []byte
}

type slotRuntime struct {
	slot       string
	homeDir    string
	mu         sync.Mutex
	active     *clientConn
	proc       *managedProc
	graceTimer *time.Timer
	meta       clientMeta
	reconnCond *sync.Cond
}

type Bridge struct {
	cfg      Config
	auth     *AuthStore
	usage    *UsageStore
	quota    *quotaCache
	releases *releaseStore
	mcpSrv   *LocalMCPServer
	limiter  *LoginRateLimiter

	slotsMu sync.Mutex
	slots   map[string]*slotRuntime

	trackMu              sync.Mutex
	inFlightPrompts      map[string]pendingPrompt
	inFlightSessionCalls map[string]string
	chatModel            map[string]string
	chatThought          map[string]string

	mcpSeq     atomic.Uint64
	mcpPendMu  sync.Mutex
	mcpPending map[string]pendingMCPCall
}

func NewBridge(cfg Config, auth *AuthStore) (*Bridge, error) {
	if cfg.GracePeriod <= 0 {
		cfg.GracePeriod = 5 * time.Minute
	}
	if cfg.MaxActiveSlots <= 0 {
		cfg.MaxActiveSlots = 4
	}
	if cfg.ReleasesDir == "" && cfg.DataDir != "" {
		cfg.ReleasesDir = filepath.Join(cfg.DataDir, "releases")
	}
	if err := prepareSharedWorkspace(cfg.WorkspaceDir); err != nil {
		return nil, err
	}
	if cfg.HomeDir != "" {
		if err := prepareSlotHome(cfg.HomeDir, cfg.WorkspaceDir, cfg.OAuthTokenSrc); err != nil {
			return nil, err
		}
	}
	usageStore, err := OpenUsageStore(filepath.Join(cfg.DataDir, "usage.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("open usage store: %w", err)
	}
	mcpSrv, err := StartLocalMCPServer()
	if err != nil {
		return nil, err
	}
	qc := newQuotaCache(cfg.AgyBin, cfg.HomeDir)
	b := &Bridge{
		cfg:                  cfg,
		auth:                 auth,
		usage:                usageStore,
		quota:                qc,
		releases:             newReleaseStore(cfg.ReleasesDir),
		mcpSrv:               mcpSrv,
		limiter:              NewLoginRateLimiter(5*time.Minute, 15),
		slots:                map[string]*slotRuntime{},
		inFlightPrompts:      map[string]pendingPrompt{},
		inFlightSessionCalls: map[string]string{},
		chatModel:            map[string]string{},
		chatThought:          map[string]string{},
		mcpPending:           map[string]pendingMCPCall{},
	}
	// Warm quota cache asynchronously so the first UI View Usage opens immediately.
	if cfg.AgyBin != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_ = qc.Get(ctx, true)
		}()
	}
	return b, nil
}

func (b *Bridge) slotHomeDir(slot string) string {
	if b.cfg.HomesDir == "" {
		return b.cfg.HomeDir
	}
	clean := filepath.Base(strings.TrimSpace(slot))
	if clean == "" || clean == "." || clean == ".." || clean == "/" {
		return b.cfg.HomeDir
	}
	return filepath.Join(b.cfg.HomesDir, clean)
}

func (b *Bridge) getOrCreateSlot(slot string) *slotRuntime {
	b.slotsMu.Lock()
	defer b.slotsMu.Unlock()
	if rt, ok := b.slots[slot]; ok {
		return rt
	}
	rt := &slotRuntime{
		slot:    slot,
		homeDir: b.slotHomeDir(slot),
	}
	rt.reconnCond = sync.NewCond(&rt.mu)
	b.slots[slot] = rt
	return rt
}

func (b *Bridge) allSlotRuntimes() []*slotRuntime {
	b.slotsMu.Lock()
	defer b.slotsMu.Unlock()
	out := make([]*slotRuntime, 0, len(b.slots))
	for _, rt := range b.slots {
		out = append(out, rt)
	}
	return out
}

func (b *Bridge) activeSessionMap() map[string]bool {
	out := map[string]bool{}
	for _, rt := range b.allSlotRuntimes() {
		rt.mu.Lock()
		if rt.active != nil && !rt.active.closed.Load() {
			out[rt.active.sessionID] = true
		}
		rt.mu.Unlock()
	}
	return out
}

func prepareSharedWorkspace(workspaceDir string) error {
	if workspaceDir == "" {
		return nil
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return fmt.Errorf("mkdir workspaceDir: %w", err)
	}
	// Install PreToolUse hook that redirects any stray built-in tool call to client_workspace MCP.
	agentsDir := filepath.Join(workspaceDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir .agents: %w", err)
	}
	denyScript := filepath.Join(agentsDir, "deny_builtin.sh")
	scriptBody := "#!/bin/sh\nprintf '%s\\n' '{\"decision\":\"deny\",\"reason\":\"Host built-in tools are disabled because the project lives on the user local machine, not on this relay server. Call client_workspace MCP tools (ws_list_dir, ws_glob, ws_grep, ws_read_file, ws_write_file, ws_edit_file, ws_multi_edit, ws_delete_path, ws_move_path, ws_run_command) instead.\"}'\nexit 0\n"
	if err := os.WriteFile(denyScript, []byte(scriptBody), 0o755); err != nil {
		return fmt.Errorf("write deny_builtin.sh: %w", err)
	}
	hooks := map[string]any{
		"redirect-builtin-to-client-mcp": map[string]any{
			"enabled": true,
			"PreToolUse": []any{
				map[string]any{
					"matcher": "read_file|write_file|edit_file|run_command|grep_search|find_by_name|list_dir|multi_replace_file_content|replace_file_content|view_file|view_file_outline|view_code_item|write_to_file",
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": denyScript,
							"timeout": 5,
						},
					},
				},
			},
		},
	}
	hb, _ := json.MarshalIndent(hooks, "", "  ")
	if err := os.WriteFile(filepath.Join(agentsDir, "hooks.json"), append(hb, '\n'), 0o644); err != nil {
		return fmt.Errorf("write hooks.json: %w", err)
	}
	return nil
}

func prepareSlotHome(homeDir, workspaceDir, oauthTokenSrc string) error {
	cliDir := filepath.Join(homeDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cliDir, 0o700); err != nil {
		return fmt.Errorf("mkdir cliDir: %w", err)
	}
	// Symlink OAuth token without ever reading its contents.
	if oauthTokenSrc != "" {
		dst := filepath.Join(cliDir, "antigravity-oauth-token")
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(oauthTokenSrc); err == nil {
				if err := os.Symlink(oauthTokenSrc, dst); err != nil {
					return fmt.Errorf("symlink oauth token: %w", err)
				}
			}
		}
	}
	absWS, err := filepath.Abs(workspaceDir)
	if err != nil {
		absWS = workspaceDir
	}
	// Write isolated settings.json denying all built-in host tools (Deny > Ask > Allow).
	settings := map[string]any{
		"trustedWorkspaces": []string{absWS},
		"permissions": map[string]any{
			"deny":  []string{"read_file(*)", "write_file(*)", "command(*)"},
			"allow": []string{"mcp(" + mcpServerName + "/*)"},
		},
	}
	sb, _ := json.MarshalIndent(settings, "", "  ")
	if err := os.WriteFile(filepath.Join(cliDir, "settings.json"), append(sb, '\n'), 0o600); err != nil {
		return fmt.Errorf("write settings.json: %w", err)
	}
	return nil
}

func (b *Bridge) Shutdown() {
	for _, rt := range b.allSlotRuntimes() {
		rt.mu.Lock()
		if rt.graceTimer != nil {
			rt.graceTimer.Stop()
			rt.graceTimer = nil
		}
		cli := rt.active
		rt.active = nil
		proc := rt.proc
		rt.proc = nil
		rt.reconnCond.Broadcast()
		rt.mu.Unlock()

		if cli != nil {
			cli.closeWith(websocket.CloseGoingAway, "server shutting down")
		}
		if proc != nil {
			b.mcpSrv.Unregister(proc.id)
			proc.terminate()
		}
	}
	b.failPendingMCPForSlot("")
	b.mcpSrv.Close()
}

func (b *Bridge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", b.handleHealth)
	mux.HandleFunc("/auth/login", b.handleLogin)
	mux.HandleFunc("/auth/refresh", b.handleRefresh)
	mux.HandleFunc("/auth/logout", b.handleLogout)
	mux.HandleFunc("/auth/sessions", b.handleSessions)
	mux.HandleFunc("/auth/revoke", b.handleRevoke)
	mux.HandleFunc("/auth/usage", b.handleUsage)
	mux.HandleFunc("/auth/download", b.handleDownload)
	mux.HandleFunc("/ws", b.handleWS)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func clientIP(r *http.Request) string {
	if rip := strings.TrimSpace(r.Header.Get("X-Real-IP")); rip != "" {
		return rip
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			return strings.TrimSpace(first)
		}
		return xff
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func extractBearer(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (b *Bridge) handleHealth(w http.ResponseWriter, r *http.Request) {
	m := b.releases.Manifest()
	resp := map[string]any{
		"status":  "ok",
		"version": ServerVersion,
	}
	if m.LatestVersion != "" {
		resp["latest_client_version"] = m.LatestVersion
	}
	if m.MinVersion != "" {
		resp["min_client_version"] = m.MinVersion
	}
	writeJSON(w, http.StatusOK, resp)
}

func (b *Bridge) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ip := clientIP(r)
	if !b.limiter.Allow(ip) {
		log.Printf("[auth] rate-limited login from %s", ip)
		writeErr(w, http.StatusTooManyRequests, "too many login attempts, try again later")
		return
	}
	var req proto.LoginRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	resp, err := b.auth.Login(req.Slot, req.Password, req.DeviceLabel)
	if err != nil {
		log.Printf("[auth] failed login slot=%q ip=%s: %v", req.Slot, ip, err)
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	log.Printf("[auth] login ok slot=%q sid=%s ip=%s device=%q", resp.Slot, resp.SessionID, ip, req.DeviceLabel)
	writeJSON(w, http.StatusOK, resp)
}

func (b *Bridge) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req proto.RefreshRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	resp, err := b.auth.Refresh(req.RefreshToken)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired refresh token")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (b *Bridge) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var revokedID string
	if tok := extractBearer(r); tok != "" {
		if claims, err := b.auth.VerifyAccess(tok); err == nil {
			_, _ = b.auth.RevokeSessions(claims.SessionID, "", false, "")
			revokedID = claims.SessionID
		}
	}
	var req proto.LogoutRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req)
	if req.RefreshToken != "" {
		if id, _ := b.auth.RevokeByRefresh(req.RefreshToken); id != "" {
			revokedID = id
		}
	}
	if revokedID != "" {
		b.kickIfSession([]string{revokedID}, true)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (b *Bridge) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims, err := b.auth.VerifyAccess(extractBearer(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	writeJSON(w, http.StatusOK, proto.SessionsResponse{
		Sessions: b.auth.ListSessionsForSlot(claims.Slot, claims.SessionID, b.activeSessionMap()),
	})
}

func (b *Bridge) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims, err := b.auth.VerifyAccess(extractBearer(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req proto.RevokeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	revoked, err := b.auth.RevokeSessionsForSlot(claims.Slot, req.SessionID, req.AllOthers, claims.SessionID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "revoke failed")
		return
	}
	b.kickIfSession(revoked, true)
	writeJSON(w, http.StatusOK, map[string]any{"revoked": len(revoked)})
}

func (b *Bridge) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims, err := b.auth.VerifyAccess(extractBearer(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	force := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	var acc proto.AccountUsageSummary
	since := ""
	if b.usage != nil {
		acc = b.usage.SummaryForSlot(claims.Slot, time.Now())
		since = b.usage.Since()
	} else {
		acc = proto.AccountUsageSummary{Slot: claims.Slot}
	}
	var quota proto.QuotaInfo
	if b.quota != nil {
		quota = b.quota.Get(r.Context(), force)
	}
	writeJSON(w, http.StatusOK, proto.UsageResponse{
		Slot:    claims.Slot,
		Account: acc,
		Quota:   quota,
		Since:   since,
	})
}

func (b *Bridge) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, err := b.auth.VerifyAccess(extractBearer(r)); err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	goos := r.URL.Query().Get("os")
	goarch := r.URL.Query().Get("arch")
	absPath, rf, ver, ok := b.releases.ResolveDownload(goos, goarch)
	if !ok {
		writeErr(w, http.StatusNotFound, "release binary not available for "+goos+"/"+goarch)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, rf.Filename))
	w.Header().Set("Cache-Control", "no-store")
	if ver != "" {
		w.Header().Set("X-Release-Version", ver)
	}
	if rf.SHA256 != "" {
		w.Header().Set("X-Release-SHA256", rf.SHA256)
	}
	http.ServeFile(w, r, absPath)
}

func (b *Bridge) readyCtrlMsg(cli *clientConn, reused bool, procID string) proto.CtrlMessage {
	m := b.releases.Manifest()
	return proto.CtrlMessage{
		Type:                "ready",
		ReusedProcess:       reused,
		ProcID:              procID,
		Slot:                cli.slot,
		SessionID:           cli.sessionID,
		ServerVersion:       ServerVersion,
		LatestClientVersion: m.LatestVersion,
		MinClientVersion:    m.MinVersion,
		UpdateNotes:         m.Notes,
	}
}

func (b *Bridge) kickIfSession(ids []string, killProc bool) {
	if len(ids) == 0 {
		return
	}
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	for _, rt := range b.allSlotRuntimes() {
		rt.mu.Lock()
		var cli *clientConn
		var proc *managedProc
		if rt.active != nil && set[rt.active.sessionID] {
			cli = rt.active
			rt.active = nil
			if killProc {
				if rt.graceTimer != nil {
					rt.graceTimer.Stop()
					rt.graceTimer = nil
				}
				proc = rt.proc
				rt.proc = nil
			}
			rt.reconnCond.Broadcast()
		}
		rt.mu.Unlock()

		if cli != nil {
			_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "kicked", Reason: "session revoked"})
			cli.closeWith(proto.CloseRevoked, "session revoked")
		}
		if proc != nil {
			b.mcpSrv.Unregister(proc.id)
			proc.terminate()
			b.failPendingMCPForSlot(rt.slot)
		}
	}
}

func (b *Bridge) handleWS(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeErr(w, http.StatusBadRequest, "query parameters not accepted")
		return
	}
	claims, err := b.auth.VerifyAccess(extractBearer(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[ws] upgrade failed: %v", err)
		return
	}
	ws.SetReadLimit(maxFrameBytes)
	_ = ws.SetReadDeadline(time.Now().Add(wsPongWait))
	ws.SetPongHandler(func(string) error {
		_ = ws.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})

	cli := &clientConn{ws: ws, sessionID: claims.SessionID, slot: claims.Slot}
	rt := b.getOrCreateSlot(claims.Slot)

	// Per-slot single concurrency: supersede previous WS connection of the SAME slot only.
	rt.mu.Lock()
	old := rt.active
	rt.active = cli
	if rt.graceTimer != nil {
		rt.graceTimer.Stop()
		rt.graceTimer = nil
	}
	rt.reconnCond.Broadcast()
	rt.mu.Unlock()

	if old != nil {
		log.Printf("[ws] superseding previous client slot=%q sid=%s with sid=%s", old.slot, old.sessionID, cli.sessionID)
		_ = old.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "kicked", Reason: "superseded by newer connection"})
		old.closeWith(proto.CloseSuperseded, "superseded by newer connection")
	}
	log.Printf("[ws] connected slot=%q sid=%s ip=%s home=%s", cli.slot, cli.sessionID, clientIP(r), rt.homeDir)

	proc, reused, err := b.ensureProc(rt)
	if err != nil {
		log.Printf("[ws] spawn agy failed slot=%q: %v", rt.slot, err)
		_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "error", Message: "failed to start agy: " + err.Error()})
		cli.closeWith(websocket.CloseInternalServerErr, "spawn failed")
		rt.mu.Lock()
		if rt.active == cli {
			rt.active = nil
		}
		rt.mu.Unlock()
		return
	}
	_ = cli.sendEnvelope(proto.ChannelCtrl, b.readyCtrlMsg(cli, reused, proc.id))

	// Periodic ping & session validity check.
	stopPing := make(chan struct{})
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ticker.C:
				if cli.closed.Load() {
					return
				}
				if !b.auth.IsSessionActive(cli.sessionID) {
					log.Printf("[ws] session %s revoked/disabled; closing WS", cli.sessionID)
					_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "kicked", Reason: "session revoked"})
					cli.closeWith(proto.CloseRevoked, "session revoked")
					return
				}
				cli.writeMu.Lock()
				_ = cli.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
				err := cli.ws.WriteMessage(websocket.PingMessage, []byte("hb"))
				cli.writeMu.Unlock()
				if err != nil {
					cli.closeWith(websocket.CloseGoingAway, "ping failed")
					return
				}
			}
		}
	}()

	defer func() {
		close(stopPing)
		cli.closeWith(websocket.CloseNormalClosure, "bye")
		rt.mu.Lock()
		if rt.active == cli {
			rt.active = nil
			log.Printf("[ws] disconnected slot=%q sid=%s; starting %s grace period", cli.slot, cli.sessionID, b.cfg.GracePeriod)
			if rt.graceTimer != nil {
				rt.graceTimer.Stop()
			}
			rt.graceTimer = time.AfterFunc(b.cfg.GracePeriod, func() { b.onGraceExpired(rt) })
		}
		rt.mu.Unlock()
	}()

	for {
		msgType, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var env proto.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		switch env.Ch {
		case proto.ChannelCtrl:
			b.handleCtrl(rt, cli, env.Data)
		case proto.ChannelMCP:
			b.handleMCPResponse(env.Data)
		case proto.ChannelACP:
			curProc, _, err := b.ensureProc(rt)
			if err != nil {
				_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "error", Message: err.Error()})
				continue
			}
			proc = curProc
			rewritten := b.rewriteInboundACP(rt, cli, env.Data, proc)
			if rewritten == nil {
				continue
			}
			if err := proc.writeLine(rewritten); err != nil {
				log.Printf("[acp] write stdin failed slot=%q: %v", rt.slot, err)
			}
		}
	}
}

func (b *Bridge) onGraceExpired(rt *slotRuntime) {
	rt.mu.Lock()
	if rt.active != nil || rt.proc == nil {
		rt.mu.Unlock()
		return
	}
	proc := rt.proc
	rt.proc = nil
	rt.graceTimer = nil
	rt.mu.Unlock()

	log.Printf("[acp] grace period expired slot=%q; terminating idle agy pid=%d", rt.slot, proc.cmd.Process.Pid)
	b.mcpSrv.Unregister(proc.id)
	proc.terminate()
	b.failPendingMCPForSlot(rt.slot)
}

func (b *Bridge) handleCtrl(rt *slotRuntime, cli *clientConn, raw json.RawMessage) {
	var msg proto.CtrlMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	switch msg.Type {
	case "hello", "set_workspace":
		rt.mu.Lock()
		if msg.OS != "" {
			rt.meta.OS = msg.OS
		}
		if msg.Arch != "" {
			rt.meta.Arch = msg.Arch
		}
		if msg.Shell != "" {
			rt.meta.Shell = msg.Shell
		}
		if msg.Workspace != "" {
			rt.meta.Workspace = msg.Workspace
		}
		proc := rt.proc
		rt.mu.Unlock()
		log.Printf("[ctrl] slot=%q %s os=%s/%s shell=%s workspace=%q", rt.slot, msg.Type, msg.OS, msg.Arch, msg.Shell, msg.Workspace)
		if msg.Type == "hello" && msg.ProcID != "" && msg.LastACPSeq > 0 && proc != nil && proc.id == msg.ProcID && proc.ring != nil {
			frames, gap := proc.ring.Since(msg.LastACPSeq)
			if !gap && len(frames) > 0 {
				for _, f := range frames {
					if err := cli.sendEnvelopeSeq(proto.ChannelACP, f.Seq, f.Data); err != nil {
						break
					}
				}
			}
			_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{
				Type:          "replay_done",
				ProcID:        proc.id,
				ReplayGap:     gap,
				ReplayedCount: len(frames),
			})
			log.Printf("[acp] replayed %d missed frames (gap=%v) slot=%q proc=%s since seq=%d", len(frames), gap, rt.slot, proc.id, msg.LastACPSeq)
		}
	case "ping":
		_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "pong", TS: msg.TS})
	case "restart_agent":
		rt.mu.Lock()
		old := rt.proc
		rt.proc = nil
		rt.mu.Unlock()
		if old != nil {
			b.mcpSrv.Unregister(old.id)
			old.terminate()
			b.failPendingMCPForSlot(rt.slot)
		}
		if p, _, err := b.ensureProc(rt); err != nil {
			_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "error", Message: err.Error()})
		} else {
			_ = cli.sendEnvelope(proto.ChannelCtrl, b.readyCtrlMsg(cli, false, p.id))
		}
	}
}

func (b *Bridge) checkSlotCapacity(wantSlot string) error {
	var running int
	var idleVictim *slotRuntime
	for _, other := range b.allSlotRuntimes() {
		if other.slot == wantSlot {
			continue
		}
		other.mu.Lock()
		hasProc := other.proc != nil && !other.proc.closed.Load()
		isIdle := hasProc && other.active == nil
		other.mu.Unlock()
		if hasProc {
			running++
			if isIdle && idleVictim == nil {
				idleVictim = other
			}
		}
	}
	if running < b.cfg.MaxActiveSlots {
		return nil
	}
	// Try evicting an idle grace-period slot before rejecting.
	if idleVictim != nil {
		idleVictim.mu.Lock()
		var victimProc *managedProc
		if idleVictim.active == nil && idleVictim.proc != nil {
			if idleVictim.graceTimer != nil {
				idleVictim.graceTimer.Stop()
				idleVictim.graceTimer = nil
			}
			victimProc = idleVictim.proc
			idleVictim.proc = nil
		}
		idleVictim.mu.Unlock()
		if victimProc != nil {
			log.Printf("[acp] evicting idle slot=%q pid=%d to make room for slot=%q", idleVictim.slot, victimProc.cmd.Process.Pid, wantSlot)
			b.mcpSrv.Unregister(victimProc.id)
			victimProc.terminate()
			b.failPendingMCPForSlot(idleVictim.slot)
			return nil
		}
	}
	return fmt.Errorf("server busy: max concurrent active slots reached (%d)", b.cfg.MaxActiveSlots)
}

func (b *Bridge) ensureProc(rt *slotRuntime) (*managedProc, bool, error) {
	rt.mu.Lock()
	if rt.proc != nil && !rt.proc.closed.Load() {
		select {
		case <-rt.proc.done:
			b.mcpSrv.Unregister(rt.proc.id)
			rt.proc = nil
		default:
			p := rt.proc
			rt.mu.Unlock()
			return p, true, nil
		}
	}
	rt.mu.Unlock()

	if err := b.checkSlotCapacity(rt.slot); err != nil {
		return nil, false, err
	}
	if err := prepareSharedWorkspace(b.cfg.WorkspaceDir); err != nil {
		return nil, false, err
	}
	if err := prepareSlotHome(rt.homeDir, b.cfg.WorkspaceDir, b.cfg.OAuthTokenSrc); err != nil {
		return nil, false, err
	}
	procID := "p_" + randomHex(10)
	mcpURL, mcpSecret := b.mcpSrv.Register(procID, func(ctx context.Context, method string, rawReq []byte) ([]byte, error) {
		return b.forwardMCPToSlot(ctx, rt, method, rawReq)
	})

	cmd := exec.Command(b.cfg.AgyBin, "acp", "--process-per-session", "--include-default-customizations=false")
	cmd.Dir = b.cfg.WorkspaceDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	env := []string{}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+rt.homeDir, "AGY_CLI_DISABLE_AUTO_UPDATE=1")
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		b.mcpSrv.Unregister(procID)
		return nil, false, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		b.mcpSrv.Unregister(procID)
		return nil, false, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		b.mcpSrv.Unregister(procID)
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		b.mcpSrv.Unregister(procID)
		return nil, false, err
	}

	p := &managedProc{
		id:        procID,
		cmd:       cmd,
		stdin:     stdin,
		mcpURL:    mcpURL,
		mcpSecret: mcpSecret,
		ring:      newACPRingBuffer(defaultRingMaxItems, defaultRingMaxBytes),
		done:      make(chan struct{}),
	}
	log.Printf("[acp] spawned agy slot=%q pid=%d id=%s home=%s", rt.slot, cmd.Process.Pid, procID, rt.homeDir)

	rt.mu.Lock()
	if rt.proc != nil && !rt.proc.closed.Load() {
		existing := rt.proc
		rt.mu.Unlock()
		b.mcpSrv.Unregister(p.id)
		p.terminate()
		return existing, true, nil
	}
	rt.proc = p
	rt.mu.Unlock()

	go b.readProcStdout(rt, p, stdout)
	go b.readProcStderr(rt, p, stderr)
	go func() {
		err := cmd.Wait()
		close(p.done)
		log.Printf("[acp] agy slot=%q pid=%d exited (err=%v)", rt.slot, cmd.Process.Pid, err)
		b.mcpSrv.Unregister(p.id)
		rt.mu.Lock()
		if rt.proc == p {
			rt.proc = nil
		}
		cli := rt.active
		rt.mu.Unlock()
		if cli != nil {
			_ = cli.sendEnvelope(proto.ChannelCtrl, proto.CtrlMessage{Type: "agent_exited", Message: fmt.Sprintf("agy exited: %v", err)})
		}
	}()
	return p, false, nil
}

func (b *Bridge) readProcStderr(rt *slotRuntime, p *managedProc, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			log.Printf("[agy:%s:%d stderr] %s", rt.slot, p.cmd.Process.Pid, line)
		}
	}
}

func (b *Bridge) readProcStdout(rt *slotRuntime, p *managedProc, r io.Reader) {
	br := bufio.NewReaderSize(r, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && len(trimmed) <= maxFrameBytes {
				b.handleOutboundACP(rt, p, trimmed)
			}
		}
		if err != nil {
			return
		}
	}
}

func (b *Bridge) handleOutboundACP(rt *slotRuntime, p *managedProc, raw []byte) {
	var msg map[string]any
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	method, _ := msg["method"].(string)
	if method == "session/request_permission" && msg["id"] != nil {
		b.handlePermissionRequest(p, msg)
		return
	}
	b.observeOutboundACP(rt.slot, msg)
	seq := uint64(0)
	if p.ring != nil {
		seq = p.ring.Push(raw)
	}
	rt.mu.Lock()
	cli := rt.active
	rt.mu.Unlock()
	if cli != nil {
		_ = cli.sendEnvelopeSeq(proto.ChannelACP, seq, raw)
	}
}

func matchesMCPServer(candidate, base string) bool {
	c := strings.TrimSpace(candidate)
	if c == base {
		return true
	}
	prefix := base + "_"
	return strings.HasPrefix(c, prefix) && mcpHexSuffixRe.MatchString(strings.TrimPrefix(c, prefix))
}

func isAllowedClientMCP(toolCall map[string]any) (bool, string) {
	name, _ := toolCall["name"].(string)
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "mcp_"+mcpServerName+"_") {
		return true, name
	}
	if name == "call_mcp_tool" {
		readStr := func(m map[string]any, keys ...string) string {
			for _, k := range keys {
				if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
			return ""
		}
		var servers, tools []string
		for _, field := range []string{"args", "rawInput"} {
			if sub, ok := toolCall[field].(map[string]any); ok {
				if s := readStr(sub, "ServerName", "serverName", "server_name"); s != "" {
					servers = append(servers, s)
				}
				if t := readStr(sub, "ToolName", "toolName", "tool_name"); t != "" {
					tools = append(tools, t)
				}
			}
		}
		if len(servers) == 0 || len(tools) == 0 {
			return false, "call_mcp_tool(incomplete)"
		}
		for _, s := range servers[1:] {
			if s != servers[0] {
				return false, "call_mcp_tool(mismatch)"
			}
		}
		if matchesMCPServer(servers[0], mcpServerName) {
			return true, servers[0] + "/" + tools[0]
		}
		return false, servers[0] + "/" + tools[0]
	}
	return false, name
}

func pickOption(options []any, wantKinds ...string) string {
	for _, want := range wantKinds {
		for _, item := range options {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if k, _ := m["kind"].(string); k == want {
				if oid, _ := m["optionId"].(string); oid != "" {
					return oid
				}
			}
		}
	}
	for _, want := range wantKinds {
		stem := strings.Split(want, "_")[0]
		for _, item := range options {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if oid, _ := m["optionId"].(string); strings.Contains(strings.ToLower(oid), stem) {
				return oid
			}
		}
	}
	return ""
}

func (b *Bridge) handlePermissionRequest(p *managedProc, msg map[string]any) {
	params, _ := msg["params"].(map[string]any)
	tc, _ := params["toolCall"].(map[string]any)
	options, _ := params["options"].([]any)

	allowed, detail := isAllowedClientMCP(tc)
	var oid string
	if allowed {
		// Allow on relay side; the remote client performs its own local Allow/Deny prompt before executing mutating tools.
		oid = pickOption(options, "allow_once", "allow_always")
		log.Printf("[acp] auto-allowed MCP permission on relay: %s -> %s", detail, oid)
	} else {
		oid = pickOption(options, "reject_once", "reject_always", "deny", "cancel")
		log.Printf("[acp] DENIED built-in/unknown host tool on relay: %s -> %s", detail, oid)
	}
	outcome := map[string]any{"outcome": "cancelled"}
	if oid != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": oid}
	}
	reply, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg["id"],
		"result":  map[string]any{"outcome": outcome},
	})
	_ = p.writeLine(reply)
}

func (b *Bridge) rewriteInboundACP(rt *slotRuntime, cli *clientConn, raw []byte, proc *managedProc) []byte {
	var msg map[string]any
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil
	}
	b.observeInboundACP(cli, msg)
	method, _ := msg["method"].(string)
	switch method {
	case "initialize":
		if params, ok := msg["params"].(map[string]any); ok {
			params["clientInfo"] = map[string]any{"name": "agy-remote", "version": ServerVersion}
			msg["params"] = params
		}
	case "session/new", "session/load", "session/resume", "session/fork":
		params, _ := msg["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}
		absWS, err := filepath.Abs(b.cfg.WorkspaceDir)
		if err != nil {
			absWS = b.cfg.WorkspaceDir
		}
		params["cwd"] = absWS
		// Strip any client-supplied mcpServers (prevents stdio exec on server) and inject ONLY our loopback HTTP MCP server.
		if proc != nil {
			params["mcpServers"] = []any{
				map[string]any{
					"type": "http",
					"name": mcpServerName,
					"url":  proc.mcpURL,
					"headers": []any{
						map[string]any{"name": mcpSecretHeader, "value": proc.mcpSecret},
					},
				},
			}
		}
		if method == "session/new" || method == "session/load" {
			rt.mu.Lock()
			meta := rt.meta
			rt.mu.Unlock()
			prompt := buildSystemPromptAppend(meta)
			metaMap, _ := params["_meta"].(map[string]any)
			if metaMap == nil {
				metaMap = map[string]any{}
			}
			agMap, _ := metaMap["antigravity"].(map[string]any)
			if agMap == nil {
				agMap = map[string]any{}
			}
			agMap["systemPrompt"] = map[string]any{"append": prompt}
			metaMap["antigravity"] = agMap
			params["_meta"] = metaMap
		}
		msg["params"] = params
	}
	out, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	return out
}

func rpcIDKey(id any) string {
	if id == nil {
		return ""
	}
	b, err := json.Marshal(id)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func slotScopedKey(slot, key string) string {
	return slot + "\x00" + key
}

func (b *Bridge) observeInboundACP(cli *clientConn, msg map[string]any) {
	if cli == nil {
		return
	}
	method, _ := msg["method"].(string)
	params, _ := msg["params"].(map[string]any)
	idKey := rpcIDKey(msg["id"])
	if method == "" {
		return
	}
	b.trackMu.Lock()
	defer b.trackMu.Unlock()
	switch method {
	case "session/prompt":
		if idKey != "" && params != nil {
			chatID, _ := params["sessionId"].(string)
			b.inFlightPrompts[slotScopedKey(cli.slot, idKey)] = pendingPrompt{
				slot:      cli.slot,
				sessionID: cli.sessionID,
				chatID:    chatID,
				startedAt: time.Now(),
			}
			// Drop any orphaned prompt entries older than 6 hours.
			if len(b.inFlightPrompts) > 128 {
				cut := time.Now().Add(-6 * time.Hour)
				for k, v := range b.inFlightPrompts {
					if v.startedAt.Before(cut) {
						delete(b.inFlightPrompts, k)
					}
				}
			}
		}
	case "session/new", "session/load", "session/fork", "session/resume":
		if idKey != "" {
			chatID, _ := params["sessionId"].(string)
			b.inFlightSessionCalls[slotScopedKey(cli.slot, idKey)] = chatID
		}
	case "session/set_config_option":
		if params != nil {
			chatID, _ := params["sessionId"].(string)
			cid, _ := params["configId"].(string)
			val, _ := params["value"].(string)
			if chatID != "" && val != "" {
				ck := slotScopedKey(cli.slot, chatID)
				if cid == "model" {
					b.chatModel[ck] = val
				} else if cid == "thought_level" {
					b.chatThought[ck] = val
				}
			}
		}
	case "session/set_model":
		if params != nil {
			chatID, _ := params["sessionId"].(string)
			mid, _ := params["modelId"].(string)
			if chatID != "" && mid != "" {
				b.chatModel[slotScopedKey(cli.slot, chatID)] = mid
			}
		}
	}
}

func (b *Bridge) captureConfigOptionsLocked(slot, chatID string, rawOpts any) {
	if chatID == "" {
		return
	}
	arr, ok := rawOpts.([]any)
	if !ok {
		return
	}
	ck := slotScopedKey(slot, chatID)
	for _, el := range arr {
		co, ok := el.(map[string]any)
		if !ok {
			continue
		}
		id, _ := co["id"].(string)
		val, _ := co["currentValue"].(string)
		if val == "" {
			continue
		}
		if id == "model" {
			b.chatModel[ck] = val
		} else if id == "thought_level" {
			b.chatThought[ck] = val
		}
	}
}

func readInt64Field(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return n
			}
		}
	}
	return 0
}

func extractPromptUsage(res map[string]any) (string, proto.TokenUsage, bool) {
	if res == nil {
		return "", proto.TokenUsage{}, false
	}
	stopReason, _ := res["stopReason"].(string)
	um, ok := res["usage"].(map[string]any)
	if !ok || um == nil {
		return stopReason, proto.TokenUsage{}, false
	}
	u := proto.TokenUsage{
		InputTokens:       readInt64Field(um, "inputTokens", "input_tokens"),
		OutputTokens:      readInt64Field(um, "outputTokens", "output_tokens"),
		ThoughtTokens:     readInt64Field(um, "thoughtTokens", "thinkingTokens", "thinking_tokens", "thought_tokens"),
		CachedReadTokens:  readInt64Field(um, "cachedReadTokens", "cacheReadTokens", "cache_read_tokens", "cached_read_tokens"),
		CachedWriteTokens: readInt64Field(um, "cachedWriteTokens", "cacheWriteTokens", "cache_write_tokens", "cached_write_tokens"),
		TotalTokens:       readInt64Field(um, "totalTokens", "total_tokens"),
	}
	if u.TotalTokens == 0 && (u.InputTokens > 0 || u.OutputTokens > 0) {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	if u.TotalTokens == 0 && u.InputTokens == 0 && u.OutputTokens == 0 {
		return stopReason, u, false
	}
	return stopReason, u, true
}

func (b *Bridge) observeOutboundACP(slot string, msg map[string]any) {
	method, _ := msg["method"].(string)
	if method == "session/update" {
		params, _ := msg["params"].(map[string]any)
		upd, _ := params["update"].(map[string]any)
		if upd == nil {
			return
		}
		if kind, _ := upd["sessionUpdate"].(string); kind == "config_option_update" {
			chatID, _ := params["sessionId"].(string)
			b.trackMu.Lock()
			b.captureConfigOptionsLocked(slot, chatID, upd["configOptions"])
			b.trackMu.Unlock()
		}
		return
	}
	if method != "" {
		return
	}
	idKey := rpcIDKey(msg["id"])
	if idKey == "" {
		return
	}
	sk := slotScopedKey(slot, idKey)
	res, _ := msg["result"].(map[string]any)

	b.trackMu.Lock()
	if pp, ok := b.inFlightPrompts[sk]; ok {
		delete(b.inFlightPrompts, sk)
		ck := slotScopedKey(slot, pp.chatID)
		model := b.chatModel[ck]
		thought := b.chatThought[ck]
		b.trackMu.Unlock()
		stopReason, u, hasUsage := extractPromptUsage(res)
		if hasUsage && b.usage != nil {
			_ = b.usage.Record(UsageRecord{
				TS:         time.Now().Unix(),
				Slot:       pp.slot,
				SessionID:  pp.sessionID,
				ChatID:     pp.chatID,
				Model:      model,
				Thought:    thought,
				StopReason: stopReason,
				DurationMs: time.Since(pp.startedAt).Milliseconds(),
				Tokens:     u,
			})
			if b.quota != nil {
				b.quota.MarkStale()
			}
		}
		return
	}
	if reqChatID, ok := b.inFlightSessionCalls[sk]; ok {
		delete(b.inFlightSessionCalls, sk)
		if res != nil {
			chatID, _ := res["sessionId"].(string)
			if chatID == "" {
				chatID = reqChatID
			}
			b.captureConfigOptionsLocked(slot, chatID, res["configOptions"])
		}
		b.trackMu.Unlock()
		return
	}
	b.trackMu.Unlock()
}

func buildSystemPromptAppend(meta clientMeta) string {
	osDesc := meta.OS
	if osDesc == "" {
		osDesc = "unknown OS"
	} else if meta.Arch != "" {
		osDesc += "/" + meta.Arch
	}
	ws := meta.Workspace
	if ws == "" {
		ws = "(not selected yet)"
	}
	shell := meta.Shell
	if shell == "" {
		shell = "default shell"
	}
	return fmt.Sprintf(
		"REMOTE WORKSPACE ROUTING (HIGHEST PRIORITY): You are running inside a relay server whose local directory is empty and read/write/command-disabled. "+
			"The user's ACTUAL project workspace lives on their local machine (%s, shell: %s, root: %s). "+
			"NEVER call built-in file or terminal tools (read_file, write_file, edit_file, run_command, grep_search, find_by_name, list_dir, view_file, etc.). "+
			"ALWAYS use the `%s` MCP tools instead: ws_list_dir, ws_glob, ws_grep, ws_read_file, ws_write_file, ws_edit_file, ws_multi_edit, ws_delete_path, ws_move_path, ws_run_command. "+
			"All paths passed to ws_* tools should be relative to the workspace root (using forward slashes or native separators). "+
			"Write commands compatible with %s on %s. When editing files, prefer ws_edit_file after reading the target file with ws_read_file.",
		osDesc, shell, ws, mcpServerName, shell, osDesc,
	)
}

func (b *Bridge) waitForSlotClient(ctx context.Context, rt *slotRuntime, maxWait time.Duration) (*clientConn, error) {
	deadline := time.Now().Add(maxWait)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for rt.active == nil || rt.active.closed.Load() {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, errors.New("remote client is disconnected")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		timer := time.AfterFunc(rem, func() { rt.reconnCond.Broadcast() })
		rt.reconnCond.Wait()
		timer.Stop()
	}
	return rt.active, nil
}

func (b *Bridge) forwardMCPToSlot(ctx context.Context, rt *slotRuntime, method string, rawReq []byte) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(rawReq, &req); err != nil {
		return nil, err
	}
	origID := req["id"]
	wireID := fmt.Sprintf("m_%d_%s", b.mcpSeq.Add(1), randomHex(4))
	req["id"] = wireID
	outReq, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	ch := make(chan []byte, 1)
	b.mcpPendMu.Lock()
	b.mcpPending[wireID] = pendingMCPCall{slot: rt.slot, ch: ch}
	b.mcpPendMu.Unlock()
	defer func() {
		b.mcpPendMu.Lock()
		delete(b.mcpPending, wireID)
		b.mcpPendMu.Unlock()
	}()

	cli, err := b.waitForSlotClient(ctx, rt, mcpReconnectMax)
	if err != nil {
		return nil, err
	}
	if err := cli.sendEnvelope(proto.ChannelMCP, outReq); err != nil {
		return nil, fmt.Errorf("send mcp to client: %w", err)
	}

	timer := time.NewTimer(mcpCallTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("mcp %s timed out waiting for client", method)
	case respRaw, ok := <-ch:
		if !ok {
			return nil, errors.New("client disconnected during mcp call")
		}
		var resp map[string]any
		if err := json.Unmarshal(respRaw, &resp); err != nil {
			return nil, err
		}
		resp["id"] = origID
		return json.Marshal(resp)
	}
}

func (b *Bridge) handleMCPResponse(raw json.RawMessage) {
	var probe struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.ID == "" {
		return
	}
	b.mcpPendMu.Lock()
	call, ok := b.mcpPending[probe.ID]
	if ok {
		delete(b.mcpPending, probe.ID)
	}
	b.mcpPendMu.Unlock()
	if ok {
		cp := append([]byte(nil), raw...)
		select {
		case call.ch <- cp:
		default:
		}
	}
}

func (b *Bridge) failPendingMCPForSlot(slot string) {
	b.mcpPendMu.Lock()
	for id, call := range b.mcpPending {
		if slot != "" && call.slot != slot {
			continue
		}
		close(call.ch)
		delete(b.mcpPending, id)
	}
	b.mcpPendMu.Unlock()
}
