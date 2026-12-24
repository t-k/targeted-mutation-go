---- MODULE DeferredBaseline ----
\* What may share the time of the ordinary baseline with --jobs above 1. Its result has
\* to be the one of --jobs 1, where it runs first and alone, and so has every verdict.
\*
\* The implementation builds the instrumented binary next to it. A compiler only adds
\* load: it can make a passing baseline fail or take longer, but it runs no test. No
\* candidate starts before both baselines have passed. An adaptive time limit derives
\* from the duration of the ordinary baseline, so the build waits for it then.
\*
\* The model covers the gate of the ordinary (plain) baseline: "check" is that baseline,
\* and "failed" stands for every way not to pass, also a failed build of its tests. The
\* instrumented baseline is left out, with the single rebuild after it fails: it runs
\* between the ordinary baseline and the first candidate, next to nothing else.
\*
\* An earlier design ran the instrumented baseline first and the ordinary one next to
\* the first replays (ReplaysWait = FALSE). A replay runs the tests, so it shares files
\* and ports with the baseline. That goes both ways: either can make the other fail, and
\* what a replay leaves behind can make a failing baseline pass, also in a later run
\* without other processes. The variants show which guarantees that breaks.
EXTENDS Naturals, FiniteSets

CONSTANTS
    Candidates,
    Workers,
    ReplaysWait,   \* TRUE: no candidate starts before the ordinary baseline has passed
    BuildWaits,    \* TRUE: with an adaptive limit, the build starts after that baseline
    RerunAlone,    \* TRUE: a baseline that failed next to others runs again alone
    StopNeighbors, \* TRUE: the second run starts only when nothing else runs
    HeedBaseline   \* TRUE: the outcome of the ordinary baseline is used at all

VARIABLES
    sound,     \* the ordinary baseline passes when it is the first and only process
    truth,     \* what a run without other processes decides about each candidate
    adaptive,  \* the time limit derives from the ordinary baseline
    check,     \* ordinary baseline: "queued", "running", "suspect", "alone", "passed", "failed"
    loaded,    \* the compiler or a replay ran next to its current run
    collided,  \* a replay ran next to its current run
    helped,    \* a replay has started, so its traces are there
    build,     \* instrumented binary: "queued", "running" or "done"
    running,   \* candidates being evaluated
    verdict,   \* "none", "killed" or "survived"
    fresh,     \* how often each candidate was evaluated in the parallel phase
    saved,     \* candidates with a record in the checkpoint
    outcome    \* "none", "report", "baseline-failed" or "cancelled"

vars == <<sound, truth, adaptive, check, loaded, collided, helped, build, running, verdict, fresh, saved, outcome>>
fixed == <<sound, truth, adaptive>>

Init ==
    /\ sound \in BOOLEAN
    /\ truth \in [Candidates -> {"killed", "survived"}]
    /\ adaptive \in BOOLEAN
    /\ check = "queued"
    /\ loaded = FALSE
    /\ collided = FALSE
    /\ helped = FALSE
    /\ build = "queued"
    /\ running = {}
    /\ verdict = [c \in Candidates |-> "none"]
    /\ fresh = [c \in Candidates |-> 0]
    /\ saved = {}
    /\ outcome = "none"

Checking == check \in {"running", "alone"}
Busy == Cardinality(running) + (IF Checking THEN 1 ELSE 0) + (IF build = "running" THEN 1 ELSE 0)

StartCheck ==
    /\ outcome = "none"
    /\ check = "queued"
    /\ Busy < Workers
    /\ ReplaysWait \/ build = "done" \* the earlier design observed first
    /\ check' = "running"
    /\ loaded' = (build = "running" \/ running /= {})
    /\ collided' = (running /= {})
    /\ UNCHANGED <<fixed, helped, build, running, verdict, fresh, saved, outcome>>

StartBuild ==
    /\ outcome = "none"
    /\ build = "queued"
    /\ Busy < Workers
    /\ check \notin {"suspect", "alone"}
    /\ adaptive /\ BuildWaits => check = "passed"
    /\ build' = "running"
    /\ loaded' = (loaded \/ Checking)
    /\ UNCHANGED <<fixed, check, collided, helped, running, verdict, fresh, saved, outcome>>

FinishBuild ==
    /\ build = "running"
    /\ build' = "done"
    /\ UNCHANGED <<fixed, check, loaded, collided, helped, running, verdict, fresh, saved, outcome>>

\* The build is given up when the baseline needs the machine for itself.
StopBuild ==
    /\ check = "suspect"
    /\ build = "running"
    /\ build' = "queued"
    /\ UNCHANGED <<fixed, check, loaded, collided, helped, running, verdict, fresh, saved, outcome>>

\* A run may pass if the baseline is sound or a replay left what it needs, and it does
\* pass if it is sound and nothing disturbs it.
Passes(passed) ==
    /\ passed => sound \/ helped
    /\ sound /\ ~loaded => passed

