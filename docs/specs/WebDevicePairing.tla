--------------------------- MODULE WebDevicePairing ---------------------------

(*
  TLA+ specification of golemmus web client device pairing (Option 1 single-use
  codes, Option 2 bounded pending approval requests & stream upgrade) and
  per-device token revocation.

  Companion to:
    - docs/plans/2026-12-28.001-web-pairing-device-tokens-and-auto-reconnect-plan.md
      (in the parent repository)
    - pkg/hub/pairing.go (PairingManager.CreatePairingCode, RedeemPairingCode,
      SubmitApprovalRequest, ApprovePairingRequest, DenyPairingRequest,
      MaxPendingApprovalRequests)
    - pkg/hub/server.go (Daemon.authenticatePairRequest, handoffReader,
      ServeStream, HubAuthenticator)
    - pkg/db/device_token.go (PairedDevice, LookupActivePairedDeviceByHash,
      RevokePairedDevice)
    - pkg/hub/pairing_rpc.go (handleDevicesRevoke)
    - pkg/hub/hub.go (disconnectDevice)
*)

EXTENDS Naturals, FiniteSets

CONSTANTS
  Codes,
  Streams,
  MaxPending

ASSUME MaxPending >= 1

VARIABLES
  codeState,
  codeRedeemCount,
  streamState,
  streamDevice,
  reqStatus,
  deviceState,
  nextDeviceId

vars == <<codeState, codeRedeemCount, streamState, streamDevice, reqStatus, deviceState, nextDeviceId>>

MaxDevices == 3
DeviceIDs == 1..MaxDevices

PendingStreams == {s \in Streams : reqStatus[s] = "pending"}

TypeOK ==
  /\ codeState \in [Codes -> {"unused", "active", "redeemed", "expired"}]
  /\ codeRedeemCount \in [Codes -> 0..2]
  /\ streamState \in [Streams -> {"idle", "pending_opt2", "approved_opt2", "authenticated", "rejected", "closed"}]
  /\ streamDevice \in [Streams -> 0..MaxDevices]
  /\ reqStatus \in [Streams -> {"none", "pending", "approved", "denied", "expired", "cancelled"}]
  /\ deviceState \in [DeviceIDs -> {"unissued", "active", "revoked"}]
  /\ nextDeviceId \in 1..(MaxDevices + 1)

Init ==
  /\ codeState = [c \in Codes |-> "unused"]
  /\ codeRedeemCount = [c \in Codes |-> 0]
  /\ streamState = [s \in Streams |-> "idle"]
  /\ streamDevice = [s \in Streams |-> 0]
  /\ reqStatus = [s \in Streams |-> "none"]
  /\ deviceState = [d \in DeviceIDs |-> "unissued"]
  /\ nextDeviceId = 1

(* Option 1: Operator creates a single-use pairing code *)
CreateCode(c) ==
  /\ codeState[c] = "unused"
  /\ codeState' = [codeState EXCEPT ![c] = "active"]
  /\ UNCHANGED <<codeRedeemCount, streamState, streamDevice, reqStatus, deviceState, nextDeviceId>>

(* Option 1: Active pairing code expires on TTL *)
ExpireCode(c) ==
  /\ codeState[c] = "active"
  /\ codeState' = [codeState EXCEPT ![c] = "expired"]
  /\ UNCHANGED <<codeRedeemCount, streamState, streamDevice, reqStatus, deviceState, nextDeviceId>>

(* Option 1: Atomic single-use lookup + delete under PairingManager.mu, then mint device token *)
RedeemCode(s, c) ==
  /\ streamState[s] = "idle"
  /\ codeState[c] = "active"
  /\ nextDeviceId <= MaxDevices
  /\ LET d == nextDeviceId IN
     /\ codeState' = [codeState EXCEPT ![c] = "redeemed"]
     /\ codeRedeemCount' = [codeRedeemCount EXCEPT ![c] = @ + 1]
     /\ deviceState' = [deviceState EXCEPT ![d] = "active"]
     /\ nextDeviceId' = nextDeviceId + 1
     /\ streamState' = [streamState EXCEPT ![s] = "authenticated"]
     /\ streamDevice' = [streamDevice EXCEPT ![s] = d]
     /\ UNCHANGED <<reqStatus>>

