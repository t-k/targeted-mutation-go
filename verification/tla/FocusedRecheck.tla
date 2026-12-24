---- MODULE FocusedRecheck ----
\* One mutant that timed out in the parallel phase, and its recheck without other workers.
\* The recheck first runs only the test that hung ("focused run"), with a limit derived
\* from the baseline duration of that test. Only if the focused run exceeds its limit is
\* the timeout confirmed. Any other outcome decides nothing, and the whole package runs.
\*
\* How long the test takes depends on what runs with it. Tests may need another test
\* before them, or set up what that test has set up in the baseline. Hence there are three
\* independent durations: with the mutant in the whole package, with the mutant alone, and
\* without the mutant alone. The baseline shows that the test ends in the whole package
\* without the mutant.
\*   "ends"  within the limit of the test
\*   "slow"  beyond that limit, but within the one of the package
\*   "hangs" beyond both
\* The control runs the test alone without the mutant. If it does not end there, the
\* focused run proves nothing about the mutant and is left out.
\*
\* A hang watch may stop the parallel run at the limit of the test, so load and "slow"
\* tests cause timeouts there as well. That is harmless as long as no parallel timeout is
\* a verdict. The recheck runs without load, as --jobs 1 does.
\*
\* With an explicit --timeout the limit of the package is the one the user chose. No
\* shorter limit may decide then: there is neither a watch nor a focused run.
EXTENDS Naturals

CONSTANTS
    ConfirmParallel, \* TRUE: a timeout of the parallel phase needs a recheck
    HeedControl,     \* TRUE: no focused run unless the control ends
    FallBack,        \* TRUE: a focused run that ends is followed by the whole package
    KeepExplicit     \* TRUE: no focused run with an explicit --timeout

Durations == {"ends", "slow", "hangs"}

VARIABLES
    whole,   \* the test with the mutant, in the whole package
    alone,   \* the test with the mutant, alone
    plain,   \* the test without the mutant, alone
    load,    \* the other workers slow the parallel run down
    explicit, \* the user passed --timeout
    phase,   \* "parallel", "control", "focused", "package" or "done"
    verdict, \* "none", "killed" or "survived"
    by       \* the run that decided: "none", "parallel", "focused" or "package"

facts == <<whole, alone, plain, load, explicit>>
vars == <<facts, phase, verdict, by>>

Init ==
    /\ whole \in Durations
    /\ alone \in Durations
    /\ plain \in Durations
    /\ load \in BOOLEAN
    /\ explicit \in BOOLEAN
    /\ phase = "parallel"
    /\ verdict = "none"
    /\ by = "none"

Decide(v, run) == verdict' = v /\ by' = run /\ phase' = "done" /\ UNCHANGED facts

Continue(next) == phase' = next /\ UNCHANGED <<facts, verdict, by>>

\* The watch may miss a slow test, for example because the limit of the package is lower.
ParallelRun ==
    /\ phase = "parallel"
    /\ \/ /\ load \/ whole = "hangs" \/ (whole = "slow" /\ ~explicit)
          /\ IF ConfirmParallel THEN Continue("control") ELSE Decide("killed", "parallel")
       \/ /\ whole /= "hangs"
          /\ Decide("survived", "parallel")

\* The hanging test may be unknown, or its focused run no faster than the package.
Control ==
    /\ phase = "control"
    /\ \/ /\ KeepExplicit => ~explicit
          /\ HeedControl => plain = "ends"
          /\ Continue("focused")
       \/ Continue("package")

Focused ==
    /\ phase = "focused"
    /\ IF alone /= "ends" THEN Decide("killed", "focused")
       ELSE IF FallBack THEN Continue("package")
       ELSE Decide("survived", "focused")

Package ==
    /\ phase = "package"
    /\ Decide(IF whole = "hangs" THEN "killed" ELSE "survived", "package")

Done == phase = "done" /\ UNCHANGED vars

Next == ParallelRun \/ Control \/ Focused \/ Package \/ Done

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

TypeInvariant ==
    /\ facts \in Durations \X Durations \X Durations \X BOOLEAN \X BOOLEAN
    /\ phase \in {"parallel", "control", "focused", "package", "done"}
    /\ verdict \in {"none", "killed", "survived"}
    /\ by \in {"none", "parallel", "focused", "package"}

\* A run without load blames the mutant: it exceeded a limit that the same tests keep
\* without the mutant.
MutantExceedsLimit == whole = "hangs" \/ (alone /= "ends" /\ plain = "ends")

NoFalseTimeoutKill == verdict = "killed" => MutantExceedsLimit

\* A mutant that hangs only together with other tests is still killed.
NoMissedHang == (phase = "done" /\ whole = "hangs") => verdict = "killed"

\* The verdict is the one of the package alone, unless the test tells the mutant apart in
\* one of two ways: it is slower than its own limit but ends within the one of the
\* package, or it exceeds the limit only alone. Both are kills by the tighter limit, not
\* by load, and the documentation names them.
SameAsPackage ==
    (phase = "done" /\ verdict = "killed" /\ whole /= "hangs") => by = "focused" /\ alone /= "ends"

\* With an explicit --timeout only that limit kills, as with --jobs 1.
ExplicitLimitDecides == (explicit /\ verdict = "killed") => whole = "hangs"

Terminates == <>(phase = "done")
====
