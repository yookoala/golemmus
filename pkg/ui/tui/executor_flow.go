package tui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// RemoteConnector establishes a remote daemon connection for a saved profile.
type RemoteConnector interface {
	Connect(context.Context, db.RemoteExecutorProfile, ssh.ProgressFunc) (RemoteExecutorConnection, error)
}

// RemoteExecutorConnection exposes daemon session and directory operations for
// the executor setup workflow.
type RemoteExecutorConnection interface {
	Ping() executor.PingResult
	ListSessions(context.Context) ([]executor.SessionSummary, error)
	AttachSession(context.Context, string, string, string) (executor.SessionSummary, error)
	CreateSession(context.Context, string, string, string) (executor.SessionSummary, error)
	ListDirectories(context.Context, string) ([]string, bool, error)
	MakeDirectory(context.Context, string) error
	NewExecutor(executor.Identity, executor.SessionSummary, string) executor.Executor
	DefaultWorkDir() string
	Close() error
}

type sshRemoteConnector struct{}

func (sshRemoteConnector) Connect(ctx context.Context, profile db.RemoteExecutorProfile, progress ssh.ProgressFunc) (RemoteExecutorConnection, error) {
	runner := ssh.NewExecRunner()
	target := ssh.Target{Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname}
	platform, err := ssh.EnsureRemoteExecutor(ctx, runner, target, executorBuildVersion(), progress)
	if err != nil {
		return nil, err
	}
	dialer := ssh.NewBridgeDialer(runner, target)
	client, ping, err := executor.ConnectRemote(ctx, dialer)
	if err != nil {
		return nil, fmt.Errorf("connect to remote executor daemon: %w", err)
	}
	if platform.OS != "" {
		ping.OS = platform.OS
	}
	if platform.Arch != "" {
		ping.Arch = platform.Arch
	}
	return &remoteExecutorConnection{client: client, dialer: dialer, ping: ping}, nil
}

func executorBuildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

type remoteExecutorConnection struct {
	client *executor.RemoteClient
	dialer executor.StreamDialer
	ping   executor.PingResult
}

func (c *remoteExecutorConnection) Ping() executor.PingResult { return c.ping }
func (c *remoteExecutorConnection) ListSessions(ctx context.Context) ([]executor.SessionSummary, error) {
	return c.client.ListSessions(ctx)
}
func (c *remoteExecutorConnection) AttachSession(ctx context.Context, sessionID, agentID, password string) (executor.SessionSummary, error) {
	return c.client.AttachSession(ctx, sessionID, agentID, password)
}
func (c *remoteExecutorConnection) CreateSession(ctx context.Context, agentID, password, workDir string) (executor.SessionSummary, error) {
	return c.client.CreateSession(ctx, agentID, password, workDir)
}
func (c *remoteExecutorConnection) ListDirectories(ctx context.Context, prefix string) ([]string, bool, error) {
	return c.client.ListDirectories(ctx, prefix)
}
func (c *remoteExecutorConnection) MakeDirectory(ctx context.Context, path string) error {
	return c.client.MakeDirectory(ctx, path)
}
func (c *remoteExecutorConnection) NewExecutor(identity executor.Identity, summary executor.SessionSummary, password string) executor.Executor {
	return executor.NewRemoteExecutor(identity, summary, password, c.dialer, c.client)
}
func (c *remoteExecutorConnection) DefaultWorkDir() string { return "~/" }
func (c *remoteExecutorConnection) Close() error {
	if c.client == nil {
		return nil
	}
	return c.client.Close()
}

type mockRemoteConnector struct {
	mu     sync.Mutex
	daemon *executor.Daemon
	root   string
	closed bool
}

func newMockRemoteConnector() *mockRemoteConnector { return &mockRemoteConnector{} }

