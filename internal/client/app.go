package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"agy-remote/internal/client/ui"
	"agy-remote/internal/proto"
)

var (
	ClientVersion    = "0.5.0"
	DefaultServerURL = ""
)

const (
	localCookieName = "agy_local_auth"
	currentCfgVer   = 1
)

type QueuedPrompt struct {
	ID     string        `json:"id"`
	Text   string        `json:"text"`
	Images []PromptImage `json:"images,omitempty"`
}

func compareSemver(a, b string) int {
	parse := func(v string) [3]int {
		v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
		if i := strings.IndexAny(v, "-+"); i >= 0 {
			v = v[:i]
		}
		parts := strings.Split(v, ".")
		var out [3]int
		for i := 0; i < 3 && i < len(parts); i++ {
			out[i], _ = strconv.Atoi(parts[i])
		}
		return out
	}
	pa, pb := parse(a), parse(b)
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

type PersistedState struct {
	ConfigVersion       int               `json:"config_version,omitempty"`
	ServerURL           string            `json:"server_url"`
	Slot                string            `json:"slot,omitempty"`
	SessionID           string            `json:"session_id,omitempty"`
	RefreshToken        string            `json:"refresh_token,omitempty"`
	RememberMe          bool              `json:"remember_me"`
	Workspace           string            `json:"workspace,omitempty"`
	RecentWorkspaces    []string          `json:"recent_workspaces,omitempty"`
	ChatWorkspaces      map[string]string `json:"chat_workspaces,omitempty"`
	ChatTitles          map[string]string `json:"chat_titles,omitempty"`
	HiddenChats         map[string]bool   `json:"hidden_chats,omitempty"`
	CachedConfigOptions []ConfigOption    `json:"cached_config_options,omitempty"`
	PreferredModel      string            `json:"preferred_model,omitempty"`
	PreferredThought    string            `json:"preferred_thought,omitempty"`
	ApprovalMode        string            `json:"approval_mode,omitempty"` // allow_all | allow_edits | ask_writes | ask_all
}

type ConfigChoice struct {
	Value string `json:"value"`
	Name  string `json:"name"`
	Group string `json:"group,omitempty"`
}

type ConfigOption struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Category     string         `json:"category,omitempty"`
	CurrentValue string         `json:"current_value"`
	Choices      []ConfigChoice `json:"choices"`
	LegacyMode   bool           `json:"legacy_mode,omitempty"`
	LegacyModel  bool           `json:"legacy_model,omitempty"`
}

type ChatSummary struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Workspace string `json:"workspace,omitempty"`
}

type PromptImage struct {
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mime_type"`
	Data     string `json:"data"` // base64 without data: prefix
}

type ChatItem struct {
	ID          string        `json:"id"`
	Kind        string        `json:"kind"` // user | thought | assistant | tool | local_tool | plan | error
	Text        string        `json:"text,omitempty"`
	Images      []PromptImage `json:"images,omitempty"`
	Name        string        `json:"name,omitempty"`
	Title       string        `json:"title,omitempty"`
	Status      string        `json:"status,omitempty"`
	Input       string        `json:"input,omitempty"`
	Output      string        `json:"output,omitempty"`
	Path        string        `json:"path,omitempty"`
	Command     string        `json:"command,omitempty"`
	Diff        string        `json:"diff,omitempty"`
	Protected   bool          `json:"protected,omitempty"`
	Entries     any           `json:"entries,omitempty"`
	StartedAtMs int64         `json:"started_at_ms,omitempty"`
	DurationSec int           `json:"duration_sec,omitempty"`
	Replayed    bool          `json:"replayed,omitempty"`
}

type SlashCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputHint   string `json:"input_hint,omitempty"`
}

type PendingApproval struct {
	ID        string `json:"id"`
	Tool      string `json:"tool"`
	Summary   string `json:"summary"`
	Path      string `json:"path,omitempty"`
	Command   string `json:"command,omitempty"`
	Diff      string `json:"diff,omitempty"`
	Protected bool   `json:"protected,omitempty"`
	ch        chan bool
}

type PendingElicit struct {
	ID        string          `json:"id"`
	RPCID     json.RawMessage `json:"-"`
	SessionID string          `json:"session_id,omitempty"`
	Message   string          `json:"message"`
	Schema    any             `json:"schema,omitempty"`
}

type StateSnapshot struct {
	Version       string            `json:"version"`
	OS            string            `json:"os"`
	Arch          string            `json:"arch"`
	Shell         string            `json:"shell"`
	ServerURL     string            `json:"server_url"`
	LoggedIn      bool              `json:"logged_in"`
	Slot          string            `json:"slot"`
	AuthSessionID string            `json:"auth_session_id"`
	RememberMe    bool              `json:"remember_me"`
	ConnState     string            `json:"conn_state"` // offline | connecting | connected | reconnecting | kicked
	ConnDetail    string            `json:"conn_detail,omitempty"`
	AgentInfo     string            `json:"agent_info,omitempty"`
	Workspace        string            `json:"workspace"`
	RecentWorkspaces []string          `json:"recent_workspaces"`
	ApprovalMode     string            `json:"approval_mode"`
	Chats             []ChatSummary     `json:"chats"`
	HiddenCount       int               `json:"hidden_count"`
	CurrentChatID     string            `json:"current_chat_id"`
	CurrentTitle      string            `json:"current_title"`
	ConfigOptions     []ConfigOption    `json:"config_options"`
	AvailableCommands []SlashCommand    `json:"available_commands"`
	ContextUsed         int64             `json:"context_used"`
	ContextSize         int64             `json:"context_size"`
	ServerVersion       string            `json:"server_version,omitempty"`
	LatestClientVersion string            `json:"latest_client_version,omitempty"`
	MinClientVersion    string            `json:"min_client_version,omitempty"`
	UpdateNotes         string            `json:"update_notes,omitempty"`
	UpdateAvailable     bool              `json:"update_available"`
	UpdateRequired      bool              `json:"update_required"`
	Busy                bool              `json:"busy"`
	ActiveTurns         int               `json:"active_turns"`
	QueuedPrompts       []QueuedPrompt    `json:"queued_prompts"`
	Items               []ChatItem        `json:"items"`
	Approvals     []PendingApproval `json:"approvals"`
	Elicits       []PendingElicit   `json:"elicits"`
}

type rpcResult struct {
	Result json.RawMessage
	Err    string
}

type pendingRPC struct {
	method string
	procID string
	ch     chan rpcResult
}

type App struct {
	statePath   string
	launchToken string
	cookieVal   string
	httpClient  *http.Client
	listenPort  int

	mu            sync.Mutex
	saved         PersistedState
	accessToken   string
	accessExp     time.Time
	refreshToken  string // always in RAM when logged in; only persisted if RememberMe
	connState     string
	connDetail    string
	agentInfo     string
	acpReady          bool
	replaying         bool
	procID            string
	lastACPSeq        uint64
	chats             []ChatSummary
	currentChatID     string
	currentTitle      string
	configOptions     []ConfigOption
	availableCommands []SlashCommand
	contextUsed         int64
	contextSize         int64
	serverVersion       string
	latestClientVersion string
	minClientVersion    string
	updateNotes         string
	activeTurns         int
	turnCancelled       bool
	queuedPrompts       []QueuedPrompt
	items               []ChatItem
	approvals         map[string]*PendingApproval
	elicits           map[string]*PendingElicit
	turnCtx           context.Context
	turnCancel        context.CancelFunc

	emitMu    sync.Mutex
	emitTimer *time.Timer

	wsMu      sync.Mutex
	wsConn    *websocket.Conn
	wsWriteMu sync.Mutex
	wsCancel  context.CancelFunc

	rpcSeq     atomic.Uint64
	rpcPendMu  sync.Mutex
	rpcPending map[string]pendingRPC

	itemSeq atomic.Uint64

	sseMu   sync.Mutex
	sseSubs map[chan []byte]struct{}

	ctx    context.Context
	cancel context.CancelFunc
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func NewApp(dataDir string) (*App, error) {
	var err error
	dataDir, err = ResolveDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &App{
		statePath:   filepath.Join(dataDir, "state.json"),
		launchToken: randomHex(24),
		cookieVal:   randomHex(24),
		httpClient:  &http.Client{Timeout: 20 * time.Second},
		connState:   "offline",
		approvals:   map[string]*PendingApproval{},
		elicits:     map[string]*PendingElicit{},
		rpcPending:  map[string]pendingRPC{},
		sseSubs:     map[chan []byte]struct{}{},
		ctx:         ctx,
		cancel:      cancel,
	}
	a.saved = PersistedState{
		ConfigVersion:  currentCfgVer,
		ServerURL:      DefaultServerURL,
		RememberMe:     true,
		ApprovalMode:   "ask_writes",
		ChatWorkspaces: map[string]string{},
		ChatTitles:     map[string]string{},
		HiddenChats:    map[string]bool{},
	}
	if raw, err := os.ReadFile(a.statePath); err == nil {
		var st PersistedState
		if json.Unmarshal(raw, &st) == nil {
			if st.ServerURL != "" {
				a.saved.ServerURL = strings.TrimRight(st.ServerURL, "/")
			}
			a.saved.Slot = st.Slot
			a.saved.SessionID = st.SessionID
			a.saved.RefreshToken = st.RefreshToken
			a.saved.RememberMe = st.RememberMe
			a.saved.Workspace = st.Workspace
			a.saved.RecentWorkspaces = st.RecentWorkspaces
			if st.ChatWorkspaces != nil {
				a.saved.ChatWorkspaces = st.ChatWorkspaces
			}
			if st.ChatTitles != nil {
				a.saved.ChatTitles = st.ChatTitles
			}
			if st.HiddenChats != nil {
				a.saved.HiddenChats = st.HiddenChats
			}
			a.saved.CachedConfigOptions = st.CachedConfigOptions
			a.saved.PreferredModel = st.PreferredModel
			a.saved.PreferredThought = st.PreferredThought
			if len(st.CachedConfigOptions) > 0 {
				a.configOptions = a.applyPreferredToOptionsLocked(st.CachedConfigOptions)
			}
			if isValidApprovalMode(st.ApprovalMode) {
				a.saved.ApprovalMode = st.ApprovalMode
			}
			if st.RefreshToken != "" {
				a.refreshToken = st.RefreshToken
			}
			if a.saved.Workspace != "" {
				a.addRecentWorkspaceLocked(a.saved.Workspace)
			}
		}
	}
	return a, nil
}

func isValidApprovalMode(m string) bool {
	return m == "allow_all" || m == "allow_edits" || m == "ask_writes" || m == "ask_all"
}

func (a *App) addRecentWorkspaceLocked(abs string) {
	if abs == "" {
		return
	}
	next := make([]string, 0, len(a.saved.RecentWorkspaces)+1)
	next = append(next, abs)
	for _, w := range a.saved.RecentWorkspaces {
		if w != "" && w != abs {
			next = append(next, w)
			if len(next) >= 16 {
				break
			}
		}
	}
	a.saved.RecentWorkspaces = next
}

func (a *App) saveLocked() {
	cp := a.saved
	if !cp.RememberMe {
		cp.RefreshToken = ""
	}
	b, _ := json.MarshalIndent(cp, "", "  ")
	tmp := a.statePath + ".tmp." + randomHex(4)
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, a.statePath)
	}
}

