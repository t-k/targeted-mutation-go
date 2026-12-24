---- MODULE ParallelRecheck ----
\* Verdicts of a parallel phase and their serial recheck. A test of another
\* worker can make a surviving mutant look killed (collision), and the load of the
\* other workers can make any mutant exceed its deadline. The phase may be
\* interrupted at any point and resumed from the checkpoint, also with --jobs 1,
\* which has no recheck phase. A mutant that times out serially as well counts as
\* killed, and that kill is saved. The time budget may leave a kill unconfirmed when
\* the collision check could not run its tests; the report says so.
\*
\* One test collides ("collider"), the other does not ("clean"). A crash of the
\* collider ends the clean test as well, and the output does not tell them apart.
\* Kills made only by tests known to collide are evaluated again, up to a limit of
\* their own. Those beyond it are reported as unstable, which makes the run
\* incomplete, and stay provisional in the checkpoint.
\*
\* With --timeout-recheck joint, timeouts may be confirmed side by side, next to a
\* control: the tests without a mutant. A mutant can exceed the longer limit of that run
\* for three reasons: it hangs by itself, the load slows it down, or it waits for another
\* mutant of the batch. The control shows at most the load. What it reports is therefore
\* independent of whether mutants wait for each other, and a joint kill can be false
\* however steady the control was. ControlShowsLoad assumes that it shows every load that
\* slows a mutant down. The implementation does not guarantee that: tests that mostly
\* wait, for example for I/O, do not notice that the processors are busy, which slows
\* down a mutant that computes. LoadNeverKills only holds under this assumption, and
\* ParallelRecheckMeanControl.cfg shows its violation without it. That is why the default
\* mode does not use joint runs, and why no joint kill is saved as a reusable result. The
\* final report, which --report-only renders, is not part of "record".
EXTENDS Naturals, FiniteSets

CONSTANTS
    Mutants,
    ConfirmKills,      \* TRUE: kills are confirmed serially before they are final
    ProvisionalSave,   \* TRUE: a parallel kill is saved as provisional
    SaveOnlyConfirmedTimeouts, \* TRUE: a parallel timeout is not saved
    SerialReevaluates, \* TRUE: --jobs 1 does not reuse provisional kills
    SettleUnconfirmed, \* TRUE: kills nobody could confirm are saved as settled
    BlameBystanders,   \* TRUE: every unfinished test of a crash counts as a collider
    LimitReruns,       \* TRUE: explained kills stop being rerun at RerunLimit
    RerunLimit,        \* time budget of these reruns, counted in reruns
    UnstableBeyondLimit, \* TRUE: explained kills nobody reran are reported as unstable
    HeedControl,       \* TRUE: a joint run with a slow control confirms nothing
    ControlShowsLoad,  \* TRUE: assume that every load that slows the mutants also slows the control
    JointOnRequest,    \* TRUE: only --timeout-recheck joint runs timeouts side by side
    SaveJointKills     \* TRUE: a joint kill is saved as if a serial run had made it

VARIABLES
    truth,      \* what a serial run decides: "killed" or "survived"
    verdict,    \* "none", "killed", "survived", "unstable" or "timeout"
    serial,     \* mutants whose verdict was settled without other workers
    record,     \* checkpoint: "none", "provisional", "killed" or "survived"
    phase,      \* "parallel", "recheck" or "done"
    jobs,       \* "one" or "many"
    unconfirmed,  \* mutants whose kill is reported as not confirmed
    restarts,
    by,         \* what a verdict rests on: "none", "clean", "collider" or "crash"
    known,      \* tests recorded as colliding in this run
    reruns,     \* explained kills that were evaluated again in this run
    mode,       \* --timeout-recheck: "serial" or "joint", the same for all runs
    joint,      \* mutants killed by a joint run in this run
    byLoad      \* those that nothing but the load made exceed the longer limit

blame == <<by, known, reruns, mode, joint, byLoad>>
vars == <<truth, verdict, serial, record, phase, jobs, unconfirmed, restarts, blame>>

Init ==
    /\ truth \in [Mutants -> {"killed", "survived"}]
    /\ verdict = [m \in Mutants |-> "none"]
    /\ serial = {}
    /\ record = [m \in Mutants |-> "none"]
    /\ phase = "parallel"
    /\ jobs = "many"
    /\ unconfirmed = {}
    /\ restarts = 0
    /\ by = [m \in Mutants |-> "none"]
    /\ known = {}
    /\ reruns = 0
    /\ mode \in {"serial", "joint"}
    /\ joint = {}
    /\ byLoad = {}

Saved(v) ==
    CASE v = "killed" /\ ProvisionalSave -> "provisional"
      [] v = "killed" /\ ~ProvisionalSave -> "killed"
      [] v = "timeout" /\ ~SaveOnlyConfirmedTimeouts -> "killed"
      [] v = "survived" -> "survived"
      [] OTHER -> "none"

