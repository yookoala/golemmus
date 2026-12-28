package hub

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

const (
	DefaultPairingCodeTTL      = 5 * time.Minute
	MaxPairingCodeTTL          = 30 * time.Minute
	MaxActivePairingCodes      = 32
	DefaultApprovalRequestTTL  = 120 * time.Second
	MaxPendingApprovalRequests = 5

	PairingCodePrefix = "gpc_"
	DeviceTokenPrefix = "gdt_"
)

// PairingEndpointInfo describes the active web / WebRTC endpoints registered
// by `golemmus-hub serve` so `pair_create` can build ready-to-scan URLs.
type PairingEndpointInfo struct {
	WebURL      string
	SignalURL   string
	HubID       string
	Fingerprint string
	HTTPAddr    string
}

// PairingCodeOptions configures a single-use Option 1 pairing code.
type PairingCodeOptions struct {
	TTL         time.Duration
	UserID      string
	DisplayName string
	Label       string
}

// PairingCodeRecord is an active, unredeemed Option 1 pairing code.
type PairingCodeRecord struct {
	Code        string
	UserID      string
	DisplayName string
	Label       string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// PairingDecision is delivered to an unauthenticated Option 2 pair_request
// stream when an operator approves or denies the request.
type PairingDecision struct {
	Approved    bool
	Reason      string
	DeviceToken string
	Device      db.PairedDevice
	Principal   wire.Principal
}

type pendingPairingRequest struct {
	RequestID   string
	VerifyCode  string
	DeviceName  string
	ClientID    string
	ClientKind  string
	Username    string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	decisionCh  chan PairingDecision
}

func (r *pendingPairingRequest) info() wire.PendingPairRequestInfo {
	return wire.PendingPairRequestInfo{
		RequestID:  r.RequestID,
		VerifyCode: r.VerifyCode,
		DeviceName: r.DeviceName,
		ClientKind: r.ClientKind,
		CreatedAt:  r.CreatedAt,
		ExpiresAt:  r.ExpiresAt,
	}
}

// PairingManager owns Option 1 single-use pairing codes, Option 2 pending
// approval requests, and per-device token minting.
//
// Lock discipline: mu protects only the in-memory maps and endpoint info.
// Database I/O and network broadcasts are ALWAYS performed outside mu.
type PairingManager struct {
	db          *db.DB
	broadcast   func(method string, params any)
	nowFn       func() time.Time
	approvalTTL time.Duration

	mu      sync.Mutex
	codes   map[string]PairingCodeRecord
	pending map[string]*pendingPairingRequest
	info    PairingEndpointInfo
}

// NewPairingManager creates a PairingManager backed by database.
func NewPairingManager(database *db.DB, broadcast func(method string, params any)) *PairingManager {
	return &PairingManager{
		db:          database,
		broadcast:   broadcast,
		nowFn:       time.Now,
		approvalTTL: DefaultApprovalRequestTTL,
		codes:       make(map[string]PairingCodeRecord),
		pending:     make(map[string]*pendingPairingRequest),
	}
}

func (pm *PairingManager) now() time.Time {
	if pm != nil && pm.nowFn != nil {
		return pm.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (pm *PairingManager) emit(method string, params any) {
	if pm != nil && pm.broadcast != nil {
		pm.broadcast(method, params)
	}
}

// SetEndpointInfo records the hub's active web/WebRTC pairing metadata.
func (pm *PairingManager) SetEndpointInfo(info PairingEndpointInfo) {
	pm.mu.Lock()
	pm.info = info
	pm.mu.Unlock()
}

// EndpointInfo returns the hub's registered web/WebRTC pairing metadata.
func (pm *PairingManager) EndpointInfo() PairingEndpointInfo {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.info
}

// SetApprovalTTL overrides the Option 2 pending request TTL (used by tests).
func (pm *PairingManager) SetApprovalTTL(ttl time.Duration) {
	pm.mu.Lock()
	pm.approvalTTL = ttl
	pm.mu.Unlock()
}

func (pm *PairingManager) currentApprovalTTL() time.Duration {
	if pm.approvalTTL > 0 {
		return pm.approvalTTL
	}
	return DefaultApprovalRequestTTL
}

// generateRandomToken creates a prefixed base64url token with nBytes of entropy.
func generateRandomToken(prefix string, nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

// generateVerifyCode returns a cryptographically random 6-digit code formatted
// as NNN-NNN.
func generateVerifyCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("generate verification code: %w", err)
	}
	v := n.Int64()
	return fmt.Sprintf("%03d-%03d", v/1000, v%1000), nil
}

func normalizeVerifyCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r == '-' || r == ' ' || r == '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// pruneExpiredCodesLocked removes expired Option 1 codes. Caller must hold pm.mu.
func (pm *PairingManager) pruneExpiredCodesLocked(now time.Time) {
	for code, rec := range pm.codes {
		if !now.Before(rec.ExpiresAt) {
			delete(pm.codes, code)
		}
	}
}

// pruneExpiredPendingLocked removes expired Option 2 requests and returns them
// so the caller can broadcast NotifyPairResolved outside pm.mu.
func (pm *PairingManager) pruneExpiredPendingLocked(now time.Time) []wire.PairResolvedParams {
	var expired []wire.PairResolvedParams
	for id, req := range pm.pending {
		if !now.Before(req.ExpiresAt) {
			delete(pm.pending, id)
			expired = append(expired, wire.PairResolvedParams{
				RequestID:  req.RequestID,
				VerifyCode: req.VerifyCode,
				Status:     "expired",
				DeviceName: req.DeviceName,
			})
		}
	}
	return expired
}

func (pm *PairingManager) broadcastExpired(expired []wire.PairResolvedParams) {
	for _, item := range expired {
		pm.emit(wire.NotifyPairResolved, item)
	}
}

// CreatePairingCode creates a short-lived, single-use Option 1 pairing code.
func (pm *PairingManager) CreatePairingCode(opts PairingCodeOptions) (PairingCodeRecord, error) {
	if pm == nil {
		return PairingCodeRecord{}, errors.New("pairing manager is not initialized")
	}
	if pm.db == nil {
		return PairingCodeRecord{}, errors.New("pairing requires a hub database")
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultPairingCodeTTL
	}
	if ttl > MaxPairingCodeTTL {
		ttl = MaxPairingCodeTTL
	}
	code, err := generateRandomToken(PairingCodePrefix, 18)
	if err != nil {
		return PairingCodeRecord{}, err
	}
	now := pm.now()
	userID := normalizeUserID(opts.UserID)
	displayName := strings.TrimSpace(opts.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(opts.UserID)
	}
	if displayName == "" {
		displayName = userID
	}
	rec := PairingCodeRecord{
		Code:        code,
		UserID:      userID,
		DisplayName: displayName,
		Label:       strings.TrimSpace(opts.Label),
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
	}

	pm.mu.Lock()
	pm.pruneExpiredCodesLocked(now)
	if len(pm.codes) >= MaxActivePairingCodes {
		pm.mu.Unlock()
		return PairingCodeRecord{}, errors.New("too many active pairing codes")
	}
	pm.codes[code] = rec
	pm.mu.Unlock()
	return rec, nil
}

// RedeemPairingCode atomically consumes a single-use Option 1 pairing code,
// mints a per-device token (gdt_...), persists its SHA-256 hash in SQLite,
// and returns the raw token, PairedDevice record, and resolved Principal.
func (pm *PairingManager) RedeemPairingCode(code, deviceName, clientID, clientKind string) (string, db.PairedDevice, wire.Principal, error) {
	if pm == nil || pm.db == nil {
		return "", db.PairedDevice{}, wire.Principal{}, errors.New(authFailure)
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return "", db.PairedDevice{}, wire.Principal{}, errors.New(authFailure)
	}

	now := pm.now()
	var (
		matched    PairingCodeRecord
		matchedKey string
		found      bool
	)
	pm.mu.Lock()
	pm.pruneExpiredCodesLocked(now)
	for k, rec := range pm.codes {
		if subtle.ConstantTimeCompare([]byte(k), []byte(code)) == 1 {
			matched = rec
			matchedKey = k
			found = true
		}
	}
	if found {
		// Strictly single-use: delete immediately under lock before unlocking.
		delete(pm.codes, matchedKey)
	}
	pm.mu.Unlock()

	if !found || !now.Before(matched.ExpiresAt) {
		return "", db.PairedDevice{}, wire.Principal{}, errors.New(authFailure)
	}

	label := matched.Label
	if label == "" {
		label = strings.TrimSpace(deviceName)
	}
	if label == "" {
		label = "Web Client"
	}

	return pm.mintDeviceToken(label, matched.UserID, matched.DisplayName, clientID, clientKind)
}

func (pm *PairingManager) mintDeviceToken(deviceName, userID, displayName, clientID, clientKind string) (string, db.PairedDevice, wire.Principal, error) {
	if pm.db == nil {
		return "", db.PairedDevice{}, wire.Principal{}, errors.New("pairing requires a hub database")
	}
	rawToken, err := generateRandomToken(DeviceTokenPrefix, 32)
	if err != nil {
		return "", db.PairedDevice{}, wire.Principal{}, err
	}
	now := pm.now()
	normUser := normalizeUserID(userID)
	disp := strings.TrimSpace(displayName)
	if disp == "" {
		disp = normUser
	}
	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = "Web Client"
	}
	dev := db.PairedDevice{
		ID:          uuid.NewString(),
		Name:        name,
		UserID:      normUser,
		DisplayName: disp,
		TokenHash:   db.HashDeviceToken(rawToken),
		CreatedAt:   now,
		LastUsedAt:  now,
	}
	if err := pm.db.CreatePairedDevice(&dev); err != nil {
		return "", db.PairedDevice{}, wire.Principal{}, fmt.Errorf("persist paired device: %w", err)
	}
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		cid = uuid.NewString()
	}
	principal := wire.Principal{
		UserID:      dev.UserID,
		DisplayName: dev.DisplayName,
		Role:        "member",
		ClientID:    cid,
		ClientKind:  strings.TrimSpace(clientKind),
		DeviceID:    dev.ID,
	}
	return rawToken, dev, principal, nil
}