func (c *mockRemoteConnector) Connect(ctx context.Context, _ db.RemoteExecutorProfile, _ ssh.ProgressFunc) (RemoteExecutorConnection, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("mock remote executor is closed")
	}
	if c.daemon == nil {
		root, err := os.MkdirTemp("", "golemmus-tui-remote-")
		if err != nil {
			c.mu.Unlock()
			return nil, err
		}
		c.root = root
		if err := os.MkdirAll(filepath.Join(root, "workspace"), 0755); err != nil {
			c.mu.Unlock()
			return nil, err
		}
		c.daemon = executor.NewDaemon("mock", 0)
	}
	daemon, root := c.daemon, c.root
	c.mu.Unlock()
	dialer := executor.StreamDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		client, server := net.Pipe()
		go daemon.ServeConn(server)
		stream := &contextBoundStream{ReadWriteCloser: client}
		stream.stop = context.AfterFunc(ctx, func() { _ = client.Close() })
		return stream, nil
	})
	client, ping, err := executor.ConnectRemote(ctx, dialer)
	if err != nil {
		return nil, err
	}
	return &mockRemoteExecutorConnection{
		remoteExecutorConnection: &remoteExecutorConnection{client: client, dialer: dialer, ping: ping},
		defaultWorkDir:           filepath.Join(root, "workspace"),
	}, nil
}

func (c *mockRemoteConnector) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	daemon, root := c.daemon, c.root
	c.mu.Unlock()
	if daemon != nil {
		_ = daemon.Close()
	}
	if root != "" {
		return os.RemoveAll(root)
	}
	return nil
}

type mockRemoteExecutorConnection struct {
	*remoteExecutorConnection
	defaultWorkDir string
}

func (c *mockRemoteExecutorConnection) DefaultWorkDir() string { return c.defaultWorkDir }

type contextBoundStream struct {
	io.ReadWriteCloser
	stop     func() bool
	close    sync.Once
	closeErr error
}

func (s *contextBoundStream) Close() error {
	s.close.Do(func() {
		if s.stop != nil {
			s.stop()
		}
		s.closeErr = s.ReadWriteCloser.Close()
	})
	return s.closeErr
}

type executorFlowState struct {
	token      string
	profile    db.RemoteExecutorProfile
	connection RemoteExecutorConnection
	cancel     context.CancelFunc
	// hub is set when the flow runs over the Phase 5 hub executor RPCs: every
	// remote-executor operation is a hub call and there is no in-process
	// connection to close. saved marks whether the flow's profile already
	// exists hub-side (connect/credential path) or is an ad-hoc setup host
	// the hub only dials through the dirs/create RPCs.
	hub   hubExecutorClient
	saved bool
}

type executorConnectResultMsg struct {
	token      string
	profile    db.RemoteExecutorProfile
	connection RemoteExecutorConnection
	err        error
}

type executorAttachResultMsg struct {
	token      string
	profile    db.RemoteExecutorProfile
	connection RemoteExecutorConnection
	credential *db.ExecutorSessionCredential
	summary    executor.SessionSummary
	err        error
}

type executorDirectoriesResultMsg struct {
	token       string
	prefix      string
	directories []string
	exact       bool
	err         error
}

type executorSwitchResultMsg struct {
	token      string
	profile    db.RemoteExecutorProfile
	connection RemoteExecutorConnection
	executor   executor.Executor
	local      bool
	err        error
}

type executorWorkDirResultMsg struct {
	token      string
	profile    db.RemoteExecutorProfile
	connection RemoteExecutorConnection
	executor   executor.Executor
	summary    executor.SessionSummary
	err        error
}

// executorDatabase resolves the sim/local executor persistence: the Data
// seam when the harness wired a direct *db.DB (sim harness path). Hub-mode
// profiles and credentials travel through hub RPCs instead, so a hub data
// client resolves to nil here.
func (m *BasicStateModel) executorDatabase() *db.DB {
	if database, ok := m.Data.(*db.DB); ok {
		return database
	}
	return nil
}

func (m *BasicStateModel) hasActiveSubagents() bool {
	if m.GlobalState.HasRunningSubagents() {
		return true
	}
	active, ok := m.Agent.(interface{ HasActiveSubagents() bool })
	return ok && active.HasActiveSubagents()
}

