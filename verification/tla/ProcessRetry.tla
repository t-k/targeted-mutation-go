---- MODULE ProcessRetry ----
EXTENDS Naturals

CONSTANTS MaxRetries, GraceEnabled

VARIABLES
    phase,          \* "idle", "running", "grace_term", "force_kill", "done"
    attempts,       \* number of attempts started (0..MaxRetries+1)
    testsStarted,   \* BOOLEAN: whether >= 1 test started in current attempt
    termSent,       \* BOOLEAN: whether SIGTERM was sent
    killSent,       \* BOOLEAN: whether SIGKILL was sent
    verdict         \* "none", "passed", "killed", "timeout", "error"

vars == <<phase, attempts, testsStarted, termSent, killSent, verdict>>

Init ==
    /\ phase = "running"
    /\ attempts = 1
    /\ testsStarted = FALSE
    /\ termSent = FALSE
    /\ killSent = FALSE
    /\ verdict = "none"

StartTest ==
    /\ phase = "running"
    /\ testsStarted = FALSE
    /\ testsStarted' = TRUE
    /\ UNCHANGED <<phase, attempts, termSent, killSent, verdict>>

Pass ==
    /\ phase = "running"
    /\ phase' = "done"
    /\ verdict' = "passed"
    /\ UNCHANGED <<attempts, testsStarted, termSent, killSent>>

FailOrCrashAfterStart ==
    /\ phase = "running"
    /\ testsStarted = TRUE
    /\ phase' = "done"
    /\ verdict' = "killed"
    /\ UNCHANGED <<attempts, testsStarted, termSent, killSent>>

InfraFailBeforeStart ==
    /\ phase = "running"
    /\ testsStarted = FALSE
    /\ IF attempts <= MaxRetries
       THEN /\ attempts' = attempts + 1
            /\ phase' = "running"
            /\ testsStarted' = FALSE
            /\ termSent' = FALSE
            /\ killSent' = FALSE
            /\ verdict' = "none"
       ELSE /\ phase' = "done"
            /\ verdict' = "error"
            /\ UNCHANGED <<attempts, testsStarted, termSent, killSent>>

TimeoutTrigger ==
    /\ phase = "running"
    /\ IF GraceEnabled
       THEN /\ phase' = "grace_term"
            /\ termSent' = TRUE
            /\ UNCHANGED <<attempts, testsStarted, killSent, verdict>>
       ELSE /\ phase' = "force_kill"
            /\ killSent' = TRUE
            /\ UNCHANGED <<attempts, testsStarted, termSent, verdict>>

GraceExitClean ==
    /\ phase = "grace_term"
    /\ phase' = "done"
    /\ verdict' = "timeout"
    /\ UNCHANGED <<attempts, testsStarted, termSent, killSent>>

GraceEscalateKill ==
    /\ phase = "grace_term"
    /\ phase' = "force_kill"
    /\ killSent' = TRUE
    /\ UNCHANGED <<attempts, testsStarted, termSent, verdict>>

ForceKillComplete ==
    /\ phase = "force_kill"
    /\ phase' = "done"
    /\ verdict' = "timeout"
    /\ UNCHANGED <<attempts, testsStarted, termSent, killSent>>

Stutter ==
    /\ phase = "done"
    /\ UNCHANGED vars

Next ==
    \/ StartTest
    \/ Pass
    \/ FailOrCrashAfterStart
    \/ InfraFailBeforeStart
    \/ TimeoutTrigger
    \/ GraceExitClean
    \/ GraceEscalateKill
    \/ ForceKillComplete
    \/ Stutter

Spec == Init /\ [][Next]_vars

TypeInvariant ==
    /\ phase \in {"running", "grace_term", "force_kill", "done"}
    /\ attempts \in 1..(MaxRetries + 1)
    /\ testsStarted \in BOOLEAN
    /\ termSent \in BOOLEAN
    /\ killSent \in BOOLEAN
    /\ verdict \in {"none", "passed", "killed", "timeout", "error"}

\* Never falsely classify a pre-test infrastructure crash as killed.
NoFalseKillBeforeTestStart ==
    (verdict = "killed") => testsStarted = TRUE

\* When grace is enabled, SIGKILL is never sent before SIGTERM.
GracePrecedesForceKill ==
    (GraceEnabled /\ killSent) => termSent = TRUE

\* When grace is disabled (--kill-grace 0), SIGTERM is never sent; the group gets SIGKILL directly.
NoTermWithoutGrace ==
    ~GraceEnabled => termSent = FALSE

\* Retries never exceed MaxRetries + 1 total attempts.
BoundedRetries ==
    attempts <= MaxRetries + 1

\* Terminal phase always produces a concrete verdict.
TerminalHasVerdict ==
    (phase = "done") <=> (verdict /= "none")

====
