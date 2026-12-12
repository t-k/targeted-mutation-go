------------------------------ MODULE Snapshot ------------------------------
EXTENDS FiniteSets, Naturals
VARIABLES ignored, current, show, phase, journal
vars == <<ignored, current, show, phase, journal>>
Init == /\ ignored \in BOOLEAN
        /\ current = ignored
        /\ show = FALSE
        /\ phase = "record"
        /\ journal = {}
Visible == IF ignored THEN {} ELSE {"gap"}
Hidden == {"kill"} \cup (IF ignored THEN {"gap"} ELSE {})
Save == /\ phase = "record"
        /\ journal' = { [id |-> i, suppress |-> (i = "gap" /\ current)]
                         : i \in Visible \cup Hidden }
        /\ phase' = "saved"
        /\ UNCHANGED <<ignored,current,show>>
Read == /\ phase = "saved"
        /\ current' \in BOOLEAN
        /\ show' \in BOOLEAN
        /\ UNCHANGED <<ignored,journal,phase>>
Spec == Init /\ [][Save \/ Read]_vars
Displayed == {r.id : r \in {e \in journal : ~e.suppress /\ (e.id # "kill" \/ show)}}
Parity == phase = "saved" =>
          /\ Cardinality(journal) = 2
          /\ Displayed = Visible \cup (IF show THEN {"kill"} ELSE {})
=============================================================================
