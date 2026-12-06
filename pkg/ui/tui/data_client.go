package tui

import (
	"net"
	"strings"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DataClient is the TUI's data seam: prompt history and TUI settings move
// through it instead of a direct database handle. *db.DB satisfies it
// structurally (the sim harness path); RemoteAgentClient serves it over the
// hub wire protocol.
type DataClient interface {
	ListPrompts() ([]db.PromptHistory, error)
	RecordPromptEntry(content string) (db.PromptHistory, error)
	GetTUISettings() (map[string]string, error)
	SetTUISetting(key, value string) error
}

// dataClient resolves the seam for a state: the wired DataClient, or nil
// when none exists (no data commands are issued then).
func (g *GlobalState) dataClient() DataClient {
	return g.Data
}

// DialHub opens an authenticated connection to a hub daemon: an address
// containing "/" (or no host:port colon) is a unix socket path, anything
// else is a TCP address. The auth first frame is part of dialing.
func DialHub(address, token string) (*RemoteAgentClient, error) {
	network := "unix"
	if strings.Contains(address, ":") && !strings.Contains(address, "/") {
		network = "tcp"
	}
	conn, err := net.Dial(network, address)
	if err != nil {
		return nil, err
	}
	client := NewRemoteAgentClient(conn)
	if err := client.Authenticate(token); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// Ping health-checks the hub connection.
func (c *RemoteAgentClient) Ping() error {
	return c.call(wire.MethodPing, nil, nil)
}

// ListPrompts fetches the hub's prompt history table.
func (c *RemoteAgentClient) ListPrompts() ([]db.PromptHistory, error) {
	var records []wire.PromptRecord
	if err := c.call(wire.MethodPromptHistoryList, nil, &records); err != nil {
		return nil, err
	}
	prompts := make([]db.PromptHistory, 0, len(records))
	for _, record := range records {
		prompts = append(prompts, db.PromptHistory{ID: record.ID, Content: record.Content, CreatedAt: record.CreatedAt})
	}
	return prompts, nil
}

// RecordPromptEntry inserts one submitted prompt into the hub's table.
func (c *RemoteAgentClient) RecordPromptEntry(content string) (db.PromptHistory, error) {
	var record wire.PromptRecord
	if err := c.call(wire.MethodPromptHistoryRecord, wire.PromptHistoryRecordParams{Content: content}, &record); err != nil {
		return db.PromptHistory{}, err
	}
	return db.PromptHistory{ID: record.ID, Content: record.Content, CreatedAt: record.CreatedAt}, nil
}

// GetTUISettings fetches the hub's TUI settings map.
func (c *RemoteAgentClient) GetTUISettings() (map[string]string, error) {
	var result wire.SettingsResult
	if err := c.call(wire.MethodSettingsGet, nil, &result); err != nil {
		return nil, err
	}
	return result.Settings, nil
}

// SetTUISetting writes one TUI setting through the hub.
func (c *RemoteAgentClient) SetTUISetting(key, value string) error {
	return c.call(wire.MethodSettingsSet, wire.SettingsSetParams{Key: key, Value: value}, nil)
}

// NewestAvailableSession asks the hub for the newest conversation session it
// can take for a resume. available=false means none qualifies; that is a
// fresh-start signal, not an error.
func (c *RemoteAgentClient) NewestAvailableSession(directory string) (wire.SessionSummary, bool, error) {
	var result wire.NewestAvailableResult
	if err := c.call(wire.MethodSessionsNewestAvailable, wire.NewestAvailableParams{Directory: directory}, &result); err != nil {
		return wire.SessionSummary{}, false, err
	}
	return result.Session, result.Available, nil
}

// SessionsExport exports one or more conversation sessions from the hub as a
// .tar.gz archive.
func (c *RemoteAgentClient) SessionsExport(params wire.SessionsExportParams) (wire.SessionsExportResult, error) {
	var result wire.SessionsExportResult
	if err := c.call(wire.MethodSessionsExport, params, &result); err != nil {
		return wire.SessionsExportResult{}, err
	}
	return result, nil
}

// SessionsImport imports one or more conversation sessions from an archive
// into the hub's database.
func (c *RemoteAgentClient) SessionsImport(params wire.SessionsImportParams) (wire.SessionsImportResult, error) {
	var result wire.SessionsImportResult
	if err := c.call(wire.MethodSessionsImport, params, &result); err != nil {
		return wire.SessionsImportResult{}, err
	}
	return result, nil
}
