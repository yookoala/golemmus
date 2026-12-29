-------------------------- MODULE WebClientReconnect --------------------------

(*
  TLA+ specification of the golemmus browser auto-reconnect backoff controller,
  hidden-tab retry pause, tab-wake liveness ping recovery for half-open
  sockets, and reload auto-reattach.

  Companion to:
    - docs/plans/2026-12-28.001-web-pairing-device-tokens-and-auto-reconnect-plan.md
      (in the parent repository)
    - web/src/lib/reconnect.ts (ReconnectController, isPermanentDisconnectError,
      isAuthRejectionError)
    - web/src/App.tsx (visibilitychange / pageshow / online wake liveness probe
      measurePingRTT, mount auto-connect, finishAttach, handleDisconnect)
    - web/src/storage/hubs.ts (loadLastActiveHubId, saveLastActiveHubId,
      updateHubLastSession, loadHubToken, clearHubToken)
*)

EXTENDS Naturals

VARIABLES
  tabVis,
  transport,
  hubUp,
  tokenValid,
  savedToken,
  lastActiveHub,
  savedSession,
  clientState,
  sessionAttached,
  sessionPreserved,
  manualDisconnect,
  wakeProbeNeeded,
  retryFiredWhileHidden

vars == <<
  tabVis, transport, hubUp, tokenValid, savedToken, lastActiveHub,
  savedSession, clientState, sessionAttached, sessionPreserved,
  manualDisconnect, wakeProbeNeeded, retryFiredWhileHidden
>>

TypeOK ==
  /\ tabVis \in {"visible", "hidden"}
  /\ transport \in {"closed", "open", "halfOpen"}
  /\ hubUp \in BOOLEAN
  /\ tokenValid \in BOOLEAN
  /\ savedToken \in BOOLEAN
  /\ lastActiveHub \in BOOLEAN
  /\ savedSession \in BOOLEAN
  /\ clientState \in {"disconnected", "connecting", "connected", "reconnecting"}
  /\ sessionAttached \in BOOLEAN
  /\ sessionPreserved \in BOOLEAN
  /\ manualDisconnect \in BOOLEAN
  /\ wakeProbeNeeded \in BOOLEAN
  /\ retryFiredWhileHidden \in BOOLEAN

(* Start from a paired browser that has a persisted device token and lastSessionId *)
Init ==
  /\ tabVis = "visible"
  /\ transport = "open"
  /\ hubUp = TRUE
  /\ tokenValid = TRUE
  /\ savedToken = TRUE
  /\ lastActiveHub = TRUE
  /\ savedSession = TRUE
  /\ clientState = "connected"
  /\ sessionAttached = TRUE
  /\ sessionPreserved = TRUE
  /\ manualDisconnect = FALSE
  /\ wakeProbeNeeded = FALSE
  /\ retryFiredWhileHidden = FALSE

(* Browser tab goes to background *)
TabHide ==
  /\ tabVis = "visible"
  /\ tabVis' = "hidden"
  /\ UNCHANGED <<transport, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 clientState, sessionAttached, sessionPreserved, manualDisconnect,
                 wakeProbeNeeded, retryFiredWhileHidden>>

(* Browser tab wakes up (visibilitychange -> visible / pageshow / online) *)
TabWake ==
  /\ tabVis = "hidden"
  /\ tabVis' = "visible"
  /\ wakeProbeNeeded' = (clientState = "connected")
  /\ UNCHANGED <<transport, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 clientState, sessionAttached, sessionPreserved, manualDisconnect,
                 retryFiredWhileHidden>>

(* Network/sleep causes socket to become half-open silently *)
SocketGoHalfOpen ==
  /\ transport = "open"
  /\ clientState = "connected"
  /\ transport' = "halfOpen"
  /\ UNCHANGED <<tabVis, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 clientState, sessionAttached, sessionPreserved, manualDisconnect,
                 wakeProbeNeeded, retryFiredWhileHidden>>

(* Transport drops with onClose while connected -> enter in-place reconnecting,
   preserving transcript and active session context *)
