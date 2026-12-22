---- MODULE ParallelRecheck ----
\* Verdicts of a parallel phase and their serial recheck. A test of another
\* worker can make a surviving mutant look killed (collision), and the load of the
\* other workers can make any mutant exceed its deadline. The phase may be
\* interrupted at any point and resumed from the checkpoint. A mutant that times
\* out serially as well counts as killed, and that kill is saved.
EXTENDS Naturals, FiniteSets

CONSTANTS
    Mutants,
    ConfirmKills,      \* TRUE: kills are confirmed serially before they are final
    ProvisionalSave,   \* TRUE: a parallel kill is saved as provisional
    SaveOnlyConfirmedTimeouts  \* TRUE: a parallel timeout is not saved

VARIABLES
    truth,      \* what a serial run decides: "killed" or "survived"
    verdict,    \* "none", "killed", "survived", "unstable" or "timeout"
    serial,     \* mutants whose verdict was settled without other workers
    record,     \* checkpoint: "none", "provisional", "killed" or "survived"
    phase,      \* "parallel", "recheck" or "done"
    restarts

vars == <<truth, verdict, serial, record, phase, restarts>>

Init ==
    /\ truth \in [Mutants -> {"killed", "survived"}]
    /\ verdict = [m \in Mutants |-> "none"]
    /\ serial = {}
    /\ record = [m \in Mutants |-> "none"]
    /\ phase = "parallel"
    /\ restarts = 0

Saved(v) ==
    CASE v = "killed" /\ ProvisionalSave -> "provisional"
      [] v = "killed" /\ ~ProvisionalSave -> "killed"
      [] v = "timeout" /\ ~SaveOnlyConfirmedTimeouts -> "killed"
      [] v = "survived" -> "survived"
      [] OTHER -> "none"

\* A collision only adds test failures: it never hides a kill.
Evaluate(m) ==
    /\ phase = "parallel"
    /\ verdict[m] = "none"
    /\ record[m] = "none"
    /\ \E v \in {truth[m], "killed", "unstable", "timeout"} :
        /\ verdict' = [verdict EXCEPT ![m] = v]
        /\ record' = [record EXCEPT ![m] = Saved(v)]
    /\ UNCHANGED <<truth, serial, phase, restarts>>

Resume(m) ==
    /\ phase = "parallel"
    /\ verdict[m] = "none"
    /\ record[m] /= "none"
    /\ verdict' = [verdict EXCEPT ![m] = IF record[m] = "provisional" THEN "killed" ELSE record[m]]
    /\ serial' = IF record[m] = "provisional" THEN serial ELSE serial \cup {m}
    /\ UNCHANGED <<truth, record, phase, restarts>>

StartRecheck ==
    /\ phase = "parallel"
    /\ \A m \in Mutants : verdict[m] /= "none"
    /\ phase' = "recheck"
    /\ UNCHANGED <<truth, verdict, serial, record, restarts>>

NeedsRecheck(m) ==
    /\ m \notin serial
    /\ \/ verdict[m] \in {"unstable", "timeout"}
       \/ verdict[m] = "killed" /\ ConfirmKills

Recheck(m) ==
    /\ phase = "recheck"
    /\ NeedsRecheck(m)
    /\ verdict' = [verdict EXCEPT ![m] = truth[m]]
    /\ record' = [record EXCEPT ![m] = truth[m]]
    /\ serial' = serial \cup {m}
    /\ UNCHANGED <<truth, phase, restarts>>

Finish ==
    /\ phase = "recheck"
    /\ \A m \in Mutants : ~NeedsRecheck(m)
    /\ phase' = "done"
    /\ UNCHANGED <<truth, verdict, serial, record, restarts>>

Interrupt ==
    /\ phase \in {"parallel", "recheck"}
    /\ restarts < 1
    /\ restarts' = restarts + 1
    /\ phase' = "parallel"
    /\ verdict' = [m \in Mutants |-> "none"]
    /\ serial' = {}
    /\ UNCHANGED <<truth, record>>

Done == phase = "done" /\ UNCHANGED vars

Next ==
    \/ \E m \in Mutants : Evaluate(m) \/ Resume(m) \/ Recheck(m)
    \/ StartRecheck
    \/ Finish
    \/ Interrupt
    \/ Done

Spec == Init /\ [][Next]_vars

TypeInvariant ==
    /\ verdict \in [Mutants -> {"none", "killed", "survived", "unstable", "timeout"}]
    /\ record \in [Mutants -> {"none", "provisional", "killed", "survived"}]
    /\ phase \in {"parallel", "recheck", "done"}

\* A finished campaign reports what --jobs 1 would.
SerialVerdicts == phase = "done" => verdict = truth

\* A record a later run reuses without confirmation is never a false kill.
SettledRecordsAreTrue == \A m \in Mutants : record[m] = "killed" => truth[m] = "killed"

====
