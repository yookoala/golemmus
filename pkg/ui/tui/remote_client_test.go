package tui

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

// fakeHub speaks the wire protocol on one net.Pipe end so the client's
// response demultiplexing and notification dispatch can be observed
// independently of a real agent.
type fakeHub struct {
	conn     net.Conn
	writeMu  sync.Mutex
	requests chan wire.Request
}

func newFakeHub(t *testing.T) (*fakeHub, *RemoteAgentClient) {
	t.Helper()
	hubSide, clientSide := net.Pipe()
	fake := &fakeHub{
		conn:     hubSide,
		requests: make(chan wire.Request, 32),
	}
	go func() {
		defer hubSide.Close()
		reader := bufio.NewReader(hubSide)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				var request wire.Request
				if err := json.Unmarshal(line, &request); err != nil {
					return
				}
				fake.requests <- request
			}
			if err != nil {
				return
			}
		}
	}()
	return fake, NewRemoteAgentClient(clientSide)
}

func (f *fakeHub) respond(response wire.Response) {
	encoded, _ := json.Marshal(response)
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	_, _ = f.conn.Write(append(encoded, '\n'))
}

func (f *fakeHub) notify(method string, params any) {
	encodedParams, _ := json.Marshal(params)
	encoded, _ := json.Marshal(wire.Notification{Method: method, Params: encodedParams})
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	_, _ = f.conn.Write(append(encoded, '\n'))
}

func (f *fakeHub) close() { f.conn.Close() }

func (f *fakeHub) awaitRequest(t *testing.T) wire.Request {
	t.Helper()
	select {
	case request := <-f.requests:
		return request
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for a hub request")
	}
	return wire.Request{}
}

