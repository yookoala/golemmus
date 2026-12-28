package tui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

type hubPairRequestMsg wire.PendingPairRequestInfo
type hubPairResolvedMsg wire.PairResolvedParams

type hubPairCommandResultMsg struct {
	text string
	err  error
}

type pairHubClient interface {
	PairCreate(wire.PairCreateParams) (wire.PairCreateResult, error)
	PairListPending() (wire.PairListPendingResult, error)
	PairApprove(wire.PairApproveParams) (wire.PairApproveResult, error)
	PairDeny(wire.PairDenyParams) (wire.PairDenyResult, error)
	DevicesList(wire.DevicesListParams) (wire.DevicesListResult, error)
	DevicesRevoke(wire.DevicesRevokeParams) (wire.DevicesRevokeResult, error)
}

// SetPairRequestHandler registers a callback invoked when the hub broadcasts
// a new Option 2 pairing request from a Web UI client.
func (c *RemoteAgentClient) SetPairRequestHandler(handler func(wire.PendingPairRequestInfo)) {
	c.pairMu.Lock()
	c.pairRequestHandler = handler
	c.pairMu.Unlock()
}

// SetPairResolvedHandler registers a callback invoked when a pending Option 2
// pairing request resolves (approved, denied, expired, or cancelled).
func (c *RemoteAgentClient) SetPairResolvedHandler(handler func(wire.PairResolvedParams)) {
	c.pairMu.Lock()
	c.pairResolvedHandler = handler
	c.pairMu.Unlock()
}

