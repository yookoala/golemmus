package tui

import (
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// HubClient is the unified hub capability interface for the TUI, covering
// session lifecycle/browsing/paging, remote executor RPCs, and subagent
// snapshot inspection on top of AgentClient. Both *RemoteAgentClient (real hub)
// and *SimAgentClient (simulation / mock mode) satisfy it.
type HubClient interface {
	AgentClient
	SessionDirectory() string

	// Session lifecycle, listing, and transcript paging
	CreateSession(directory string) (wire.SessionsAttachResult, error)
	AttachSession(sessionID string) (wire.SessionsAttachResult, error)
	ViewSession(sessionID string) (wire.SessionsAttachResult, error)
	DetachSession(sessionID string) error
	DeleteSession(sessionID string) error
	WatchSession(attach wire.SessionsAttachResult) (wire.EventsSubscribeResult, error)
	CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error)
	TranscriptWindow(sessionID string, limit int, beforeItemID string) (wire.TranscriptTailResult, error)
	SessionsList(directory string) ([]component.SessionBrowserRow, error)
	SessionsDirectories() ([]string, error)
	HubDirs(params wire.HubDirsParams) (wire.HubDirsResult, error)
	HubRecentDirs() (wire.HubRecentDirsResult, error)
	HubMkdir(params wire.HubMkdirParams) (wire.HubMkdirResult, error)

	// Executor RPCs
	ExecutorsList() (wire.ExecutorsListResult, error)
	ExecutorsConnect(profileID string) (wire.ExecutorsOpResult, error)
	ExecutorsCreate(params wire.ExecutorsCreateParams) (wire.ExecutorsOpResult, error)
	ExecutorsDelete(profileID string) error
	ExecutorsDirs(params wire.ExecutorsDirsParams) (wire.ExecutorsDirsResult, error)
	ExecutorSwitch(executorID string) (wire.ExecutorSwitchResult, error)

	// Light Sandbox RPCs
	SandboxProfileCreate(params wire.SandboxProfileCreateParams) (wire.SandboxProfileInfo, error)
	SandboxProfileDelete(profileID string) error
	SandboxLocalPaths(params wire.SandboxLocalPathsParams) (wire.SandboxLocalPathsResult, error)
	SandboxValidatePath(params wire.SandboxValidatePathParams) (wire.SandboxValidatePathResult, error)
	SandboxStart(params wire.SandboxStartParams) (wire.SandboxStartResult, error)
	SandboxCancel() error

	// Subagent inspection and control
	SubagentsState(sessionID string) (wire.SubagentsStateResult, error)
	TerminateSubagent(subagentID, reason string) error
	BackgroundSubagent(subagentID string) (bool, error)

	// Bash job monitoring and control
	BashJobsState(sessionID string) (wire.BashJobsStateResult, error)
	BashJobInspect(jobID, callID string) (wire.BashJobInspectResult, error)
	BashJobTerminate(jobID, callID string) error
	BackgroundBash() bool
}

var (
	_ HubClient = (*RemoteAgentClient)(nil)
	_ HubClient = (*SimAgentClient)(nil)
)

// hubClient resolves the unified HubClient capability from g.Agent.
func (g *GlobalState) hubClient() (HubClient, bool) {
	client, ok := g.Agent.(HubClient)
	return client, ok
}