func TestRemoteClientDemultiplex(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()
	client.setSessionID("sess-demux")

	// Two concurrent calls; the hub answers them out of order. The pending
	// ID map must route each response to its own waiter.
	// Subscribe attaches synchronously, so drive it while the fake hub
	// answers the attach request.
	type subscription struct {
		events <-chan *agent.Event
		cancel func()
	}
	subscribed := make(chan subscription, 1)
	go func() {
		events, cancel := client.Subscribe()
		subscribed <- subscription{events: events, cancel: cancel}
	}()
	attach := fake.awaitRequest(t)
	if attach.Method != wire.MethodEventsSubscribe {
		t.Fatalf("attach method = %q, want %q", attach.Method, wire.MethodEventsSubscribe)
	}
	fake.respond(wire.Response{ID: attach.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 0, OldestSeq: 0})})
	var events <-chan *agent.Event
	var cancel func()
	select {
	case sub := <-subscribed:
		events, cancel = sub.events, sub.cancel
	case <-time.After(3 * time.Second):
		t.Fatal("Subscribe did not complete after the attach response")
	}
	defer cancel()

	type callOutcome struct {
		dirs []string
		err  error
	}
	dirsDone := make(chan callOutcome, 1)
	commandsDone := make(chan []agent.CommandInfo, 1)
	go func() {
		dirs, err := client.SessionsDirectories()
		dirsDone <- callOutcome{dirs: dirs, err: err}
	}()
	go func() { commandsDone <- client.Commands() }()

	dirsRequest := fake.awaitRequest(t)
	otherRequest := fake.awaitRequest(t)
	if dirsRequest.Method == wire.MethodCommandsList {
		dirsRequest, otherRequest = otherRequest, dirsRequest
	}
	commandsRequest := otherRequest
	if dirsRequest.Method != wire.MethodSessionsDirectories || commandsRequest.Method != wire.MethodCommandsList {
		t.Fatalf("request methods = %q/%q, want sessions_directories and commands_list", dirsRequest.Method, commandsRequest.Method)
	}
	// Answer the commands call first even though the directories call arrived
	// first.
	fake.respond(wire.Response{ID: commandsRequest.ID, Result: mustJSON(t, []agent.CommandInfo{{Name: agent.CommandCompact, Description: "compact"}})})
	fake.respond(wire.Response{ID: dirsRequest.ID, Result: mustJSON(t, []string{"/work/a"})})

	select {
	case outcome := <-dirsDone:
		if outcome.err != nil || len(outcome.dirs) != 1 || outcome.dirs[0] != "/work/a" {
			t.Fatalf("dirs call = %+v, want [/work/a]", outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("dirs call did not complete")
	}
	select {
	case commands := <-commandsDone:
		if len(commands) != 1 || commands[0].Name != agent.CommandCompact {
			t.Fatalf("commands = %v, want the compact command", commands)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("commands call did not complete")
	}

	// Event notifications fan out to every active subscriber channel and
	// reconstruct agent.Event payloads.
	second, cancelSecond := client.Subscribe()
	defer cancelSecond()
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 11, Kind: agent.EventKindTurn, TurnID: "turn-9", Type: agent.EventTypeText, Content: "streamed"})
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 12, Kind: agent.EventKindTurn, TurnID: "turn-9", End: true})
	for _, subscriber := range []<-chan *agent.Event{events, second} {
		first := readEvent(t, subscriber)
		secondEvent := readEvent(t, subscriber)
		if first.Seq != 11 || first.Content != "streamed" || first.TurnID != "turn-9" {
			t.Fatalf("first event = %+v, want seq 11 streamed turn-9", first)
		}
		if secondEvent.Seq != 12 || !secondEvent.End {
			t.Fatalf("second event = %+v, want seq 12 end", secondEvent)
		}
	}

	// session_status notifications reach the registered handler.
	statusSeen := make(chan wire.SessionStatus, 1)
	client.SetSessionStatusHandler(func(status wire.SessionStatus) { statusSeen <- status })
	fake.notify(wire.NotifySessionStatus, wire.SessionStatus{Error: "lease lost", OwnershipLost: true})
	select {
	case status := <-statusSeen:
		if status.Error != "lease lost" || !status.OwnershipLost {
			t.Fatalf("session status = %+v, want lease lost/ownership lost", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session_status notification did not arrive")
	}

	// Hub-side errors surface as call errors.
	unknownErr := make(chan error, 1)
	go func() { unknownErr <- client.call("nonsense", struct{}{}, nil) }()
	unknownRequest := fake.awaitRequest(t)
	if unknownRequest.Method != "nonsense" {
		t.Fatalf("request method = %q, want nonsense", unknownRequest.Method)
	}
	fake.respond(wire.Response{ID: unknownRequest.ID, Error: "unknown method \"nonsense\""})
	select {
	case err := <-unknownErr:
		if err == nil || err.Error() != "unknown method \"nonsense\"" {
			t.Fatalf("unknown method call error = %v, want the hub error text", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("unknown method call did not complete")
	}

	// Closing the stream terminates pending calls instead of hanging them.
	terminated := make(chan error, 1)
	go func() { terminated <- client.call(wire.MethodPing, struct{}{}, nil) }()
	fake.close()
	select {
	case err := <-terminated:
		if err == nil {
			t.Fatal("pending call completed without error after the stream closed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending call did not terminate after the stream closed")
	}
}

// TestRemoteClientEventGapResubscribesOnce pins the client half of the
// slow-consumer contract: an event_gap notification makes the client re-issue
// events_subscribe from exactly the last delivered sequence, once; duplicate
// frames the re-subscribe replays are dropped, and a second gap closes the
// client with an error instead of resubscribing again.
func TestRemoteClientEventGapResubscribesOnce(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	events, cancel := attachClient(t, fake, client)
	defer cancel()

	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 1, Kind: agent.EventKindTurn, Content: "one"})
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 2, Kind: agent.EventKindTurn, Content: "two"})
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 3, Kind: agent.EventKindTurn, Content: "three"})
	for _, want := range []uint64{1, 2, 3} {
		event := readEvent(t, events)
		if event.Seq != want {
			t.Fatalf("delivered event seq = %d, want %d", event.Seq, want)
		}
	}

	fake.notify(wire.NotifyEventGap, wire.EventGapParams{FromSeq: 4, OldestSeq: 1})
	request := fake.awaitRequest(t)
	if request.Method != wire.MethodEventsSubscribe {
		t.Fatalf("gap follow-up request = %q, want %q", request.Method, wire.MethodEventsSubscribe)
	}
	var params wire.EventsSubscribeParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		t.Fatalf("decode resubscribe params: %v", err)
	}
	if params.FromSeq != 3 {
		t.Fatalf("resubscribe from_seq = %d, want the last delivered seq 3", params.FromSeq)
	}
	fake.respond(wire.Response{ID: request.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 3, OldestSeq: 1})})

	// The replay the hub sends back starts at the gap: frame 3 was already
	// delivered and must not reach the consumer twice.
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 3, Kind: agent.EventKindTurn, Content: "three"})
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 4, Kind: agent.EventKindTurn, Content: "four"})
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 5, Kind: agent.EventKindTurn, Content: "five"})
	for _, want := range []uint64{4, 5} {
		event := readEvent(t, events)
		if event.Seq != want {
			t.Fatalf("delivered event seq = %d, want %d (duplicates must be dropped)", event.Seq, want)
		}
	}
	assertNoRequestWithin(t, fake, 500*time.Millisecond, "a second resubscribe")

	// A second gap exhausts the single-retry budget: the client terminates.
	fake.notify(wire.NotifyEventGap, wire.EventGapParams{FromSeq: 6, OldestSeq: 4})
	assertNoRequestWithin(t, fake, 500*time.Millisecond, "a resubscribe after the retry budget")
	if err := client.call(wire.MethodPing, struct{}{}, nil); err == nil {
		t.Fatal("client still serves calls after the event_gap retry budget was exhausted")
	}
}

