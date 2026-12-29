---- MODULE KillRecovery ----
\* One parallel kill. Probe and source tests may need different setup.
CONSTANTS CheckControl, InvalidateFirst, Invalidate, DistinguishDeadline,
          RejectExternal, CheckSource, CheckPublication
VARIABLES setup, probeKills, sourceKills, signal, fullSignal, phase, verdict,
          cache, rejected, invalidated, deadline, sourceSetup, committed

facts == <<setup, probeKills, signal, fullSignal, deadline, sourceSetup>>
vars == <<facts, sourceKills, phase, verdict, cache, rejected, invalidated, committed>>
SourceVerdict == IF sourceKills THEN "kill" ELSE "survive"
NeedsFull == (CheckControl /\ ~setup) \/ signal \/ (setup /\ ~probeKills)

Init ==
    /\ signal \in BOOLEAN
    /\ fullSignal \in BOOLEAN
    /\ deadline \in BOOLEAN
    /\ sourceSetup \in BOOLEAN
    /\ invalidated = FALSE
    /\ setup \in BOOLEAN
    /\ probeKills \in BOOLEAN
    /\ sourceKills \in BOOLEAN
    /\ phase = "parallel"
    /\ verdict = "unknown"
    /\ cache = {"provisional"}
    /\ rejected = FALSE
    /\ committed = TRUE \* The previous generation has a complete report.

Continue(next) ==
    /\ phase' = next
    /\ UNCHANGED <<facts, sourceKills, verdict, cache, rejected, invalidated, committed>>

Confirm ==
    /\ phase = "parallel"
    /\ Continue(IF CheckControl /\ ~setup THEN "full" ELSE "limited")

\* The watchdog's cancellation and independent evidence of an external
\* signal can coexist. The latter blocks promotion even at the deadline.
DeadlineStop ==
    /\ phase = "full" /\ deadline
    /\ Continue("stopped")

Replay ==
    /\ phase = "limited" \/ (phase = "full" /\ ~deadline) \/ phase = "stopped"
    /\ IF phase = "limited" /\ NeedsFull
       THEN /\ phase' = "full"
            /\ UNCHANGED <<verdict, cache>>
       ELSE IF phase /= "limited" /\ ((fullSignal /\ (RejectExternal \/ ~deadline))
                                      \/ (deadline /\ ~DistinguishDeadline))
            THEN /\ phase' = "incomplete"
                 /\ UNCHANGED <<verdict, cache>>
            ELSE /\ phase' = "audit"
                 /\ verdict' = IF probeKills \/ phase = "stopped" \/ (phase = "limited" /\ ~setup)
                               THEN "kill" ELSE "survive"
                 /\ cache' = cache \cup {"settled"}
    /\ UNCHANGED <<facts, sourceKills, rejected, invalidated, committed>>

\* If the unmutated source also hangs alone, only the full suite decides.
Audit ==
    /\ phase = "audit"
    /\ verdict' = IF ~NeedsFull /\ ~sourceSetup /\ ~CheckSource THEN "kill" ELSE SourceVerdict
    /\ rejected' = (verdict /= verdict')
    /\ invalidated' = (invalidated \/ rejected')
    /\ cache' = IF rejected' /\ (IF invalidated THEN Invalidate ELSE InvalidateFirst)
                THEN {} ELSE cache
    /\ phase' = "pending"
    /\ committed' = FALSE
    /\ UNCHANGED <<facts, sourceKills>>

Publish ==
    /\ phase = "pending"
    /\ phase' = "restart"
    /\ committed' = TRUE
    /\ UNCHANGED <<facts, sourceKills, verdict, cache, rejected, invalidated>>

\* The old snapshot may still be displayed, but a newer invalidation
\* prevents its completion marker from being used by report-only.
CrashAfterInvalidation ==
    /\ phase = "pending" /\ rejected
    /\ phase' = "interrupted"
    /\ committed' = ~CheckPublication
    /\ UNCHANGED <<facts, sourceKills, verdict, cache, rejected, invalidated>>

AuditSignal == phase = "audit" /\ Continue("unchecked")

Resume ==
    /\ phase \in {"restart", "interrupted"}
    /\ phase' = IF cache = {} THEN "individual" ELSE "reused"
    /\ verdict' = IF cache = {} THEN "unknown" ELSE verdict
    /\ UNCHANGED <<facts, sourceKills, cache, rejected, invalidated, committed>>

Interrupt ==
    /\ phase = "individual"
    /\ phase' = "interrupted"
    /\ committed' = FALSE
    /\ UNCHANGED <<facts, sourceKills, verdict, cache, rejected, invalidated>>

Replace ==
    /\ phase = "individual"
    /\ phase' = "pending"
    /\ verdict' = SourceVerdict
    /\ cache' = {"replacement"}
    /\ rejected' = FALSE
    /\ committed' = FALSE
    /\ UNCHANGED <<facts, sourceKills, invalidated>>

\* Exercise another invalidation of the same key group after a fresh probe.
Reaudit ==
    /\ phase = "reused"
    /\ cache = {"replacement"}
    /\ phase' = "audit"
    /\ sourceKills' = ~sourceKills
    /\ UNCHANGED <<facts, verdict, cache, rejected, invalidated, committed>>

Done == phase \in {"reused", "incomplete", "unchecked"} /\ UNCHANGED vars
Next == Confirm \/ DeadlineStop \/ Replay \/ Audit \/ AuditSignal \/ Publish
        \/ CrashAfterInvalidation \/ Resume \/ Interrupt \/ Replace \/ Reaudit \/ Done
Spec == Init /\ [][Next]_vars

NoFalseConfirmation == phase = "audit" /\ "settled" \in cache
                       => ((verdict = "kill") = (probeKills \/ (NeedsFull /\ deadline)))
NoRejectedReuse == rejected => phase /= "reused"
CorrectedVerdict == phase \in {"pending", "restart", "reused"} => verdict = SourceVerdict
NoSignalConfirmation == fullSignal /\ NeedsFull => verdict = "unknown" /\ cache = {"provisional"}
OwnDeadlineDecides == NeedsFull /\ deadline /\ ~fullSignal => phase /= "incomplete"
NoStaleCompletion == phase = "interrupted" /\ rejected => ~committed
====