Reusable(m) ==
    /\ record[m] /= "none"
    /\ ~(jobs = "one" /\ SerialReevaluates /\ record[m] = "provisional")

\* Only the mutant can make the clean test fail by itself.
Causes(m, v) ==
    CASE v = "killed" /\ truth[m] = "killed" -> {"clean", "collider", "crash"}
      [] v \in {"killed", "unstable"} -> {"collider", "crash"}
      [] OTHER -> {"none"}

\* A collision only adds test failures: it never hides a kill.
Evaluate(m) ==
    /\ phase = "parallel"
    /\ jobs = "many"
    /\ verdict[m] = "none"
    /\ ~Reusable(m)
    /\ \E v \in {truth[m], "killed", "unstable", "timeout"} :
        /\ verdict' = [verdict EXCEPT ![m] = v]
        /\ record' = [record EXCEPT ![m] = Saved(v)]
        /\ \E cause \in Causes(m, v) : by' = [by EXCEPT ![m] = cause]
    /\ UNCHANGED <<truth, serial, phase, jobs, unconfirmed, restarts, known, reruns, mode, joint, byLoad>>

\* The settled record takes precedence over a provisional one beside it.
EvaluateSerially(m) ==
    /\ phase = "parallel"
    /\ jobs = "one"
    /\ verdict[m] = "none"
    /\ ~Reusable(m)
    /\ verdict' = [verdict EXCEPT ![m] = truth[m]]
    /\ record' = [record EXCEPT ![m] = truth[m]]
    /\ serial' = serial \cup {m}
    /\ UNCHANGED <<truth, phase, jobs, unconfirmed, restarts, blame>>

Resume(m) ==
    /\ phase = "parallel"
    /\ verdict[m] = "none"
    /\ Reusable(m)
    /\ verdict' = [verdict EXCEPT ![m] = IF record[m] = "provisional" THEN "killed" ELSE record[m]]
    /\ serial' = IF record[m] = "provisional" THEN serial ELSE serial \cup {m}
    /\ UNCHANGED <<truth, record, phase, jobs, unconfirmed, restarts, blame>>

StartRecheck ==
    /\ phase = "parallel"
    /\ \A m \in Mutants : verdict[m] /= "none"
    /\ phase' = "recheck"
    /\ UNCHANGED <<truth, verdict, serial, record, jobs, unconfirmed, restarts, blame>>

NeedsRecheck(m) ==
    /\ jobs = "many"
    /\ m \notin serial \cup unconfirmed \cup joint
    /\ \/ verdict[m] \in {"unstable", "timeout"}
       \/ verdict[m] = "killed" /\ ConfirmKills

Failed(cause) ==
    CASE cause = "none" -> {}
      [] cause = "crash" -> {"clean", "collider"}
      [] OTHER -> {cause}

\* The kill rests only on tests known to collide.
Explained(m) == verdict[m] = "killed" /\ Failed(by[m]) \subseteq known

\* The tests that a changed verdict adds to the known colliders.
Blamed(m) ==
    IF verdict[m] = truth[m] \/ (by[m] = "crash" /\ ~BlameBystanders) THEN {} ELSE Failed(by[m])

Recheck(m) ==
    /\ phase = "recheck"
    /\ NeedsRecheck(m)
    /\ Explained(m) /\ LimitReruns => reruns < RerunLimit
    /\ verdict' = [verdict EXCEPT ![m] = truth[m]]
    /\ record' = [record EXCEPT ![m] = truth[m]]
    /\ serial' = serial \cup {m}
    /\ known' = known \cup Blamed(m)
    /\ reruns' = IF Explained(m) THEN reruns + 1 ELSE reruns
    /\ UNCHANGED <<truth, phase, jobs, unconfirmed, restarts, by, mode, joint, byLoad>>

\* A batch runs side by side. "waiting" are the mutants of it that need something only
\* one of them can hold, "load" is whether the machine slows them down, and "steady" is
\* what the control reports; ControlShowsLoad ties it to "load", which is an assumption
\* about the tests. "killed" are those that exceeded the longer limit.
ConfirmJointly(batch) ==
    /\ phase = "recheck"
    /\ JointOnRequest => mode = "joint"
    /\ Cardinality(batch) > 1
    /\ \A m \in batch : NeedsRecheck(m) /\ verdict[m] = "timeout"
    /\ \E waiting \in SUBSET batch, load \in BOOLEAN, steady \in BOOLEAN, killed \in SUBSET batch :
        /\ killed /= {}
        /\ ControlShowsLoad => steady = ~load
        /\ HeedControl => steady
        /\ \A m \in killed :
            truth[m] = "killed" \/ load \/ (m \in waiting /\ Cardinality(waiting) > 1)
        /\ verdict' = [m \in Mutants |-> IF m \in killed THEN "killed" ELSE verdict[m]]
        /\ record' = [m \in Mutants |-> IF m \in killed /\ SaveJointKills THEN "killed" ELSE record[m]]
        /\ joint' = joint \cup killed
        /\ byLoad' = byLoad \cup {m \in killed : truth[m] /= "killed" /\ ~(m \in waiting /\ Cardinality(waiting) > 1)}
    /\ UNCHANGED <<truth, serial, phase, jobs, unconfirmed, restarts, by, known, reruns, mode>>