func (a *App) Start(port int, openBrowser bool) (string, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	a.listenPort = ln.Addr().(*net.TCPAddr).Port
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleIndex)
	mux.HandleFunc("/api/ping", a.handlePing)
	vendorSrv := http.FileServer(http.FS(ui.VendorFS))
	mux.HandleFunc("/vendor/", a.withAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		vendorSrv.ServeHTTP(w, r)
	}))
	mux.HandleFunc("/api/state", a.withAuth(a.handleState))
	mux.HandleFunc("/api/events", a.withAuth(a.handleEvents))
	mux.HandleFunc("/api/login", a.withAuth(a.handleLogin))
	mux.HandleFunc("/api/logout", a.withAuth(a.handleLogout))
	mux.HandleFunc("/api/reconnect", a.withAuth(a.handleReconnect))
	mux.HandleFunc("/api/sessions/auth", a.withAuth(a.handleAuthSessions))
	mux.HandleFunc("/api/sessions/auth/revoke", a.withAuth(a.handleAuthRevoke))
	mux.HandleFunc("/api/usage", a.withAuth(a.handleUsage))
	mux.HandleFunc("/api/update/download", a.withAuth(a.handleUpdateDownload))
	mux.HandleFunc("/api/workspace", a.withAuth(a.handleWorkspace))
	mux.HandleFunc("/api/workspace/remove", a.withAuth(a.handleWorkspaceRemove))
	mux.HandleFunc("/api/fs/browse", a.withAuth(a.handleBrowse))
	mux.HandleFunc("/api/fs/tree", a.withAuth(a.handleFSTree))
	mux.HandleFunc("/api/fs/read", a.withAuth(a.handleFSRead))
	mux.HandleFunc("/api/fs/write", a.withAuth(a.handleFSWrite))
	mux.HandleFunc("/api/fs/files", a.withAuth(a.handleFSFiles))
	mux.HandleFunc("/api/git/status", a.withAuth(a.handleGitStatus))
	mux.HandleFunc("/api/git/diff", a.withAuth(a.handleGitDiff))
	mux.HandleFunc("/api/agent/restart", a.withAuth(a.handleAgentRestart))
	mux.HandleFunc("/api/settings", a.withAuth(a.handleSettings))
	mux.HandleFunc("/api/chats", a.withAuth(a.handleChats))
	mux.HandleFunc("/api/chats/draft", a.withAuth(a.handleChatDraft))
	mux.HandleFunc("/api/chats/new", a.withAuth(a.handleChatNew))
	mux.HandleFunc("/api/chats/load", a.withAuth(a.handleChatLoad))
	mux.HandleFunc("/api/chats/rename", a.withAuth(a.handleChatRename))
	mux.HandleFunc("/api/chats/fork", a.withAuth(a.handleChatFork))
	mux.HandleFunc("/api/chats/hide", a.withAuth(a.handleChatHide))
	mux.HandleFunc("/api/chats/unhide_all", a.withAuth(a.handleChatUnhideAll))
	mux.HandleFunc("/api/chats/prompt", a.withAuth(a.handleChatPrompt))
	mux.HandleFunc("/api/chats/queue/remove", a.withAuth(a.handleQueueRemove))
	mux.HandleFunc("/api/chats/queue/send_now", a.withAuth(a.handleQueueSendNow))
	mux.HandleFunc("/api/chats/cancel", a.withAuth(a.handleChatCancel))
	mux.HandleFunc("/api/chats/config", a.withAuth(a.handleChatConfig))
	mux.HandleFunc("/api/approval/reply", a.withAuth(a.handleApprovalReply))
	mux.HandleFunc("/api/elicit/reply", a.withAuth(a.handleElicitReply))

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[ui] serve error: %v", err)
		}
	}()
	go func() {
		<-a.ctx.Done()
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(cctx)
	}()

	// If a saved refresh token exists, start connecting immediately.
	a.mu.Lock()
	hasRT := a.refreshToken != ""
	a.mu.Unlock()
	if hasRT {
		a.startWSLoop()
	}

	launchURL := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", a.listenPort, a.launchToken)
	a.writeInstanceFile(launchURL)
	if openBrowser {
		go openURL(launchURL)
	}
	return launchURL, nil
}

func (a *App) Close() {
	a.removeInstanceFile()
	a.stopWSLoop()
	a.cancel()
}

func (a *App) DataDir() string {
	return filepath.Dir(a.statePath)
}

func OpenURL(u string) {
	openURL(u)
}

func openURL(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

// --- Local auth guard ---

func (a *App) isCookieValid(r *http.Request) bool {
	c, err := r.Cookie(localCookieName)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(a.cookieVal)) == 1
}

func (a *App) isOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	want1 := fmt.Sprintf("http://127.0.0.1:%d", a.listenPort)
	want2 := fmt.Sprintf("http://localhost:%d", a.listenPort)
	return origin == want1 || origin == want2
}

