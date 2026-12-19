package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"

	"agy-remote/internal/proto"
)

const (
	AccessTokenTTL  = 30 * time.Minute
	RefreshTokenTTL = 60 * 24 * time.Hour

	scryptN      = 32768
	scryptR      = 8
	scryptP      = 1
	scryptKeyLen = 32
)

var (
	ErrInvalidCredentials = errors.New("invalid slot or password")
	ErrSlotDisabled       = errors.New("slot is disabled")
	ErrInvalidToken       = errors.New("invalid or expired token")
	ErrSlotExists         = errors.New("slot already exists")
	ErrSlotNotFound       = errors.New("slot not found")
	ErrInvalidSlotName    = errors.New("slot name must be 2-32 chars of [a-zA-Z0-9._-]")
	ErrWeakPassword       = errors.New("password must be at least 10 characters")
)

type Slot struct {
	Name         string    `json:"name"`
	PasswordHash string    `json:"password_hash"`
	Disabled     bool      `json:"disabled"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type AuthSession struct {
	ID              string    `json:"id"`
	Slot            string    `json:"slot"`
	DeviceLabel     string    `json:"device_label"`
	RefreshHash     string    `json:"refresh_hash"`
	PrevRefreshHash string    `json:"prev_refresh_hash,omitempty"`
	PrevGraceUntil  time.Time `json:"prev_grace_until,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	LastUsedAt      time.Time `json:"last_used_at"`
	ExpiresAt       time.Time `json:"expires_at"`
}

type authState struct {
	SigningKey string                  `json:"signing_key"`
	Slots      map[string]*Slot        `json:"slots"`
	Sessions   map[string]*AuthSession `json:"sessions"`
}