func (m *BasicStateModel) openExecutorsPopup() (BasicStateModel, tea.Cmd) {
	if m.hasActiveSubagents() {
		m.ensureConversation()
		m.Conversation.AppendError(errors.New("cannot switch executor while subagents are running"))
		m.SessionError = "Cannot switch executor while subagents are running"
		m.OutputBox.Refresh()
		m.syncViewedTab(time.Now())
		return *m, nil
	}
	if hub, ok := m.Agent.(hubExecutorClient); ok {
		return m.openExecutorsPopupOverHub(hub)
	}
	if m.RemoteConnector == nil {
		if simulated, ok := m.Agent.(*SimAgentClient); ok {
			m.RemoteConnector = simulated.remoteConnector()
		} else {
			m.RemoteConnector = sshRemoteConnector{}
		}
	}
	profiles := []db.RemoteExecutorProfile(nil)
	if m.executorDatabase() != nil {
		var err error
		profiles, err = m.executorDatabase().ListRemoteExecutorProfiles()
		if err != nil {
			m.ensureConversation()
			m.Conversation.AppendError(fmt.Errorf("load remote executor profiles: %w", err))
			m.OutputBox.Refresh()
			return *m, nil
		}
	}
	hosts, err := ssh.LoadUserConfig()
	if err != nil {
		m.ensureConversation()
		m.Conversation.AppendError(err)
		m.OutputBox.Refresh()
	}
	m.ExecutorsPopup = component.NewExecutorsPopupModel(profiles, m.effectiveExecutorID(), hosts)
	m.ExecutorsPopupVisible = true
	m.Focus = FocusExecutorsPopup
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

func (m *BasicStateModel) closeExecutorsPopup() (BasicStateModel, tea.Cmd) {
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	if m.executorFlow != nil {
		m.executorFlow.cancel()
		if m.executorFlow.connection != nil {
			_ = m.executorFlow.connection.Close()
		}
		m.executorFlow = nil
	}
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) startExecutorConnection(profile db.RemoteExecutorProfile) (BasicStateModel, tea.Cmd) {
	if hub, ok := m.Agent.(hubExecutorClient); ok {
		return m.startExecutorConnectionOverHub(hub, profile)
	}
	if m.RemoteConnector == nil {
		if simulated, ok := m.Agent.(*SimAgentClient); ok {
			m.RemoteConnector = simulated.remoteConnector()
		} else {
			m.RemoteConnector = sshRemoteConnector{}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	token := uuid.NewString()
	m.executorFlow = &executorFlowState{token: token, profile: profile, cancel: cancel}
	m.ExecutorsPopup.Mode = component.ExecutorsModeConnecting
	m.ExecutorsPopup.ConnectingLabel = profile.Label()
	m.ExecutorsPopup.Status = "Connecting to " + profile.Label() + "..."
	connector := m.RemoteConnector
	return *m, func() tea.Msg {
		connection, err := connector.Connect(ctx, profile, func(string) {})
		return executorConnectResultMsg{token: token, profile: profile, connection: connection, err: err}
	}
}

func (m *BasicStateModel) handleExecutorConnectResult(msg executorConnectResultMsg) (BasicStateModel, tea.Cmd) {
	if m.executorFlow == nil || m.executorFlow.token != msg.token || !m.ExecutorsPopupVisible {
		if msg.connection != nil {
			_ = msg.connection.Close()
		}
		return *m, nil
	}
	if msg.err != nil {
		m.executorFlow.cancel()
		m.executorFlow = nil
		m.appendExecutorError(fmt.Errorf("connect remote executor: %w", msg.err))
		m.ExecutorsPopupVisible = false
		m.Focus = FocusInputBox
		return *m, m.InputBox.Focus()
	}
	m.executorFlow.connection = msg.connection
	if msg.profile.ID != "" && m.executorDatabase() != nil {
		credential, err := m.executorDatabase().GetExecutorSessionCredential(m.localExecutorSessionKey(), msg.profile.ID)
		if err != nil {
			return m.executorConnectionFailed(fmt.Errorf("load executor session credential: %w", err))
		}
		if credential != nil {
			return *m, attachExecutorSession(msg.token, msg.profile, msg.connection, credential)
		}
	}
	return m.openExecutorWorkDir()
}

func (m *BasicStateModel) handleExecutorAttachResult(msg executorAttachResultMsg) (BasicStateModel, tea.Cmd) {
	if m.executorFlow == nil || m.executorFlow.token != msg.token {
		if msg.connection != nil {
			_ = msg.connection.Close()
		}
		return *m, nil
	}
	if msg.err != nil {
		if m.executorDatabase() != nil && msg.profile.ID != "" {
			_ = m.executorDatabase().DeleteExecutorSessionCredential(m.localExecutorSessionKey(), msg.profile.ID)
		}
		return m.openExecutorWorkDir()
	}
	identity := m.executorIdentity(msg.profile, msg.connection.Ping(), msg.summary.WorkDir)
	remote := msg.connection.NewExecutor(identity, msg.summary, msg.credential.Password)
	return *m, m.switchExecutorCmd(msg.token, msg.profile, msg.connection, remote, false)
}

func (m *BasicStateModel) openExecutorWorkDir() (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.connection == nil {
		return m.executorConnectionFailed(errors.New("remote executor connection is unavailable"))
	}
	profile := flow.profile
	if profile.LastWorkDir == "" {
		profile.LastWorkDir = flow.connection.DefaultWorkDir()
	}
	flow.profile = profile
	m.ExecutorsPopup.SetWorkingDirectory(profile)
	m.ExecutorsPopup.ConnectingLabel = profile.Label()
	return *m, queryExecutorDirectories(flow.token, flow.connection, profile.LastWorkDir)
}

func (m *BasicStateModel) queryExecutorDirectories(prefix string) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil {
		return *m, nil
	}
	if flow.hub != nil {
		return *m, queryExecutorDirectoriesOverHub(flow.token, flow.hub, flow.profile, prefix)
	}
	if flow.connection == nil {
		return *m, nil
	}
	return *m, queryExecutorDirectories(flow.token, flow.connection, prefix)
}

func queryExecutorDirectories(token string, connection RemoteExecutorConnection, prefix string) tea.Cmd {
	return func() tea.Msg {
		directories, exact, err := connection.ListDirectories(context.Background(), prefix)
		return executorDirectoriesResultMsg{token: token, prefix: prefix, directories: directories, exact: exact, err: err}
	}
}

func (m *BasicStateModel) handleExecutorDirectoriesResult(msg executorDirectoriesResultMsg) (BasicStateModel, tea.Cmd) {
	if m.executorFlow == nil || m.executorFlow.token != msg.token || !m.ExecutorsPopupVisible || m.ExecutorsPopup.WorkDir != msg.prefix {
		return *m, nil
	}
	if msg.err != nil {
		m.appendExecutorError(fmt.Errorf("list remote directories: %w", msg.err))
		return *m, nil
	}
	m.ExecutorsPopup.SetDirectories(msg.directories, msg.exact)
	return *m, nil
}

func (m *BasicStateModel) chooseExecutorWorkDir(choice component.ExecutorsPopupWorkDirChosenMsg) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || strings.TrimSpace(choice.Path) == "" {
		return *m, nil
	}
	if flow.hub != nil {
		token, profile, hubClient, saved := flow.token, flow.profile, flow.hub, flow.saved
		return *m, func() tea.Msg {
			params := wire.ExecutorsCreateParams{WorkDir: choice.Path, CreateIfMissing: choice.CreateIfMissing}
			if saved {
				params.ProfileID = profile.ID
			} else {
				params.Host, params.User, params.KeyFile, params.Nickname = profile.Host, profile.User, profile.KeyFile, profile.Nickname
			}
			op, err := hubClient.ExecutorsCreate(params)
			return executorHubOperationResultMsg{token: token, profile: profile, op: op, err: err}
		}
	}
	if flow.connection == nil {
		return *m, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	flow.cancel = cancel
	token, profile, connection := flow.token, flow.profile, flow.connection
	localKey := m.localExecutorSessionKey()
	return *m, func() tea.Msg {
		if choice.CreateIfMissing {
			if err := connection.MakeDirectory(ctx, choice.Path); err != nil {
				return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, err: fmt.Errorf("create remote directory: %w", err)}
			}
		}
		passwordBytes := make([]byte, 16)
		if _, err := rand.Read(passwordBytes); err != nil {
			return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, err: fmt.Errorf("generate executor session password: %w", err)}
		}
		password := hex.EncodeToString(passwordBytes)
		summary, err := connection.CreateSession(ctx, localKey, password, choice.Path)
		if err != nil {
			return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, err: fmt.Errorf("create remote executor session: %w", err)}
		}
		profile.LastWorkDir = summary.WorkDir
		if profile.ID == "" {
			profile.ID = uuid.NewString()
		}
		if m.executorDatabase() != nil {
			saved, saveErr := m.executorDatabase().SaveRemoteExecutorProfile(profile)
			if saveErr != nil {
				return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, err: fmt.Errorf("save remote executor profile: %w", saveErr)}
			}
			profile = saved
			if err := m.executorDatabase().SaveExecutorSessionCredential(db.ExecutorSessionCredential{
				LocalSessionKey: localKey, ExecutorProfileID: profile.ID, RemoteSessionID: summary.SessionID,
				AgentID: localKey, Password: password, WorkDir: summary.WorkDir,
			}); err != nil {
				return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, err: fmt.Errorf("save executor session credential: %w", err)}
			}
		}
		identity := executor.Identity{
			ID: profile.ID, Label: profile.Label(), IsRemote: true,
			Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname,
			OS: connection.Ping().OS, Arch: connection.Ping().Arch, WorkDir: summary.WorkDir,
		}
		remote := connection.NewExecutor(identity, summary, password)
		return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, executor: remote, summary: summary}
	}
}

