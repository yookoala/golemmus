package hub

import (
	"bufio"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

func newTestPairingDaemon(t *testing.T, dbPath, masterToken string) (*Daemon, *db.DB) {
	t.Helper()
	database, err := db.InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := database.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	h, err := newSupervisedHub(supervisorConfig{
		DB:      database,
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	d := NewDaemon(h, masterToken, 0)
	t.Cleanup(d.Close)
	return d, database
}

func dialDaemonPipe(t *testing.T, d *Daemon) (net.Conn, *bufio.Reader) {
	t.Helper()
	client, server := net.Pipe()
	go d.ServeStream(server)
	t.Cleanup(func() { _ = client.Close() })
	return client, bufio.NewReader(client)
}

func writeJSONLine(t *testing.T, conn net.Conn, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func readJSONLine(t *testing.T, conn net.Conn, r *bufio.Reader) []byte {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	line, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read line: %v", err)
	}
	return line
}

func authConnWithMaster(t *testing.T, d *Daemon, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, r := dialDaemonPipe(t, d)
	params, _ := json.Marshal(wire.AuthParams{Token: token, ClientKind: "tui"})
	writeJSONLine(t, conn, wire.Request{ID: "auth-1", Method: wire.MethodAuth, Params: params})
	line := readJSONLine(t, conn, r)
	var resp wire.Response
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal auth resp: %v", err)
	}
	if resp.Error != "" {
		t.Fatalf("master auth failed: %s", resp.Error)
	}
	// Ensure serveReaderWithPrincipal has registered this connection in h.conns
	// before any subsequent broadcast notifications are triggered.
	pingResp := callRPC(t, conn, r, "auth-ready-ping", wire.MethodPing, nil)
	if pingResp.Error != "" {
		t.Fatalf("post-auth ping failed: %s", pingResp.Error)
	}
	return conn, r
}

func callRPC(t *testing.T, conn net.Conn, r *bufio.Reader, id, method string, params any) wire.Response {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		raw, _ = json.Marshal(params)
	}
	writeJSONLine(t, conn, wire.Request{ID: id, Method: method, Params: raw})
	for {
		line := readJSONLine(t, conn, r)
		var resp wire.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		if resp.ID == id {
			return resp
		}
	}
}

func TestOption1PairingCodeRedeemReplayAndExpiry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	d, _ := newTestPairingDaemon(t, dbPath, "master-secret")
	d.Hub().SetPairingInfo(PairingEndpointInfo{
		WebURL:      "https://golemmus.github.io/app/",
		SignalURL:   "https://ntfy.sh",
		HubID:       "hub-xyz",
		Fingerprint: "AA:BB:CC",
		HTTPAddr:    "127.0.0.1:4242",
	})

	adminConn, adminR := authConnWithMaster(t, d, "master-secret")

	// Create Option 1 pairing code via RPC.
	resp := callRPC(t, adminConn, adminR, "pc-1", wire.MethodPairCreate, wire.PairCreateParams{
		TTLSeconds: 60,
		UserID:     "alice",
		Label:      "Alice Phone",
	})
	if resp.Error != "" {
		t.Fatalf("pair_create error: %s", resp.Error)
	}
	var created wire.PairCreateResult
	if err := json.Unmarshal(resp.Result, &created); err != nil {
		t.Fatalf("unmarshal pair_create: %v", err)
	}
	if !strings.HasPrefix(created.Code, PairingCodePrefix) {
		t.Fatalf("expected code with prefix %q, got %q", PairingCodePrefix, created.Code)
	}
	if !strings.Contains(created.PairingURL, "#") || strings.Contains(created.PairingURL, "?") {
		t.Fatalf("pairing URL must use #fragment only: %q", created.PairingURL)
	}
	if !strings.Contains(created.PairingURL, "pair="+created.Code) {
		t.Fatalf("pairing URL missing pair code: %q", created.PairingURL)
	}

	// Concurrent redemption race: 8 goroutines attempt to redeem the same single-use code.
	const contenders = 8
	var successes atomic.Int32
	var mintedToken string
	var mintedDeviceID string
	var tokMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, r := dialDaemonPipe(t, d)
			p, _ := json.Marshal(wire.AuthParams{
				PairCode:   created.Code,
				DeviceName: "Browser",
				ClientKind: "web",
			})
			writeJSONLine(t, c, wire.Request{ID: "a1", Method: wire.MethodAuth, Params: p})
			line := readJSONLine(t, c, r)
			var ar wire.Response
			if err := json.Unmarshal(line, &ar); err != nil {
				return
			}
			if ar.Error == "" {
				successes.Add(1)
				var res wire.AuthResult
				_ = json.Unmarshal(ar.Result, &res)
				tokMu.Lock()
				mintedToken = res.DeviceToken
				mintedDeviceID = res.DeviceID
				tokMu.Unlock()
			}
		}()
	}
	wg.Wait()

	if successes.Load() != 1 {
		t.Fatalf("expected exactly 1 successful redemption, got %d", successes.Load())
	}
	if !strings.HasPrefix(mintedToken, DeviceTokenPrefix) || mintedDeviceID == "" {
		t.Fatalf("expected gdt_ token and device_id, got token=%q id=%q", mintedToken, mintedDeviceID)
	}

	// Expired code cannot be redeemed.
	expRec, err := d.Hub().Pairing().CreatePairingCode(PairingCodeOptions{TTL: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	c2, r2 := dialDaemonPipe(t, d)
	p2, _ := json.Marshal(wire.AuthParams{PairCode: expRec.Code})
	writeJSONLine(t, c2, wire.Request{ID: "a-exp", Method: wire.MethodAuth, Params: p2})
	var expResp wire.Response
	_ = json.Unmarshal(readJSONLine(t, c2, r2), &expResp)
	if expResp.Error == "" {
		t.Fatalf("expected expired pairing code to fail")
	}
}

func TestOption2PairRequestApproveUpgradesStreamAndRevokesLiveConnection(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	d, _ := newTestPairingDaemon(t, dbPath, "master-secret")

	adminConn, adminR := authConnWithMaster(t, d, "master-secret")

	// Unauthenticated web client initiates pair_request.
	webConn, webR := dialDaemonPipe(t, d)
	prParams, _ := json.Marshal(wire.PairRequestParams{
		DeviceName: "Chrome on Pixel",
		ClientKind: "web",
	})
	writeJSONLine(t, webConn, wire.Request{ID: "pr-1", Method: wire.MethodPairRequest, Params: prParams})

	// 1. Web client receives pair_challenge notification.
	var challengeNotif wire.Notification
	if err := json.Unmarshal(readJSONLine(t, webConn, webR), &challengeNotif); err != nil {
		t.Fatalf("unmarshal challenge: %v", err)
	}
	if challengeNotif.Method != wire.NotifyPairChallenge {
		t.Fatalf("expected %s, got %s", wire.NotifyPairChallenge, challengeNotif.Method)
	}
	var challenge wire.PairChallengeParams
	if err := json.Unmarshal(challengeNotif.Params, &challenge); err != nil {
		t.Fatalf("unmarshal challenge params: %v", err)
	}
	if len(challenge.VerifyCode) != 7 || challenge.VerifyCode[3] != '-' {
		t.Fatalf("unexpected verify code format: %q", challenge.VerifyCode)
	}

	// 2. Authenticated admin receives pair_request notification.
	var reqNotif wire.Notification
	if err := json.Unmarshal(readJSONLine(t, adminConn, adminR), &reqNotif); err != nil {
		t.Fatalf("unmarshal admin pair_request notif: %v", err)
	}
	if reqNotif.Method != wire.NotifyPairRequest {
		t.Fatalf("expected %s, got %s", wire.NotifyPairRequest, reqNotif.Method)
	}

	// 3. Admin approves using unhyphenated code.
	plainCode := strings.ReplaceAll(challenge.VerifyCode, "-", "")
	approveResp := callRPC(t, adminConn, adminR, "app-1", wire.MethodPairApprove, wire.PairApproveParams{
		Code:   plainCode,
		UserID: "bob",
	})
	if approveResp.Error != "" {
		t.Fatalf("pair_approve failed: %s", approveResp.Error)
	}
	var approveRes wire.PairApproveResult
	_ = json.Unmarshal(approveResp.Result, &approveRes)
	if approveRes.Device.ID == "" || approveRes.Device.UserID != "bob" {
		t.Fatalf("unexpected approve result: %+v", approveRes)
	}

	// 4. Web client receives AuthResult with DeviceToken and DeviceID.
	var authResp wire.Response
	if err := json.Unmarshal(readJSONLine(t, webConn, webR), &authResp); err != nil {
		t.Fatalf("unmarshal pair_request authResp: %v", err)
	}
	if authResp.ID != "pr-1" || authResp.Error != "" {
		t.Fatalf("unexpected pair_request response: %+v", authResp)
	}
	var authResult wire.AuthResult
	_ = json.Unmarshal(authResp.Result, &authResult)
	if !authResult.OK || !strings.HasPrefix(authResult.DeviceToken, DeviceTokenPrefix) || authResult.DeviceID != approveRes.Device.ID {
		t.Fatalf("unexpected authResult: %+v", authResult)
	}

	// 5. Web client immediately sends ping on the SAME upgraded stream (proves handoffReader!).
	pingResp := callRPC(t, webConn, webR, "ping-1", wire.MethodPing, nil)
	if pingResp.Error != "" {
		t.Fatalf("post-approval ping failed: %s", pingResp.Error)
	}
	// Send a second ping to prove handoff to underlying stream.reader works too.
	pingResp2 := callRPC(t, webConn, webR, "ping-2", wire.MethodPing, nil)
	if pingResp2.Error != "" {
		t.Fatalf("second post-approval ping failed: %s", pingResp2.Error)
	}

	// 6. devices_list shows the device without leaking token or hash.
	listResp := callRPC(t, adminConn, adminR, "dl-1", wire.MethodDevicesList, wire.DevicesListParams{})
	if listResp.Error != "" {
		t.Fatalf("devices_list failed: %s", listResp.Error)
	}
	if strings.Contains(string(listResp.Result), authResult.DeviceToken) {
		t.Fatalf("devices_list must NEVER contain raw device token")
	}

	// 7. devices_revoke revokes the device AND disconnects the live webConn stream!
	revResp := callRPC(t, adminConn, adminR, "dr-1", wire.MethodDevicesRevoke, wire.DevicesRevokeParams{
		DeviceID: authResult.DeviceID,
	})
	if revResp.Error != "" {
		t.Fatalf("devices_revoke failed: %s", revResp.Error)
	}
	var revRes wire.DevicesRevokeResult
	_ = json.Unmarshal(revResp.Result, &revRes)
	if !revRes.Revoked || revRes.Disconnected != 1 {
		t.Fatalf("expected Revoked=true Disconnected=1, got %+v", revRes)
	}

	// Live webConn should observe EOF/close promptly.
	_ = webConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := webR.ReadBytes('\n'); err == nil {
		t.Fatalf("expected revoked live connection to be closed")
	}

	// Subsequent reconnect with revoked device token must fail.
	cAgain, rAgain := dialDaemonPipe(t, d)
	pAgain, _ := json.Marshal(wire.AuthParams{Token: authResult.DeviceToken})
	writeJSONLine(t, cAgain, wire.Request{ID: "a-rev", Method: wire.MethodAuth, Params: pAgain})
	var revAuth wire.Response
	_ = json.Unmarshal(readJSONLine(t, cAgain, rAgain), &revAuth)
	if revAuth.Error == "" {
		t.Fatalf("expected revoked device token to be rejected")
	}
}

func TestOption2DenyTimeoutDisconnectAndPendingCap(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	d, _ := newTestPairingDaemon(t, dbPath, "master-secret")
	adminConn, adminR := authConnWithMaster(t, d, "master-secret")

	// Deny flow.
	cDeny, rDeny := dialDaemonPipe(t, d)
	writeJSONLine(t, cDeny, wire.Request{ID: "pr-deny", Method: wire.MethodPairRequest})
	var chNotif wire.Notification
	_ = json.Unmarshal(readJSONLine(t, cDeny, rDeny), &chNotif)
	var ch wire.PairChallengeParams
	_ = json.Unmarshal(chNotif.Params, &ch)

	denyResp := callRPC(t, adminConn, adminR, "deny-1", wire.MethodPairDeny, wire.PairDenyParams{Code: ch.VerifyCode})
	if denyResp.Error != "" {
		t.Fatalf("pair_deny failed: %s", denyResp.Error)
	}
	var clientDenyResp wire.Response
	_ = json.Unmarshal(readJSONLine(t, cDeny, rDeny), &clientDenyResp)
	if !strings.Contains(clientDenyResp.Error, "denied") {
		t.Fatalf("expected pairing denied error, got %+v", clientDenyResp)
	}

	// Client disconnect cleans up pending request.
	cDisc, rDisc := dialDaemonPipe(t, d)
	writeJSONLine(t, cDisc, wire.Request{ID: "pr-disc", Method: wire.MethodPairRequest})
	_ = readJSONLine(t, cDisc, rDisc) // pair_challenge
	_ = cDisc.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(d.Hub().Pairing().ListPendingPairingRequests()) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if n := len(d.Hub().Pairing().ListPendingPairingRequests()); n != 0 {
		t.Fatalf("expected 0 pending requests after disconnect, got %d", n)
	}

	// Pre-auth RPC frame before approval is rejected and cleans up.
	cPre, rPre := dialDaemonPipe(t, d)
	writeJSONLine(t, cPre, wire.Request{ID: "pr-pre", Method: wire.MethodPairRequest})
	_ = readJSONLine(t, cPre, rPre) // pair_challenge
	writeJSONLine(t, cPre, wire.Request{ID: "sneak", Method: wire.MethodSessionsList})
	var preResp wire.Response
	_ = json.Unmarshal(readJSONLine(t, cPre, rPre), &preResp)
	if preResp.Error == "" {
		t.Fatalf("expected error on pre-auth RPC frame")
	}

	// Pending cap (MaxPendingApprovalRequests = 5).
	var held []net.Conn
	for i := 0; i < MaxPendingApprovalRequests; i++ {
		c, r := dialDaemonPipe(t, d)
		held = append(held, c)
		writeJSONLine(t, c, wire.Request{ID: "cap", Method: wire.MethodPairRequest})
		_ = readJSONLine(t, c, r) // pair_challenge
	}
	// 6th request must be rejected.
	cOver, rOver := dialDaemonPipe(t, d)
	writeJSONLine(t, cOver, wire.Request{ID: "cap-over", Method: wire.MethodPairRequest})
	var overResp wire.Response
	_ = json.Unmarshal(readJSONLine(t, cOver, rOver), &overResp)
	if !strings.Contains(overResp.Error, "too many pending") {
		t.Fatalf("expected pending cap error, got %+v", overResp)
	}
	for _, c := range held {
		_ = c.Close()
	}

	// Wait for held cleanup.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(d.Hub().Pairing().ListPendingPairingRequests()) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Timeout / expiry flow.
	d.Hub().Pairing().SetApprovalTTL(60 * time.Millisecond)
	cExp, rExp := dialDaemonPipe(t, d)
	writeJSONLine(t, cExp, wire.Request{ID: "pr-exp", Method: wire.MethodPairRequest})
	_ = readJSONLine(t, cExp, rExp) // pair_challenge
	var expResp wire.Response
	_ = json.Unmarshal(readJSONLine(t, cExp, rExp), &expResp)
	if !strings.Contains(expResp.Error, "expired") {
		t.Fatalf("expected expired error, got %+v", expResp)
	}
}

func TestDeviceTokenPersistsAcrossHubRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "persist.db")

	// First daemon: pair device via Option 1.
	d1, _ := newTestPairingDaemon(t, dbPath, "master-1")
	rec, err := d1.Hub().Pairing().CreatePairingCode(PairingCodeOptions{UserID: "carol", Label: "Safari"})
	if err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	c1, r1 := dialDaemonPipe(t, d1)
	p1, _ := json.Marshal(wire.AuthParams{PairCode: rec.Code})
	writeJSONLine(t, c1, wire.Request{ID: "a1", Method: wire.MethodAuth, Params: p1})
	var ar1 wire.Response
	_ = json.Unmarshal(readJSONLine(t, c1, r1), &ar1)
	var res1 wire.AuthResult
	_ = json.Unmarshal(ar1.Result, &res1)
	if !res1.OK || res1.DeviceToken == "" {
		t.Fatalf("initial pair failed: %+v", ar1)
	}
	d1.Close()

	// Second daemon on same DB (even with different master token): device token still works!
	d2, _ := newTestPairingDaemon(t, dbPath, "master-2")
	c2, r2 := dialDaemonPipe(t, d2)
	p2, _ := json.Marshal(wire.AuthParams{Token: res1.DeviceToken, ClientKind: "web"})
	writeJSONLine(t, c2, wire.Request{ID: "a2", Method: wire.MethodAuth, Params: p2})
	var ar2 wire.Response
	_ = json.Unmarshal(readJSONLine(t, c2, r2), &ar2)
	if ar2.Error != "" {
		t.Fatalf("device token reconnect after restart failed: %s", ar2.Error)
	}
	var res2 wire.AuthResult
	_ = json.Unmarshal(ar2.Result, &res2)
	if res2.User == nil || res2.User.UserID != "carol" || res2.User.DeviceID != res1.DeviceID {
		t.Fatalf("unexpected principal after restart: %+v", res2)
	}
}