// attachClient runs Subscribe, answers the hub-side attach request, and
// returns the subscribed event channel.
func attachClient(t *testing.T, fake *fakeHub, client *RemoteAgentClient) (<-chan *agent.Event, func()) {
	t.Helper()
	if client.SessionID() == "" {
		client.setSessionID("sess-attached")
	}
	type subscription struct {
		events <-chan *agent.Event
		cancel func()
	}
	subscribed := make(chan subscription, 1)
	go func() {
		events, cancel := client.Subscribe()
		subscribed <- subscription{events: events, cancel: cancel}
	}()
	request := fake.awaitRequest(t)
	if request.Method != wire.MethodEventsSubscribe {
		t.Fatalf("attach request = %q, want %q", request.Method, wire.MethodEventsSubscribe)
	}
	fake.respond(wire.Response{ID: request.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 0, OldestSeq: 0})})
	select {
	case sub := <-subscribed:
		return sub.events, sub.cancel
	case <-time.After(3 * time.Second):
		t.Fatal("Subscribe did not complete after the attach response")
	}
	return nil, nil
}

func assertNoRequestWithin(t *testing.T, fake *fakeHub, window time.Duration, what string) {
	t.Helper()
	select {
	case request := <-fake.requests:
		t.Fatalf("%s was issued: %q", what, request.Method)
	case <-time.After(window):
	}
}

func readEvent(t *testing.T, subscriber <-chan *agent.Event) *agent.Event {
	t.Helper()
	select {
	case event := <-subscriber:
		if event == nil {
			t.Fatal("subscriber closed")
		}
		return event
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for an event")
	}
	return nil
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return encoded
}