func (m *BasicStateModel) handleExecutorWorkDirResult(msg executorWorkDirResultMsg) (BasicStateModel, tea.Cmd) {
	if m.executorFlow == nil || m.executorFlow.token != msg.token {
		if msg.connection != nil {
			_ = msg.connection.Close()
		}
		return *m, nil
	}
	if msg.err != nil {
		return m.executorConnectionFailed(msg.err)
	}
	return *m, m.switchExecutorCmd(msg.token, msg.profile, msg.connection, msg.executor, false)
}

func (m *BasicStateModel) switchExecutorCmd(token string, profile db.RemoteExecutorProfile, connection RemoteExecutorConnection, next executor.Executor, local bool) tea.Cmd {
	agentClient := m.Agent
	return func() tea.Msg {
		var err error
		if switcher, ok := agentClient.(interface{ SwitchExecutor(executor.Executor) error }); ok {
			err = switcher.SwitchExecutor(next)
		} else if agentClient != nil {
			err = errors.New("agent client cannot switch executors")
		}
		return executorSwitchResultMsg{token: token, profile: profile, connection: connection, executor: next, local: local, err: err}
	}
}

func (m *BasicStateModel) handleExecutorSwitchResult(msg executorSwitchResultMsg) (BasicStateModel, tea.Cmd) {
	if m.executorFlow == nil || m.executorFlow.token != msg.token {
		if msg.connection != nil {
			_ = msg.connection.Close()
		}
		if msg.executor != nil {
			_ = msg.executor.Close()
		}
		return *m, nil
	}
	if msg.err != nil {
		if msg.connection != nil {
			_ = msg.connection.Close()
		}
		return m.executorConnectionFailed(msg.err)
	}
	if !msg.local {
		m.ExecutorID, m.ExecutorLabel = msg.profile.ID, msg.profile.Label()
	} else {
		m.ExecutorID, m.ExecutorLabel = "local", "local"
	}
	m.normalizeExecutorState()
	if m.ActiveTabID != "" && m.ActiveSubagentTab() == nil {
		m.ActiveTabID = ""
		m.bindActiveConversation(true)
	}
	m.Sidebar.Executor = m.ExecutorLabel
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	m.executorFlow = nil
	m.updateTurnStatus(time.Now())
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) switchToLocalExecutor() (BasicStateModel, tea.Cmd) {
	token := uuid.NewString()
	if hub, ok := m.Agent.(hubExecutorClient); ok {
		m.executorFlow = &executorFlowState{token: token, cancel: func() {}, hub: hub}
		return *m, func() tea.Msg {
			state, err := hub.ExecutorSwitch("local")
			return executorHubSwitchResultMsg{token: token, state: state, err: err}
		}
	}
	m.executorFlow = &executorFlowState{token: token, cancel: func() {}}
	return *m, m.switchExecutorCmd(token, db.RemoteExecutorProfile{}, nil, nil, true)
}