(* Option 1: Attempt to redeem an expired or already-used code is rejected *)
RedeemCodeFail(s, c) ==
  /\ streamState[s] = "idle"
  /\ codeState[c] \in {"redeemed", "expired"}
  /\ streamState' = [streamState EXCEPT ![s] = "rejected"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, reqStatus, deviceState, nextDeviceId>>

(* Option 2: Unauthenticated stream submits pair_request subject to MaxPending cap *)
SubmitPairRequest(s) ==
  /\ streamState[s] = "idle"
  /\ reqStatus[s] = "none"
  /\ Cardinality(PendingStreams) < MaxPending
  /\ streamState' = [streamState EXCEPT ![s] = "pending_opt2"]
  /\ reqStatus' = [reqStatus EXCEPT ![s] = "pending"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, deviceState, nextDeviceId>>

(* Option 2: Operator approves pending request and mints a per-device token *)
ApprovePairRequest(s) ==
  /\ streamState[s] = "pending_opt2"
  /\ reqStatus[s] = "pending"
  /\ nextDeviceId <= MaxDevices
  /\ LET d == nextDeviceId IN
     /\ reqStatus' = [reqStatus EXCEPT ![s] = "approved"]
     /\ streamState' = [streamState EXCEPT ![s] = "approved_opt2"]
     /\ streamDevice' = [streamDevice EXCEPT ![s] = d]
     /\ deviceState' = [deviceState EXCEPT ![d] = "active"]
     /\ nextDeviceId' = nextDeviceId + 1
     /\ UNCHANGED <<codeState, codeRedeemCount>>

(* Option 2: Approved stream upgrades directly into authenticated hub session *)
UpgradeApprovedStream(s) ==
  /\ streamState[s] = "approved_opt2"
  /\ streamDevice[s] # 0
  /\ deviceState[streamDevice[s]] = "active"
  /\ streamState' = [streamState EXCEPT ![s] = "authenticated"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, reqStatus, deviceState, nextDeviceId>>

(* Option 2: Operator denies pending request *)
DenyPairRequest(s) ==
  /\ streamState[s] = "pending_opt2"
  /\ reqStatus[s] = "pending"
  /\ reqStatus' = [reqStatus EXCEPT ![s] = "denied"]
  /\ streamState' = [streamState EXCEPT ![s] = "rejected"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, deviceState, nextDeviceId>>

(* Option 2: Pending request expires on TTL *)
ExpirePairRequest(s) ==
  /\ streamState[s] = "pending_opt2"
  /\ reqStatus[s] = "pending"
  /\ reqStatus' = [reqStatus EXCEPT ![s] = "expired"]
  /\ streamState' = [streamState EXCEPT ![s] = "rejected"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, deviceState, nextDeviceId>>

(* Option 2: Client disconnects or sends disallowed pre-auth frame while pending *)
CancelPairRequest(s) ==
  /\ streamState[s] = "pending_opt2"
  /\ reqStatus[s] = "pending"
  /\ reqStatus' = [reqStatus EXCEPT ![s] = "cancelled"]
  /\ streamState' = [streamState EXCEPT ![s] = "closed"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, deviceState, nextDeviceId>>

(* Subsequent reconnect using an active per-device token *)
AuthWithDeviceToken(s, d) ==
  /\ streamState[s] = "idle"
  /\ deviceState[d] = "active"
  /\ streamState' = [streamState EXCEPT ![s] = "authenticated"]
  /\ streamDevice' = [streamDevice EXCEPT ![s] = d]
  /\ UNCHANGED <<codeState, codeRedeemCount, reqStatus, deviceState, nextDeviceId>>