// TestRemoteClientDataRPCMethods pins the client side of the data plane:
// each DataClient method speaks its hub RPC method with the plan's params,
// and decodes the wire DTO back into the database-shaped values the TUI
// call sites already consume.
func TestRemoteClientDataRPCMethods(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	recordedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	recorded := make(chan db.PromptHistory, 1)
	go func() {
		entry, err := client.RecordPromptEntry("wire prompt")
		if err != nil {
			t.Errorf("RecordPromptEntry: %v", err)
		}
		recorded <- entry
	}()
	request := fake.awaitRequest(t)
	if request.Method != wire.MethodPromptHistoryRecord {
		t.Fatalf("record method = %q, want %q", request.Method, wire.MethodPromptHistoryRecord)
	}
	var recordParams wire.PromptHistoryRecordParams
	if err := json.Unmarshal(request.Params, &recordParams); err != nil || recordParams.Content != "wire prompt" {
		t.Fatalf("record params = %s err %v, want content \"wire prompt\"", request.Params, err)
	}
	fake.respond(wire.Response{ID: request.ID, Result: mustJSON(t, wire.PromptRecord{ID: 42, Content: "wire prompt", CreatedAt: recordedAt})})
	entry := <-recorded
	if entry.ID != 42 || entry.Content != "wire prompt" || !entry.CreatedAt.Equal(recordedAt) {
		t.Fatalf("recorded entry = %+v, want the wire record decoded into a db.PromptHistory", entry)
	}

	listed := make(chan []db.PromptHistory, 1)
	go func() {
		prompts, err := client.ListPrompts()
		if err != nil {
			t.Errorf("ListPrompts: %v", err)
		}
		listed <- prompts
	}()
	request = fake.awaitRequest(t)
	if request.Method != wire.MethodPromptHistoryList {
		t.Fatalf("list method = %q, want %q", request.Method, wire.MethodPromptHistoryList)
	}
	fake.respond(wire.Response{ID: request.ID, Result: mustJSON(t, []wire.PromptRecord{{ID: 1, Content: "one", CreatedAt: recordedAt}})})
	prompts := <-listed
	if len(prompts) != 1 || prompts[0].ID != 1 || prompts[0].Content != "one" {
		t.Fatalf("listed prompts = %+v, want the wire list decoded", prompts)
	}

	settings := make(chan map[string]string, 1)
	go func() {
		values, err := client.GetTUISettings()
		if err != nil {
			t.Errorf("GetTUISettings: %v", err)
		}
		settings <- values
	}()
	request = fake.awaitRequest(t)
	if request.Method != wire.MethodSettingsGet {
		t.Fatalf("settings get method = %q, want %q", request.Method, wire.MethodSettingsGet)
	}
	fake.respond(wire.Response{ID: request.ID, Result: mustJSON(t, wire.SettingsResult{Settings: map[string]string{"mouse_mode": "off"}})})
	values := <-settings
	if values["mouse_mode"] != "off" {
		t.Fatalf("settings = %+v, want mouse_mode=off", values)
	}

	setDone := make(chan error, 1)
	go func() { setDone <- client.SetTUISetting("enter_key_mode", "newline") }()
	request = fake.awaitRequest(t)
	if request.Method != wire.MethodSettingsSet {
		t.Fatalf("settings set method = %q, want %q", request.Method, wire.MethodSettingsSet)
	}
	var setParams wire.SettingsSetParams
	if err := json.Unmarshal(request.Params, &setParams); err != nil || setParams.Key != "enter_key_mode" || setParams.Value != "newline" {
		t.Fatalf("settings set params = %s err %v, want enter_key_mode=newline", request.Params, err)
	}
	fake.respond(wire.Response{ID: request.ID})
	if err := <-setDone; err != nil {
		t.Fatalf("SetTUISetting: %v", err)
	}

	resume := make(chan wire.SessionSummary, 1)
	avail := make(chan bool, 1)
	go func() {
		summary, available, err := client.NewestAvailableSession("/work/dir")
		if err != nil {
			t.Errorf("NewestAvailableSession: %v", err)
		}
		resume <- summary
		avail <- available
	}()
	request = fake.awaitRequest(t)
	if request.Method != wire.MethodSessionsNewestAvailable {
		t.Fatalf("newest available method = %q, want %q", request.Method, wire.MethodSessionsNewestAvailable)
	}
	var newestParams wire.NewestAvailableParams
	if err := json.Unmarshal(request.Params, &newestParams); err != nil || newestParams.Directory != "/work/dir" {
		t.Fatalf("newest available params = %s err %v, want directory /work/dir", request.Params, err)
	}
	fake.respond(wire.Response{ID: request.ID, Result: mustJSON(t, wire.NewestAvailableResult{
		Session: wire.SessionSummary{ID: "session-7", Directory: "/work/dir", Title: "Resume me"}, Available: true,
	})})
	summary := <-resume
	available := <-avail
	if !available || summary.ID != "session-7" || summary.Title != "Resume me" {
		t.Fatalf("newest available = %+v available=%v, want session-7", summary, available)
	}
}

