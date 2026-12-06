------------------------- MODULE ProcessSignals -------------------------
EXTENDS Naturals

(*
 * Review v0.9.9 (process): cancel/cleanup of one test process group, plus the
 * CLI's two-stage signal handling.
 *  - leader may be stopped (SIGSTOP) and continued; only an exit counts as
 *    termination (macOS waitid si_code fix).
 *  - enumeration of the remaining group may be unavailable (hidepid); then the
 *    cancel path must not spend grace steps waiting.
 *  - the first shutdown signal (INT/TERM/HUP/QUIT) cancels; a second one
 *    terminates the CLI at once.
 *)
CONSTANTS Grace

VARIABLES leader, desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced

vars == <<leader, desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>

\* AtomicStart = TRUE models processRegistry.start (cmd.Start and registration
\* under the sweep's lock, refused once forced). FALSE models the round-1
\* code, where registration followed Start without that lock.
CONSTANT AtomicStart

Init ==
    /\ leader = "none"
    /\ registered = FALSE
    /\ forced = FALSE
    /\ desc = "none"
    /\ enumKnown \in BOOLEAN
    /\ cancel = "idle"           \* idle | term | done
    /\ graceUsed = 0
    /\ cleaned = FALSE
    /\ cli = "running"           \* running | cancelling | dead
    /\ sigs = 0
    /\ exitObserved = FALSE      \* waitid reported termination

\* A test, build or hook process starts (hooks may start after the first signal).
StartAtomic ==
    /\ AtomicStart /\ leader = "none" /\ ~forced /\ cli # "dead"
    /\ leader' = "running" /\ registered' = TRUE /\ desc' \in {"none", "alive"}
    /\ UNCHANGED <<enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, forced>>
StartUnlocked ==
    /\ ~AtomicStart /\ leader = "none" /\ cli # "dead"
    /\ leader' = "running" /\ desc' \in {"none", "alive"}
    /\ UNCHANGED <<enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>
RegisterLate ==
    /\ ~AtomicStart /\ leader # "none" /\ ~registered /\ cli # "dead"
    /\ registered' = TRUE
    /\ UNCHANGED <<leader, desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, forced>>

Stop     == leader = "running" /\ leader' = "stopped" /\ UNCHANGED <<desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>
Continue == leader = "stopped" /\ leader' = "running" /\ UNCHANGED <<desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>
Exit     == leader \in {"running", "stopped"} /\ leader' = "exited" /\ UNCHANGED <<desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>

\* waitid(WEXITED|WNOWAIT) with the si_code check: only an exited leader is reported.
ObserveExit ==
    /\ leader = "exited" /\ ~exitObserved
    /\ exitObserved' = TRUE
    /\ UNCHANGED <<leader, desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, registered, forced>>

\* First shutdown signal: cancel the campaign context.
Signal1 ==
    /\ cli = "running" /\ sigs = 0
    /\ sigs' = 1 /\ cli' = "cancelling"
    /\ UNCHANGED <<leader, desc, enumKnown, cancel, graceUsed, cleaned, exitObserved, registered, forced>>

\* Second signal: KillActiveProcesses SIGKILLs every unreaped group, then the
\* CLI ends with the signal's default action.
Signal2 ==
    /\ cli = "cancelling" /\ sigs = 1
    /\ sigs' = 2 /\ cli' = "dead" /\ forced' = TRUE
    /\ leader' = IF registered /\ leader \in {"running", "stopped"} THEN "exited" ELSE leader
    /\ desc' = IF registered /\ desc = "alive" THEN "dead" ELSE desc
    /\ UNCHANGED <<enumKnown, cancel, graceUsed, cleaned, exitObserved, registered>>

\* cmd.Cancel: SIGTERM to the group (leader and descendants exit or ignore it).
CancelTerm ==
    /\ cli = "cancelling" /\ cancel = "idle" /\ ~cleaned /\ leader # "none"
    /\ cancel' = "term"
    /\ leader' = IF leader = "reaped" THEN leader ELSE "exited"
    /\ UNCHANGED <<desc, enumKnown, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>

\* Grace wait: only while the group is known to be alive.
GraceWait ==
    /\ cancel = "term" /\ graceUsed < Grace
    /\ enumKnown /\ desc = "alive"
    /\ graceUsed' = graceUsed + 1
    /\ desc' \in {"alive", "dead"}
    /\ UNCHANGED <<leader, enumKnown, cancel, cleaned, cli, sigs, exitObserved, registered, forced>>

\* Leave the grace loop: group gone, grace expired, or enumeration unknown (kill now).
CancelKill ==
    /\ cancel = "term"
    /\ \/ ~enumKnown
       \/ desc # "alive"
       \/ graceUsed = Grace
    /\ cancel' = "done"
    /\ desc' = IF desc = "alive" THEN "dead" ELSE desc
    /\ UNCHANGED <<leader, enumKnown, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>

\* Post-exit cleanup before reaping (also covers the no-cancel normal exit).
Cleanup ==
    /\ exitObserved /\ ~cleaned
    /\ cancel # "term"
    /\ desc' = IF desc = "alive" THEN "dead" ELSE desc
    /\ cleaned' = TRUE
    /\ UNCHANGED <<leader, enumKnown, cancel, graceUsed, cli, sigs, exitObserved, registered, forced>>

Reap ==
    /\ leader = "exited" /\ cleaned
    /\ leader' = "reaped"
    /\ UNCHANGED <<desc, enumKnown, cancel, graceUsed, cleaned, cli, sigs, exitObserved, registered, forced>>

Next == StartAtomic \/ StartUnlocked \/ RegisterLate \/ Stop \/ Continue \/ Exit \/ ObserveExit \/ Signal1 \/ Signal2 \/ CancelTerm \/ GraceWait \/ CancelKill \/ Cleanup \/ Reap
         \/ ((leader = "reaped" \/ cli = "dead") /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars /\ WF_vars(ObserveExit) /\ WF_vars(Cleanup) /\ WF_vars(Reap) /\ WF_vars(CancelKill) /\ WF_vars(CancelTerm) /\ WF_vars(GraceWait) /\ WF_vars(RegisterLate)

TypeOK ==
    /\ leader \in {"none", "running", "stopped", "exited", "reaped"}
    /\ desc \in {"none", "alive", "dead"}
    /\ cancel \in {"idle", "term", "done"}
    /\ graceUsed \in 0..Grace
    /\ cli \in {"running", "cancelling", "dead"}
    /\ sigs \in 0..2

\* A stopped leader is never reported as exited.
StoppedNotExited == exitObserved => leader \in {"exited", "reaped"}
\* With unknown enumeration the cancel path never spends grace.
UnknownNoGrace == ~enumKnown => graceUsed = 0
\* No descendant survives the reap of the leader.
NoOrphanAfterReap == leader = "reaped" => desc # "alive"
\* The second signal always ends the CLI.
SecondSignalKills == sigs = 2 => cli = "dead"
\* A forced exit leaves no live member of the group behind.
ForcedExitNoSurvivor == cli = "dead" => (desc # "alive" /\ leader \in {"none", "exited", "reaped"})
\* Once cancelled (and not force-killed), the group is eventually torn down.
CancelTerminates == (cli = "cancelling" /\ leader # "none") ~> (leader = "reaped" \/ cli = "dead")
=============================================================================