(* Attempt to authenticate with a revoked device token fails *)
AuthWithRevokedDeviceFail(s, d) ==
  /\ streamState[s] = "idle"
  /\ deviceState[d] = "revoked"
  /\ streamState' = [streamState EXCEPT ![s] = "rejected"]
  /\ UNCHANGED <<codeState, codeRedeemCount, streamDevice, reqStatus, deviceState, nextDeviceId>>

(* Revoke device in SQLite AND disconnect all live connections belonging to it *)
RevokeDevice(d) ==
  /\ deviceState[d] = "active"
  /\ deviceState' = [deviceState EXCEPT ![d] = "revoked"]
  /\ streamState' = [s \in Streams |->
        IF streamDevice[s] = d /\ streamState[s] \in {"authenticated", "approved_opt2"}
        THEN "closed"
        ELSE streamState[s]]
  /\ streamDevice' = [s \in Streams |->
        IF streamDevice[s] = d /\ streamState[s] \in {"authenticated", "approved_opt2"}
        THEN 0
        ELSE streamDevice[s]]
  /\ UNCHANGED <<codeState, codeRedeemCount, reqStatus, nextDeviceId>>

(* Normal client disconnect *)
CloseStream(s) ==
  /\ streamState[s] = "authenticated"
  /\ streamState' = [streamState EXCEPT ![s] = "closed"]
  /\ streamDevice' = [streamDevice EXCEPT ![s] = 0]
  /\ UNCHANGED <<codeState, codeRedeemCount, reqStatus, deviceState, nextDeviceId>>

Stutter == UNCHANGED vars

Next ==
  \/ \E c \in Codes : CreateCode(c) \/ ExpireCode(c)
  \/ \E s \in Streams, c \in Codes : RedeemCode(s, c) \/ RedeemCodeFail(s, c)
  \/ \E s \in Streams :
       SubmitPairRequest(s)
       \/ ApprovePairRequest(s)
       \/ UpgradeApprovedStream(s)
       \/ DenyPairRequest(s)
       \/ ExpirePairRequest(s)
       \/ CancelPairRequest(s)
       \/ CloseStream(s)
  \/ \E s \in Streams, d \in DeviceIDs :
       AuthWithDeviceToken(s, d) \/ AuthWithRevokedDeviceFail(s, d)
  \/ \E d \in DeviceIDs : RevokeDevice(d)
  \/ Stutter

Fairness ==
  \A s \in Streams :
    WF_vars(ExpirePairRequest(s) \/ DenyPairRequest(s) \/ CancelPairRequest(s) \/ ApprovePairRequest(s))

Spec == Init /\ [][Next]_vars /\ Fairness

(* ---- Safety Invariants ---- *)

SingleUsePairingCode ==
  \A c \in Codes : codeRedeemCount[c] <= 1

NoAuthWithExpiredOrUsedCode ==
  \A c \in Codes : codeState[c] = "expired" => codeRedeemCount[c] = 0

PendingCapRespected ==
  Cardinality(PendingStreams) <= MaxPending

NoUnapprovedUpgrade ==
  \A s \in Streams :
    (reqStatus[s] \in {"pending", "denied", "expired", "cancelled"}) =>
      streamState[s] # "authenticated"

RevokedDeviceDisconnected ==
  \A s \in Streams :
    (streamState[s] \in {"authenticated", "approved_opt2"}) =>
      (streamDevice[s] # 0 /\ deviceState[streamDevice[s]] = "active")

NoAuthWithRevokedDevice ==
  \A s \in Streams :
    (streamDevice[s] # 0 /\ deviceState[streamDevice[s]] = "revoked") =>
      streamState[s] # "authenticated"

Invariant ==
  /\ TypeOK
  /\ SingleUsePairingCode
  /\ NoAuthWithExpiredOrUsedCode
  /\ PendingCapRespected
  /\ NoUnapprovedUpgrade
  /\ RevokedDeviceDisconnected
  /\ NoAuthWithRevokedDevice

(* ---- Liveness Property ---- *)

PendingEventuallyResolves ==
  \A s \in Streams :
    [](reqStatus[s] = "pending" => <>(reqStatus[s] \in {"approved", "denied", "expired", "cancelled"}))

===============================================================================