func (m *BasicStateModel) localExecutorSessionKey() string {
	if client, ok := m.Agent.(interface{ LocalSessionKey() string }); ok {
		if key := client.LocalSessionKey(); key != "" {
			return key
		}
	}
	if m.fallbackSessionKey == "" {
		m.fallbackSessionKey = uuid.NewString()
	}
	return m.fallbackSessionKey
}

func (m *BasicStateModel) executorIdentity(profile db.RemoteExecutorProfile, ping executor.PingResult, workDir string) executor.Identity {
	return executor.Identity{ID: profile.ID, Label: profile.Label(), IsRemote: true, Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname, OS: ping.OS, Arch: ping.Arch, WorkDir: workDir}
}

func (m *BasicStateModel) deleteExecutorProfile(profileID string) (BasicStateModel, tea.Cmd) {
	if hub, ok := m.Agent.(hubExecutorClient); ok {
		if err := hub.ExecutorsDelete(profileID); err != nil {
			m.appendExecutorError(fmt.Errorf("delete remote executor profile: %w", err))
			return *m, nil
		}
		list, err := hub.ExecutorsList()
		if err != nil {
			m.appendExecutorError(fmt.Errorf("refresh remote executor profiles: %w", err))
			return *m, nil
		}
		m.ExecutorsPopup.SetProfiles(executorProfilesFromDTO(list.Profiles))
		return *m, nil
	}
	if m.executorDatabase() == nil {
		return *m, nil
	}
	if err := m.executorDatabase().DeleteRemoteExecutorProfile(profileID); err != nil {
		m.appendExecutorError(fmt.Errorf("delete remote executor profile: %w", err))
		return *m, nil
	}
	profiles, err := m.executorDatabase().ListRemoteExecutorProfiles()
	if err != nil {
		m.appendExecutorError(fmt.Errorf("refresh remote executor profiles: %w", err))
		return *m, nil
	}
	m.ExecutorsPopup.SetProfiles(profiles)
	return *m, nil
}