// SubmitApprovalRequest registers an unauthenticated Option 2 pairing request,
// broadcasts NotifyPairRequest to authenticated clients, and returns the
// challenge metadata, a decision channel, and a cleanup function that resolves
// the request as expired/cancelled if it is still pending.
func (pm *PairingManager) SubmitApprovalRequest(
	deviceName, clientID, clientKind, username, displayName string,
) (wire.PendingPairRequestInfo, <-chan PairingDecision, func(status string), error) {
	if pm == nil || pm.db == nil {
		return wire.PendingPairRequestInfo{}, nil, nil, errors.New("pairing requires a hub database")
	}
	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = "Web Client"
	}
	now := pm.now()

	pm.mu.Lock()
	expired := pm.pruneExpiredPendingLocked(now)
	if len(pm.pending) >= MaxPendingApprovalRequests {
		pm.mu.Unlock()
		pm.broadcastExpired(expired)
		return wire.PendingPairRequestInfo{}, nil, nil, errors.New("too many pending pairing requests")
	}
	var verifyCode string
	for attempts := 0; attempts < 16; attempts++ {
		candidate, err := generateVerifyCode()
		if err != nil {
			pm.mu.Unlock()
			pm.broadcastExpired(expired)
			return wire.PendingPairRequestInfo{}, nil, nil, err
		}
		collision := false
		for _, existing := range pm.pending {
			if existing.VerifyCode == candidate {
				collision = true
				break
			}
		}
		if !collision {
			verifyCode = candidate
			break
		}
	}
	if verifyCode == "" {
		pm.mu.Unlock()
		pm.broadcastExpired(expired)
		return wire.PendingPairRequestInfo{}, nil, nil, errors.New("failed to allocate verification code")
	}

	req := &pendingPairingRequest{
		RequestID:   uuid.NewString(),
		VerifyCode:  verifyCode,
		DeviceName:  name,
		ClientID:    strings.TrimSpace(clientID),
		ClientKind:  strings.TrimSpace(clientKind),
		Username:    strings.TrimSpace(username),
		DisplayName: strings.TrimSpace(displayName),
		CreatedAt:   now,
		ExpiresAt:   now.Add(pm.currentApprovalTTL()),
		decisionCh:  make(chan PairingDecision, 1),
	}
	pm.pending[req.RequestID] = req
	info := req.info()
	pm.mu.Unlock()

	pm.broadcastExpired(expired)
	pm.emit(wire.NotifyPairRequest, info)

	cleanup := func(status string) {
		if status == "" {
			status = "cancelled"
		}
		pm.mu.Lock()
		removed, ok := pm.pending[req.RequestID]
		if ok {
			delete(pm.pending, req.RequestID)
		}
		pm.mu.Unlock()
		if ok {
			pm.emit(wire.NotifyPairResolved, wire.PairResolvedParams{
				RequestID:  removed.RequestID,
				VerifyCode: removed.VerifyCode,
				Status:     status,
				DeviceName: removed.DeviceName,
			})
		}
	}
	return info, req.decisionCh, cleanup, nil
}

