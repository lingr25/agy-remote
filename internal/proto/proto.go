package proto

import "encoding/json"

// Channel names carried inside the single multiplexed WebSocket connection.
const (
	ChannelACP  = "acp"
	ChannelMCP  = "mcp"
	ChannelCtrl = "ctrl"
)

// Custom WebSocket close codes.
const (
	CloseSuperseded   = 4001
	CloseUnauthorized = 4401
	CloseRevoked      = 4403
)

// Envelope wraps every text frame sent over /ws.
type Envelope struct {
	Ch   string          `json:"ch"`
	Seq  uint64          `json:"seq,omitempty"`
	Data json.RawMessage `json:"data"`
}

// CtrlMessage is carried in Envelope.Data when Ch == ChannelCtrl.
type CtrlMessage struct {
	Type          string `json:"type"`
	OS            string `json:"os,omitempty"`
	Arch          string `json:"arch,omitempty"`
	Shell         string `json:"shell,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	ClientVersion string `json:"client_version,omitempty"`
	ReusedProcess bool   `json:"reused_process,omitempty"`
	ProcID        string `json:"proc_id,omitempty"`
	LastACPSeq    uint64 `json:"last_acp_seq,omitempty"`
	ReplayGap     bool   `json:"replay_gap,omitempty"`
	ReplayedCount int    `json:"replayed_count,omitempty"`
	Slot                string `json:"slot,omitempty"`
	SessionID           string `json:"session_id,omitempty"`
	ServerVersion       string `json:"server_version,omitempty"`
	LatestClientVersion string `json:"latest_client_version,omitempty"`
	MinClientVersion    string `json:"min_client_version,omitempty"`
	UpdateNotes         string `json:"update_notes,omitempty"`
	Reason              string `json:"reason,omitempty"`
	Message             string `json:"message,omitempty"`
	TS                  int64  `json:"ts,omitempty"`
}

// --- Auth REST payloads ---

type LoginRequest struct {
	Slot        string `json:"slot"`
	Password    string `json:"password"`
	DeviceLabel string `json:"device_label,omitempty"`
}

type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type LogoutRequest struct {
	RefreshToken string `json:"refresh_token,omitempty"`
}

type RevokeRequest struct {
	SessionID string `json:"session_id,omitempty"`
	Slot      string `json:"slot,omitempty"`
	AllOthers bool   `json:"all_others,omitempty"`
}

type AuthResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	RefreshExpiresAt string `json:"refresh_expires_at"`
	Slot             string `json:"slot"`
	SessionID        string `json:"session_id"`
}

type SessionInfo struct {
	SessionID   string `json:"session_id"`
	Slot        string `json:"slot"`
	DeviceLabel string `json:"device_label"`
	CreatedAt   string `json:"created_at"`
	LastUsedAt  string `json:"last_used_at"`
	ExpiresAt   string `json:"expires_at"`
	ActiveWS    bool   `json:"active_ws"`
	Current     bool   `json:"current"`
}

type SessionsResponse struct {
	Sessions []SessionInfo `json:"sessions"`
}

// --- Usage & quota payloads ---

type TokenUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	ThoughtTokens     int64 `json:"thought_tokens"`
	CachedReadTokens  int64 `json:"cached_read_tokens"`
	CachedWriteTokens int64 `json:"cached_write_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
}

type UsageWindow struct {
	Turns   int64            `json:"turns"`
	Tokens  TokenUsage       `json:"tokens"`
	ByGroup map[string]int64 `json:"by_group,omitempty"`
}

type AccountUsageSummary struct {
	Slot     string      `json:"slot"`
	FiveHour UsageWindow `json:"five_hour"`
	Weekly   UsageWindow `json:"weekly"`
	Monthly  UsageWindow `json:"monthly"`
	Total    UsageWindow `json:"total"`
}

type QuotaBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time,omitempty"`
}

type QuotaGroup struct {
	Name    string        `json:"name"`
	Buckets []QuotaBucket `json:"buckets"`
}

type QuotaInfo struct {
	Groups    []QuotaGroup `json:"groups"`
	FetchedAt string       `json:"fetched_at,omitempty"`
	Error     string       `json:"error,omitempty"`
}

type UsageResponse struct {
	Slot    string              `json:"slot"`
	Account AccountUsageSummary `json:"account"`
	Quota   QuotaInfo           `json:"quota"`
	Since   string              `json:"since,omitempty"`
}