func (m *BasicStateModel) executorConnectionFailed(err error) (BasicStateModel, tea.Cmd) {
	if m.executorFlow != nil {
		m.executorFlow.cancel()
		if m.executorFlow.connection != nil {
			_ = m.executorFlow.connection.Close()
		}
		m.executorFlow = nil
	}
	m.appendExecutorError(err)
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) appendExecutorError(err error) {
	m.ensureConversation()
	m.Conversation.AppendError(err)
	m.SessionError = "Remote executor operation failed"
	m.OutputBox.Refresh()
	m.updateTurnStatus(time.Now())
}

func attachExecutorSession(token string, profile db.RemoteExecutorProfile, connection RemoteExecutorConnection, credential *db.ExecutorSessionCredential) tea.Cmd {
	return func() tea.Msg {
		summary, err := connection.AttachSession(context.Background(), credential.RemoteSessionID, credential.AgentID, credential.Password)
		return executorAttachResultMsg{token: token, profile: profile, connection: connection, credential: credential, summary: summary, err: err}
	}
}

var _ RemoteConnector = sshRemoteConnector{}

// hubExecutorClient is the Phase 5 executor seam: a hub-attached agent client
// (RemoteAgentClient) runs every remote-executor operation daemon-side, so
// the flow dispatches to these RPCs instead of the in-process connector,
// database, or ssh config. Profiles, credentials, and live executor
// connections are hub-owned; the client only carries popup state.
type hubExecutorClient interface {
	ExecutorsList() (wire.ExecutorsListResult, error)
	ExecutorsHints() ([]wire.ExecutorHostHint, error)
	ExecutorsConnect(profileID string) (wire.ExecutorsOpResult, error)
	ExecutorsCreate(params wire.ExecutorsCreateParams) (wire.ExecutorsOpResult, error)
	ExecutorsDelete(profileID string) error
	ExecutorsDirs(params wire.ExecutorsDirsParams) (wire.ExecutorsDirsResult, error)
	ExecutorSwitch(executorID string) (wire.ExecutorSwitchResult, error)
}

