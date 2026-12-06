------------------------------ MODULE Campaign ------------------------------
EXTENDS FiniteSets, Naturals

CONSTANTS Binaries, Jobs, Workers, Consumer
ASSUME /\ IsFiniteSet(Binaries) /\ IsFiniteSet(Jobs)
       /\ Binaries # {} /\ Workers \in Nat \ {0}
       /\ Consumer \in [Jobs -> Binaries]

\* persisted: checkpointへ書いたjob。incomplete: 中断時の部分レポートのIncomplete件数。
\* reportKind: 閉じたときのレポートの種類（"open"、"complete"、"partial"、"baseline-failed"）。
VARIABLES baseline, state, active, outcome, cancelled, closed, persisted, incomplete, reportKind

vars == <<baseline, state, active, outcome, cancelled, closed, persisted, incomplete, reportKind>>

\* checkpointVerdictに相当する、checkpointへ書いてよい確定判定。
Verdicts == {"killed", "survived"}

Init ==
    /\ baseline = [b \in Binaries |-> "pending"]
    /\ state = [j \in Jobs |-> "pending"]
    /\ active = {}
    /\ outcome = [j \in Jobs |-> "unset"]
    /\ cancelled = FALSE
    /\ closed = FALSE
    /\ persisted = {}
    /\ incomplete = 0
    /\ reportKind = "open"

Baseline(b, result) ==
    /\ ~cancelled /\ ~closed /\ baseline[b] = "pending"
    /\ baseline' = [baseline EXCEPT ![b] = result]
    /\ UNCHANGED <<state, active, outcome, cancelled, closed, persisted, incomplete, reportKind>>

Ready == \A b \in Binaries : baseline[b] = "passed"

Start(j) ==
    /\ ~cancelled /\ ~closed /\ Ready
    /\ state[j] = "pending" /\ Cardinality(active) < Workers
    /\ state' = [state EXCEPT ![j] = "running"]
    /\ active' = active \cup {j}
    /\ UNCHANGED <<baseline, outcome, cancelled, closed, persisted, incomplete, reportKind>>

Finish(j, evidence, result) ==
    /\ j \in active
    /\ \/ result \in {"error", "timeout"}
       \/ result = "cancelled" /\ cancelled
       \/ result \in Verdicts /\ evidence /\ ~cancelled
    /\ state' = [state EXCEPT ![j] = IF evidence THEN "applied" ELSE "unconfirmed"]
    /\ outcome' = [outcome EXCEPT ![j] = result]
    /\ active' = active \ {j}
    \* 実装（resume.goのcachedEdit）はcheckpointVerdictの判定だけをjournalへPutする。
    /\ persisted' = IF result \in Verdicts THEN persisted \cup {j} ELSE persisted
    /\ UNCHANGED <<baseline, cancelled, closed, incomplete, reportKind>>

Cancel ==
    /\ ~cancelled /\ ~closed
    /\ cancelled' = TRUE
    /\ UNCHANGED <<baseline, state, active, outcome, closed, persisted, incomplete, reportKind>>

Close ==
    /\ ~closed /\ active = {}
    /\ cancelled \/ (\E b \in Binaries : baseline[b] = "failed")
       \/ (Ready /\ \A j \in Jobs : state[j] # "pending")
    /\ closed' = TRUE
    \* baselineが失敗するか、baselineの途中で中断されたら、Runはbaseline-failedのレポートとエラーを返し、部分レポートは作らない。
    /\ reportKind' = IF (\E b \in Binaries : baseline[b] = "failed") \/ (cancelled /\ ~Ready) THEN "baseline-failed"
                 ELSE IF cancelled THEN "partial"
                 ELSE "complete"
    \* 部分レポートではfinalizePartialReportが、確定判定のないjob（cancelled・error・未着手）をUnevaluated/Incompleteに数え、0件でも1にする。
    /\ incomplete' = IF reportKind' = "partial"
                     THEN LET n == Cardinality({j \in Jobs : outcome[j] \notin Verdicts})
                          IN IF n = 0 THEN 1 ELSE n
                     ELSE 0
    /\ UNCHANGED <<baseline, state, active, outcome, cancelled, persisted>>

Next ==
    \/ \E b \in Binaries, r \in {"passed", "failed"} : Baseline(b, r)
    \/ \E j \in Jobs : Start(j)
    \/ \E j \in Jobs, e \in BOOLEAN, r \in {"killed", "survived", "error", "timeout", "cancelled"} : Finish(j, e, r)
    \/ Cancel
    \/ Close
    \/ closed /\ UNCHANGED vars

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ baseline \in [Binaries -> {"pending", "passed", "failed"}]
    /\ state \in [Jobs -> {"pending", "running", "applied", "unconfirmed"}]
    /\ active \subseteq Jobs
    /\ outcome \in [Jobs -> {"unset", "killed", "survived", "error", "timeout", "cancelled"}]
    /\ cancelled \in BOOLEAN /\ closed \in BOOLEAN
    /\ persisted \subseteq Jobs
    /\ incomplete \in Nat
    /\ reportKind \in {"open", "complete", "partial", "baseline-failed"}

BoundedWorkers ==
    /\ Cardinality(active) <= Workers
    /\ active = {j \in Jobs : state[j] = "running"}

SoundVerdict ==
    \A j \in Jobs : outcome[j] \in {"killed", "survived"} =>
        /\ state[j] = "applied"
        /\ baseline[Consumer[j]] = "passed"
        /\ Ready

CleanClose == closed => active = {}

\* cancelledの結果は決してcheckpointへ書かない。書いたものは確定判定だけ。
CancelledNotPersisted ==
    /\ \A j \in Jobs : outcome[j] = "cancelled" => j \notin persisted
    /\ \A j \in persisted : outcome[j] \in Verdicts

ResultMatchesClose == (reportKind = "open") <=> ~closed

\* 部分レポートは中断されbaselineが全部通ったときだけ作られ、必ずIncomplete>=1で、cancelledのjobを全部数える。
InterruptedIsIncomplete ==
    reportKind = "partial" =>
        /\ cancelled /\ Ready
        /\ incomplete >= 1
        /\ incomplete >= Cardinality({j \in Jobs : outcome[j] = "cancelled"})

\* 中断されずに閉じたら部分レポートにはならない。baseline-failedでは判定もcheckpointへの保存も起きない。
UninterruptedHasNoPartial ==
    /\ closed /\ ~cancelled => reportKind # "partial"
    /\ reportKind # "partial" => incomplete = 0
    /\ reportKind = "baseline-failed" => persisted = {}
ModelBinaries == 1..2
ModelJobs == 1..3
ModelConsumer == [j \in Jobs |-> IF j = 2 THEN 2 ELSE 1]
=============================================================================
