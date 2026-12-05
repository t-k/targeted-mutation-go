---------------------------- MODULE Weakened -------------------------------
EXTENDS Naturals

Candidates == {1, 2}

VARIABLES
    phase,
    hasProdChanges,
    noWeakenedFlag,
    precheck,        \* "none", "passed", "incompatible", "broken"
    skippedReason,   \* "none", "incompatible_previous_tests"
    interrupted,     \* BOOLEAN
    curState,        \* [Candidates -> {"unevaluated", "killed", "survived", "incomplete"}]
    prevState        \* [Candidates -> {"none", "survived", "killed", "incomplete"}]

vars == <<phase, hasProdChanges, noWeakenedFlag, precheck, skippedReason, interrupted, curState, prevState>>

Init ==
    /\ phase = "start"
    /\ hasProdChanges \in BOOLEAN
    /\ noWeakenedFlag \in BOOLEAN
    /\ precheck = "none"
    /\ skippedReason = "none"
    /\ interrupted = FALSE
    /\ curState = [c \in Candidates |-> "unevaluated"]
    /\ prevState = [c \in Candidates |-> "none"]

StartNoWeakened ==
    /\ phase = "start"
    /\ noWeakenedFlag = TRUE
    /\ phase' = "done"
    /\ UNCHANGED <<hasProdChanges, noWeakenedFlag, precheck, skippedReason, interrupted, curState, prevState>>

\* Precheck runs once before unchanged candidate trials.
\* Non-timeout build/test failure skips only when production .go files changed.
RunPrecheck(outcome) ==
    /\ phase = "start"
    /\ noWeakenedFlag = FALSE
    /\ outcome \in {"passed", "non_timeout_fail", "timeout_fail"}
    /\ IF outcome = "passed" THEN
           /\ precheck' = "passed"
           /\ skippedReason' = "none"
           /\ phase' = "current"
       ELSE IF outcome = "non_timeout_fail" /\ hasProdChanges THEN
           /\ precheck' = "incompatible"
           /\ skippedReason' = "incompatible_previous_tests"
           /\ phase' = "done"
       ELSE
           /\ precheck' = "broken"
           /\ skippedReason' = "none"
           /\ phase' = "current"
    /\ UNCHANGED <<hasProdChanges, noWeakenedFlag, interrupted, curState, prevState>>

EvalCurrent(c, res) ==
    /\ phase = "current"
    /\ curState[c] = "unevaluated"
    /\ res \in {"killed", "survived", "incomplete"}
    /\ curState' = [curState EXCEPT ![c] = res]
    /\ UNCHANGED <<phase, hasProdChanges, noWeakenedFlag, precheck, skippedReason, interrupted, prevState>>

FinishCurrent ==
    /\ phase = "current"
    /\ \A c \in Candidates : curState[c] # "unevaluated"
    /\ IF \E c \in Candidates : curState[c] = "survived" THEN
           IF precheck = "passed" THEN
               phase' = "previous-mutant"
           ELSE
               phase' = "done"
       ELSE
           phase' = "done"
    /\ UNCHANGED <<hasProdChanges, noWeakenedFlag, precheck, skippedReason, interrupted, curState, prevState>>

EvalPrevious(c, res) ==
    /\ phase = "previous-mutant"
    /\ curState[c] = "survived"
    /\ prevState[c] = "none"
    /\ res \in {"survived", "killed", "incomplete"}
    /\ prevState' = [prevState EXCEPT ![c] = res]
    /\ UNCHANGED <<phase, hasProdChanges, noWeakenedFlag, precheck, skippedReason, interrupted, curState>>

FinishPrevious ==
    /\ phase = "previous-mutant"
    /\ \A c \in Candidates : curState[c] = "survived" => prevState[c] # "none"
    /\ phase' = "done"
    /\ UNCHANGED <<hasProdChanges, noWeakenedFlag, precheck, skippedReason, interrupted, curState, prevState>>

Interrupt ==
    /\ phase \in {"start", "current", "previous-mutant"}
    /\ interrupted' = TRUE
    /\ phase' = "done"
    /\ UNCHANGED <<hasProdChanges, noWeakenedFlag, precheck, skippedReason, curState, prevState>>