func (a *App) handlePing(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("t")
	if (tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(a.launchToken)) != 1) && !a.isCookieValid(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusForbidden)
		return
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"pid":     os.Getpid(),
		"version": ClientVersion,
	})
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if tok := r.URL.Query().Get("t"); tok != "" {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(a.launchToken)) == 1 {
			http.SetCookie(w, &http.Cookie{
				Name:     localCookieName,
				Value:    a.cookieVal,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		http.Error(w, "invalid launch token", http.StatusForbidden)
		return
	}
	if !a.isCookieValid(r) {
		http.Error(w, "unauthorized — open the launch URL printed by agy-remote", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	_, _ = w.Write(ui.IndexHTML)
}

func (a *App) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.isCookieValid(r) || !a.isOriginAllowed(r) {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// --- SSE fan-out ---

func (a *App) emit(event string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	frame := []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", event, b))
	a.sseMu.Lock()
	for ch := range a.sseSubs {
		select {
		case ch <- frame:
		default:
		}
	}
	a.sseMu.Unlock()
}

func (a *App) emitState() {
	a.emitMu.Lock()
	if a.emitTimer != nil {
		a.emitTimer.Stop()
		a.emitTimer = nil
	}
	a.emitMu.Unlock()
	a.emit("state", a.snapshot())
}

func (a *App) emitStateThrottled() {
	a.emitMu.Lock()
	if a.emitTimer == nil {
		a.emitTimer = time.AfterFunc(55*time.Millisecond, func() {
			a.emitMu.Lock()
			a.emitTimer = nil
			a.emitMu.Unlock()
			a.emit("state", a.snapshot())
		})
	}
	a.emitMu.Unlock()
}

func (a *App) emitToast(msg, level string) {
	a.emit("toast", map[string]string{"message": msg, "level": level})
}

func (a *App) snapshot() StateSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	apps := make([]PendingApproval, 0, len(a.approvals))
	for _, p := range a.approvals {
		cp := *p
		cp.ch = nil
		apps = append(apps, cp)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })

	els := make([]PendingElicit, 0, len(a.elicits))
	for _, e := range a.elicits {
		els = append(els, *e)
	}
	sort.Slice(els, func(i, j int) bool { return els[i].ID < els[j].ID })

	items := append([]ChatItem(nil), a.items...)
	chats := make([]ChatSummary, 0, len(a.chats))
	for _, c := range a.chats {
		if a.saved.HiddenChats != nil && a.saved.HiddenChats[c.SessionID] {
			continue
		}
		if a.saved.ChatTitles != nil {
			if ov := a.saved.ChatTitles[c.SessionID]; ov != "" {
				c.Title = ov
			}
		}
		if c.Workspace == "" && a.saved.ChatWorkspaces != nil {
			c.Workspace = a.saved.ChatWorkspaces[c.SessionID]
		}
		chats = append(chats, c)
	}
	recent := append([]string(nil), a.saved.RecentWorkspaces...)
	opts := append([]ConfigOption(nil), a.configOptions...)
	cmds := append([]SlashCommand(nil), a.availableCommands...)
	curTitle := a.currentTitle
	if a.currentChatID != "" && a.saved.ChatTitles != nil {
		if ov := a.saved.ChatTitles[a.currentChatID]; ov != "" {
			curTitle = ov
		}
	}
	queued := append([]QueuedPrompt(nil), a.queuedPrompts...)
	updAvail := a.latestClientVersion != "" && compareSemver(ClientVersion, a.latestClientVersion) < 0
	updReq := a.minClientVersion != "" && compareSemver(ClientVersion, a.minClientVersion) < 0
	return StateSnapshot{
		Version:             ClientVersion,
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		Shell:               defaultShellName(),
		ServerURL:           a.saved.ServerURL,
		LoggedIn:            a.refreshToken != "" || a.accessToken != "",
		Slot:                a.saved.Slot,
		AuthSessionID:       a.saved.SessionID,
		RememberMe:          a.saved.RememberMe,
		ConnState:           a.connState,
		ConnDetail:          a.connDetail,
		AgentInfo:           a.agentInfo,
		Workspace:           a.saved.Workspace,
		RecentWorkspaces:    recent,
		ApprovalMode:        a.saved.ApprovalMode,
		Chats:               chats,
		HiddenCount:         len(a.saved.HiddenChats),
		CurrentChatID:       a.currentChatID,
		CurrentTitle:        curTitle,
		ConfigOptions:       opts,
		AvailableCommands:   cmds,
		ContextUsed:         a.contextUsed,
		ContextSize:         a.contextSize,
		ServerVersion:       a.serverVersion,
		LatestClientVersion: a.latestClientVersion,
		MinClientVersion:    a.minClientVersion,
		UpdateNotes:         a.updateNotes,
		UpdateAvailable:     updAvail,
		UpdateRequired:      updReq,
		Busy:                a.activeTurns > 0,
		ActiveTurns:         a.activeTurns,
		QueuedPrompts:       queued,
		Items:               items,
		Approvals:           apps,
		Elicits:             els,
	}
}

// --- Remote auth calls ---

func (a *App) postJSON(endpoint string, body any, bearer string) (int, []byte, error) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(a.ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	return resp.StatusCode, out, err
}

func (a *App) getJSON(endpoint, bearer string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(a.ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	return resp.StatusCode, out, err
}

func (a *App) ensureAccessToken() (string, error) {
	a.mu.Lock()
	if a.accessToken != "" && time.Now().Add(2*time.Minute).Before(a.accessExp) {
		tok := a.accessToken
		a.mu.Unlock()
		return tok, nil
	}
	rt := a.refreshToken
	srv := a.saved.ServerURL
	a.mu.Unlock()
	if rt == "" {
		return "", errors.New("not logged in")
	}
	code, out, err := a.postJSON(srv+"/auth/refresh", proto.RefreshRequest{RefreshToken: rt}, "")
	if err != nil {
		return "", err
	}
	if code == http.StatusUnauthorized {
		a.clearAuthLocked(true, "session expired or revoked")
		a.emitState()
		return "", errors.New("session expired or revoked")
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("refresh failed (HTTP %d): %s", code, string(out))
	}
	var ar proto.AuthResponse
	if err := json.Unmarshal(out, &ar); err != nil {
		return "", err
	}
	a.mu.Lock()
	a.accessToken = ar.AccessToken
	a.accessExp = time.Now().Add(time.Duration(ar.ExpiresIn) * time.Second)
	a.refreshToken = ar.RefreshToken
	a.saved.Slot = ar.Slot
	a.saved.SessionID = ar.SessionID
	if a.saved.RememberMe {
		a.saved.RefreshToken = ar.RefreshToken
	}
	a.saveLocked()
	a.mu.Unlock()
	return ar.AccessToken, nil
}

func (a *App) effectiveApprovalModeLocked() string {
	return a.saved.ApprovalMode
}

func (a *App) clearAuthLocked(persist bool, detail string) {
	a.mu.Lock()
	a.accessToken = ""
	a.accessExp = time.Time{}
	a.refreshToken = ""
	a.saved.RefreshToken = ""
	a.saved.SessionID = ""
	a.connState = "offline"
	a.connDetail = detail
	a.acpReady = false
	a.procID = ""
	a.lastACPSeq = 0
	a.availableCommands = nil
	a.activeTurns = 0
	a.queuedPrompts = nil
	a.serverVersion = ""
	a.latestClientVersion = ""
	a.minClientVersion = ""
	a.updateNotes = ""
	a.chats = nil
	a.currentChatID = ""
	a.currentTitle = ""
	a.items = nil
	a.configOptions = nil
	if persist {
		a.saveLocked()
	}
	a.mu.Unlock()
}

// --- WebSocket connection loop ---

func (a *App) startWSLoop() {
	a.stopWSLoop()
	wctx, wcancel := context.WithCancel(a.ctx)
	a.wsMu.Lock()
	a.wsCancel = wcancel
	a.wsMu.Unlock()
	go a.wsLoop(wctx)
}

func (a *App) stopWSLoop() {
	a.wsMu.Lock()
	if a.wsCancel != nil {
		a.wsCancel()
		a.wsCancel = nil
	}
	conn := a.wsConn
	a.wsConn = nil
	a.wsMu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	a.failAllPendingRPC("disconnected")
}

func toWSURL(httpURL string) (string, error) {
	u, err := url.Parse(strings.TrimRight(httpURL, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported scheme: %s", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"
	u.RawQuery = ""
	return u.String(), nil
}

func (a *App) wsLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		if a.refreshToken == "" && a.accessToken == "" {
			a.connState = "offline"
			a.mu.Unlock()
			a.emitState()
			return
		}
		if a.connState != "reconnecting" {
			a.connState = "connecting"
		}
		a.connDetail = ""
		srv := a.saved.ServerURL
		a.mu.Unlock()
		a.emitState()

		tok, err := a.ensureAccessToken()
		if err != nil {
			log.Printf("[ws] auth error: %v", err)
			if strings.Contains(err.Error(), "expired") || strings.Contains(err.Error(), "revoked") || strings.Contains(err.Error(), "not logged in") {
				return
			}
			a.setConnState("reconnecting", err.Error())
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 15*time.Second)
			continue
		}

		wsURL, err := toWSURL(srv)
		if err != nil {
			a.setConnState("offline", err.Error())
			return
		}
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer "+tok)
		dialer := websocket.Dialer{
			HandshakeTimeout: 20 * time.Second,
			Proxy:            http.ProxyFromEnvironment,
		}
		conn, resp, err := dialer.DialContext(ctx, wsURL, hdr)
		if err != nil {
			detail := err.Error()
			if resp != nil {
				detail = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, detail)
				if resp.StatusCode == http.StatusUnauthorized {
					// Force refresh next attempt
					a.mu.Lock()
					a.accessToken = ""
					a.mu.Unlock()
				}
			}
			log.Printf("[ws] dial failed: %s", detail)
			a.setConnState("reconnecting", detail)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 15*time.Second)
			continue
		}

		backoff = time.Second
		conn.SetReadLimit(32 * 1024 * 1024)
		a.wsMu.Lock()
		a.wsConn = conn
		a.wsMu.Unlock()

		// Send hello with OS/shell/workspace + last ACP sequence for seamless grace-period replay.
		a.mu.Lock()
		wsPath := a.saved.Workspace
		procID := a.procID
		lastSeq := a.lastACPSeq
		a.mu.Unlock()
		_ = a.sendWS(proto.ChannelCtrl, proto.CtrlMessage{
			Type:          "hello",
			OS:            runtime.GOOS,
			Arch:          runtime.GOARCH,
			Shell:         defaultShellName(),
			Workspace:     wsPath,
			ProcID:        procID,
			LastACPSeq:    lastSeq,
			ClientVersion: ClientVersion,
		})

		stopAuto := a.readWS(ctx, conn)
		a.wsMu.Lock()
		if a.wsConn == conn {
			a.wsConn = nil
		}
		a.wsMu.Unlock()
		_ = conn.Close()

		if stopAuto || ctx.Err() != nil {
			a.failAllPendingRPC("connection closed")
			a.cancelActiveTurn()
			a.mu.Lock()
			a.acpReady = false
			a.mu.Unlock()
			a.emitState()
			return
		}
		// Transient disconnect: keep in-flight session/prompt alive so grace-period ring replay can deliver its result.
		a.failPendingRPC("connection closed", true)
		a.setConnState("reconnecting", "connection lost, retrying...")
		if !sleepCtx(ctx, backoff) {
			a.failAllPendingRPC("connection closed")
			return
		}
		backoff = min(backoff*2, 15*time.Second)
	}
}

func (a *App) setConnState(st, detail string) {
	a.mu.Lock()
	a.connState = st
	a.connDetail = detail
	a.mu.Unlock()
	a.emitState()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (a *App) sendWS(ch string, payload any) error {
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
	frame, err := json.Marshal(proto.Envelope{Ch: ch, Data: raw})
	if err != nil {
		return err
	}
	a.wsMu.Lock()
	conn := a.wsConn
	a.wsMu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	a.wsWriteMu.Lock()
	defer a.wsWriteMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, frame)
}

func (a *App) readWS(ctx context.Context, conn *websocket.Conn) (stopAutoReconnect bool) {
	_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		a.wsWriteMu.Lock()
		defer a.wsWriteMu.Unlock()
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(10*time.Second))
	})
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		return nil
	})
	for {
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) {
				if ce.Code == proto.CloseSuperseded {
					a.setConnState("kicked", "Connected from another device. Click Reconnect to take over.")
					return true
				}
				if ce.Code == proto.CloseRevoked || ce.Code == proto.CloseUnauthorized {
					a.clearAuthLocked(true, "session revoked")
					a.emitState()
					return true
				}
			}
			return false
		}
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		if mt != websocket.TextMessage {
			continue
		}
		var env proto.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		switch env.Ch {
		case proto.ChannelCtrl:
			var cm proto.CtrlMessage
			if json.Unmarshal(env.Data, &cm) == nil {
				switch cm.Type {
				case "ready":
					a.mu.Lock()
					prevProc := a.procID
					reusedSame := cm.ReusedProcess && (cm.ProcID == "" || prevProc == "" || cm.ProcID == prevProc)
					if !reusedSame {
						a.acpReady = false
						a.procID = cm.ProcID
						a.lastACPSeq = 0
					} else if cm.ProcID != "" {
						a.procID = cm.ProcID
					}
					if cm.ServerVersion != "" {
						a.serverVersion = cm.ServerVersion
					}
					if cm.LatestClientVersion != "" {
						a.latestClientVersion = cm.LatestClientVersion
					}
					if cm.MinClientVersion != "" {
						a.minClientVersion = cm.MinClientVersion
					}
					a.updateNotes = cm.UpdateNotes
					a.mu.Unlock()
					if !reusedSame {
						a.failPendingRPCNotProc(cm.ProcID, "remote agy restarted")
					}
					a.setConnState("connected", "")
					go a.onServerReady(ctx, reusedSame)
				case "replay_done":
					if cm.ReplayGap {
						a.failAllPendingRPC("connection gap — reloading conversation")
						a.mu.Lock()
						cid := a.currentChatID
						a.mu.Unlock()
						if cid != "" {
							go func() { _ = a.loadChat(ctx, cid) }()
						}
					} else if cm.ReplayedCount > 0 {
						a.emitToast(fmt.Sprintf("已恢复断线期间的 %d 条事件", cm.ReplayedCount), "info")
					}
				case "kicked":
					if strings.Contains(cm.Reason, "revoked") {
						a.clearAuthLocked(true, cm.Reason)
					} else {
						a.setConnState("kicked", cm.Reason)
					}
					a.emitState()
					return true
				case "error":
					a.emitToast(cm.Message, "error")
				case "agent_exited":
					a.mu.Lock()
					a.acpReady = false
					a.procID = ""
					a.lastACPSeq = 0
					a.mu.Unlock()
					a.cancelActiveTurn()
					a.failAllPendingRPC("remote agy exited: " + cm.Message)
					a.emitState()
					a.emitToast(cm.Message, "warn")
				}
			}
		case proto.ChannelACP:
			if env.Seq > 0 {
				a.mu.Lock()
				if env.Seq <= a.lastACPSeq {
					a.mu.Unlock()
					continue
				}
				a.lastACPSeq = env.Seq
				a.mu.Unlock()
			}
			a.handleInboundACP(env.Data)
		case proto.ChannelMCP:
			// Handle MCP calls in a goroutine so waiting on user approval never blocks WS read/ping!
			cp := append([]byte(nil), env.Data...)
			go a.handleInboundMCP(ctx, cp)
		}
	}
}