func TestRemoteClientSessionIDTrackedAcrossLifecycle(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	if got := client.SessionID(); got != "" {
		t.Fatalf("initial SessionID() = %q, want empty", got)
	}

	// CreateSession seeds SessionID.
	createErr := make(chan error, 1)
	go func() {
		_, err := client.CreateSession("/work/a")
		createErr <- err
	}()
	req := fake.awaitRequest(t)
	fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.SessionsAttachResult{
		SessionID: "sess-created",
		Role:      "controller",
		Session:   &wire.SessionSummary{ID: "sess-created", Directory: "/work/a"},
	})})
	if err := <-createErr; err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if got := client.SessionID(); got != "sess-created" {
		t.Fatalf("SessionID after CreateSession = %q, want sess-created", got)
	}

	// AttachSession updates SessionID.
	attachErr := make(chan error, 1)
	go func() {
		_, err := client.AttachSession("sess-attached")
		attachErr <- err
	}()
	req = fake.awaitRequest(t)
	fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.SessionsAttachResult{
		SessionID: "sess-attached",
		Role:      "controller",
	})})
	if err := <-attachErr; err != nil {
		t.Fatalf("AttachSession: %v", err)
	}
	if got := client.SessionID(); got != "sess-attached" {
		t.Fatalf("SessionID after AttachSession = %q, want sess-attached", got)
	}

	// ViewSession updates SessionID.
	viewErr := make(chan error, 1)
	go func() {
		_, err := client.ViewSession("sess-viewed")
		viewErr <- err
	}()
	req = fake.awaitRequest(t)
	fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.SessionsAttachResult{
		SessionID: "sess-viewed",
		Role:      "viewer",
	})})
	if err := <-viewErr; err != nil {
		t.Fatalf("ViewSession: %v", err)
	}
	if got := client.SessionID(); got != "sess-viewed" {
		t.Fatalf("SessionID after ViewSession = %q, want sess-viewed", got)
	}

	// RestoreCommit updates SessionID.
	restoreErr := make(chan error, 1)
	go func() {
		_, err := client.RestoreCommit("attach-1")
		restoreErr <- err
	}()
	req = fake.awaitRequest(t)
	fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.PrepareRestoreResult{
		AttachID: "attach-1",
		Session:  wire.SessionSummary{ID: "sess-restored", Directory: "/work/b"},
	})})
	if err := <-restoreErr; err != nil {
		t.Fatalf("RestoreCommit: %v", err)
	}
	if got := client.SessionID(); got != "sess-restored" {
		t.Fatalf("SessionID after RestoreCommit = %q, want sess-restored", got)
	}

	// SetInitialAttach stores the attached payload and updates SessionID / SessionDirectory.
	if _, ok := client.InitialAttach(); ok {
		t.Fatal("InitialAttach before SetInitialAttach = ok, want false")
	}
	wantAttach := AttachedSession{
		Attach: wire.SessionsAttachResult{
			SessionID: "sess-baseline",
			Role:      "controller",
			Session:   &wire.SessionSummary{ID: "sess-baseline", Directory: "/work/c", Title: "Resumed"},
		},
		HasMore: true,
	}
	client.SetInitialAttach(wantAttach)
	if got := client.SessionID(); got != "sess-baseline" {
		t.Fatalf("SessionID after SetInitialAttach = %q, want sess-baseline", got)
	}
	if got := client.SessionDirectory(); got != "/work/c" {
		t.Fatalf("SessionDirectory after SetInitialAttach = %q, want /work/c", got)
	}
	gotAttach, ok := client.InitialAttach()
	if !ok {
		t.Fatal("InitialAttach after SetInitialAttach = !ok, want true")
	}
	if gotAttach.Attach.SessionID != "sess-baseline" || !gotAttach.HasMore || gotAttach.Attach.Role != "controller" {
		t.Fatalf("InitialAttach = %+v, want %+v", gotAttach, wantAttach)
	}
}

