package hub

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

func pairedDeviceToWire(dev db.PairedDevice) wire.PairedDeviceInfo {
	return wire.PairedDeviceInfo{
		ID:          dev.ID,
		Name:        dev.Name,
		UserID:      dev.UserID,
		DisplayName: dev.DisplayName,
		CreatedAt:   dev.CreatedAt,
		LastUsedAt:  dev.LastUsedAt,
		RevokedAt:   dev.RevokedAt,
	}
}

func buildFragmentPairingURL(webBaseURL, signalURL, hubID, fingerprint, pairCode string) string {
	base := strings.TrimSpace(webBaseURL)
	if base == "" {
		return ""
	}
	if idx := strings.IndexByte(base, '#'); idx >= 0 {
		base = base[:idx]
	}
	frag := url.Values{}
	if signalURL != "" {
		frag.Set("signal", signalURL)
	}
	if hubID != "" {
		frag.Set("hub", hubID)
	}
	if fingerprint != "" {
		frag.Set("fp", fingerprint)
	}
	if pairCode != "" {
		frag.Set("pair", pairCode)
	}
	encoded := frag.Encode()
	if encoded == "" {
		return base
	}
	return base + "#" + encoded
}

func httpAddrToWebBaseURL(httpAddr string) string {
	addr := strings.TrimSpace(httpAddr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		if !strings.HasSuffix(addr, "/") {
			return addr + "/"
		}
		return addr
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	} else if strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	} else if strings.HasPrefix(addr, "[::]:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "[::]:")
	}
	return "http://" + addr + "/"
}

func (h *Hub) handlePairCreate(request wire.Request) (any, string) {
	if h.pairing == nil {
		return nil, "pairing is not enabled on this hub"
	}
	var params wire.PairCreateParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	var ttl time.Duration
	if params.TTLSeconds > 0 {
		ttl = time.Duration(params.TTLSeconds) * time.Second
	}
	rec, err := h.pairing.CreatePairingCode(PairingCodeOptions{
		TTL:         ttl,
		UserID:      params.UserID,
		DisplayName: params.DisplayName,
		Label:       params.Label,
	})
	if err != nil {
		return nil, err.Error()
	}

	info := h.pairing.EndpointInfo()
	webBase := strings.TrimSpace(params.WebURL)
	if webBase == "" {
		webBase = strings.TrimSpace(info.WebURL)
	}

	var pairingURL, wsURL string
	if info.HTTPAddr != "" {
		wsBase := httpAddrToWebBaseURL(info.HTTPAddr)
		wsURL = buildFragmentPairingURL(wsBase, "", "", "", rec.Code)
	}
	if info.SignalURL != "" && info.HubID != "" {
		if webBase == "" {
			webBase = "https://golemmus.github.io/app/"
		}
		pairingURL = buildFragmentPairingURL(webBase, info.SignalURL, info.HubID, info.Fingerprint, rec.Code)
	} else if webBase != "" {
		pairingURL = buildFragmentPairingURL(webBase, "", "", "", rec.Code)
	} else if wsURL != "" {
		pairingURL = wsURL
	}

	return wire.PairCreateResult{
		Code:       rec.Code,
		PairingURL: pairingURL,
		WSURL:      wsURL,
		ExpiresAt:  rec.ExpiresAt,
	}, ""
}

func (h *Hub) handlePairListPending() (any, string) {
	if h.pairing == nil {
		return wire.PairListPendingResult{Requests: []wire.PendingPairRequestInfo{}}, ""
	}
	reqs := h.pairing.ListPendingPairingRequests()
	if reqs == nil {
		reqs = []wire.PendingPairRequestInfo{}
	}
	return wire.PairListPendingResult{Requests: reqs}, ""
}

func (h *Hub) handlePairApprove(request wire.Request) (any, string) {
	if h.pairing == nil {
		return nil, "pairing is not enabled on this hub"
	}
	var params wire.PairApproveParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	dev, err := h.pairing.ApprovePairingRequest(params.Code, params.UserID, params.DisplayName, params.Label)
	if err != nil {
		return nil, err.Error()
	}
	return wire.PairApproveResult{Device: pairedDeviceToWire(dev)}, ""
}

func (h *Hub) handlePairDeny(request wire.Request) (any, string) {
	if h.pairing == nil {
		return nil, "pairing is not enabled on this hub"
	}
	var params wire.PairDenyParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if err := h.pairing.DenyPairingRequest(params.Code); err != nil {
		return nil, err.Error()
	}
	return wire.PairDenyResult{Denied: true}, ""
}

func (h *Hub) handleDevicesList(request wire.Request) (any, string) {
	database := h.database()
	if database == nil {
		return nil, "devices_list requires a hub database"
	}
	var params wire.DevicesListParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	rows, err := database.ListPairedDevices(params.IncludeRevoked)
	if err != nil {
		return nil, fmt.Sprintf("list paired devices: %v", err)
	}
	devices := make([]wire.PairedDeviceInfo, 0, len(rows))
	for _, row := range rows {
		devices = append(devices, pairedDeviceToWire(row))
	}
	return wire.DevicesListResult{Devices: devices}, ""
}

func (h *Hub) handleDevicesRevoke(request wire.Request) (any, string) {
	database := h.database()
	if database == nil {
		return nil, "devices_revoke requires a hub database"
	}
	var params wire.DevicesRevokeParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	deviceID := strings.TrimSpace(params.DeviceID)
	if deviceID == "" {
		return nil, "device_id is required"
	}
	revoked, err := database.RevokePairedDevice(deviceID)
	if err != nil {
		return nil, fmt.Sprintf("revoke paired device: %v", err)
	}
	disconnected := h.disconnectDevice(deviceID)
	return wire.DevicesRevokeResult{
		Revoked:      revoked,
		Disconnected: disconnected,
	}, ""
}
