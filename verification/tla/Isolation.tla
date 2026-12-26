---------------------------- MODULE Isolation ----------------------------
CONSTANT ControlOnly
VARIABLES isolated, survivor, interference, controlPassed, collision, crash, settled
inputs == <<isolated, survivor, interference, controlPassed, collision, crash>>
vars == <<inputs, settled>>

Init == /\ isolated \in BOOLEAN
        /\ survivor \in BOOLEAN
        /\ interference \in BOOLEAN
        /\ controlPassed \in BOOLEAN
        /\ collision \in BOOLEAN
        /\ crash \in BOOLEAN
        /\ isolated => ~interference
        /\ settled = "pending"

ParallelKill == ~survivor \/ interference
Skip == /\ ParallelKill /\ ~collision /\ ~crash
        /\ IF ControlOnly THEN controlPassed ELSE isolated

Next == /\ UNCHANGED inputs
        /\ settled' = IF Skip \/ ~survivor THEN "kill" ELSE "survive"

Spec == Init /\ [][Next]_vars
NoFalseKill == settled = "kill" => ~survivor
=============================================================================