func TestRemoteClientCallWithTimeoutAndForceClose(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	// Never respond to Ping -> callWithTimeout must return a timeout error promptly.
	err := client.callWithTimeout(wire.MethodPing, struct{}{}, nil, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("callWithTimeout err = %v, want timeout error", err)
	}

	// ForceClose immediately unblocks an in-flight call.
	inFlight := make(chan error, 1)
	go func() {
		inFlight <- client.call(wire.MethodPing, struct{}{}, nil)
	}()
	_ = fake.awaitRequest(t)
	if err := client.ForceClose(); err != nil {
		t.Fatalf("ForceClose: %v", err)
	}
	select {
	case callErr := <-inFlight:
		if callErr == nil {
			t.Fatal("expected in-flight call to fail after ForceClose")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ForceClose did not unblock in-flight call")
	}
}

func TestRemoteClientDispatchPreservesTerminalEndEventWhenFull(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	events, cancel := attachClient(t, fake, client)
	defer cancel()

	// Fill the 4096-slot subscriber buffer completely.
	for seq := uint64(1); seq <= 4096; seq++ {
		client.dispatchNotification(wire.NotifyEvent, mustJSON(t, wire.EventFrame{
			Seq:     seq,
			Kind:    agent.EventKindTurn,
			Content: "tok",
		}))
	}
	// Dispatch a terminal End=true event while buffer is full: must NOT be dropped.
	client.dispatchNotification(wire.NotifyEvent, mustJSON(t, wire.EventFrame{
		Seq:   4097,
		Kind:  agent.EventKindTurn,
		Phase: agent.TurnPhaseCanceled,
		End:   true,
	}))

	sawEnd := false
	for i := 0; i < 4096; i++ {
		ev := <-events
		if ev.End && ev.Seq == 4097 {
			sawEnd = true
		}
	}
	if !sawEnd {
		t.Fatal("terminal End=true event was dropped when subscriber channel was full")
	}
}

func TestRemoteClientSubscribeUsesInitialAttach(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	client.SetInitialAttach(AttachedSession{
		Attach: wire.SessionsAttachResult{
			SessionID: "sess-resumed",
			Role:      "controller",
			AttachSeq: 15,
		},
	})

	type subscription struct {
		events <-chan *agent.Event
		cancel func()
	}
	subscribed := make(chan subscription, 1)
	go func() {
		events, cancel := client.Subscribe()
		subscribed <- subscription{events: events, cancel: cancel}
	}()

	req := fake.awaitRequest(t)
	if req.Method != wire.MethodEventsSubscribe {
		t.Fatalf("request method = %q, want %q", req.Method, wire.MethodEventsSubscribe)
	}
	var params wire.EventsSubscribeParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		t.Fatalf("unmarshal events_subscribe params: %v", err)
	}
	if params.FromSeq != 15 || params.SessionID != "sess-resumed" {
		t.Fatalf("events_subscribe params = %+v, want FromSeq=15 SessionID=sess-resumed", params)
	}

	// Respond to events_subscribe and immediately push a Seq=0 ModelState
	// snapshot (exactly as Hub.handleSubscribe does). Because Subscribe()
	// registered the local subscriber before sending events_subscribe, the
	// snapshot must not be dropped.
	fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 15})})
	fake.notify(wire.NotifyEvent, wire.EventFrame{
		Seq:  0,
		Kind: agent.EventKindModelState,
		ModelState: &agent.ModelState{
			ProviderKey:  "openai",
			ProviderName: "OpenAI",
			ModelID:      "gpt-5",
		},
	})
	// A stale frame at or below AttachSeq (15) must be ignored, while a newer
	// frame (16) must be delivered.
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 15, Kind: agent.EventKindTurn, Content: "stale"})
	fake.notify(wire.NotifyEvent, wire.EventFrame{Seq: 16, Kind: agent.EventKindTurn, Content: "live"})

	var sub subscription
	select {
	case sub = <-subscribed:
	case <-time.After(3 * time.Second):
		t.Fatal("Subscribe did not return after events_subscribe response")
	}
	defer sub.cancel()

	first := readEvent(t, sub.events)
	if first.Kind != agent.EventKindModelState || first.Seq != 0 || first.ModelState == nil || first.ModelState.ModelID != "gpt-5" || first.ModelState.ProviderName != "OpenAI" {
		t.Fatalf("first event = %+v, want Seq=0 ModelState OpenAI/gpt-5", first)
	}
	second := readEvent(t, sub.events)
	if second.Seq != 16 || second.Content != "live" {
		t.Fatalf("second event = %+v, want Seq=16 live (Seq=15 should be filtered)", second)
	}
}

func TestRemoteClientSubscribeGuardWithoutAndWithSession(t *testing.T) {
	t.Run("skips_events_subscribe_when_no_session_attached_then_watch_delivers", func(t *testing.T) {
		fake, client := newFakeHub(t)
		defer client.Close()
		defer fake.close()

		events, cancel := client.Subscribe()
		defer cancel()

		assertNoRequestWithin(t, fake, 150*time.Millisecond, "events_subscribe without session")

		// After directory selection, WatchSession sends events_subscribe and
		// notifications flow into the previously registered subscriber channel.
		watchDone := make(chan error, 1)
		go func() {
			_, err := client.WatchSession(wire.SessionsAttachResult{
				SessionID: "sess-picked",
				AttachSeq: 0,
			})
			watchDone <- err
		}()
		req := fake.awaitRequest(t)
		if req.Method != wire.MethodEventsSubscribe {
			t.Fatalf("watch method = %q, want %q", req.Method, wire.MethodEventsSubscribe)
		}
		fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 0})})
		if err := <-watchDone; err != nil {
			t.Fatalf("WatchSession: %v", err)
		}

		fake.notify(wire.NotifyEvent, wire.EventFrame{
			Seq:        0,
			Kind:       agent.EventKindModelState,
			ModelState: &agent.ModelState{ModelID: "gpt-4o", ProviderName: "openai"},
		})
		ev := readEvent(t, events)
		if ev.Kind != agent.EventKindModelState || ev.ModelState == nil || ev.ModelState.ModelID != "gpt-4o" {
			t.Fatalf("unexpected event after WatchSession: %+v", ev)
		}
	})

	t.Run("sends_events_subscribe_when_session_attached", func(t *testing.T) {
		fake, client := newFakeHub(t)
		defer client.Close()
		defer fake.close()

		client.setSessionID("sess-ready")
		subscribed := make(chan func(), 1)
		go func() {
			_, cancel := client.Subscribe()
			subscribed <- cancel
		}()
		req := fake.awaitRequest(t)
		if req.Method != wire.MethodEventsSubscribe {
			t.Fatalf("method = %q, want %q", req.Method, wire.MethodEventsSubscribe)
		}
		fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 0})})
		select {
		case cancel := <-subscribed:
			cancel()
		case <-time.After(3 * time.Second):
			t.Fatal("Subscribe did not return after response")
		}
	})
}