TransportDrop ==
  /\ clientState = "connected"
  /\ transport \in {"open", "halfOpen"}
  /\ ~manualDisconnect
  /\ savedToken
  /\ transport' = "closed"
  /\ clientState' = "reconnecting"
  /\ sessionAttached' = FALSE
  /\ sessionPreserved' = savedSession
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 manualDisconnect, retryFiredWhileHidden>>

(* Wake liveness probe (client.ping(3000)) on healthy open socket succeeds *)
WakePingSucceed ==
  /\ tabVis = "visible"
  /\ clientState = "connected"
  /\ wakeProbeNeeded
  /\ transport = "open"
  /\ hubUp
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, transport, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 clientState, sessionAttached, sessionPreserved, manualDisconnect,
                 retryFiredWhileHidden>>

(* Wake liveness probe on half-open socket fails/times out -> force-close to reconnecting *)
WakePingFailForceClose ==
  /\ tabVis = "visible"
  /\ clientState = "connected"
  /\ wakeProbeNeeded
  /\ (transport = "halfOpen" \/ ~hubUp)
  /\ transport' = "closed"
  /\ clientState' = "reconnecting"
  /\ sessionAttached' = FALSE
  /\ sessionPreserved' = savedSession
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 manualDisconnect, retryFiredWhileHidden>>

(* ReconnectController attempt succeeds (only fires while tabVis = "visible") *)
ReconnectSucceed ==
  /\ clientState = "reconnecting"
  /\ tabVis = "visible"
  /\ ~manualDisconnect
  /\ savedToken
  /\ hubUp
  /\ tokenValid
  /\ transport' = "open"
  /\ clientState' = "connected"
  /\ sessionAttached' = savedSession
  /\ sessionPreserved' = savedSession
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 manualDisconnect, retryFiredWhileHidden>>

(* ReconnectController attempt hits transient failure (hub down): stay reconnecting *)
ReconnectTransientFail ==
  /\ clientState = "reconnecting"
  /\ tabVis = "visible"
  /\ ~manualDisconnect
  /\ savedToken
  /\ ~hubUp
  /\ UNCHANGED vars

(* ReconnectController attempt hits permanent auth error (revoked token):
   stop retrying, clear saved token & lastActiveHub, return to ConnectView *)
ReconnectPermanentFail ==
  /\ clientState = "reconnecting"
  /\ tabVis = "visible"
  /\ ~manualDisconnect
  /\ savedToken
  /\ hubUp
  /\ ~tokenValid
  /\ clientState' = "disconnected"
  /\ savedToken' = FALSE
  /\ lastActiveHub' = FALSE
  /\ sessionAttached' = FALSE
  /\ sessionPreserved' = FALSE
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, transport, hubUp, tokenValid, savedSession,
                 manualDisconnect, retryFiredWhileHidden>>

(* Tab discarded / reloaded by OS: in-memory state resets, localStorage persists *)
TabReload ==
  /\ transport' = "closed"
  /\ clientState' = "disconnected"
  /\ sessionAttached' = FALSE
  /\ sessionPreserved' = FALSE
  /\ wakeProbeNeeded' = FALSE
  /\ tabVis' = "visible"
  /\ UNCHANGED <<hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 manualDisconnect, retryFiredWhileHidden>>

(* On mount after reload, auto-reconnect using lastActiveHub + savedToken *)
MountAutoConnectSucceed ==
  /\ clientState = "disconnected"
  /\ tabVis = "visible"
  /\ ~manualDisconnect
  /\ lastActiveHub
  /\ savedToken
  /\ hubUp
  /\ tokenValid
  /\ transport' = "open"
  /\ clientState' = "connected"
  /\ sessionAttached' = savedSession
  /\ sessionPreserved' = savedSession
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, hubUp, tokenValid, savedToken, lastActiveHub, savedSession,
                 manualDisconnect, retryFiredWhileHidden>>

