---- MODULE ProcessRetry ----
EXTENDS Naturals

CONSTANTS
    MaxRetries,
    GraceEnabled,
    CheckInitStack  \* TRUE: a pre-test panic counts only with a target initializer on its stack

VARIABLES
    phase,          \* "idle", "running", "grace_term", "force_kill", "done"
    attempts,       \* number of attempts started (0..MaxRetries+1)
    testsStarted,   \* BOOLEAN: whether >= 1 test started in current attempt
    termSent,       \* BOOLEAN: whether SIGTERM was sent
    killSent,       \* BOOLEAN: whether SIGKILL was sent
    initPanic,      \* BOOLEAN: whether an initializer of the target module panicked
    verdict         \* "none", "passed", "killed", "timeout", "error"

vars == <<phase, attempts, testsStarted, termSent, killSent, initPanic, verdict>>

Init ==
    /\ phase = "running"
    /\ attempts = 1
    /\ testsStarted = FALSE
    /\ termSent = FALSE
    /\ killSent = FALSE
    /\ initPanic = FALSE
    /\ verdict = "none"

StartTest ==
    /\ phase = "running"
    /\ testsStarted = FALSE
    /\ testsStarted' = TRUE
    /\ UNCHANGED <<initPanic, phase, attempts, termSent, killSent, verdict>>

Pass ==
    /\ phase = "running"
    /\ phase' = "done"
    /\ verdict' = "passed"
    /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, killSent>>

FailOrCrashAfterStart ==
    /\ phase = "running"
    /\ testsStarted = TRUE
    /\ phase' = "done"
    /\ verdict' = "killed"
    /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, killSent>>

\* The baseline ran the same initializers, so their panic is the mutant's.
InitPanicBeforeStart ==
    /\ phase = "running"
    /\ testsStarted = FALSE
    /\ phase' = "done"
    /\ initPanic' = TRUE
    /\ verdict' = "killed"
    /\ UNCHANGED <<attempts, testsStarted, termSent, killSent>>

\* TestMain or a dependency panics: only the stack tells it from the case above.
OtherPanicBeforeStart ==
    /\ ~CheckInitStack
    /\ phase = "running"
    /\ testsStarted = FALSE
    /\ phase' = "done"
    /\ verdict' = "killed"
    /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, killSent>>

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
            /\ UNCHANGED initPanic
       ELSE /\ phase' = "done"
            /\ verdict' = "error"
            /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, killSent>>

TimeoutTrigger ==
    /\ phase = "running"
    /\ IF GraceEnabled
       THEN /\ phase' = "grace_term"
            /\ termSent' = TRUE
            /\ UNCHANGED <<initPanic, attempts, testsStarted, killSent, verdict>>
       ELSE /\ phase' = "force_kill"
            /\ killSent' = TRUE
            /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, verdict>>

GraceExitClean ==
    /\ phase = "grace_term"
    /\ phase' = "done"
    /\ verdict' = "timeout"
    /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, killSent>>

GraceEscalateKill ==
    /\ phase = "grace_term"
    /\ phase' = "force_kill"
    /\ killSent' = TRUE
    /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, verdict>>

ForceKillComplete ==
    /\ phase = "force_kill"
    /\ phase' = "done"
    /\ verdict' = "timeout"
    /\ UNCHANGED <<initPanic, attempts, testsStarted, termSent, killSent>>

Stutter ==
    /\ phase = "done"
    /\ UNCHANGED vars

Next ==
    \/ StartTest
    \/ Pass
    \/ FailOrCrashAfterStart
    \/ InitPanicBeforeStart
    \/ OtherPanicBeforeStart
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
    /\ initPanic \in BOOLEAN
    /\ verdict \in {"none", "passed", "killed", "timeout", "error"}

\* Never falsely classify a pre-test infrastructure crash as killed.
NoFalseKillBeforeTestStart ==
    (verdict = "killed") => (testsStarted \/ initPanic)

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