type AccessClaims struct {
	SessionID string `json:"sid"`
	Slot      string `json:"slot"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

type AuthStore struct {
	mu    sync.Mutex
	path  string
	mtime time.Time
	state authState
}

func OpenAuthStore(path string) (*AuthStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &AuthStore{path: path}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		s.state = authState{
			SigningKey: hex.EncodeToString(key),
			Slots:      map[string]*Slot{},
			Sessions:   map[string]*AuthSession{},
		}
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("parse auth state: %w", err)
	}
	if fi, err := os.Stat(path); err == nil {
		s.mtime = fi.ModTime()
	}
	if s.state.Slots == nil {
		s.state.Slots = map[string]*Slot{}
	}
	if s.state.Sessions == nil {
		s.state.Sessions = map[string]*AuthSession{}
	}
	if len(s.state.SigningKey) < 64 {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		s.state.SigningKey = hex.EncodeToString(key)
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *AuthStore) reloadLocked() {
	fi, err := os.Stat(s.path)
	if err != nil || !fi.ModTime().After(s.mtime) {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var st authState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	if st.Slots == nil {
		st.Slots = map[string]*Slot{}
	}
	if st.Sessions == nil {
		st.Sessions = map[string]*AuthSession{}
	}
	if len(st.SigningKey) >= 64 {
		s.state = st
		s.mtime = fi.ModTime()
	}
}

func (s *AuthStore) saveLocked() error {
	now := time.Now().UTC()
	for id, sess := range s.state.Sessions {
		if now.After(sess.ExpiresAt) {
			delete(s.state.Sessions, id)
		}
	}
	data, err := json.MarshalIndent(&s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp." + randomHex(6)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	if fi, err := os.Stat(s.path); err == nil {
		s.mtime = fi.ModTime()
	}
	return nil
}

func validateSlotName(name string) bool {
	if len(name) < 2 || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := scrypt.Key([]byte(password), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("scrypt$%d$%d$%d$%s$%s", scryptN, scryptR, scryptP, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return false
	}
	n, err1 := strconv.Atoi(parts[1])
	r, err2 := strconv.Atoi(parts[2])
	p, err3 := strconv.Atoi(parts[3])
	salt, err4 := hex.DecodeString(parts[4])
	want, err5 := hex.DecodeString(parts[5])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || len(want) == 0 {
		return false
	}
	got, err := scrypt.Key([]byte(password), salt, n, r, p, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *AuthStore) signAccessLocked(claims AccessClaims) (string, error) {
	key, err := hex.DecodeString(s.state.SigningKey)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encPayload := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("v1."))
	mac.Write([]byte(encPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return "v1." + encPayload + "." + sig, nil
}

func (s *AuthStore) AddSlot(name, password string) error {
	name = strings.TrimSpace(name)
	if !validateSlotName(name) {
		return ErrInvalidSlotName
	}
	if len(password) < 10 {
		return ErrWeakPassword
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.state.Slots[name]; exists {
		return ErrSlotExists
	}
	now := time.Now().UTC()
	s.state.Slots[name] = &Slot{
		Name:         name,
		PasswordHash: hash,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	return s.saveLocked()
}

func (s *AuthStore) SetPassword(name, password string) error {
	if len(password) < 10 {
		return ErrWeakPassword
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.state.Slots[name]
	if !ok {
		return ErrSlotNotFound
	}
	slot.PasswordHash = hash
	slot.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

func (s *AuthStore) SetDisabled(name string, disabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.state.Slots[name]
	if !ok {
		return ErrSlotNotFound
	}
	slot.Disabled = disabled
	slot.UpdatedAt = time.Now().UTC()
	if disabled {
		for id, sess := range s.state.Sessions {
			if sess.Slot == name {
				delete(s.state.Sessions, id)
			}
		}
	}
	return s.saveLocked()
}

func (s *AuthStore) DeleteSlot(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Slots[name]; !ok {
		return ErrSlotNotFound
	}
	delete(s.state.Slots, name)
	for id, sess := range s.state.Sessions {
		if sess.Slot == name {
			delete(s.state.Sessions, id)
		}
	}
	return s.saveLocked()
}

func (s *AuthStore) ListSlots() []Slot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Slot, 0, len(s.state.Slots))
	for _, sl := range s.state.Slots {
		cp := *sl
		cp.PasswordHash = ""
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *AuthStore) Login(slotName, password, deviceLabel string) (*proto.AuthResponse, error) {
	slotName = strings.TrimSpace(slotName)
	deviceLabel = strings.TrimSpace(deviceLabel)
	if len(deviceLabel) > 120 {
		deviceLabel = deviceLabel[:120]
	}

	s.mu.Lock()
	s.reloadLocked()
	slot, ok := s.state.Slots[slotName]
	var storedHash string
	var disabled bool
	if ok {
		storedHash = slot.PasswordHash
		disabled = slot.Disabled
	}
	s.mu.Unlock()

	if !ok || !verifyPassword(password, storedHash) {
		return nil, ErrInvalidCredentials
	}
	if disabled {
		return nil, ErrSlotDisabled
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	slot, ok = s.state.Slots[slotName]
	if !ok || slot.Disabled {
		return nil, ErrSlotDisabled
	}

	now := time.Now().UTC()
	sid := "s_" + randomHex(12)
	rt := "rt_" + randomToken(32)
	sess := &AuthSession{
		ID:          sid,
		Slot:        slotName,
		DeviceLabel: deviceLabel,
		RefreshHash: hashToken(rt),
		CreatedAt:   now,
		LastUsedAt:  now,
		ExpiresAt:   now.Add(RefreshTokenTTL),
	}
	s.state.Sessions[sid] = sess
	at, err := s.signAccessLocked(AccessClaims{
		SessionID: sid,
		Slot:      slotName,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(AccessTokenTTL).Unix(),
	})
	if err != nil {
		return nil, err
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return &proto.AuthResponse{
		AccessToken:      at,
		ExpiresIn:        int64(AccessTokenTTL.Seconds()),
		RefreshToken:     rt,
		RefreshExpiresAt: sess.ExpiresAt.Format(time.RFC3339),
		Slot:             slotName,
		SessionID:        sid,
	}, nil
}

func (s *AuthStore) Refresh(refreshToken string) (*proto.AuthResponse, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, ErrInvalidToken
	}
	h := hashToken(refreshToken)
	now := time.Now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()

	var matched *AuthSession
	for _, sess := range s.state.Sessions {
		if subtle.ConstantTimeCompare([]byte(sess.RefreshHash), []byte(h)) == 1 {
			matched = sess
			break
		}
		if sess.PrevRefreshHash != "" && subtle.ConstantTimeCompare([]byte(sess.PrevRefreshHash), []byte(h)) == 1 {
			if now.Before(sess.PrevGraceUntil) {
				matched = sess
				break
			}
			// Reuse of a rotated refresh token outside grace window -> revoke session.
			delete(s.state.Sessions, sess.ID)
			_ = s.saveLocked()
			return nil, ErrInvalidToken
		}
	}
	if matched == nil || now.After(matched.ExpiresAt) {
		if matched != nil {
			delete(s.state.Sessions, matched.ID)
			_ = s.saveLocked()
		}
		return nil, ErrInvalidToken
	}
	slot, ok := s.state.Slots[matched.Slot]
	if !ok || slot.Disabled {
		delete(s.state.Sessions, matched.ID)
		_ = s.saveLocked()
		return nil, ErrSlotDisabled
	}

	newRT := "rt_" + randomToken(32)
	matched.PrevRefreshHash = matched.RefreshHash
	matched.PrevGraceUntil = now.Add(15 * time.Second)
	matched.RefreshHash = hashToken(newRT)
	matched.LastUsedAt = now
	matched.ExpiresAt = now.Add(RefreshTokenTTL)

	at, err := s.signAccessLocked(AccessClaims{
		SessionID: matched.ID,
		Slot:      matched.Slot,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(AccessTokenTTL).Unix(),
	})
	if err != nil {
		return nil, err
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return &proto.AuthResponse{
		AccessToken:      at,
		ExpiresIn:        int64(AccessTokenTTL.Seconds()),
		RefreshToken:     newRT,
		RefreshExpiresAt: matched.ExpiresAt.Format(time.RFC3339),
		Slot:             matched.Slot,
		SessionID:        matched.ID,
	}, nil
}

func (s *AuthStore) VerifyAccess(token string) (*AccessClaims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return nil, ErrInvalidToken
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	key, err := hex.DecodeString(s.state.SigningKey)
	if err != nil {
		return nil, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("v1."))
	mac.Write([]byte(parts[1]))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(wantSig), []byte(parts[2])) != 1 {
		return nil, ErrInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrInvalidToken
	}
	var claims AccessClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, ErrInvalidToken
	}
	now := time.Now().UTC()
	if now.Unix() > claims.ExpiresAt {
		return nil, ErrInvalidToken
	}
	sess, ok := s.state.Sessions[claims.SessionID]
	if !ok || now.After(sess.ExpiresAt) || sess.Slot != claims.Slot {
		return nil, ErrInvalidToken
	}
	slot, ok := s.state.Slots[claims.Slot]
	if !ok || slot.Disabled {
		return nil, ErrInvalidToken
	}
	return &claims, nil
}

func (s *AuthStore) IsSessionActive(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	sess, ok := s.state.Sessions[sessionID]
	if !ok || time.Now().UTC().After(sess.ExpiresAt) {
		return false
	}
	slot, ok := s.state.Slots[sess.Slot]
	return ok && !slot.Disabled
}

func (s *AuthStore) RevokeByRefresh(refreshToken string) (string, error) {
	h := hashToken(strings.TrimSpace(refreshToken))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	for id, sess := range s.state.Sessions {
		if subtle.ConstantTimeCompare([]byte(sess.RefreshHash), []byte(h)) == 1 {
			delete(s.state.Sessions, id)
			return id, s.saveLocked()
		}
	}
	return "", nil
}

func (s *AuthStore) RevokeSessions(sessionID, slotName string, allOthers bool, keepSessionID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	var revoked []string
	for id, sess := range s.state.Sessions {
		if allOthers && id != keepSessionID {
			delete(s.state.Sessions, id)
			revoked = append(revoked, id)
			continue
		}
		if sessionID != "" && id == sessionID {
			delete(s.state.Sessions, id)
			revoked = append(revoked, id)
			continue
		}
		if slotName != "" && sess.Slot == slotName {
			delete(s.state.Sessions, id)
			revoked = append(revoked, id)
			continue
		}
	}
	if len(revoked) > 0 {
		if err := s.saveLocked(); err != nil {
			return revoked, err
		}
	}
	return revoked, nil
}

func (s *AuthStore) ListSessions(currentID string, activeWS map[string]bool) []proto.SessionInfo {
	return s.ListSessionsForSlot("", currentID, activeWS)
}

func (s *AuthStore) ListSessionsForSlot(slotFilter, currentID string, activeWS map[string]bool) []proto.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	now := time.Now().UTC()
	out := make([]proto.SessionInfo, 0, len(s.state.Sessions))
	for _, sess := range s.state.Sessions {
		if now.After(sess.ExpiresAt) {
			continue
		}
		if slotFilter != "" && sess.Slot != slotFilter {
			continue
		}
		out = append(out, proto.SessionInfo{
			SessionID:   sess.ID,
			Slot:        sess.Slot,
			DeviceLabel: sess.DeviceLabel,
			CreatedAt:   sess.CreatedAt.Format(time.RFC3339),
			LastUsedAt:  sess.LastUsedAt.Format(time.RFC3339),
			ExpiresAt:   sess.ExpiresAt.Format(time.RFC3339),
			ActiveWS:    activeWS != nil && activeWS[sess.ID],
			Current:     sess.ID == currentID,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastUsedAt > out[j].LastUsedAt })
	return out
}

// RevokeSessionsForSlot restricts revocation to sessions belonging to slotName (used by /auth/revoke).
func (s *AuthStore) RevokeSessionsForSlot(slotName, sessionID string, allOthers bool, currentID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	var revoked []string
	for id, sess := range s.state.Sessions {
		if sess.Slot != slotName {
			continue
		}
		if allOthers && id != currentID {
			delete(s.state.Sessions, id)
			revoked = append(revoked, id)
			continue
		}
		if sessionID != "" && id == sessionID {
			delete(s.state.Sessions, id)
			revoked = append(revoked, id)
			continue
		}
	}
	if len(revoked) > 0 {
		if err := s.saveLocked(); err != nil {
			return revoked, err
		}
	}
	return revoked, nil
}

// LoginRateLimiter limits failed/total login attempts per IP using a simple sliding window.
type LoginRateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	maxHits int
	hits    map[string][]time.Time
}

func NewLoginRateLimiter(window time.Duration, maxHits int) *LoginRateLimiter {
	return &LoginRateLimiter{
		window:  window,
		maxHits: maxHits,
		hits:    map[string][]time.Time{},
	}
}

func (l *LoginRateLimiter) Allow(ip string) bool {
	if ip == "" {
		ip = "unknown"
	}
	now := time.Now()
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()
	arr := l.hits[ip]
	kept := arr[:0]
	for _, t := range arr {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.maxHits {
		l.hits[ip] = kept
		return false
	}
	l.hits[ip] = append(kept, now)
	return true
}