func (c *RemoteAgentClient) PairCreate(params wire.PairCreateParams) (wire.PairCreateResult, error) {
	var result wire.PairCreateResult
	if err := c.call(wire.MethodPairCreate, params, &result); err != nil {
		return wire.PairCreateResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) PairListPending() (wire.PairListPendingResult, error) {
	var result wire.PairListPendingResult
	if err := c.call(wire.MethodPairListPending, nil, &result); err != nil {
		return wire.PairListPendingResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) PairApprove(params wire.PairApproveParams) (wire.PairApproveResult, error) {
	var result wire.PairApproveResult
	if err := c.call(wire.MethodPairApprove, params, &result); err != nil {
		return wire.PairApproveResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) PairDeny(params wire.PairDenyParams) (wire.PairDenyResult, error) {
	var result wire.PairDenyResult
	if err := c.call(wire.MethodPairDeny, params, &result); err != nil {
		return wire.PairDenyResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) DevicesList(params wire.DevicesListParams) (wire.DevicesListResult, error) {
	var result wire.DevicesListResult
	if err := c.call(wire.MethodDevicesList, params, &result); err != nil {
		return wire.DevicesListResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) DevicesRevoke(params wire.DevicesRevokeParams) (wire.DevicesRevokeResult, error) {
	var result wire.DevicesRevokeResult
	if err := c.call(wire.MethodDevicesRevoke, params, &result); err != nil {
		return wire.DevicesRevokeResult{}, err
	}
	return result, nil
}

func (m *BasicStateModel) appendPairingNotice(text string, state transcript.State) (BasicStateModel, tea.Cmd) {
	m.ensureConversation()
	m.Conversation.AppendNoticeWithTarget(text, state, "")
	m.bindActiveConversation(false)
	return *m, m.flushFinalizedScrollbackCmd()
}

func (m *BasicStateModel) applyPairRequest(msg hubPairRequestMsg) (BasicStateModel, tea.Cmd) {
	device := strings.TrimSpace(msg.DeviceName)
	if device == "" {
		device = "Web Client"
	}
	text := fmt.Sprintf("Pairing request from %s — code %s. Run /pair approve %s or /pair deny %s",
		device, msg.VerifyCode, msg.VerifyCode, msg.VerifyCode)
	return m.appendPairingNotice(text, transcript.StateSucceeded)
}

func (m *BasicStateModel) applyPairResolved(msg hubPairResolvedMsg) (BasicStateModel, tea.Cmd) {
	device := strings.TrimSpace(msg.DeviceName)
	if device == "" {
		device = "Web Client"
	}
	text := fmt.Sprintf("Pairing request %s (%s) %s.", msg.VerifyCode, device, msg.Status)
	return m.appendPairingNotice(text, transcript.StateSucceeded)
}

func (m *BasicStateModel) applyPairCommandResult(msg hubPairCommandResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.OutputBox.AppendError(msg.err)
		return *m, nil
	}
	if strings.TrimSpace(msg.text) == "" {
		return *m, nil
	}
	return m.appendPairingNotice(msg.text, transcript.StateSucceeded)
}

func (m *BasicStateModel) handlePairCommand(rawArgs string) (BasicStateModel, tea.Cmd) {
	client, ok := m.Agent.(pairHubClient)
	if !ok || client == nil {
		m.OutputBox.AppendError(errors.New("/pair requires a hub connection"))
		return *m, nil
	}
	fields := strings.Fields(rawArgs)
	if len(fields) == 0 {
		return *m, func() tea.Msg {
			res, err := client.PairCreate(wire.PairCreateParams{})
			if err != nil {
				return hubPairCommandResultMsg{err: err}
			}
			var lines []string
			lines = append(lines, fmt.Sprintf("One-time pairing code: %s (expires %s)", res.Code, res.ExpiresAt.Local().Format(time.Kitchen)))
			if res.PairingURL != "" {
				lines = append(lines, "Pairing URL: "+res.PairingURL)
			}
			if res.WSURL != "" && res.WSURL != res.PairingURL {
				lines = append(lines, "Local WS URL: "+res.WSURL)
			}
			return hubPairCommandResultMsg{text: strings.Join(lines, "\n")}
		}
	}

	sub := strings.ToLower(fields[0])
	switch sub {
	case "approve":
		if len(fields) < 2 {
			m.OutputBox.AppendError(errors.New("usage: /pair approve <verify-code>"))
			return *m, nil
		}
		code := fields[1]
		return *m, func() tea.Msg {
			res, err := client.PairApprove(wire.PairApproveParams{Code: code})
			if err != nil {
				return hubPairCommandResultMsg{err: err}
			}
			return hubPairCommandResultMsg{
				text: fmt.Sprintf("Approved device %s (%s) for user %s.", res.Device.Name, res.Device.ID, res.Device.UserID),
			}
		}
	case "deny":
		if len(fields) < 2 {
			m.OutputBox.AppendError(errors.New("usage: /pair deny <verify-code>"))
			return *m, nil
		}
		code := fields[1]
		return *m, func() tea.Msg {
			if _, err := client.PairDeny(wire.PairDenyParams{Code: code}); err != nil {
				return hubPairCommandResultMsg{err: err}
			}
			return hubPairCommandResultMsg{text: fmt.Sprintf("Denied pairing request %s.", code)}
		}
	case "pending":
		return *m, func() tea.Msg {
			res, err := client.PairListPending()
			if err != nil {
				return hubPairCommandResultMsg{err: err}
			}
			if len(res.Requests) == 0 {
				return hubPairCommandResultMsg{text: "No pending pairing requests."}
			}
			var lines []string
			lines = append(lines, "Pending pairing requests:")
			for _, req := range res.Requests {
				lines = append(lines, fmt.Sprintf("  %s  %s (expires %s)", req.VerifyCode, req.DeviceName, req.ExpiresAt.Local().Format(time.Kitchen)))
			}
			return hubPairCommandResultMsg{text: strings.Join(lines, "\n")}
		}
	case "devices":
		return *m, func() tea.Msg {
			res, err := client.DevicesList(wire.DevicesListParams{})
			if err != nil {
				return hubPairCommandResultMsg{err: err}
			}
			if len(res.Devices) == 0 {
				return hubPairCommandResultMsg{text: "No paired devices."}
			}
			var lines []string
			lines = append(lines, "Paired devices:")
			for _, dev := range res.Devices {
				lines = append(lines, fmt.Sprintf("  %s  %s (user=%s, last used %s)", dev.ID, dev.Name, dev.UserID, dev.LastUsedAt.Local().Format(time.RFC822)))
			}
			return hubPairCommandResultMsg{text: strings.Join(lines, "\n")}
		}
	case "revoke":
		if len(fields) < 2 {
			m.OutputBox.AppendError(errors.New("usage: /pair revoke <device-id>"))
			return *m, nil
		}
		deviceID := fields[1]
		return *m, func() tea.Msg {
			res, err := client.DevicesRevoke(wire.DevicesRevokeParams{DeviceID: deviceID})
			if err != nil {
				return hubPairCommandResultMsg{err: err}
			}
			if !res.Revoked {
				return hubPairCommandResultMsg{text: fmt.Sprintf("Device %s was not active or not found.", deviceID)}
			}
			return hubPairCommandResultMsg{
				text: fmt.Sprintf("Revoked device %s (disconnected %d active connection(s)).", deviceID, res.Disconnected),
			}
		}
	default:
		m.OutputBox.AppendError(errors.New("usage: /pair [approve <code> | deny <code> | pending | devices | revoke <device-id>]"))
		return *m, nil
	}
}