// ApprovePairingRequest approves a pending Option 2 request matching codeOrID
// (accepting "482-917", "482917", or the RequestID), mints a per-device token,
// persists it, and delivers the approval decision to the waiting stream.
func (pm *PairingManager) ApprovePairingRequest(codeOrID, userOverride, displayOverride, labelOverride string) (db.PairedDevice, error) {
	if pm == nil || pm.db == nil {
		return db.PairedDevice{}, errors.New("pairing requires a hub database")
	}
	normQuery := normalizeVerifyCode(codeOrID)
	trimmedQuery := strings.TrimSpace(codeOrID)
	if trimmedQuery == "" {
		return db.PairedDevice{}, errors.New("verification code is required")
	}

	now := pm.now()
	pm.mu.Lock()
	expired := pm.pruneExpiredPendingLocked(now)
	var target *pendingPairingRequest
	for id, req := range pm.pending {
		if id == trimmedQuery || (normQuery != "" && normalizeVerifyCode(req.VerifyCode) == normQuery) {
			target = req
			delete(pm.pending, id)
			break
		}
	}
	pm.mu.Unlock()

	pm.broadcastExpired(expired)
	if target == nil {
		return db.PairedDevice{}, fmt.Errorf("no pending pairing request matches %q", codeOrID)
	}

	userID := strings.TrimSpace(userOverride)
	if userID == "" {
		userID = target.Username
	}
	displayName := strings.TrimSpace(displayOverride)
	if displayName == "" {
		displayName = target.DisplayName
	}
	if displayName == "" && strings.TrimSpace(userOverride) != "" {
		displayName = strings.TrimSpace(userOverride)
	}
	label := strings.TrimSpace(labelOverride)
	if label == "" {
		label = target.DeviceName
	}

	rawToken, dev, principal, err := pm.mintDeviceToken(label, userID, displayName, target.ClientID, target.ClientKind)
	if err != nil {
		target.decisionCh <- PairingDecision{
			Approved: false,
			Reason:   "failed to persist paired device",
		}
		pm.emit(wire.NotifyPairResolved, wire.PairResolvedParams{
			RequestID:  target.RequestID,
			VerifyCode: target.VerifyCode,
			Status:     "denied",
			DeviceName: target.DeviceName,
		})
		return db.PairedDevice{}, err
	}

	target.decisionCh <- PairingDecision{
		Approved:    true,
		DeviceToken: rawToken,
		Device:      dev,
		Principal:   principal,
	}
	pm.emit(wire.NotifyPairResolved, wire.PairResolvedParams{
		RequestID:  target.RequestID,
		VerifyCode: target.VerifyCode,
		Status:     "approved",
		DeviceID:   dev.ID,
		DeviceName: dev.Name,
	})
	return dev, nil
}