FinishCheck ==
    /\ check = "running"
    /\ \E passed \in BOOLEAN :
        /\ Passes(passed)
        /\ check' = CASE passed \/ ~HeedBaseline -> "passed"
                      [] ~passed /\ HeedBaseline /\ RerunAlone -> "suspect"
                      [] OTHER -> "failed"
    /\ outcome' = IF check' = "failed" THEN "baseline-failed" ELSE outcome
    /\ UNCHANGED <<fixed, loaded, collided, helped, build, running, verdict, fresh, saved>>

StartAlone ==
    /\ outcome = "none"
    /\ check = "suspect"
    /\ StopNeighbors => running = {} /\ build /= "running"
    /\ check' = "alone"
    /\ loaded' = (running /= {} \/ build = "running")
    /\ collided' = (running /= {})
    /\ UNCHANGED <<fixed, helped, build, running, verdict, fresh, saved, outcome>>

FinishAlone ==
    /\ check = "alone"
    /\ \E passed \in BOOLEAN :
        /\ Passes(passed)
        /\ check' = IF passed THEN "passed" ELSE "failed"
        /\ outcome' = IF passed THEN outcome ELSE "baseline-failed"
    /\ UNCHANGED <<fixed, loaded, collided, helped, build, running, verdict, fresh, saved>>

StartReplay(c) ==
    /\ outcome = "none"
    /\ build = "done"
    /\ check \in (IF ReplaysWait THEN {"passed"} ELSE {"running", "passed"})
    /\ Busy < Workers
    /\ fresh[c] = 0
    /\ c \notin running
    /\ running' = running \cup {c}
    /\ helped' = TRUE
    /\ loaded' = (loaded \/ Checking)
    /\ collided' = (collided \/ Checking)
    /\ UNCHANGED <<fixed, check, build, verdict, fresh, saved, outcome>>

\* Next to other test processes, a surviving mutant can look killed. Verdicts are saved
\* as soon as they exist.
FinishReplay(c) ==
    /\ c \in running
    /\ \E v \in {truth[c], "killed"} :
        /\ v /= truth[c] => collided \/ Cardinality(Candidates) > 1
        /\ verdict' = [verdict EXCEPT ![c] = v]
    /\ running' = running \ {c}
    /\ fresh' = [fresh EXCEPT ![c] = @ + 1]
    /\ saved' = saved \cup {c}
    /\ UNCHANGED <<fixed, check, loaded, collided, helped, build, outcome>>

\* The recheck confirms kills without other processes. It skips a single candidate,
\* which had no other candidate to collide with.
Finish ==
    /\ outcome = "none"
    /\ check = "passed"
    /\ running = {}
    /\ \A c \in Candidates : fresh[c] /= 0
    /\ outcome' = "report"
    /\ verdict' = IF Cardinality(Candidates) > 1 THEN truth ELSE verdict
    /\ UNCHANGED <<fixed, check, loaded, collided, helped, build, running, fresh, saved>>

Cancel ==
    /\ outcome = "none"
    /\ outcome' = "cancelled"
    /\ UNCHANGED <<fixed, check, loaded, collided, helped, build, running, verdict, fresh, saved>>

Done == outcome /= "none" /\ UNCHANGED vars

Next ==
    \/ StartCheck
    \/ StartBuild
    \/ FinishBuild
    \/ StopBuild
    \/ FinishCheck
    \/ StartAlone
    \/ FinishAlone
    \/ \E c \in Candidates : StartReplay(c) \/ FinishReplay(c)
    \/ Finish
    \/ Cancel
    \/ Done

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

TypeInvariant ==
    /\ check \in {"queued", "running", "suspect", "alone", "passed", "failed"}
    /\ build \in {"queued", "running", "done"}
    /\ running \subseteq Candidates
    /\ saved \subseteq Candidates
    /\ verdict \in [Candidates -> {"none", "killed", "survived"}]
    /\ outcome \in {"none", "report", "baseline-failed", "cancelled"}

WorkersWithinLimit == Busy <= Workers

EvaluatedOnce == \A c \in Candidates : fresh[c] <= 1

\* As with --jobs 1, a report means that the baseline passes by itself, and only a
\* baseline that fails by itself fails the campaign.
ReportNeedsSoundBaseline == outcome = "report" => sound
CollisionsDoNotFail == outcome = "baseline-failed" => ~sound

SerialVerdicts == outcome = "report" => verdict = truth

\* A failed or cancelled campaign leaves no verdict that no baseline vouches for.
SavedAfterApproval == saved /= {} => check = "passed"

\* The adaptive limit is measured like that of --jobs 1.
LimitMeasuredAlone == adaptive /\ check = "passed" => ~loaded

Ends == <>(outcome /= "none")

====