var _ hubExecutorClient = (*RemoteAgentClient)(nil)

// hubExecutorDefaultWorkDir is the starting remote path when a profile has no
// remembered work directory, matching the ssh connector's default.
const hubExecutorDefaultWorkDir = "~/"

// executorHubOperationResultMsg carries one executors_connect or
// executors_create outcome for the hub flow. NeedsWorkDir routes into the
// work-directory step; a ready executor routes straight into the switch.
type executorHubOperationResultMsg struct {
	token   string
	profile db.RemoteExecutorProfile
	op      wire.ExecutorsOpResult
	err     error
}

// executorHubSwitchResultMsg carries one executor_switch outcome; the hub
// reports the target runtime's resulting executor state.
type executorHubSwitchResultMsg struct {
	token string
	state wire.ExecutorSwitchResult
	err   error
}

func (m *BasicStateModel) openExecutorsPopupOverHub(hub hubExecutorClient) (BasicStateModel, tea.Cmd) {
	list, err := hub.ExecutorsList()
	if err != nil {
		m.ensureConversation()
		m.Conversation.AppendError(fmt.Errorf("load hub executor overview: %w", err))
		m.OutputBox.Refresh()
		return *m, nil
	}
	// Setup-form host autocomplete comes from the daemon-side ssh config
	// (the hub-path twin of the local path's ssh.LoadUserConfig call).
	hints, err := hub.ExecutorsHints()
	if err != nil {
		m.ensureConversation()
		m.Conversation.AppendError(err)
		m.OutputBox.Refresh()
	}
	m.ExecutorsPopup = component.NewExecutorsPopupModel(executorProfilesFromDTO(list.Profiles), m.effectiveExecutorID(), executorHostHintsFromDTO(hints))
	m.ExecutorsPopupVisible = true
	m.Focus = FocusExecutorsPopup
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

func (m *BasicStateModel) startExecutorConnectionOverHub(hub hubExecutorClient, profile db.RemoteExecutorProfile) (BasicStateModel, tea.Cmd) {
	token := uuid.NewString()
	saved := false
	for _, savedProfile := range m.ExecutorsPopup.Profiles {
		if savedProfile.ID == profile.ID {
			saved = true
			break
		}
	}
	m.executorFlow = &executorFlowState{token: token, profile: profile, cancel: func() {}, hub: hub, saved: saved}
	m.ExecutorsPopup.Mode = component.ExecutorsModeConnecting
	m.ExecutorsPopup.ConnectingLabel = profile.Label()
	m.ExecutorsPopup.Status = "Connecting to " + profile.Label() + "..."
	return *m, func() tea.Msg {
		if !saved {
			// An ad-hoc setup host has no hub profile yet: the hub dials it
			// through the dirs and create RPCs, so the flow goes straight to
			// the work-directory step.
			return executorHubOperationResultMsg{token: token, profile: profile, op: wire.ExecutorsOpResult{
				Executor:     wire.ExecutorSummary{Label: profile.Label(), Host: profile.Host, User: profile.User, Nickname: profile.Nickname},
				NeedsWorkDir: true,
			}}
		}
		op, err := hub.ExecutorsConnect(profile.ID)
		return executorHubOperationResultMsg{token: token, profile: profile, op: op, err: err}
	}
}

func (m *BasicStateModel) handleExecutorHubOperationResult(msg executorHubOperationResultMsg) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.token != msg.token {
		return *m, nil
	}
	if msg.err != nil {
		return m.executorConnectionFailed(fmt.Errorf("connect remote executor: %w", msg.err))
	}
	if msg.op.NeedsWorkDir {
		return m.openExecutorWorkDirOverHub(msg.profile)
	}
	return m.switchExecutorOverHub(msg.op.Executor)
}