// DenyPairingRequest denies a pending Option 2 request matching codeOrID.
func (pm *PairingManager) DenyPairingRequest(codeOrID string) error {
	if pm == nil {
		return errors.New("pairing manager is not initialized")
	}
	normQuery := normalizeVerifyCode(codeOrID)
	trimmedQuery := strings.TrimSpace(codeOrID)
	if trimmedQuery == "" {
		return errors.New("verification code is required")
	}

	now := pm.now()
	pm.mu.Lock()
	expired := pm.pruneExpiredPendingLocked(now)
	var target *pendingPairingRequest
	for id, req := range pm.pending {
		if id == trimmedQuery || (normQuery != "" && normalizeVerifyCode(req.VerifyCode) == normQuery) {
			target = req
			delete(pm.pending, id)
			break
		}
	}
	pm.mu.Unlock()

	pm.broadcastExpired(expired)
	if target == nil {
		return fmt.Errorf("no pending pairing request matches %q", codeOrID)
	}

	target.decisionCh <- PairingDecision{
		Approved: false,
		Reason:   "pairing denied",
	}
	pm.emit(wire.NotifyPairResolved, wire.PairResolvedParams{
		RequestID:  target.RequestID,
		VerifyCode: target.VerifyCode,
		Status:     "denied",
		DeviceName: target.DeviceName,
	})
	return nil
}

// ListPendingPairingRequests returns all currently active pending Option 2
// requests sorted by CreatedAt ascending.
func (pm *PairingManager) ListPendingPairingRequests() []wire.PendingPairRequestInfo {
	if pm == nil {
		return nil
	}
	now := pm.now()
	pm.mu.Lock()
	expired := pm.pruneExpiredPendingLocked(now)
	out := make([]wire.PendingPairRequestInfo, 0, len(pm.pending))
	for _, req := range pm.pending {
		out = append(out, req.info())
	}
	pm.mu.Unlock()

	pm.broadcastExpired(expired)
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].RequestID < out[j].RequestID
	})
	return out
}