func (a *App) onServerReady(ctx context.Context, reused bool) {
	if !reused || !a.acpReady {
		res, err := a.callACP(ctx, "initialize", map[string]any{
			"protocolVersion": 1,
			"clientInfo":      map[string]any{"name": "agy-remote", "version": ClientVersion},
			"clientCapabilities": map[string]any{
				"elicitation": map[string]any{"form": map[string]any{}},
			},
		}, 30*time.Second)
		if err != nil {
			a.emitToast("ACP initialize failed: "+err.Error(), "error")
			return
		}
		var initR struct {
			AgentInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"agentInfo"`
		}
		_ = json.Unmarshal(res, &initR)
		a.mu.Lock()
		a.acpReady = true
		if initR.AgentInfo.Name != "" {
			a.agentInfo = initR.AgentInfo.Name + " " + initR.AgentInfo.Version
		}
		a.mu.Unlock()
	}
	_ = a.refreshChats(ctx)
	a.mu.Lock()
	curID := a.currentChatID
	a.mu.Unlock()
	if curID != "" && !reused {
		_ = a.loadChat(ctx, curID)
	}
	a.emitState()
}

// --- ACP JSON-RPC ---

func (a *App) callACP(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id := fmt.Sprintf("c_%d", a.rpcSeq.Add(1))
	ch := make(chan rpcResult, 1)
	a.mu.Lock()
	pid := a.procID
	a.mu.Unlock()
	a.rpcPendMu.Lock()
	a.rpcPending[id] = pendingRPC{method: method, procID: pid, ch: ch}
	a.rpcPendMu.Unlock()
	defer func() {
		a.rpcPendMu.Lock()
		delete(a.rpcPending, id)
		a.rpcPendMu.Unlock()
	}()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := a.sendWS(proto.ChannelACP, req); err != nil {
		return nil, err
	}
	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timerCh:
		return nil, fmt.Errorf("ACP %s timed out", method)
	case r, ok := <-ch:
		if !ok {
			return nil, errors.New("connection closed")
		}
		if r.Err != "" {
			return nil, errors.New(r.Err)
		}
		return r.Result, nil
	}
}

func (a *App) notifyACP(method string, params any) error {
	return a.sendWS(proto.ChannelACP, map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (a *App) cancelActiveTurn() {
	a.mu.Lock()
	tcancel := a.turnCancel
	for id, ap := range a.approvals {
		select {
		case ap.ch <- false:
		default:
		}
		delete(a.approvals, id)
	}
	a.mu.Unlock()
	if tcancel != nil {
		tcancel()
	}
}

func (a *App) failAllPendingRPC(reason string) {
	a.failPendingRPC(reason, false)
}

func (a *App) failPendingRPC(reason string, keepPrompt bool) {
	a.rpcPendMu.Lock()
	for id, p := range a.rpcPending {
		if keepPrompt && p.method == "session/prompt" {
			continue
		}
		select {
		case p.ch <- rpcResult{Err: reason}:
		default:
		}
		close(p.ch)
		delete(a.rpcPending, id)
	}
	a.rpcPendMu.Unlock()
}

func (a *App) failPendingRPCNotProc(curProcID, reason string) {
	a.rpcPendMu.Lock()
	for id, p := range a.rpcPending {
		if curProcID != "" && p.procID == curProcID {
			continue
		}
		select {
		case p.ch <- rpcResult{Err: reason}:
		default:
		}
		close(p.ch)
		delete(a.rpcPending, id)
	}
	a.rpcPendMu.Unlock()
}

func (a *App) handleInboundACP(raw json.RawMessage) {
	var msg struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}

	// Inbound notification or request
	if msg.Method != "" {
		switch msg.Method {
		case "session/update":
			a.handleSessionUpdate(msg.Params)
		case "elicitation/create", "session/elicit":
			a.handleElicit(msg.ID, msg.Params)
		default:
			if len(bytes.TrimSpace(msg.ID)) > 0 {
				_ = a.sendWS(proto.ChannelACP, map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error":   map[string]any{"code": -32601, "message": "unsupported: " + msg.Method},
				})
			}
		}
		return
	}

	// Reply to an outbound request
	var idStr string
	if err := json.Unmarshal(msg.ID, &idStr); err != nil {
		idStr = strings.TrimSpace(string(msg.ID))
	}
	a.rpcPendMu.Lock()
	p, ok := a.rpcPending[idStr]
	if ok {
		delete(a.rpcPending, idStr)
	}
	a.rpcPendMu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		p.ch <- rpcResult{Err: fmt.Sprintf("[%d] %s", msg.Error.Code, msg.Error.Message)}
	} else {
		p.ch <- rpcResult{Result: msg.Result}
	}
}

func (a *App) nextItemID(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, a.itemSeq.Add(1))
}

func extractChunkText(u map[string]any) string {
	if c, ok := u["content"].(map[string]any); ok {
		if t, ok := c["text"].(string); ok {
			return t
		}
	}
	if t, ok := u["text"].(string); ok {
		return t
	}
	return ""
}

func (a *App) handleSessionUpdate(raw json.RawMessage) {
	var p struct {
		SessionID string         `json:"sessionId"`
		Update    map[string]any `json:"update"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Update == nil {
		return
	}
	a.mu.Lock()
	if p.SessionID != "" && a.currentChatID != "" && p.SessionID != a.currentChatID {
		a.mu.Unlock()
		return
	}
	kind, _ := p.Update["sessionUpdate"].(string)
	changed := false
	isChunk := false
	finalizeThought := func() {
		if len(a.items) > 0 && a.items[len(a.items)-1].Kind == "thought" && a.items[len(a.items)-1].StartedAtMs > 0 && a.items[len(a.items)-1].DurationSec == 0 {
			sec := int(time.Since(time.UnixMilli(a.items[len(a.items)-1].StartedAtMs)).Seconds())
			if sec < 1 {
				sec = 1
			}
			a.items[len(a.items)-1].DurationSec = sec
		}
	}
	switch kind {
	case "user_message_chunk":
		txt := extractChunkText(p.Update)
		if txt != "" {
			finalizeThought()
			// Avoid duplicating echoed user prompts while active turns (including steered turns) are running.
			if a.activeTurns > 0 {
				dup := false
				for i := len(a.items) - 1; i >= 0 && i >= len(a.items)-4; i-- {
					if a.items[i].Kind == "user" && a.items[i].Text == txt {
						dup = true
						break
					}
				}
				if dup {
					break
				}
			}
			if len(a.items) > 0 && a.items[len(a.items)-1].Kind == "user" {
				a.items[len(a.items)-1].Text += txt
			} else {
				a.items = append(a.items, ChatItem{ID: a.nextItemID("u"), Kind: "user", Text: txt})
			}
			changed = true
		}
	case "agent_thought_chunk":
		txt := extractChunkText(p.Update)
		if txt != "" {
			if len(a.items) > 0 && a.items[len(a.items)-1].Kind == "thought" {
				a.items[len(a.items)-1].Text += txt
			} else {
				started := int64(0)
				if a.activeTurns > 0 {
					started = time.Now().UnixMilli()
				}
				a.items = append(a.items, ChatItem{ID: a.nextItemID("th"), Kind: "thought", Text: txt, StartedAtMs: started})
			}
			changed = true
			isChunk = true
		}
	case "agent_message_chunk":
		txt := extractChunkText(p.Update)
		if txt != "" {
			finalizeThought()
			if len(a.items) > 0 && a.items[len(a.items)-1].Kind == "assistant" {
				a.items[len(a.items)-1].Text += txt
			} else {
				a.items = append(a.items, ChatItem{ID: a.nextItemID("a"), Kind: "assistant", Text: txt})
			}
			changed = true
			isChunk = true
		}
	case "tool_call", "tool_call_update":
		tcID, _ := p.Update["toolCallId"].(string)
		name, _ := p.Update["name"].(string)
		title, _ := p.Update["title"].(string)
		status, _ := p.Update["status"].(string)
		if name == "call_mcp_tool" {
			if args, ok := p.Update["args"].(map[string]any); ok {
				if tn, _ := args["ToolName"].(string); tn != "" {
					name = tn
				}
			}
		}
		if title == "" {
			title = name
		}
		inStr := ""
		if ri := p.Update["rawInput"]; ri != nil {
			b, _ := json.Marshal(ri)
			inStr = string(b)
			if len(inStr) > 4000 {
				inStr = inStr[:4000] + "..."
			}
		}
		outStr := ""
		if ro := p.Update["rawOutput"]; ro != nil {
			if s, ok := ro.(string); ok {
				outStr = s
			} else {
				b, _ := json.Marshal(ro)
				outStr = string(b)
			}
			if len(outStr) > 6000 {
				outStr = outStr[:6000] + "..."
			}
		}
		if outStr == "" {
			if arr, ok := p.Update["content"].([]any); ok && len(arr) > 0 {
				var parts []string
				for _, el := range arr {
					if m, ok := el.(map[string]any); ok {
						if c, ok := m["content"].(map[string]any); ok {
							if t, _ := c["text"].(string); t != "" {
								parts = append(parts, t)
							}
						} else if t, _ := m["text"].(string); t != "" {
							parts = append(parts, t)
						}
					}
				}
				if len(parts) > 0 {
					outStr = strings.Join(parts, "\n")
					if len(outStr) > 6000 {
						outStr = outStr[:6000] + "..."
					}
				}
			}
		}
		if tcID == "" {
			tcID = a.nextItemID("tc")
		}
		found := false
		for i := len(a.items) - 1; i >= 0; i-- {
			if a.items[i].Kind == "tool" && a.items[i].ID == tcID {
				if name != "" {
					a.items[i].Name = name
				}
				if title != "" {
					a.items[i].Title = title
				}
				if status != "" {
					a.items[i].Status = status
				}
				if inStr != "" {
					a.items[i].Input = inStr
				}
				if outStr != "" {
					a.items[i].Output = outStr
				}
				found = true
				break
			}
		}
		if !found {
			a.items = append(a.items, ChatItem{
				ID:       tcID,
				Kind:     "tool",
				Name:     name,
				Title:    title,
				Status:   status,
				Input:    inStr,
				Output:   outStr,
				Replayed: a.replaying,
			})
		}
		changed = true
	case "plan", "plan_update":
		entries := p.Update["entries"]
		if entries == nil {
			if pl, ok := p.Update["plan"].(map[string]any); ok {
				entries = pl["entries"]
				if entries == nil {
					entries = pl["steps"]
				}
			}
		}
		if entries != nil {
			updated := false
			for i := len(a.items) - 1; i >= 0; i-- {
				if a.items[i].Kind == "plan" {
					a.items[i].Entries = entries
					updated = true
					break
				}
			}
			if !updated {
				a.items = append(a.items, ChatItem{ID: a.nextItemID("pl"), Kind: "plan", Entries: entries})
			}
			changed = true
		}
	case "session_info_update":
		if t, _ := p.Update["title"].(string); t != "" {
			a.currentTitle = t
			for i := range a.chats {
				if a.chats[i].SessionID == a.currentChatID {
					a.chats[i].Title = t
				}
			}
			changed = true
		}
	case "available_commands_update":
		if arr, ok := p.Update["availableCommands"].([]any); ok {
			cmds := make([]SlashCommand, 0, len(arr))
			for _, el := range arr {
				if cm, ok := el.(map[string]any); ok {
					n, _ := cm["name"].(string)
					if n == "" {
						continue
					}
					d, _ := cm["description"].(string)
					hint := ""
					if inp, ok := cm["input"].(map[string]any); ok {
						hint, _ = inp["hint"].(string)
					}
					cmds = append(cmds, SlashCommand{Name: n, Description: d, InputHint: hint})
				}
			}
			a.availableCommands = cmds
			changed = true
		}
	case "config_option_update":
		if rawOpts, ok := p.Update["configOptions"]; ok {
			b, _ := json.Marshal(map[string]any{"configOptions": rawOpts})
			if opts := parseConfigOptions(b); len(opts) > 0 {
				a.configOptions = opts
				a.saved.CachedConfigOptions = opts
				a.saveLocked()
				changed = true
			}
		}
	case "current_mode_update":
		if mid, _ := p.Update["currentModeId"].(string); mid != "" {
			for i := range a.configOptions {
				if a.configOptions[i].ID == "mode" {
					a.configOptions[i].CurrentValue = mid
					changed = true
				}
			}
		}
	case "usage_update":
		if v, ok := p.Update["used"].(float64); ok {
			if int64(v) != a.contextUsed {
				a.contextUsed = int64(v)
				changed = true
			}
		}
		if v, ok := p.Update["size"].(float64); ok && v > 0 {
			if int64(v) != a.contextSize {
				a.contextSize = int64(v)
				changed = true
			}
		}
	}
	replaying := a.replaying
	a.mu.Unlock()
	if changed {
		if isChunk || replaying {
			a.emitStateThrottled()
		} else {
			a.emitState()
		}
	}
}

func (a *App) handleElicit(rpcID json.RawMessage, rawParams json.RawMessage) {
	var p struct {
		SessionID       string `json:"sessionId"`
		Message         string `json:"message"`
		RequestedSchema any    `json:"requestedSchema"`
	}
	_ = json.Unmarshal(rawParams, &p)
	if p.Message == "" {
		p.Message = "Agent requested additional input:"
	}
	eid := a.nextItemID("el")
	a.mu.Lock()
	a.elicits[eid] = &PendingElicit{
		ID:        eid,
		RPCID:     append(json.RawMessage(nil), rpcID...),
		SessionID: p.SessionID,
		Message:   p.Message,
		Schema:    p.RequestedSchema,
	}
	a.mu.Unlock()
	a.emitState()
}

func parseConfigOptions(raw json.RawMessage) []ConfigOption {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	var out []ConfigOption
	seen := map[string]bool{}
	if arr, ok := m["configOptions"].([]any); ok {
		for _, el := range arr {
			co, ok := el.(map[string]any)
			if !ok {
				continue
			}
			id, _ := co["id"].(string)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			name, _ := co["name"].(string)
			cat, _ := co["category"].(string)
			cur, _ := co["currentValue"].(string)
			var choices []ConfigChoice
			if opts, ok := co["options"].([]any); ok {
				for _, o := range opts {
					om, ok := o.(map[string]any)
					if !ok {
						continue
					}
					if sub, ok := om["options"].([]any); ok {
						grp, _ := om["name"].(string)
						for _, so := range sub {
							if som, ok := so.(map[string]any); ok {
								v, _ := som["value"].(string)
								n, _ := som["name"].(string)
								if n == "" {
									n = v
								}
								if v != "" {
									choices = append(choices, ConfigChoice{Value: v, Name: n, Group: grp})
								}
							}
						}
						continue
					}
					v, _ := om["value"].(string)
					n, _ := om["name"].(string)
					if n == "" {
						n = v
					}
					if v != "" {
						choices = append(choices, ConfigChoice{Value: v, Name: n})
					}
				}
			}
			out = append(out, ConfigOption{ID: id, Name: name, Category: cat, CurrentValue: cur, Choices: choices})
		}
	}
	if !seen["model"] {
		if mm, ok := m["models"].(map[string]any); ok {
			cur, _ := mm["currentModelId"].(string)
			var choices []ConfigChoice
			if avail, ok := mm["availableModels"].([]any); ok {
				for _, el := range avail {
					if em, ok := el.(map[string]any); ok {
						v, _ := em["modelId"].(string)
						n, _ := em["name"].(string)
						if n == "" {
							n = v
						}
						if v != "" {
							choices = append(choices, ConfigChoice{Value: v, Name: n})
						}
					}
				}
			}
			if len(choices) > 0 {
				out = append([]ConfigOption{{ID: "model", Name: "Model", CurrentValue: cur, Choices: choices, LegacyModel: true}}, out...)
			}
		}
	}
	if !seen["mode"] {
		if mm, ok := m["modes"].(map[string]any); ok {
			cur, _ := mm["currentModeId"].(string)
			var choices []ConfigChoice
			if avail, ok := mm["availableModes"].([]any); ok {
				for _, el := range avail {
					if em, ok := el.(map[string]any); ok {
						v, _ := em["id"].(string)
						n, _ := em["name"].(string)
						if n == "" {
							n = v
						}
						if v != "" {
							choices = append(choices, ConfigChoice{Value: v, Name: n})
						}
					}
				}
			}
			if len(choices) > 0 {
				out = append(out, ConfigOption{ID: "mode", Name: "Mode", CurrentValue: cur, Choices: choices, LegacyMode: true})
			}
		}
	}
	return out
}

// --- Reverse MCP execution ---

func (a *App) handleInboundMCP(ctx context.Context, raw []byte) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return
	}
	sendResult := func(res any) {
		_ = a.sendWS(proto.ChannelMCP, map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  res,
		})
	}
	sendToolText := func(text string, isErr bool) {
		sendResult(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
			"isError": isErr,
		})
	}

	switch req.Method {
	case "tools/list":
		a.mu.Lock()
		ws := a.saved.Workspace
		a.mu.Unlock()
		sendResult(map[string]any{"tools": MCPToolDefinitions(ws)})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			sendToolText("invalid tool call params: "+err.Error(), true)
			return
		}
		a.mu.Lock()
		ws := a.saved.Workspace
		mode := a.effectiveApprovalModeLocked()
		a.mu.Unlock()

		plan, err := PrepareToolCall(ws, mode, p.Name, p.Arguments)
		if err != nil {
			sendToolText("error: "+err.Error(), true)
			return
		}
		itemID := a.nextItemID("lt")
		status := "running"
		if plan.NeedsApproval {
			status = "awaiting_approval"
		}
		a.mu.Lock()
		a.items = append(a.items, ChatItem{
			ID:        itemID,
			Kind:      "local_tool",
			Name:      plan.Tool,
			Title:     plan.Summary,
			Path:      plan.RelPath,
			Command:   plan.Command,
			Diff:      plan.Diff,
			Protected: plan.Protected,
			Status:    status,
		})
		var waitCh chan bool
		var appID string
		if plan.NeedsApproval {
			appID = a.nextItemID("ap")
			waitCh = make(chan bool, 1)
			a.approvals[appID] = &PendingApproval{
				ID:        appID,
				Tool:      plan.Tool,
				Summary:   plan.Summary,
				Path:      plan.RelPath,
				Command:   plan.Command,
				Diff:      plan.Diff,
				Protected: plan.Protected,
				ch:        waitCh,
			}
		}
		a.mu.Unlock()
		a.emitState()
		if plan.NeedsApproval {
			a.emit("approval_req", map[string]string{"id": appID, "tool": plan.Tool, "summary": plan.Summary})
		}

		execCtx := a.activeTurnCtx(ctx)
		if plan.NeedsApproval {
			approved := false
			timer := time.NewTimer(9 * time.Minute)
			select {
			case <-execCtx.Done():
				timer.Stop()
			case <-timer.C:
			case ok := <-waitCh:
				timer.Stop()
				approved = ok
			}
			a.mu.Lock()
			delete(a.approvals, appID)
			a.mu.Unlock()
			if !approved {
				a.updateLocalTool(itemID, "denied", "Denied by user.")
				sendToolText("User denied permission for "+plan.Tool+" ("+plan.Summary+").", true)
				return
			}
			a.updateLocalTool(itemID, "running", "")
		}

		plan.OnStream = func(snap string) {
			a.updateLocalTool(itemID, "running", snap)
		}
		out, err := plan.Execute(execCtx)
		if err != nil {
			a.updateLocalTool(itemID, "error", err.Error())
			sendToolText("error: "+err.Error(), true)
			return
		}
		preview := out
		if len(preview) > 4000 {
			preview = preview[:4000] + "\n... (preview truncated)"
		}
		a.updateLocalTool(itemID, "done", preview)
		sendToolText(out, false)
	default:
		_ = a.sendWS(proto.ChannelMCP, map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   map[string]any{"code": -32601, "message": "method not found: " + req.Method},
		})
	}
}