(* On mount after reload, permanent auth error clears savedToken and stays disconnected *)
MountAutoConnectPermanentFail ==
  /\ clientState = "disconnected"
  /\ tabVis = "visible"
  /\ ~manualDisconnect
  /\ lastActiveHub
  /\ savedToken
  /\ hubUp
  /\ ~tokenValid
  /\ savedToken' = FALSE
  /\ lastActiveHub' = FALSE
  /\ UNCHANGED <<tabVis, transport, hubUp, tokenValid, savedSession, clientState,
                 sessionAttached, sessionPreserved, manualDisconnect,
                 wakeProbeNeeded, retryFiredWhileHidden>>

(* User explicitly clicks Disconnect: clears lastActiveHub and stops auto-reconnect *)
ManualDisconnect ==
  /\ clientState \in {"connected", "reconnecting"}
  /\ manualDisconnect' = TRUE
  /\ lastActiveHub' = FALSE
  /\ transport' = "closed"
  /\ clientState' = "disconnected"
  /\ sessionAttached' = FALSE
  /\ sessionPreserved' = FALSE
  /\ wakeProbeNeeded' = FALSE
  /\ UNCHANGED <<tabVis, hubUp, tokenValid, savedToken, savedSession, retryFiredWhileHidden>>

(* Environment changes: hub restarts / goes down, or operator revokes device token *)
HubToggle ==
  /\ hubUp' = ~hubUp
  /\ UNCHANGED <<tabVis, transport, tokenValid, savedToken, lastActiveHub, savedSession,
                 clientState, sessionAttached, sessionPreserved, manualDisconnect,
                 wakeProbeNeeded, retryFiredWhileHidden>>

RevokeTokenOnHub ==
  /\ tokenValid = TRUE
  /\ tokenValid' = FALSE
  /\ UNCHANGED <<tabVis, transport, hubUp, savedToken, lastActiveHub, savedSession,
                 clientState, sessionAttached, sessionPreserved, manualDisconnect,
                 wakeProbeNeeded, retryFiredWhileHidden>>

Stutter == UNCHANGED vars

Next ==
  \/ TabHide
  \/ TabWake
  \/ SocketGoHalfOpen
  \/ TransportDrop
  \/ WakePingSucceed
  \/ WakePingFailForceClose
  \/ ReconnectSucceed
  \/ ReconnectTransientFail
  \/ ReconnectPermanentFail
  \/ TabReload
  \/ MountAutoConnectSucceed
  \/ MountAutoConnectPermanentFail
  \/ ManualDisconnect
  \/ HubToggle
  \/ RevokeTokenOnHub
  \/ Stutter

Fairness ==
  /\ WF_vars(WakePingFailForceClose)
  /\ WF_vars(ReconnectSucceed)
  /\ WF_vars(MountAutoConnectSucceed)

Spec == Init /\ [][Next]_vars /\ Fairness

(* ---- Safety Invariants ---- *)

NoRetryWhileHidden ==
  ~retryFiredWhileHidden

ManualDisconnectStaysDisconnected ==
  manualDisconnect =>
    (clientState = "disconnected" /\ ~lastActiveHub /\ ~sessionAttached)

PermanentErrorStopsRetry ==
  (~savedToken /\ clientState = "disconnected") => ~lastActiveHub

ReconnectingPreservesSession ==
  (clientState = "reconnecting" /\ savedSession) => sessionPreserved

Invariant ==
  /\ TypeOK
  /\ NoRetryWhileHidden
  /\ ManualDisconnectStaysDisconnected
  /\ PermanentErrorStopsRetry
  /\ ReconnectingPreservesSession

(* ---- Liveness Properties (under stable healthy environment) ---- *)

HealthyVisibleEnv ==
  [](hubUp /\ tokenValid /\ tabVis = "visible" /\ ~manualDisconnect)

HalfOpenEventuallyRecovered ==
  HealthyVisibleEnv =>
    []((clientState = "connected" /\ transport = "halfOpen" /\ wakeProbeNeeded /\ savedToken)
        => <>(clientState = "connected" /\ transport = "open" /\ (savedSession => sessionAttached)))

ReloadEventuallyReattaches ==
  HealthyVisibleEnv =>
    []((clientState = "disconnected" /\ lastActiveHub /\ savedToken /\ savedSession)
        => <>(clientState = "connected" /\ sessionAttached))

===============================================================================