func TestRemoteClientWatchSessionHighToLowSeqDoesNotDropReplayedFrames(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	client.setSessionID("sess-high")
	subDone := make(chan (<-chan *agent.Event), 1)
	cancelDone := make(chan func(), 1)
	go func() {
		ch, cancel := client.Subscribe()
		subDone <- ch
		cancelDone <- cancel
	}()
	reqA := fake.awaitRequest(t)
	fake.respond(wire.Response{ID: reqA.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 0})})
	events := <-subDone
	cancel := <-cancelDone
	defer cancel()

	// Deliver a high-sequence frame on Session A so client.lastSeq == 500.
	fake.notify(wire.NotifyEvent, wire.EventFrame{
		Seq:     500,
		Kind:    agent.EventKindTurn,
		TurnID:  "turn-a",
		Content: "from session A",
		End:     true,
	})
	evA := readEvent(t, events)
	if evA.Seq != 500 {
		t.Fatalf("session A event seq = %d, want 500", evA.Seq)
	}

	// Switch to Session B whose AttachSeq is 0. Immediately send the
	// events_subscribe response followed back-to-back by Session B's replayed
	// frames (Seq 1 and Seq 2) before WatchSession even returns.
	watchResCh := make(chan wire.EventsSubscribeResult, 1)
	watchErrCh := make(chan error, 1)
	go func() {
		res, err := client.WatchSession(wire.SessionsAttachResult{
			SessionID: "sess-low",
			AttachSeq: 0,
		})
		watchResCh <- res
		watchErrCh <- err
	}()
	reqB := fake.awaitRequest(t)
	if reqB.Method != wire.MethodEventsSubscribe {
		t.Fatalf("method = %q, want %q", reqB.Method, wire.MethodEventsSubscribe)
	}
	fake.respond(wire.Response{ID: reqB.ID, Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 2})})
	fake.notify(wire.NotifyEvent, wire.EventFrame{
		Seq:     1,
		Kind:    agent.EventKindTurn,
		TurnID:  "turn-b",
		Content: "session B start",
	})
	fake.notify(wire.NotifyEvent, wire.EventFrame{
		Seq:    2,
		Kind:   agent.EventKindTurn,
		TurnID: "turn-b",
		End:    true,
	})

	if err := <-watchErrCh; err != nil {
		t.Fatalf("WatchSession: %v", err)
	}
	if res := <-watchResCh; res.AttachSeq != 2 {
		t.Fatalf("WatchSession result = %+v, want AttachSeq=2", res)
	}

	evB1 := readEvent(t, events)
	if evB1.Seq != 1 || evB1.TurnID != "turn-b" {
		t.Fatalf("first replayed event on Session B = %+v, want Seq=1 turn-b", evB1)
	}
	evB2 := readEvent(t, events)
	if evB2.Seq != 2 || !evB2.End {
		t.Fatalf("second replayed event on Session B = %+v, want Seq=2 End=true", evB2)
	}
}