Next ==
    \/ StartNoWeakened
    \/ \E o \in {"passed", "non_timeout_fail", "timeout_fail"} : RunPrecheck(o)
    \/ \E c \in Candidates, r \in {"killed", "survived", "incomplete"} : EvalCurrent(c, r)
    \/ FinishCurrent
    \/ \E c \in Candidates, r \in {"survived", "killed", "incomplete"} : EvalPrevious(c, r)
    \/ FinishPrevious
    \/ Interrupt
    \/ phase = "done" /\ UNCHANGED vars

Spec == Init /\ [][Next]_vars

\* Final per-candidate disposition once phase = "done".
FinalVerdict(c) ==
    IF noWeakenedFlag \/ skippedReason = "incompatible_previous_tests" THEN
        "skipped"
    ELSE IF curState[c] = "unevaluated" THEN
        "unevaluated"
    ELSE IF curState[c] = "killed" THEN
        "dropped-killed"
    ELSE IF curState[c] = "incomplete" THEN
        "incomplete"
    ELSE \* curState[c] = "survived"
        IF prevState[c] = "killed" THEN
            "weakened-test"
        ELSE IF prevState[c] = "survived" THEN
            "dropped-not-weakened"
        ELSE IF prevState[c] = "incomplete" THEN
            "incomplete"
        ELSE IF interrupted THEN
            "pending-comparison"
        ELSE \* precheck = "broken"
            "unconfirmed-baseline"

HasIncomplete ==
    \/ interrupted
    \/ \E c \in Candidates : FinalVerdict(c) \in {"incomplete", "unevaluated", "pending-comparison", "unconfirmed-baseline"}

HasWeakened ==
    \E c \in Candidates : FinalVerdict(c) = "weakened-test"

ExitCode ==
    IF HasIncomplete THEN 3
    ELSE IF HasWeakened THEN 2
    ELSE 0

\* S1: Every weakened-test verdict has complete current survival + passing prior baseline + prior kill.
Evidence ==
    (phase = "done") =>
        (\A c \in Candidates :
            (FinalVerdict(c) = "weakened-test") =>
                (/\ ~noWeakenedFlag
                 /\ skippedReason = "none"
                 /\ precheck = "passed"
                 /\ curState[c] = "survived"
                 /\ prevState[c] = "killed"))

\* S2: Test-only diffs (hasProdChanges = FALSE) and timeouts never skip as incompatible.
NoFalseIncompatibleSkip ==
    (skippedReason = "incompatible_previous_tests") =>
        (/\ hasProdChanges
         /\ ~noWeakenedFlag
         /\ precheck = "incompatible"
         /\ \A c \in Candidates : curState[c] = "unevaluated")

\* S3: Uncompared provisional unchanged survivors never leak as ordinary gaps;
\*     completed non-weakened comparisons before interrupt stay dropped, while uncompared become pending-comparison.
PartialInterruptSeparation ==
    (phase = "done" /\ interrupted /\ ~noWeakenedFlag /\ skippedReason = "none") =>
        (\A c \in Candidates :
            /\ FinalVerdict(c) # "ordinary-gap"
            /\ ((curState[c] = "survived" /\ prevState[c] = "none") => (FinalVerdict(c) = "pending-comparison"))
            /\ ((curState[c] = "survived" /\ prevState[c] = "survived") => (FinalVerdict(c) = "dropped-not-weakened"))
            /\ ((curState[c] = "survived" /\ prevState[c] = "killed") => (FinalVerdict(c) = "weakened-test")))

\* S4: Any unchanged incomplete/unconfirmed/interrupted outcome exits 3 (never squashed to 0 or 2).
IncompleteExitSoundness ==
    (phase = "done") =>
        (((\E c \in Candidates : curState[c] = "incomplete" \/ prevState[c] = "incomplete")
          \/ (precheck = "broken" /\ ~interrupted /\ \E c \in Candidates : curState[c] = "survived")
          \/ interrupted) => (ExitCode = 3))
=============================================================================