func (a *App) activeTurnCtx(fallback context.Context) context.Context {
	a.mu.Lock()
	tc := a.turnCtx
	a.mu.Unlock()
	if tc != nil {
		return tc
	}
	return fallback
}

func (a *App) updateLocalTool(itemID, status, output string) {
	a.mu.Lock()
	for i := len(a.items) - 1; i >= 0; i-- {
		if a.items[i].ID == itemID {
			a.items[i].Status = status
			if output != "" {
				a.items[i].Output = output
			}
			break
		}
	}
	a.mu.Unlock()
	if status == "running" {
		a.emitStateThrottled()
	} else {
		a.emitState()
	}
}

// --- Chat operations ---

func (a *App) refreshChats(ctx context.Context) error {
	res, err := a.callACP(ctx, "session/list", map[string]any{}, 20*time.Second)
	if err != nil {
		return err
	}
	var p struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
			Title     string `json:"title"`
			UpdatedAt string `json:"updatedAt"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(res, &p); err != nil {
		return err
	}
	list := make([]ChatSummary, 0, len(p.Sessions))
	for _, s := range p.Sessions {
		t := s.Title
		if t == "" {
			t = s.SessionID
		}
		list = append(list, ChatSummary{SessionID: s.SessionID, Title: t, UpdatedAt: s.UpdatedAt})
	}
	a.mu.Lock()
	a.chats = list
	a.mu.Unlock()
	return nil
}

func (a *App) applyPreferredToOptionsLocked(src []ConfigOption) []ConfigOption {
	out := make([]ConfigOption, len(src))
	for i, co := range src {
		cp := co
		cp.Choices = append([]ConfigChoice(nil), co.Choices...)
		want := ""
		if co.ID == "model" && a.saved.PreferredModel != "" {
			want = a.saved.PreferredModel
		} else if co.ID == "thought_level" && a.saved.PreferredThought != "" {
			want = a.saved.PreferredThought
		}
		if want != "" {
			for _, ch := range cp.Choices {
				if ch.Value == want {
					cp.CurrentValue = want
					break
				}
			}
		}
		out[i] = cp
	}
	return out
}

func (a *App) newChat(ctx context.Context) error {
	a.mu.Lock()
	ws := a.saved.Workspace
	prefModel := a.saved.PreferredModel
	prefThought := a.saved.PreferredThought
	a.mu.Unlock()
	if ws == "" {
		return errors.New("please select a local workspace folder first")
	}
	// Make sure server knows current workspace before session/new
	_ = a.sendWS(proto.ChannelCtrl, proto.CtrlMessage{Type: "set_workspace", Workspace: ws, OS: runtime.GOOS, Arch: runtime.GOARCH, Shell: defaultShellName()})

	res, err := a.callACP(ctx, "session/new", map[string]any{"cwd": ws, "mcpServers": []any{}}, 30*time.Second)
	if err != nil {
		return err
	}
	var r struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &r); err != nil || r.SessionID == "" {
		return fmt.Errorf("invalid session/new response: %s", string(res))
	}
	opts := parseConfigOptions(res)

	// Auto-apply saved preferred model & thought_level if available.
	applyPref := func(id, want string) {
		if want == "" {
			return
		}
		var target *ConfigOption
		for i := range opts {
			if opts[i].ID == id {
				target = &opts[i]
				break
			}
		}
		if target == nil || target.CurrentValue == want {
			return
		}
		hasChoice := false
		for _, ch := range target.Choices {
			if ch.Value == want {
				hasChoice = true
				break
			}
		}
		if !hasChoice {
			return
		}
		var r2 json.RawMessage
		var e2 error
		if target.LegacyModel {
			r2, e2 = a.callACP(ctx, "session/set_model", map[string]any{"sessionId": r.SessionID, "modelId": want}, 15*time.Second)
		} else {
			r2, e2 = a.callACP(ctx, "session/set_config_option", map[string]any{"sessionId": r.SessionID, "configId": id, "value": want}, 15*time.Second)
		}
		if e2 == nil {
			if updated := parseConfigOptions(r2); len(updated) > 0 {
				opts = updated
			} else {
				target.CurrentValue = want
			}
		}
	}
	applyPref("model", prefModel)
	applyPref("thought_level", prefThought)

	a.mu.Lock()
	a.currentChatID = r.SessionID
	a.currentTitle = "New chat"
	a.items = nil
	a.contextUsed = 0
	a.contextSize = 0
	a.configOptions = opts
	if len(opts) > 0 {
		a.saved.CachedConfigOptions = opts
	}
	a.activeTurns = 0
	a.queuedPrompts = nil
	if a.saved.ChatWorkspaces == nil {
		a.saved.ChatWorkspaces = map[string]string{}
	}
	a.saved.ChatWorkspaces[r.SessionID] = ws
	a.addRecentWorkspaceLocked(ws)
	a.saveLocked()
	a.chats = append([]ChatSummary{{SessionID: r.SessionID, Title: "New chat", UpdatedAt: time.Now().UTC().Format(time.RFC3339), Workspace: ws}}, a.chats...)
	a.mu.Unlock()
	a.emitState()
	return nil
}

func (a *App) loadChat(ctx context.Context, sid string) error {
	a.mu.Lock()
	ws := a.saved.Workspace
	if a.saved.ChatWorkspaces != nil {
		if cw := a.saved.ChatWorkspaces[sid]; cw != "" {
			if fi, err := os.Stat(cw); err == nil && fi.IsDir() {
				ws = cw
				a.saved.Workspace = cw
				a.addRecentWorkspaceLocked(cw)
				a.saveLocked()
			}
		}
	}
	a.currentChatID = sid
	a.items = nil
	a.contextUsed = 0
	a.contextSize = 0
	a.activeTurns = 0
	a.queuedPrompts = nil
	a.replaying = true
	for _, c := range a.chats {
		if c.SessionID == sid {
			a.currentTitle = c.Title
			break
		}
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.replaying = false
		a.mu.Unlock()
		a.emitState()
	}()
	if ws != "" {
		_ = a.sendWS(proto.ChannelCtrl, proto.CtrlMessage{Type: "set_workspace", Workspace: ws, OS: runtime.GOOS, Arch: runtime.GOARCH, Shell: defaultShellName()})
	}
	a.emitState()

	res, err := a.callACP(ctx, "session/load", map[string]any{"sessionId": sid, "cwd": ws, "mcpServers": []any{}}, 45*time.Second)
	if err != nil {
		return err
	}
	opts := parseConfigOptions(res)
	a.mu.Lock()
	if len(opts) > 0 {
		a.configOptions = opts
		a.saved.CachedConfigOptions = opts
		a.saveLocked()
	}
	a.mu.Unlock()
	return nil
}

// --- Local HTTP handlers ---

func writeLocalJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) handleState(w http.ResponseWriter, r *http.Request) {
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan []byte, 64)
	a.sseMu.Lock()
	a.sseSubs[ch] = struct{}{}
	a.sseMu.Unlock()
	defer func() {
		a.sseMu.Lock()
		delete(a.sseSubs, ch)
		a.sseMu.Unlock()
	}()

	// Initial snapshot
	initBytes, _ := json.Marshal(a.snapshot())
	_, _ = fmt.Fprintf(w, "event: state\ndata: %s\n\n", initBytes)
	fl.Flush()

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			fl.Flush()
		case frame := <-ch:
			_, _ = w.Write(frame)
			fl.Flush()
		}
	}
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeLocalJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		ServerURL  string `json:"server_url"`
		Slot       string `json:"slot"`
		Password   string `json:"password"`
		RememberMe bool   `json:"remember_me"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	srv := strings.TrimRight(strings.TrimSpace(req.ServerURL), "/")
	if srv == "" {
		srv = DefaultServerURL
	}
	host, _ := os.Hostname()
	label := fmt.Sprintf("%s (%s/%s)", host, runtime.GOOS, runtime.GOARCH)
	code, out, err := a.postJSON(srv+"/auth/login", proto.LoginRequest{
		Slot:        strings.TrimSpace(req.Slot),
		Password:    req.Password,
		DeviceLabel: label,
	}, "")
	if err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if code != http.StatusOK {
		var er struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(out, &er)
		msg := er.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", code)
		}
		writeLocalJSON(w, code, map[string]string{"error": msg})
		return
	}
	var ar proto.AuthResponse
	if err := json.Unmarshal(out, &ar); err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": "bad server response"})
		return
	}
	a.mu.Lock()
	a.saved.ServerURL = srv
	a.saved.Slot = ar.Slot
	a.saved.SessionID = ar.SessionID
	a.saved.RememberMe = req.RememberMe
	a.accessToken = ar.AccessToken
	a.accessExp = time.Now().Add(time.Duration(ar.ExpiresIn) * time.Second)
	a.refreshToken = ar.RefreshToken
	if req.RememberMe {
		a.saved.RefreshToken = ar.RefreshToken
	} else {
		a.saved.RefreshToken = ""
	}
	a.saveLocked()
	a.mu.Unlock()

	a.startWSLoop()
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	srv := a.saved.ServerURL
	at := a.accessToken
	rt := a.refreshToken
	a.mu.Unlock()
	if srv != "" && (at != "" || rt != "") {
		_, _, _ = a.postJSON(srv+"/auth/logout", proto.LogoutRequest{RefreshToken: rt}, at)
	}
	a.stopWSLoop()
	a.clearAuthLocked(true, "")
	a.emitState()
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleReconnect(w http.ResponseWriter, r *http.Request) {
	a.startWSLoop()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleAuthSessions(w http.ResponseWriter, r *http.Request) {
	tok, err := a.ensureAccessToken()
	if err != nil {
		writeLocalJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	a.mu.Lock()
	srv := a.saved.ServerURL
	a.mu.Unlock()
	code, out, err := a.getJSON(srv+"/auth/sessions", tok)
	if err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(out)
}

func (a *App) handleUsage(w http.ResponseWriter, r *http.Request) {
	tok, err := a.ensureAccessToken()
	if err != nil {
		writeLocalJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	a.mu.Lock()
	srv := a.saved.ServerURL
	a.mu.Unlock()
	q := ""
	if r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true" {
		q = "?refresh=1"
	}
	code, out, err := a.getJSON(srv+"/auth/usage"+q, tok)
	if err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(out)
}

func (a *App) handleUpdateDownload(w http.ResponseWriter, r *http.Request) {
	tok, err := a.ensureAccessToken()
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	a.mu.Lock()
	srv := strings.TrimRight(a.saved.ServerURL, "/")
	a.mu.Unlock()
	if srv == "" {
		http.Error(w, "server URL not configured", http.StatusBadRequest)
		return
	}
	dlURL := fmt.Sprintf("%s/auth/download?os=%s&arch=%s", srv, url.QueryEscape(runtime.GOOS), url.QueryEscape(runtime.GOARCH))
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, dlURL, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	dlClient := &http.Client{Timeout: 5 * time.Minute}
	resp, err := dlClient.Do(req)
	if err != nil {
		http.Error(w, "download failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		http.Error(w, fmt.Sprintf("server returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))), resp.StatusCode)
		return
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	} else {
		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="agy-remote-%s-%s%s"`, runtime.GOOS, runtime.GOARCH, ext))
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
}

func (a *App) handleAuthRevoke(w http.ResponseWriter, r *http.Request) {
	tok, err := a.ensureAccessToken()
	if err != nil {
		writeLocalJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	var req proto.RevokeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	a.mu.Lock()
	srv := a.saved.ServerURL
	a.mu.Unlock()
	code, out, err := a.postJSON(srv+"/auth/revoke", req, tok)
	if err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(out)
}

func (a *App) handleWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	p := strings.TrimSpace(req.Path)
	if p == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "directory does not exist: " + abs})
		return
	}
	a.mu.Lock()
	a.saved.Workspace = abs
	a.addRecentWorkspaceLocked(abs)
	a.saveLocked()
	a.mu.Unlock()
	_ = a.sendWS(proto.ChannelCtrl, proto.CtrlMessage{
		Type:      "set_workspace",
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Shell:     defaultShellName(),
		Workspace: abs,
	})
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]string{"workspace": abs})
}

func (a *App) handleBrowse(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("path"))
	type entry struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	if q == "" && runtime.GOOS == "windows" {
		// List available drive letters + user home shortcut
		var dirs []entry
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, entry{Name: "Home (" + home + ")", Path: home})
		}
		for c := 'A'; c <= 'Z'; c++ {
			drv := string(c) + `:\`
			if fi, err := os.Stat(drv); err == nil && fi.IsDir() {
				dirs = append(dirs, entry{Name: drv, Path: drv})
			}
		}
		writeLocalJSON(w, http.StatusOK, map[string]any{"current": "", "parent": "", "dirs": dirs})
		return
	}
	if q == "" {
		if a.saved.Workspace != "" {
			q = a.saved.Workspace
		} else if home, err := os.UserHomeDir(); err == nil {
			q = home
		} else {
			q = "/"
		}
	}
	abs, err := filepath.Abs(q)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var dirs []entry
	for _, de := range des {
		if !de.IsDir() {
			continue
		}
		dirs = append(dirs, entry{Name: de.Name(), Path: filepath.Join(abs, de.Name())})
	}
	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name) })
	parent := filepath.Dir(abs)
	if parent == abs {
		if runtime.GOOS == "windows" {
			parent = ""
		}
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{"current": abs, "parent": parent, "dirs": dirs})
}

func (a *App) handleWorkspaceRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Path == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "path required"})
		return
	}
	a.mu.Lock()
	kept := make([]string, 0, len(a.saved.RecentWorkspaces))
	for _, w := range a.saved.RecentWorkspaces {
		if w != req.Path {
			kept = append(kept, w)
		}
	}
	a.saved.RecentWorkspaces = kept
	if a.saved.Workspace == req.Path {
		if len(kept) > 0 {
			a.saved.Workspace = kept[0]
		} else {
			a.saved.Workspace = ""
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleFSTree(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	ws := a.saved.Workspace
	a.mu.Unlock()
	relReq := strings.TrimSpace(r.URL.Query().Get("path"))
	abs, rel, _, err := resolveWorkspacePath(ws, relReq)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	type node struct {
		Name  string `json:"name"`
		Path  string `json:"path"`
		IsDir bool   `json:"is_dir"`
		Size  int64  `json:"size,omitempty"`
	}
	nodes := make([]node, 0, len(des))
	for _, de := range des {
		name := de.Name()
		if name == ".git" || name == "node_modules" || name == ".DS_Store" {
			continue
		}
		childRel := name
		if rel != "" && rel != "." {
			childRel = rel + "/" + name
		}
		var sz int64
		if !de.IsDir() {
			if info, err := de.Info(); err == nil {
				sz = info.Size()
			}
		}
		nodes = append(nodes, node{Name: name, Path: childRel, IsDir: de.IsDir(), Size: sz})
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].IsDir != nodes[j].IsDir {
			return nodes[i].IsDir
		}
		return strings.ToLower(nodes[i].Name) < strings.ToLower(nodes[j].Name)
	})
	writeLocalJSON(w, http.StatusOK, map[string]any{"path": rel, "entries": nodes})
}

func (a *App) handleFSRead(w http.ResponseWriter, r *http.Request) {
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
	fi, err := os.Stat(abs)
	if err != nil || fi.IsDir() {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "not a file"})
		return
	}
	const maxView = 512 * 1024
	if fi.Size() > maxView {
		writeLocalJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file too large to preview (>512 KB)"})
		return
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		writeLocalJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "binary file cannot be previewed"})
		return
	}
	writeLocalJSON(w, http.StatusOK, map[string]any{"path": rel, "size": fi.Size(), "content": string(raw)})
}

func (a *App) handleAgentRestart(w http.ResponseWriter, r *http.Request) {
	if err := a.sendWS(proto.ChannelCtrl, proto.CtrlMessage{Type: "restart_agent"}); err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	a.mu.Lock()
	a.acpReady = false
	a.mu.Unlock()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ApprovalMode string `json:"approval_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if !isValidApprovalMode(req.ApprovalMode) {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid approval_mode"})
		return
	}
	a.mu.Lock()
	a.saved.ApprovalMode = req.ApprovalMode
	a.saved.ConfigVersion = currentCfgVer
	a.saveLocked()
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleChats(w http.ResponseWriter, r *http.Request) {
	if err := a.refreshChats(r.Context()); err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	a.emitState()
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleChatNew(w http.ResponseWriter, r *http.Request) {
	if err := a.newChat(r.Context()); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleChatLoad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id required"})
		return
	}
	if err := a.loadChat(r.Context(), req.SessionID); err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleChatPrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text   string        `json:"text"`
		Images []PromptImage `json:"images,omitempty"`
		Mode   string        `json:"mode,omitempty"` // steer (default) | queue
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 24*1024*1024)).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" && len(req.Images) == 0 {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "empty prompt"})
		return
	}
	if len(req.Images) > 6 {
		req.Images = req.Images[:6]
	}

	// Queue mode while a turn is already active.
	if strings.EqualFold(strings.TrimSpace(req.Mode), "queue") {
		a.mu.Lock()
		if a.activeTurns > 0 {
			if len(a.queuedPrompts) >= 10 {
				a.mu.Unlock()
				writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "queue full (max 10)"})
				return
			}
			a.queuedPrompts = append(a.queuedPrompts, QueuedPrompt{
				ID:     a.nextItemID("q"),
				Text:   text,
				Images: req.Images,
			})
			a.mu.Unlock()
			a.emitState()
			writeLocalJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": true})
			return
		}
		a.mu.Unlock()
	}

	a.mu.Lock()
	sid := a.currentChatID
	a.mu.Unlock()
	if sid == "" {
		if err := a.newChat(r.Context()); err != nil {
			writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		a.mu.Lock()
		sid = a.currentChatID
		a.mu.Unlock()
	}

	a.startPromptTurn(sid, text, req.Images)
	writeLocalJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func (a *App) startPromptTurn(sid, text string, imgs []PromptImage) {
	blocks := make([]any, 0, len(imgs)+1)
	if text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for _, img := range imgs {
		if img.MimeType != "" && img.Data != "" {
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": img.MimeType, "data": img.Data})
		}
	}

	a.mu.Lock()
	if a.activeTurns == 0 || a.turnCtx == nil {
		tctx, tcancel := context.WithCancel(a.ctx)
		a.turnCtx = tctx
		a.turnCancel = tcancel
		a.turnCancelled = false
	}
	tctx := a.turnCtx
	a.activeTurns++
	a.items = append(a.items, ChatItem{ID: a.nextItemID("u"), Kind: "user", Text: text, Images: imgs})
	if a.currentTitle == "" || a.currentTitle == "New chat" || a.currentTitle == "New Conversation" {
		short := text
		if short == "" {
			short = "Image prompt"
		}
		runes := []rune(short)
		if len(runes) > 36 {
			short = string(runes[:36]) + "…"
		}
		a.currentTitle = short
	}
	a.mu.Unlock()
	a.emitState()

	go func() {
		var nextQueued *QueuedPrompt
		allDone := false
		defer func() {
			a.mu.Lock()
			if a.activeTurns > 0 {
				a.activeTurns--
			}
			if a.activeTurns == 0 {
				allDone = true
				if len(a.items) > 0 && a.items[len(a.items)-1].Kind == "thought" && a.items[len(a.items)-1].StartedAtMs > 0 && a.items[len(a.items)-1].DurationSec == 0 {
					sec := int(time.Since(time.UnixMilli(a.items[len(a.items)-1].StartedAtMs)).Seconds())
					if sec < 1 {
						sec = 1
					}
					a.items[len(a.items)-1].DurationSec = sec
				}
				a.turnCtx = nil
				a.turnCancel = nil
				if !a.turnCancelled && a.currentChatID == sid && len(a.queuedPrompts) > 0 {
					cp := a.queuedPrompts[0]
					a.queuedPrompts = a.queuedPrompts[1:]
					nextQueued = &cp
				}
				a.turnCancelled = false
			}
			a.mu.Unlock()
			a.emitState()
			if allDone {
				if nextQueued != nil {
					a.startPromptTurn(sid, nextQueued.Text, nextQueued.Images)
				} else {
					a.emit("turn_done", map[string]string{"session_id": sid})
				}
			}
		}()
		_, err := a.callACP(tctx, "session/prompt", map[string]any{
			"sessionId": sid,
			"prompt":    blocks,
		}, 0)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.mu.Lock()
			a.items = append(a.items, ChatItem{ID: a.nextItemID("err"), Kind: "error", Text: err.Error()})
			a.mu.Unlock()
		}
		_ = a.refreshChats(a.ctx)
	}()
}

