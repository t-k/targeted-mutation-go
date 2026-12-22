------------------------------ MODULE Snapshot ------------------------------
\* Final checkpoint snapshot parity across --since on/off, hidden verdicts
\* (killed, suppressed gaps, unreached), timeout kills, and untested findings.
EXTENDS FiniteSets, Naturals

CONSTANTS KeepWithoutSince

VARIABLES since, ignored, current, showKilled, showUnreached, phase, journal
vars == <<since, ignored, current, showKilled, showUnreached, phase, journal>>

AllVerdicts == {"gap", "kill", "timeout_kill", "untested", "unreached"}

Init == /\ since \in BOOLEAN
        /\ ignored \in BOOLEAN
        /\ current = ignored
        /\ showKilled \in BOOLEAN
        /\ showUnreached \in BOOLEAN
        /\ phase = "record"
        /\ journal = {}

Visible(sk, su) ==
    (IF ignored THEN {} ELSE {"gap"})
    \cup {"untested"}
    \cup (IF sk THEN {"kill", "timeout_kill"} ELSE {})
    \cup (IF su THEN {"unreached"} ELSE {})

Hidden ==
    IF KeepWithoutSince \/ since
       THEN (IF showKilled THEN {} ELSE {"kill", "timeout_kill"})
            \cup (IF showUnreached THEN {} ELSE {"unreached"})
            \cup (IF ignored THEN {"gap"} ELSE {})
       ELSE {}

\* Resume cache stores only cacheable verdicts (excludes untested, unreached).
ResumeCache == {"gap", "kill", "timeout_kill"}

SavedIds ==
    IF KeepWithoutSince \/ since
       THEN Visible(showKilled, showUnreached) \cup Hidden
       ELSE ResumeCache

Save == /\ phase = "record"
        /\ journal' = { [id |-> i, suppress |-> (i = "gap" /\ current)]
                         : i \in SavedIds }
        /\ phase' = "saved"
        /\ UNCHANGED <<since, ignored, current, showKilled, showUnreached>>

Read == /\ phase = "saved"
        /\ current' \in BOOLEAN
        /\ showKilled' \in BOOLEAN
        /\ showUnreached' \in BOOLEAN
        /\ UNCHANGED <<since, ignored, journal, phase>>

Spec == Init /\ [][Save \/ Read]_vars

Displayed ==
    { r.id : r \in { e \in journal :
        /\ ~e.suppress
        /\ (e.id \notin {"kill", "timeout_kill"} \/ showKilled)
        /\ (e.id # "unreached" \/ showUnreached) } }

Parity == phase = "saved" =>
          /\ Cardinality(journal) = Cardinality(AllVerdicts)
          /\ Displayed = Visible(showKilled, showUnreached)
=============================================================================