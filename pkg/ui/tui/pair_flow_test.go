package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type fakePairAgentClient struct {
	*SimAgentClient
	created       bool
	approvedCode  string
	deniedCode    string
	revokedID     string
	pendingReqs   []wire.PendingPairRequestInfo
	pairedDevices []wire.PairedDeviceInfo
}

func (f *fakePairAgentClient) PairCreate(_ wire.PairCreateParams) (wire.PairCreateResult, error) {
	f.created = true
	return wire.PairCreateResult{
		Code:       "gpc_test123",
		PairingURL: "https://golemmus.github.io/app/#pair=gpc_test123",
		ExpiresAt:  time.Now().Add(5 * time.Minute),
	}, nil
}

func (f *fakePairAgentClient) PairListPending() (wire.PairListPendingResult, error) {
	return wire.PairListPendingResult{Requests: f.pendingReqs}, nil
}

func (f *fakePairAgentClient) PairApprove(p wire.PairApproveParams) (wire.PairApproveResult, error) {
	f.approvedCode = p.Code
	return wire.PairApproveResult{
		Device: wire.PairedDeviceInfo{ID: "dev-1", Name: "Chrome", UserID: "local"},
	}, nil
}

func (f *fakePairAgentClient) PairDeny(p wire.PairDenyParams) (wire.PairDenyResult, error) {
	f.deniedCode = p.Code
	return wire.PairDenyResult{Denied: true}, nil
}

func (f *fakePairAgentClient) DevicesList(_ wire.DevicesListParams) (wire.DevicesListResult, error) {
	return wire.DevicesListResult{Devices: f.pairedDevices}, nil
}

func (f *fakePairAgentClient) DevicesRevoke(p wire.DevicesRevokeParams) (wire.DevicesRevokeResult, error) {
	f.revokedID = p.DeviceID
	return wire.DevicesRevokeResult{Revoked: true, Disconnected: 1}, nil
}

func TestPairNotificationsAndSlashCommands(t *testing.T) {
	sim := NewSimAgentClient(SimAgentConfig{})
	fake := &fakePairAgentClient{
		SimAgentClient: sim,
		pendingReqs: []wire.PendingPairRequestInfo{
			{RequestID: "r1", VerifyCode: "482-917", DeviceName: "Pixel Chrome", ExpiresAt: time.Now().Add(time.Minute)},
		},
		pairedDevices: []wire.PairedDeviceInfo{
			{ID: "dev-1", Name: "Pixel Chrome", UserID: "local", LastUsedAt: time.Now()},
		},
	}

	m := NewBasicStateModel("")
	m.Agent = fake
	m.ViewWidth = 100
	m.ViewHeight = 30

	// 1. Incoming pair_request notification renders actionable notice.
	updated, _ := m.Update(hubPairRequestMsg{
		RequestID:  "r1",
		VerifyCode: "482-917",
		DeviceName: "Pixel Chrome",
	})
	m = updated.(BasicStateModel)
	snap := m.Conversation.Snapshot()
	if len(snap.Items) == 0 || !strings.Contains(snap.Items[len(snap.Items)-1].Text, "482-917") {
		t.Fatalf("expected pair request notice in transcript, got %+v", snap.Items)
	}

	// 2. Incoming pair_resolved notification renders resolved notice.
	updated, _ = m.Update(hubPairResolvedMsg{
		RequestID:  "r1",
		VerifyCode: "482-917",
		DeviceName: "Pixel Chrome",
		Status:     "approved",
	})
	m = updated.(BasicStateModel)
	snap = m.Conversation.Snapshot()
	if !strings.Contains(snap.Items[len(snap.Items)-1].Text, "approved") {
		t.Fatalf("expected pair resolved notice in transcript, got %+v", snap.Items)
	}

	// 3. `/pair` generates one-time code.
	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/pair"})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatalf("expected async cmd for /pair")
	}
	resMsg := cmd()
	updated, _ = m.Update(resMsg)
	m = updated.(BasicStateModel)
	if !fake.created {
		t.Fatalf("expected PairCreate to be called")
	}
	snap = m.Conversation.Snapshot()
	if !strings.Contains(snap.Items[len(snap.Items)-1].Text, "gpc_test123") {
		t.Fatalf("expected pairing code in transcript, got %q", snap.Items[len(snap.Items)-1].Text)
	}

	// 4. `/pair approve 482-917`
	updated, cmd = m.Update(component.InputSubmitMsg{Value: "/pair approve 482-917"})
	m = updated.(BasicStateModel)
	resMsg = cmd()
	updated, _ = m.Update(resMsg)
	m = updated.(BasicStateModel)
	if fake.approvedCode != "482-917" {
		t.Fatalf("expected approvedCode 482-917, got %q", fake.approvedCode)
	}

	// 5. `/pair deny 111-222`
	updated, cmd = m.Update(component.InputSubmitMsg{Value: "/pair deny 111-222"})
	m = updated.(BasicStateModel)
	resMsg = cmd()
	updated, _ = m.Update(resMsg)
	m = updated.(BasicStateModel)
	if fake.deniedCode != "111-222" {
		t.Fatalf("expected deniedCode 111-222, got %q", fake.deniedCode)
	}

	// 6. `/pair pending` & `/pair devices` & `/pair revoke dev-1`
	for _, input := range []string{"/pair pending", "/pair devices", "/pair revoke dev-1"} {
		updated, cmd = m.Update(component.InputSubmitMsg{Value: input})
		m = updated.(BasicStateModel)
		if cmd == nil {
			t.Fatalf("expected cmd for %q", input)
		}
		resMsg = cmd()
		updated, _ = m.Update(resMsg)
		m = updated.(BasicStateModel)
	}
	if fake.revokedID != "dev-1" {
		t.Fatalf("expected revokedID dev-1, got %q", fake.revokedID)
	}
}
