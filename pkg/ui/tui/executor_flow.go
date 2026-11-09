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
	if m.RemoteConnector == nil {
		if simulated, ok := m.Agent.(*SimAgentClient); ok {
			m.RemoteConnector = simulated.remoteConnector()
		} else {
			m.RemoteConnector = sshRemoteConnector{}
		}
	}
	profiles := []db.RemoteExecutorProfile(nil)
	if m.Database != nil {
		var err error
		profiles, err = m.Database.ListRemoteExecutorProfiles()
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
	if msg.profile.ID != "" && m.Database != nil {
		credential, err := m.Database.GetExecutorSessionCredential(m.localExecutorSessionKey(), msg.profile.ID)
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
		if m.Database != nil && msg.profile.ID != "" {
			_ = m.Database.DeleteExecutorSessionCredential(m.localExecutorSessionKey(), msg.profile.ID)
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
	if flow == nil || flow.connection == nil {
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
	if flow == nil || flow.connection == nil || strings.TrimSpace(choice.Path) == "" {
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
		if m.Database != nil {
			saved, saveErr := m.Database.SaveRemoteExecutorProfile(profile)
			if saveErr != nil {
				return executorWorkDirResultMsg{token: token, profile: profile, connection: connection, err: fmt.Errorf("save remote executor profile: %w", saveErr)}
			}
			profile = saved
			if err := m.Database.SaveExecutorSessionCredential(db.ExecutorSessionCredential{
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
	m.executorFlow = &executorFlowState{token: token, cancel: func() {}}
	return *m, m.switchExecutorCmd(token, db.RemoteExecutorProfile{}, nil, nil, true)
}

func (m *BasicStateModel) localExecutorSessionKey() string {
	if m.Session != nil && m.Session.ID() != "" {
		return m.Session.ID()
	}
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
	if m.Database == nil {
		return *m, nil
	}
	if err := m.Database.DeleteRemoteExecutorProfile(profileID); err != nil {
		m.appendExecutorError(fmt.Errorf("delete remote executor profile: %w", err))
		return *m, nil
	}
	profiles, err := m.Database.ListRemoteExecutorProfiles()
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
