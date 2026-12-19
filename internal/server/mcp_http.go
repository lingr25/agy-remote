package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	mcpSecretHeader = "X-Agy-Mcp-Secret"
	maxMCPBodyBytes = 16 * 1024 * 1024
)

type mcpForwardFunc func(ctx context.Context, method string, rawReq []byte) ([]byte, error)

type mcpRoute struct {
	secret  string
	forward mcpForwardFunc
}

// LocalMCPServer exposes an ephemeral loopback-only Streamable HTTP MCP endpoint
// so `agy acp` (mcpCapabilities.http=true) can call back into the connected remote client
// without spawning per-session stdio proxy subprocesses.
type LocalMCPServer struct {
	ln     net.Listener
	srv    *http.Server
	mu     sync.RWMutex
	routes map[string]mcpRoute
}

func StartLocalMCPServer() (*LocalMCPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := &LocalMCPServer{
		ln:     ln,
		routes: map[string]mcpRoute{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/mcp/", m.handleMCP)
	m.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		if err := m.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[mcp-http] serve error: %v", err)
		}
	}()
	log.Printf("[mcp-http] listening on http://%s", ln.Addr().String())
	return m, nil
}

func (m *LocalMCPServer) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = m.srv.Shutdown(ctx)
}

func (m *LocalMCPServer) Register(id string, forward mcpForwardFunc) (urlStr, secret string) {
	secret = "ms_" + randomHex(24)
	m.mu.Lock()
	m.routes[id] = mcpRoute{secret: secret, forward: forward}
	m.mu.Unlock()
	return fmt.Sprintf("http://%s/mcp/%s", m.ln.Addr().String(), id), secret
}

func (m *LocalMCPServer) Unregister(id string) {
	m.mu.Lock()
	delete(m.routes, id)
	m.mu.Unlock()
}

type jsonRPCProbe struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func isNullOrEmptyID(id json.RawMessage) bool {
	s := strings.TrimSpace(string(id))
	return s == "" || s == "null"
}

func (m *LocalMCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/mcp/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	m.mu.RLock()
	rt, ok := m.routes[id]
	m.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	gotSecret := r.Header.Get(mcpSecretHeader)
	if subtle.ConstantTimeCompare([]byte(gotSecret), []byte(rt.secret)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Streamable HTTP SSE stream is optional; 405 tells the client POST-only mode.
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
		// continue below
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if len(body) > maxMCPBodyBytes {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	var probe jsonRPCProbe
	if err := json.Unmarshal(body, &probe); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	// JSON-RPC notifications (no id) MUST receive 202 Accepted with empty body.
	if isNullOrEmptyID(probe.ID) {
		w.Header().Set("Mcp-Session-Id", id)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	writeRPC := func(obj any) {
		out, _ := json.Marshal(obj)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", id)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	}

	switch probe.Method {
	case "initialize":
		protoVer := "2025-03-26"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(probe.Params, &p) == nil && p.ProtocolVersion != "" {
			protoVer = p.ProtocolVersion
		}
		writeRPC(map[string]any{
			"jsonrpc": "2.0",
			"id":      probe.ID,
			"result": map[string]any{
				"protocolVersion": protoVer,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "client_workspace", "version": "0.1.0"},
			},
		})
		return
	case "ping":
		writeRPC(map[string]any{"jsonrpc": "2.0", "id": probe.ID, "result": map[string]any{}})
		return
	case "tools/list", "tools/call":
		log.Printf("[mcp-http] forward %s (route=%s)", probe.Method, id)
		respBytes, err := rt.forward(r.Context(), probe.Method, body)
		if err != nil {
			log.Printf("[mcp-http] forward %s failed: %v", probe.Method, err)
			writeRPC(map[string]any{
				"jsonrpc": "2.0",
				"id":      probe.ID,
				"error":   map[string]any{"code": -32000, "message": err.Error()},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", id)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBytes)
		return
	default:
		writeRPC(map[string]any{
			"jsonrpc": "2.0",
			"id":      probe.ID,
			"error":   map[string]any{"code": -32601, "message": "method not found: " + probe.Method},
		})
		return
	}
}
