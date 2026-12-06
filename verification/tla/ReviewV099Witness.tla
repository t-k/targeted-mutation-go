---- MODULE ReviewV099Witness ----
\* firstVerifiedSourceWitness の探索（項目6）と、witnessグループのエラー付与（項目8）。
EXTENDS Naturals, FiniteSets

CONSTANTS N, Max, Jobs

Outcomes == {"same", "ok", "nil", "err"}

VARIABLES outcome, i, attempts, result, done, marked, incomplete, phase

vars == <<outcome, i, attempts, result, done, marked, incomplete, phase>>

NilsBefore(k) == Cardinality({j \in 1..(k-1) : outcome[j] = "nil"})
ErrBefore(k) == \E j \in 1..(k-1) : outcome[j] = "err"

Init ==
    /\ outcome \in [1..N -> Outcomes]
    /\ i = 1 /\ attempts = 0 /\ result = "running"
    /\ done \in SUBSET Jobs
    /\ marked = {} /\ incomplete = 0 /\ phase = "search"

Search ==
    /\ phase = "search" /\ result = "running"
    /\ IF i > N THEN /\ result' = "none" /\ UNCHANGED <<i, attempts>>
       ELSE CASE outcome[i] = "same" -> /\ i' = i + 1 /\ UNCHANGED <<attempts, result>>
              [] outcome[i] = "ok"   -> /\ result' = "found" /\ UNCHANGED <<i, attempts>>
              [] outcome[i] = "err"  -> /\ result' = "error" /\ UNCHANGED <<i, attempts>>
              [] outcome[i] = "nil"  -> /\ attempts' = attempts + 1
                                        /\ IF attempts + 1 >= Max
                                           THEN /\ result' = "exhausted" /\ UNCHANGED i
                                           ELSE /\ i' = i + 1 /\ UNCHANGED result
    /\ UNCHANGED <<outcome, done, marked, incomplete, phase>>

\* グループのエラー: 未処理のジョブにだけ付け、件数を合わせる。
MarkGroupError ==
    /\ phase = "search" /\ result # "running"
    /\ marked' = Jobs \ done
    /\ incomplete' = Cardinality(Jobs \ done)
    /\ phase' = "marked"
    /\ UNCHANGED <<outcome, i, attempts, result, done>>

Next == Search \/ MarkGroupError \/ (phase = "marked" /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars /\ WF_vars(Search \/ MarkGroupError)

TypeOK == attempts <= Max /\ result \in {"running", "found", "error", "exhausted", "none"}

\* 見つけたwitnessは検証済みの呼び出しで、エラーより後ではなく、予算内。
FoundIsSound == result = "found" => /\ outcome[i] = "ok" /\ ~ErrBefore(i) /\ NilsBefore(i) < Max

\* 予算内で到達できた検証可能な呼び出しを見逃さない。
NoMissedWitness ==
    result \in {"none", "exhausted"} =>
        \A k \in 1..N : (outcome[k] = "ok" /\ ~ErrBefore(k)) => NilsBefore(k) >= Max

ErrorStops == result = "error" => outcome[i] = "err"

MarkOnlyPending == phase = "marked" => /\ marked \cap done = {} /\ incomplete = Cardinality(marked)

Terminates == <>(phase = "marked")
====
