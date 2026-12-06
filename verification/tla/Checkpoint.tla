---------------------------- MODULE Checkpoint ----------------------------
\* Checkpoint journal: exclusive lock, fingerprint isolation, crash recovery
\* (a torn final record, with or without a trailing newline, is discarded on
\* open) and the opt-in --checkpoint-reset-on-mismatch path, which truncates a
\* journal written for another fingerprint and reinitializes it.
EXTENDS FiniteSets, Naturals

Clients == {"first", "second", "foreign"}
Fingerprints == {"campaign", "other"}
Fp(c) == IF c = "foreign" THEN "other" ELSE "campaign"
Keys == 1..2
NoKey == 0

VARIABLES holders, owner, tail, pending, durable, acknowledged, visible
vars == <<holders, owner, tail, pending, durable, acknowledged, visible>>

\* Results are tagged with the fingerprint that produced them.
Results == Fingerprints \X Keys

Init ==
    /\ holders = {}
    /\ owner = "campaign"
    /\ tail = "none"
    /\ pending = NoKey
    /\ durable = {}
    /\ acknowledged = {}
    /\ visible = {}

Recover == IF tail = "complete" THEN durable \cup {<<owner, pending>>} ELSE durable

Open(c) ==
    /\ holders = {} /\ Fp(c) = owner
    /\ holders' = {c}
    /\ durable' = Recover
    /\ visible' = durable'  \* the journal has no per-record fingerprint
    /\ tail' = "none"
    /\ pending' = NoKey
    /\ UNCHANGED <<owner, acknowledged>>

Reject(c) ==
    /\ holders # {} \/ Fp(c) # owner
    /\ UNCHANGED vars

\* --checkpoint-reset-on-mismatch: under the same lock, truncate the journal
\* (including any torn tail) and reinitialize it for the caller's fingerprint.
Reset(c) ==
    /\ holders = {} /\ Fp(c) # owner
    /\ holders' = {c}
    /\ owner' = Fp(c)
    /\ durable' = {}
    /\ visible' = {}
    /\ tail' = "none"
    /\ pending' = NoKey
    \* The user opted into discarding results of the old fingerprint.
    /\ acknowledged' = {}

StartWrite(c, key) ==
    /\ c \in holders /\ tail = "none" /\ <<owner, key>> \notin visible
    /\ tail' = "partial"
    /\ pending' = key
    /\ UNCHANGED <<holders, owner, durable, acknowledged, visible>>

FinishWrite(c) ==
    /\ c \in holders /\ tail = "partial"
    /\ tail' = "complete"
    /\ UNCHANGED <<holders, owner, pending, durable, acknowledged, visible>>

Sync(c) ==
    /\ c \in holders /\ tail = "complete"
    /\ durable' = durable \cup {<<owner, pending>>}
    /\ tail' = "synced"
    /\ UNCHANGED <<holders, owner, pending, acknowledged, visible>>

Acknowledge(c) ==
    /\ c \in holders /\ tail = "synced"
    /\ acknowledged' = acknowledged \cup {<<owner, pending>>}
    /\ visible' = visible \cup {<<owner, pending>>}
    /\ tail' = "none"
    /\ pending' = NoKey
    /\ UNCHANGED <<holders, owner, durable>>

\* "torn" covers both an unterminated record and garbage ending in a newline.
Crash(c, retained) ==
    /\ c \in holders
    /\ retained \in CASE tail = "partial" -> {"none", "torn"}
                      [] tail = "complete" -> {"none", "torn", "complete"}
                      [] OTHER -> {"none"}
    /\ holders' = {}
    /\ visible' = {}
    /\ pending' = IF retained = "none" THEN NoKey ELSE pending
    /\ tail' = retained
    /\ UNCHANGED <<owner, durable, acknowledged>>

Close(c) ==
    /\ c \in holders /\ tail = "none"
    /\ holders' = {}
    /\ visible' = {}
    /\ UNCHANGED <<owner, tail, pending, durable, acknowledged>>

Next ==
    \E c \in Clients:
        \/ Open(c)
        \/ Reject(c)
        \/ Reset(c)
        \/ \E key \in Keys: StartWrite(c, key)
        \/ FinishWrite(c)
        \/ Sync(c)
        \/ Acknowledge(c)
        \/ \E retained \in {"none", "torn", "complete"}: Crash(c, retained)
        \/ Close(c)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ holders \subseteq Clients
    /\ owner \in Fingerprints
    /\ tail \in {"none", "partial", "torn", "complete", "synced"}
    /\ pending \in Keys \cup {NoKey}
    /\ (tail = "none") = (pending = NoKey)
    /\ durable \subseteq Results /\ acknowledged \subseteq Results /\ visible \subseteq Results

ExclusiveLock == Cardinality(holders) <= 1
\* Only clients whose fingerprint owns the journal ever hold it.
FingerprintIsolation == \A c \in holders : Fp(c) = owner
\* A reset never lets results of another fingerprint become visible.
NoForeignResult == \A r \in visible : r[1] = owner
NoIncompleteResult == visible \subseteq durable /\ (tail \in {"torn", "partial"} => <<owner, pending>> \notin visible)
\* Acknowledged results survive crashes and lock hand-offs; only an explicit
\* reset (a different fingerprint taking over) discards them.
AcknowledgedResultsSurvive == acknowledged \subseteq durable /\ (holders # {} => acknowledged \subseteq visible)
=============================================================================