func TestRemoteClientOverflowPreservesTerminalSandboxStatus(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	events, cancel := client.Subscribe()
	defer cancel()

	// Fill the subscriber buffer (cap 4096) completely with non-terminal frames.
	for seq := uint64(1); seq <= 4096; seq++ {
		fake.notify(wire.NotifyEvent, wire.EventFrame{
			Seq:     seq,
			Kind:    agent.EventKindTurn,
			TurnID:  "turn-flood",
			Content: "chunk",
		})
	}
	// Send all three terminal sandbox status states while the channel is full.
	terminalStates := []agent.SandboxStatusState{
		agent.SandboxStateSucceeded,
		agent.SandboxStateFailed,
		agent.SandboxStateCanceled,
	}
	for i, st := range terminalStates {
		fake.notify(wire.NotifyEvent, wire.EventFrame{
			Seq:  uint64(4097 + i),
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    fmt.Sprintf("sb-%d", i),
				State: st,
			},
		})
	}
	// Send a sentinel RPC so we know readFrames has processed all preceding notifications.
	pingDone := make(chan error, 1)
	go func() {
		pingDone <- client.Call(wire.MethodPing, nil, nil)
	}()
	pingReq := fake.awaitRequest(t)
	fake.respond(wire.Response{ID: pingReq.ID, Result: mustJSON(t, map[string]string{"status": "pong"})})
	if err := <-pingDone; err != nil {
		t.Fatalf("ping: %v", err)
	}

	// Drain the subscriber channel and confirm all three terminal sandbox events survived.
	found := make(map[agent.SandboxStatusState]bool, len(terminalStates))
	for len(events) > 0 {
		ev := <-events
		if ev.Kind == agent.EventKindSandboxStatus && ev.SandboxStatus != nil {
			found[ev.SandboxStatus.State] = true
		}
	}
	for _, st := range terminalStates {
		if !found[st] {
			t.Fatalf("terminal sandbox status %q was dropped on channel overflow; found=%v", st, found)
		}
	}
}

func TestRemoteClientWatchSessionAndInitialSubscribeReturnGapSnapshot(t *testing.T) {
	t.Run("watch_session_gap", func(t *testing.T) {
		fake, client := newFakeHub(t)
		defer client.Close()
		defer fake.close()

		resCh := make(chan wire.EventsSubscribeResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := client.WatchSession(wire.SessionsAttachResult{
				SessionID: "sess-gap",
				AttachSeq: 5,
			})
			resCh <- res
			errCh <- err
		}()
		req := fake.awaitRequest(t)
		fake.respond(wire.Response{
			ID: req.ID,
			Result: mustJSON(t, wire.EventsSubscribeResult{
				AttachSeq:         5000,
				OldestSeq:         905,
				ActiveTurnID:      "",
				SandboxInitiating: true,
				SandboxInitID:     "sb-99",
			}),
		})
		if err := <-errCh; err != nil {
			t.Fatalf("WatchSession: %v", err)
		}
		res := <-resCh
		if res.OldestSeq != 905 || res.AttachSeq != 5000 || res.ActiveTurnID != "" || !res.SandboxInitiating || res.SandboxInitID != "sb-99" {
			t.Fatalf("WatchSession gap result = %+v, want oldest=905 attach=5000 turn='' sandbox=(true, sb-99)", res)
		}
	})

	t.Run("initial_subscribe_gap", func(t *testing.T) {
		fake, client := newFakeHub(t)
		defer client.Close()
		defer fake.close()

		client.SetInitialAttach(AttachedSession{
			Attach: wire.SessionsAttachResult{
				SessionID:    "sess-init-gap",
				AttachSeq:    10,
				ActiveTurnID: "turn-old",
			},
		})
		subDone := make(chan func(), 1)
		go func() {
			_, cancel := client.Subscribe()
			subDone <- cancel
		}()
		req := fake.awaitRequest(t)
		fake.respond(wire.Response{
			ID: req.ID,
			Result: mustJSON(t, wire.EventsSubscribeResult{
				AttachSeq:         5010,
				OldestSeq:         915,
				ActiveTurnID:      "",
				SandboxInitiating: false,
			}),
		})
		cancel := <-subDone
		defer cancel()

		sid, fromSeq, res, ok := client.InitialSubscribeResult()
		if !ok {
			t.Fatal("InitialSubscribeResult() = !ok, want true")
		}
		if sid != "sess-init-gap" || fromSeq != 10 || res.OldestSeq != 915 || res.AttachSeq != 5010 || res.ActiveTurnID != "" {
			t.Fatalf("InitialSubscribeResult() = (%q, %d, %+v), want (sess-init-gap, 10, oldest=915 attach=5010)", sid, fromSeq, res)
		}
	})
}
