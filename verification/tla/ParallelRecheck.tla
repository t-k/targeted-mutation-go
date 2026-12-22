---- MODULE ParallelRecheck ----
\* Verdicts of a parallel phase and their serial recheck. A test of another
\* worker can make a surviving mutant look killed (collision), and the load of the
\* other workers can make any mutant exceed its deadline. The phase may be
\* interrupted at any point and resumed from the checkpoint, also with --jobs 1,
\* which has no recheck phase. A mutant that times out serially as well counts as
\* killed, and that kill is saved. The time budget may leave a kill unconfirmed when
\* the collision check could not run its tests; the report says so.
EXTENDS Naturals, FiniteSets

CONSTANTS
    Mutants,
    ConfirmKills,      \* TRUE: kills are confirmed serially before they are final
    ProvisionalSave,   \* TRUE: a parallel kill is saved as provisional
    SaveOnlyConfirmedTimeouts, \* TRUE: a parallel timeout is not saved
    SerialReevaluates, \* TRUE: --jobs 1 does not reuse provisional kills
    SettleUnconfirmed  \* TRUE: kills nobody could confirm are saved as settled

VARIABLES
    truth,      \* what a serial run decides: "killed" or "survived"
    verdict,    \* "none", "killed", "survived", "unstable" or "timeout"
    serial,     \* mutants whose verdict was settled without other workers
    record,     \* checkpoint: "none", "provisional", "killed" or "survived"
    phase,      \* "parallel", "recheck" or "done"
    jobs,       \* "one" or "many"
    unconfirmed,  \* mutants whose kill is reported as not confirmed
    restarts

vars == <<truth, verdict, serial, record, phase, jobs, unconfirmed, restarts>>

Init ==
    /\ truth \in [Mutants -> {"killed", "survived"}]
    /\ verdict = [m \in Mutants |-> "none"]
    /\ serial = {}
    /\ record = [m \in Mutants |-> "none"]
    /\ phase = "parallel"
    /\ jobs = "many"
    /\ unconfirmed = {}
    /\ restarts = 0

Saved(v) ==
    CASE v = "killed" /\ ProvisionalSave -> "provisional"
      [] v = "killed" /\ ~ProvisionalSave -> "killed"
      [] v = "timeout" /\ ~SaveOnlyConfirmedTimeouts -> "killed"
      [] v = "survived" -> "survived"
      [] OTHER -> "none"

Reusable(m) ==
    /\ record[m] /= "none"
    /\ ~(jobs = "one" /\ SerialReevaluates /\ record[m] = "provisional")

\* A collision only adds test failures: it never hides a kill.
Evaluate(m) ==
    /\ phase = "parallel"
    /\ jobs = "many"
    /\ verdict[m] = "none"
    /\ ~Reusable(m)
    /\ \E v \in {truth[m], "killed", "unstable", "timeout"} :
        /\ verdict' = [verdict EXCEPT ![m] = v]
        /\ record' = [record EXCEPT ![m] = Saved(v)]
    /\ UNCHANGED <<truth, serial, phase, jobs, unconfirmed, restarts>>

\* The settled record takes precedence over a provisional one beside it.
EvaluateSerially(m) ==
    /\ phase = "parallel"
    /\ jobs = "one"
    /\ verdict[m] = "none"
    /\ ~Reusable(m)
    /\ verdict' = [verdict EXCEPT ![m] = truth[m]]
    /\ record' = [record EXCEPT ![m] = truth[m]]
    /\ serial' = serial \cup {m}
    /\ UNCHANGED <<truth, phase, jobs, unconfirmed, restarts>>

Resume(m) ==
    /\ phase = "parallel"
    /\ verdict[m] = "none"
    /\ Reusable(m)
    /\ verdict' = [verdict EXCEPT ![m] = IF record[m] = "provisional" THEN "killed" ELSE record[m]]
    /\ serial' = IF record[m] = "provisional" THEN serial ELSE serial \cup {m}
    /\ UNCHANGED <<truth, record, phase, jobs, unconfirmed, restarts>>

StartRecheck ==
    /\ phase = "parallel"
    /\ \A m \in Mutants : verdict[m] /= "none"
    /\ phase' = "recheck"
    /\ UNCHANGED <<truth, verdict, serial, record, jobs, unconfirmed, restarts>>

NeedsRecheck(m) ==
    /\ jobs = "many"
    /\ m \notin serial \cup unconfirmed
    /\ \/ verdict[m] \in {"unstable", "timeout"}
       \/ verdict[m] = "killed" /\ ConfirmKills

Recheck(m) ==
    /\ phase = "recheck"
    /\ NeedsRecheck(m)
    /\ verdict' = [verdict EXCEPT ![m] = truth[m]]
    /\ record' = [record EXCEPT ![m] = truth[m]]
    /\ serial' = serial \cup {m}
    /\ UNCHANGED <<truth, phase, jobs, unconfirmed, restarts>>

\* The budget is used up and the collision check is inconclusive.
LeaveUnconfirmed(m) ==
    /\ phase = "recheck"
    /\ NeedsRecheck(m)
    /\ verdict[m] = "killed"
    /\ unconfirmed' = unconfirmed \cup {m}
    /\ record' = IF SettleUnconfirmed THEN [record EXCEPT ![m] = "killed"] ELSE record
    /\ UNCHANGED <<truth, verdict, serial, phase, jobs, restarts>>

Finish ==
    /\ phase = "recheck"
    /\ \A m \in Mutants : ~NeedsRecheck(m)
    /\ phase' = "done"
    /\ UNCHANGED <<truth, verdict, serial, record, jobs, unconfirmed, restarts>>

\* The next run may use another --jobs. It may also follow a finished one.
Restart ==
    /\ restarts < 1
    /\ restarts' = restarts + 1
    /\ phase' = "parallel"
    /\ jobs' \in {"one", "many"}
    /\ unconfirmed' = {}
    /\ verdict' = [m \in Mutants |-> "none"]
    /\ serial' = {}
    /\ UNCHANGED <<truth, record>>

Done == phase = "done" /\ UNCHANGED vars

Next ==
    \/ \E m \in Mutants : Evaluate(m) \/ EvaluateSerially(m) \/ Resume(m) \/ Recheck(m) \/ LeaveUnconfirmed(m)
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

\* A finished campaign reports what --jobs 1 would, except for the kills it
\* reports as not confirmed.
SerialVerdicts == phase = "done" => \A m \in Mutants \ unconfirmed : verdict[m] = truth[m]

\* A record a later run reuses without confirmation is never a false kill.
SettledRecordsAreTrue == \A m \in Mutants : record[m] = "killed" => truth[m] = "killed"

====