func (m *BasicStateModel) openExecutorWorkDirOverHub(profile db.RemoteExecutorProfile) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.hub == nil {
		return m.executorConnectionFailed(errors.New("hub executor connection is unavailable"))
	}
	if profile.LastWorkDir == "" {
		profile.LastWorkDir = hubExecutorDefaultWorkDir
	}
	flow.profile = profile
	m.ExecutorsPopup.SetWorkingDirectory(profile)
	m.ExecutorsPopup.ConnectingLabel = profile.Label()
	return *m, queryExecutorDirectoriesOverHub(flow.token, flow.hub, profile, profile.LastWorkDir)
}

func queryExecutorDirectoriesOverHub(token string, hub hubExecutorClient, profile db.RemoteExecutorProfile, prefix string) tea.Cmd {
	return func() tea.Msg {
		result, err := hub.ExecutorsDirs(wire.ExecutorsDirsParams{
			ExecutorID: profile.ID, Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname, Prefix: prefix,
		})
		return executorDirectoriesResultMsg{token: token, prefix: prefix, directories: result.Directories, exact: result.ExactExists, err: err}
	}
}

// switchExecutorOverHub binds the hub-side executor onto the target runtime
// (the hub keys the remote credential and composes the executor state
// itself).
func (m *BasicStateModel) switchExecutorOverHub(summary wire.ExecutorSummary) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.hub == nil {
		return m.executorConnectionFailed(errors.New("hub executor connection is unavailable"))
	}
	token, hub := flow.token, flow.hub
	return *m, func() tea.Msg {
		state, err := hub.ExecutorSwitch(summary.ID)
		return executorHubSwitchResultMsg{token: token, state: state, err: err}
	}
}

func (m *BasicStateModel) handleExecutorHubSwitchResult(msg executorHubSwitchResultMsg) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.token != msg.token {
		return *m, nil
	}
	if msg.err != nil {
		return m.executorConnectionFailed(fmt.Errorf("switch remote executor: %w", msg.err))
	}
	state := msg.state.State
	if state.ID == "" {
		state.ID, state.Label = "local", "local"
	}
	m.ExecutorID, m.ExecutorLabel = state.ID, state.Label
	m.normalizeExecutorState()
	if m.ActiveTabID != "" && m.ActiveSubagentTab() == nil {
		m.ActiveTabID = ""
		m.bindActiveConversation(true)
	}
	m.Sidebar.Executor = m.ExecutorLabel
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	m.executorFlow = nil
	m.updateTurnStatus(time.Now())
	return *m, m.InputBox.Focus()
}

func executorProfilesFromDTO(profiles []wire.ExecutorProfileInfo) []db.RemoteExecutorProfile {
	converted := make([]db.RemoteExecutorProfile, 0, len(profiles))
	for _, profile := range profiles {
		converted = append(converted, db.RemoteExecutorProfile{
			ID: profile.ID, Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile,
			Nickname: profile.Nickname, LastWorkDir: profile.LastWorkDir,
		})
	}
	return converted
}

func executorHostHintsFromDTO(hints []wire.ExecutorHostHint) []ssh.HostEntry {
	converted := make([]ssh.HostEntry, 0, len(hints))
	for _, hint := range hints {
		converted = append(converted, ssh.HostEntry{
			Alias: hint.Alias, HostName: hint.HostName, User: hint.User, IdentityFile: hint.IdentityFile,
		})
	}
	return converted
}