\* The collision check ran the clean test without the mutant and it passed, which
\* settles the kills it made. The collider does not pass this check.
Vouch(m) ==
    /\ phase = "recheck"
    /\ NeedsRecheck(m)
    /\ verdict[m] = "killed"
    /\ by[m] = "clean"
    /\ record' = [record EXCEPT ![m] = "killed"]
    /\ serial' = serial \cup {m}
    /\ UNCHANGED <<truth, verdict, phase, jobs, unconfirmed, restarts, blame>>

\* A budget is used up, and the collision check is inconclusive or explains the kill.
LeaveUnconfirmed(m) ==
    /\ phase = "recheck"
    /\ NeedsRecheck(m)
    /\ verdict[m] = "killed"
    /\ unconfirmed' = unconfirmed \cup {m}
    /\ record' = IF SettleUnconfirmed THEN [record EXCEPT ![m] = "killed"] ELSE record
    /\ UNCHANGED <<truth, verdict, serial, phase, jobs, restarts, blame>>

\* Colliders found late also explain kills that were left unconfirmed before.
Finish ==
    /\ phase = "recheck"
    /\ \A m \in Mutants : ~NeedsRecheck(m)
    /\ phase' = "done"
    /\ verdict' = [m \in Mutants |->
        IF UnstableBeyondLimit /\ m \in unconfirmed /\ Explained(m) THEN "unstable" ELSE verdict[m]]
    /\ UNCHANGED <<truth, serial, record, jobs, unconfirmed, restarts, blame>>

\* The next run may use another --jobs. It may also follow a finished one.
Restart ==
    /\ restarts < 1
    /\ restarts' = restarts + 1
    /\ phase' = "parallel"
    /\ jobs' \in {"one", "many"}
    /\ unconfirmed' = {}
    /\ verdict' = [m \in Mutants |-> "none"]
    /\ serial' = {}
    /\ known' = {}
    /\ reruns' = 0
    /\ joint' = {}
    /\ byLoad' = {}
    /\ UNCHANGED <<truth, record, by, mode>>

Done == phase = "done" /\ UNCHANGED vars

Next ==
    \/ \E m \in Mutants : Evaluate(m) \/ EvaluateSerially(m) \/ Resume(m) \/ Recheck(m) \/ Vouch(m) \/ LeaveUnconfirmed(m)
    \/ \E batch \in SUBSET Mutants : ConfirmJointly(batch)
    \/ StartRecheck
    \/ Finish
    \/ Restart
    \/ Done

Spec == Init /\ [][Next]_vars

TypeInvariant ==
    /\ verdict \in [Mutants -> {"none", "killed", "survived", "unstable", "timeout"}]
    /\ record \in [Mutants -> {"none", "provisional", "killed", "survived"}]
    /\ phase \in {"parallel", "recheck", "done"}
    /\ jobs \in {"one", "many"}
    /\ unconfirmed \subseteq Mutants
    /\ by \in [Mutants -> {"none", "clean", "collider", "crash"}]
    /\ known \subseteq {"clean", "collider"}
    /\ reruns \in 0..Cardinality(Mutants)
    /\ mode \in {"serial", "joint"}
    /\ joint \subseteq Mutants
    /\ byLoad \subseteq joint

\* A finished campaign reports what --jobs 1 would, except for the kills it
\* reports as not confirmed and those that --timeout-recheck joint asks for.
SerialVerdicts ==
    phase = "done" =>
        \A m \in Mutants \ (unconfirmed \cup (IF mode = "joint" THEN joint ELSE {})) : verdict[m] = truth[m]

\* If the control shows every load (ControlShowsLoad), no joint kill is due to the load.
LoadNeverKills == byLoad = {}

\* A record a later run reuses without confirmation is never a false kill.
SettledRecordsAreTrue == \A m \in Mutants : record[m] = "killed" => truth[m] = "killed"

\* A test that fails only because another test crashed is never held for a collider.
OnlyCollidersKnown == known \subseteq {"collider"}

\* A kill that rests only on known colliders is reported only if a serial run made it.
ExplainedKillsAreConfirmed == phase = "done" => \A m \in Mutants \ (serial \cup joint) : ~Explained(m)

\* However many kills the colliders explain, their reruns end at the limit.
RerunsWithinLimit == reruns <= RerunLimit

====
