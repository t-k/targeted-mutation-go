--------------------------- MODULE ProcessCleanup ---------------------------
EXTENDS Naturals

(*
 * Models Unix process-group lifecycle for runCmdWithCleanup (issue F):
 *   - Leader starts with Setpgid: true (PGID = leader PID).
 *   - Leader exits into zombie state without being reaped (waitid WNOWAIT).
 *   - Context cancellation (cmd.Cancel) and post-exit cleanup run serialized
 *     via cancelMu while leader is still alive or zombie (never after Reap).
 *   - Once cleanup completes, cmd.Wait() reaps the leader and releases PID/PGID.
 *   - After Reap, the OS may recycle the PID/PGID to an unrelated process.
 *)

VARIABLES
    leader,        \* "alive", "zombie", "reaped"
    child,         \* "none", "alive", "exited"
    pidRecycled,   \* BOOLEAN: OS recycled PID/PGID to unrelated group
    cancelStarted, \* BOOLEAN: cmd.Cancel entered
    cancelDone,    \* BOOLEAN: cmd.Cancel finished
    cleanupDone,   \* BOOLEAN: post-exit cleanup finished
    badSignal      \* BOOLEAN: a signal was ever sent after Reap or to recycled PID

vars == <<leader, child, pidRecycled, cancelStarted, cancelDone, cleanupDone, badSignal>>

Init ==
    /\ leader = "alive"
    /\ child \in {"none", "alive"}
    /\ pidRecycled = FALSE
    /\ cancelStarted = FALSE
    /\ cancelDone = FALSE
    /\ cleanupDone = FALSE
    /\ badSignal = FALSE

\* Leader finishes naturally (enters zombie, PID/PGID still held by kernel).
LeaderNaturalExit ==
    /\ leader = "alive"
    /\ leader' = "zombie"
    /\ UNCHANGED <<child, pidRecycled, cancelStarted, cancelDone, cleanupDone, badSignal>>

\* Background child exits on its own.
ChildNaturalExit ==
    /\ child = "alive"
    /\ child' = "exited"
    /\ UNCHANGED <<leader, pidRecycled, cancelStarted, cancelDone, cleanupDone, badSignal>>

\* Context cancellation triggers cmd.Cancel. Once cleanupDone is TRUE, cmd.Cancel
\* observes cleanupDone under outcome.mu and returns os.ErrProcessDone without signaling.
StartCancel ==
    /\ ~cancelStarted
    /\ cancelStarted' = TRUE
    /\ IF cleanupDone
       THEN /\ cancelDone' = TRUE
            /\ UNCHANGED <<leader, child, pidRecycled, cleanupDone, badSignal>>
       ELSE /\ badSignal' = (badSignal \/ pidRecycled \/ leader = "reaped")
            /\ UNCHANGED <<leader, child, pidRecycled, cancelDone, cleanupDone>>

\* cmd.Cancel terminates leader and any child (SIGTERM / SIGKILL) before returning.
FinishCancel ==
    /\ cancelStarted
    /\ ~cancelDone
    /\ leader' = IF leader = "alive" THEN "zombie" ELSE leader
    /\ child' = IF child = "alive" THEN "exited" ELSE child
    /\ cancelDone' = TRUE
    /\ badSignal' = (badSignal \/ pidRecycled \/ leader = "reaped")
    /\ UNCHANGED <<pidRecycled, cancelStarted, cleanupDone>>

\* Post-waitid(WNOWAIT) cleanup runs after leader is zombie and any in-flight cancel finishes.
RunCleanup ==
    /\ leader = "zombie"
    /\ ~cleanupDone
    /\ (~cancelStarted \/ cancelDone)
    /\ child' = IF child = "alive" THEN "exited" ELSE child
    /\ cleanupDone' = TRUE
    /\ badSignal' = (badSignal \/ pidRecycled \/ leader = "reaped")
    /\ UNCHANGED <<leader, pidRecycled, cancelStarted, cancelDone>>

\* cmd.Wait() reaps zombie leader only after cleanupDone.
ReapLeader ==
    /\ leader = "zombie"
    /\ cleanupDone
    /\ (~cancelStarted \/ cancelDone)
    /\ leader' = "reaped"
    /\ UNCHANGED <<child, pidRecycled, cancelStarted, cancelDone, cleanupDone, badSignal>>

\* OS may recycle PID/PGID only after leader is reaped and no child remains in PGID.
RecyclePID ==
    /\ leader = "reaped"
    /\ child # "alive"
    /\ ~pidRecycled
    /\ pidRecycled' = TRUE
    /\ UNCHANGED <<leader, child, cancelStarted, cancelDone, cleanupDone, badSignal>>

Next ==
    \/ LeaderNaturalExit
    \/ ChildNaturalExit
    \/ StartCancel
    \/ FinishCancel
    \/ RunCleanup
    \/ ReapLeader
    \/ RecyclePID
    \/ (leader = "reaped" /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ leader \in {"alive", "zombie", "reaped"}
    /\ child \in {"none", "alive", "exited"}
    /\ pidRecycled \in BOOLEAN
    /\ cancelStarted \in BOOLEAN
    /\ cancelDone \in BOOLEAN
    /\ cleanupDone \in BOOLEAN
    /\ badSignal \in BOOLEAN

\* Safety: never signal after leader is reaped or PID is recycled.
NoSignalAfterReap == ~badSignal

\* Safety: once leader is reaped, no orphan child from the trial PGID remains alive.
NoOrphanAfterReap == (leader = "reaped") => (child # "alive")

=============================================================================