func (a *App) handleQueueRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	a.mu.Lock()
	kept := a.queuedPrompts[:0]
	for _, q := range a.queuedPrompts {
		if q.ID != req.ID {
			kept = append(kept, q)
		}
	}
	a.queuedPrompts = kept
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleQueueSendNow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	a.mu.Lock()
	var found *QueuedPrompt
	kept := make([]QueuedPrompt, 0, len(a.queuedPrompts))
	for _, q := range a.queuedPrompts {
		if q.ID == req.ID && found == nil {
			cp := q
			found = &cp
			continue
		}
		kept = append(kept, q)
	}
	a.queuedPrompts = kept
	sid := a.currentChatID
	a.mu.Unlock()
	if found == nil {
		writeLocalJSON(w, http.StatusNotFound, map[string]string{"error": "queued prompt not found"})
		return
	}
	if sid == "" {
		if err := a.newChat(r.Context()); err != nil {
			writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		a.mu.Lock()
		sid = a.currentChatID
		a.mu.Unlock()
	}
	a.startPromptTurn(sid, found.Text, found.Images)
	writeLocalJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (a *App) handleChatCancel(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	sid := a.currentChatID
	tcancel := a.turnCancel
	a.turnCancelled = true
	// Deny any pending approvals so nothing hangs
	for id, ap := range a.approvals {
		select {
		case ap.ch <- false:
		default:
		}
		delete(a.approvals, id)
	}
	a.mu.Unlock()
	if tcancel != nil {
		tcancel()
	}
	if sid != "" {
		_ = a.notifyACP("session/cancel", map[string]any{"sessionId": sid})
	}
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleChatDraft(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.currentChatID = ""
	a.currentTitle = "New Conversation"
	a.items = nil
	a.contextUsed = 0
	a.contextSize = 0
	a.activeTurns = 0
	a.queuedPrompts = nil
	if len(a.saved.CachedConfigOptions) > 0 {
		a.configOptions = a.applyPreferredToOptionsLocked(a.saved.CachedConfigOptions)
	}
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleChatRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		Title     string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id required"})
		return
	}
	title := strings.TrimSpace(req.Title)
	a.mu.Lock()
	if a.saved.ChatTitles == nil {
		a.saved.ChatTitles = map[string]string{}
	}
	if title == "" {
		delete(a.saved.ChatTitles, req.SessionID)
	} else {
		a.saved.ChatTitles[req.SessionID] = title
	}
	a.saveLocked()
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleChatFork(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id required"})
		return
	}
	a.mu.Lock()
	ws := a.saved.Workspace
	if a.saved.ChatWorkspaces != nil && a.saved.ChatWorkspaces[req.SessionID] != "" {
		ws = a.saved.ChatWorkspaces[req.SessionID]
	}
	a.mu.Unlock()
	res, err := a.callACP(r.Context(), "session/fork", map[string]any{"sessionId": req.SessionID, "cwd": ws, "mcpServers": []any{}}, 30*time.Second)
	if err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	var fr struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &fr); err != nil || fr.SessionID == "" {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid session/fork response"})
		return
	}
	a.mu.Lock()
	if a.saved.ChatWorkspaces == nil {
		a.saved.ChatWorkspaces = map[string]string{}
	}
	if ws != "" {
		a.saved.ChatWorkspaces[fr.SessionID] = ws
	}
	a.saveLocked()
	a.mu.Unlock()
	_ = a.refreshChats(r.Context())
	if err := a.loadChat(r.Context(), fr.SessionID); err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleChatHide(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id required"})
		return
	}
	go func(sid string) {
		_, _ = a.callACP(a.ctx, "session/close", map[string]any{"sessionId": sid}, 5*time.Second)
	}(req.SessionID)
	a.mu.Lock()
	if a.saved.HiddenChats == nil {
		a.saved.HiddenChats = map[string]bool{}
	}
	a.saved.HiddenChats[req.SessionID] = true
	if a.currentChatID == req.SessionID {
		a.currentChatID = ""
		a.currentTitle = "New Conversation"
		a.items = nil
		a.activeTurns = 0
		a.queuedPrompts = nil
		if len(a.saved.CachedConfigOptions) > 0 {
			a.configOptions = a.applyPreferredToOptionsLocked(a.saved.CachedConfigOptions)
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleChatUnhideAll(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.saved.HiddenChats = map[string]bool{}
	a.saveLocked()
	a.mu.Unlock()
	_ = a.refreshChats(r.Context())
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleChatConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ConfigID string `json:"config_id"`
		Value    string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ConfigID == "" {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "config_id required"})
		return
	}
	a.mu.Lock()
	sid := a.currentChatID
	var legacyMode, legacyModel bool
	for _, co := range a.configOptions {
		if co.ID == req.ConfigID {
			legacyMode = co.LegacyMode
			legacyModel = co.LegacyModel
			break
		}
	}
	a.mu.Unlock()
	if sid == "" {
		// Draft mode: save preference locally so it is applied automatically on session/new.
		a.mu.Lock()
		if req.ConfigID == "model" {
			a.saved.PreferredModel = req.Value
		} else if req.ConfigID == "thought_level" {
			a.saved.PreferredThought = req.Value
		}
		for i := range a.configOptions {
			if a.configOptions[i].ID == req.ConfigID {
				a.configOptions[i].CurrentValue = req.Value
			}
		}
		for i := range a.saved.CachedConfigOptions {
			if a.saved.CachedConfigOptions[i].ID == req.ConfigID {
				a.saved.CachedConfigOptions[i].CurrentValue = req.Value
			}
		}
		a.saveLocked()
		a.mu.Unlock()
		a.emitState()
		writeLocalJSON(w, http.StatusOK, a.snapshot())
		return
	}
	var res json.RawMessage
	var err error
	if legacyMode {
		res, err = a.callACP(r.Context(), "session/set_mode", map[string]any{"sessionId": sid, "modeId": req.Value}, 15*time.Second)
	} else if legacyModel {
		res, err = a.callACP(r.Context(), "session/set_model", map[string]any{"sessionId": sid, "modelId": req.Value}, 15*time.Second)
	} else {
		res, err = a.callACP(r.Context(), "session/set_config_option", map[string]any{"sessionId": sid, "configId": req.ConfigID, "value": req.Value}, 15*time.Second)
	}
	if err != nil {
		writeLocalJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	opts := parseConfigOptions(res)
	a.mu.Lock()
	if req.ConfigID == "model" {
		a.saved.PreferredModel = req.Value
	} else if req.ConfigID == "thought_level" {
		a.saved.PreferredThought = req.Value
	}
	if len(opts) > 0 {
		a.configOptions = opts
		a.saved.CachedConfigOptions = opts
	} else {
		for i := range a.configOptions {
			if a.configOptions[i].ID == req.ConfigID {
				a.configOptions[i].CurrentValue = req.Value
			}
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.emitState()
	writeLocalJSON(w, http.StatusOK, a.snapshot())
}

func (a *App) handleApprovalReply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Allow bool   `json:"allow"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	a.mu.Lock()
	ap, ok := a.approvals[req.ID]
	if ok {
		delete(a.approvals, req.ID)
	}
	a.mu.Unlock()
	if !ok {
		writeLocalJSON(w, http.StatusNotFound, map[string]string{"error": "approval not found"})
		return
	}
	select {
	case ap.ch <- req.Allow:
	default:
	}
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleElicitReply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID      string         `json:"id"`
		Action  string         `json:"action"` // accept | decline | cancel
		Content map[string]any `json:"content,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeLocalJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	a.mu.Lock()
	el, ok := a.elicits[req.ID]
	if ok {
		delete(a.elicits, req.ID)
	}
	a.mu.Unlock()
	if !ok {
		writeLocalJSON(w, http.StatusNotFound, map[string]string{"error": "elicit not found"})
		return
	}
	act := req.Action
	if act != "accept" && act != "decline" {
		act = "cancel"
	}
	result := map[string]any{"action": act}
	if act == "accept" && req.Content != nil {
		result["content"] = req.Content
	}
	_ = a.sendWS(proto.ChannelACP, map[string]any{
		"jsonrpc": "2.0",
		"id":      el.RPCID,
		"result":  result,
	})
	a.emitState()
	writeLocalJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
