package executor

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestDaemonAuthenticatesExecAndCancelAndHandlesEarlyCancellation(t *testing.T) {
	daemon := NewDaemon("test", time.Minute)
	defer daemon.Close()
	client, session := newInternalTestSession(t, daemon)
	defer client.Close()

	wrongExec := execToolParams{
		sessionCredentials: sessionCredentials{SessionID: session.SessionID, AgentID: session.AgentID, Password: "wrong"},
		CallID:             "not-authorized", ToolName: "bash", Input: `{"command":"sleep 30"}`,
	}
	var result ToolResult
	if err := client.call(context.Background(), "exec_tool", wrongExec, &result); err == nil {
		t.Fatal("exec_tool accepted wrong password")
	}
	wrongCancel := cancelCallParams{
		sessionCredentials: sessionCredentials{SessionID: session.SessionID, AgentID: "other-agent", Password: "password"},
		CallID:             "not-authorized",
	}
	var canceled bool
	if err := client.call(context.Background(), "cancel_call", wrongCancel, &canceled); err == nil {
		t.Fatal("cancel_call accepted mismatched agent")
	}

	credentials := sessionCredentials{SessionID: session.SessionID, AgentID: session.AgentID, Password: "password"}
	if err := client.call(context.Background(), "cancel_call", cancelCallParams{sessionCredentials: credentials, CallID: "cancel-first"}, &canceled); err != nil || !canceled {
		t.Fatalf("cancel_call before exec = %v, %v", canceled, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.call(ctx, "exec_tool", execToolParams{
		sessionCredentials: credentials,
		CallID:             "cancel-first", ToolName: "bash", Input: `{"command":"sleep 30"}`,
	}, &result); err != nil {
		t.Fatalf("pre-canceled exec_tool transport error: %v", err)
	}
	if result.Status != "error" {
		t.Fatalf("pre-canceled exec_tool result = %#v", result)
	}
}

func TestDaemonCloseSessionCancelsActiveCommand(t *testing.T) {
	daemon := NewDaemon("test", time.Minute)
	defer daemon.Close()
	client, session := newInternalTestSession(t, daemon)
	defer client.Close()
	credentials := sessionCredentials{SessionID: session.SessionID, AgentID: session.AgentID, Password: "password"}
	completed := make(chan error, 1)
	go func() {
		var result ToolResult
		completed <- client.call(context.Background(), "exec_tool", execToolParams{
			sessionCredentials: credentials,
			CallID:             "close-active", ToolName: "bash", Input: `{"command":"sleep 30"}`,
		}, &result)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sessions, err := client.ListSessions(context.Background())
		if err == nil && len(sessions) == 1 && sessions[0].ActiveCommands == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := client.CloseSession(context.Background(), session.SessionID, "other", "password"); err == nil {
		t.Fatal("close_session accepted mismatched agent")
	}
	if err := client.CloseSession(context.Background(), session.SessionID, session.AgentID, "password"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-completed:
	case <-time.After(2 * time.Second):
		t.Fatal("close_session did not cancel active command")
	}
}

func newInternalTestSession(t *testing.T, daemon *Daemon) (*RemoteClient, SessionSummary) {
	t.Helper()
	dialer := func(context.Context) (io.ReadWriteCloser, error) {
		clientConn, serverConn := net.Pipe()
		go daemon.ServeConn(serverConn)
		return clientConn, nil
	}
	client, _, err := ConnectRemote(context.Background(), dialer)
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSession(context.Background(), "agent", "password", t.TempDir())
	if err != nil {
		_ = client.Close()
		t.Fatal(err)
	}
	return client, session
}
