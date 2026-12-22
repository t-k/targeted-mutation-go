---------------------------- MODULE Checkpoint ----------------------------
\* Checkpoint journal: exclusive lock, fingerprint isolation, crash recovery
\* (single-record torn tail and torn uncommitted publish batches), opt-in
\* --checkpoint-reset-on-mismatch, and two-phase fsync batch PublishFinal.
EXTENDS FiniteSets, Naturals

CONSTANTS SyncBeforeMarker, AckAfterMarkerSync

Clients == {"first", "second", "foreign"}
Fingerprints == {"campaign", "other"}
Fp(c) == IF c = "foreign" THEN "other" ELSE "campaign"
Keys == 1..2
NoKey == 0
BatchItems == {1, 2}

VARIABLES holders, owner, tail, pending, durable, acknowledged, visible,
          pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
          committedBatch, ackedPublish
vars == <<holders, owner, tail, pending, durable, acknowledged, visible,
          pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
          committedBatch, ackedPublish>>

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
    /\ pubPhase = "idle"
    /\ pubWritten = {}
    /\ pubDurable = {}
    /\ markerWritten = FALSE
    /\ markerDurable = FALSE
    /\ committedBatch = {}
    /\ ackedPublish = FALSE

Recover == IF tail = "complete" THEN durable \cup {<<owner, pending>>} ELSE durable

\* On open, if the commit marker survived (durable or complete-on-disk), the
\* published batch is visible as whatever report records survived on disk;
\* otherwise any partial/torn uncommitted batch is discarded cleanly.
RecoverCommitted ==
    IF markerDurable \/ markerWritten THEN pubDurable ELSE committedBatch

Open(c) ==
    /\ holders = {} /\ Fp(c) = owner
    /\ holders' = {c}
    /\ durable' = Recover
    /\ visible' = durable'
    /\ tail' = "none"
    /\ pending' = NoKey
    /\ committedBatch' = RecoverCommitted
    /\ pubPhase' = "idle"
    /\ pubWritten' = {}
    /\ pubDurable' = IF markerDurable \/ markerWritten THEN pubDurable ELSE {}
    /\ markerWritten' = FALSE
    /\ UNCHANGED <<owner, acknowledged, markerDurable, ackedPublish>>

Reject(c) ==
    /\ holders # {} \/ Fp(c) # owner
    /\ UNCHANGED vars

\* --checkpoint-reset-on-mismatch: under the same lock, truncate the journal
\* (including any torn tail or uncommitted batch) and reinitialize it.
Reset(c) ==
    /\ holders = {} /\ Fp(c) # owner
    /\ holders' = {c}
    /\ owner' = Fp(c)
    /\ durable' = {}
    /\ visible' = {}
    /\ tail' = "none"
    /\ pending' = NoKey
    /\ acknowledged' = {}
    /\ pubPhase' = "idle"
    /\ pubWritten' = {}
    /\ pubDurable' = {}
    /\ markerWritten' = FALSE
    /\ markerDurable' = FALSE
    /\ committedBatch' = {}
    /\ ackedPublish' = FALSE

StartWrite(c, key) ==
    /\ c \in holders /\ tail = "none" /\ pubPhase = "idle" /\ <<owner, key>> \notin visible
    /\ tail' = "partial"
    /\ pending' = key
    /\ UNCHANGED <<holders, owner, durable, acknowledged, visible,
                   pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
                   committedBatch, ackedPublish>>

FinishWrite(c) ==
    /\ c \in holders /\ tail = "partial"
    /\ tail' = "complete"
    /\ UNCHANGED <<holders, owner, pending, durable, acknowledged, visible,
                   pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
                   committedBatch, ackedPublish>>

Sync(c) ==
    /\ c \in holders /\ tail = "complete"
    /\ durable' = durable \cup {<<owner, pending>>}
    /\ tail' = "synced"
    /\ UNCHANGED <<holders, owner, pending, acknowledged, visible,
                   pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
                   committedBatch, ackedPublish>>

Acknowledge(c) ==
    /\ c \in holders /\ tail = "synced"
    /\ acknowledged' = acknowledged \cup {<<owner, pending>>}
    /\ visible' = visible \cup {<<owner, pending>>}
    /\ tail' = "none"
    /\ pending' = NoKey
    /\ UNCHANGED <<holders, owner, durable,
                   pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
                   committedBatch, ackedPublish>>

\* Two-phase batch PublishFinalWithMeta:
\*   1. Write all report records in a batch buffer
\*   2. Sync #1 (when SyncBeforeMarker = TRUE)
\*   3. Write gen completion marker
\*   4. Sync #2 (required before ack when AckAfterMarkerSync = TRUE)
\*   5. Acknowledge completion to caller
WriteBatch(c) ==
    /\ c \in holders /\ tail = "none" /\ pubPhase = "idle" /\ ~ackedPublish
    /\ pubPhase' = "batch_written"
    /\ pubWritten' = BatchItems
    /\ UNCHANGED <<holders, owner, tail, pending, durable, acknowledged, visible,
                   pubDurable, markerWritten, markerDurable, committedBatch, ackedPublish>>

SyncBatch(c) ==
    /\ c \in holders /\ pubPhase = "batch_written"
    /\ pubPhase' = "batch_synced"
    /\ pubDurable' = pubWritten
    /\ UNCHANGED <<holders, owner, tail, pending, durable, acknowledged, visible,
                   pubWritten, markerWritten, markerDurable, committedBatch, ackedPublish>>

WriteMarker(c) ==
    /\ c \in holders
    /\ IF SyncBeforeMarker
          THEN pubPhase = "batch_synced"
          ELSE pubPhase \in {"batch_written", "batch_synced"}
    /\ pubPhase' = "marker_written"
    /\ markerWritten' = TRUE
    /\ UNCHANGED <<holders, owner, tail, pending, durable, acknowledged, visible,
                   pubWritten, pubDurable, markerDurable, committedBatch, ackedPublish>>

SyncMarker(c) ==
    /\ c \in holders /\ pubPhase = "marker_written"
    /\ pubPhase' = "marker_synced"
    /\ markerDurable' = TRUE
    /\ pubDurable' = pubWritten
    /\ committedBatch' = pubWritten
    /\ UNCHANGED <<holders, owner, tail, pending, durable, acknowledged, visible,
                   pubWritten, markerWritten, ackedPublish>>

AckPublish(c) ==
    /\ c \in holders
    /\ IF AckAfterMarkerSync
          THEN pubPhase = "marker_synced"
          ELSE pubPhase \in {"marker_written", "marker_synced"}
    /\ pubPhase' = "idle"
    /\ ackedPublish' = TRUE
    /\ UNCHANGED <<holders, owner, tail, pending, durable, acknowledged, visible,
                   pubWritten, pubDurable, markerWritten, markerDurable, committedBatch>>

\* Crash may leave any subset of unsynced batch records on disk, and may
\* reorder unsynced marker/batch writes if Sync #1 was skipped.
Crash(c, retained, keptBatch, keptMarker) ==
    /\ c \in holders
    /\ retained \in CASE tail = "partial" -> {"none", "torn"}
                      [] tail = "complete" -> {"none", "torn", "complete"}
                      [] OTHER -> {"none"}
    /\ keptBatch \in IF pubPhase \in {"batch_written", "marker_written"} /\ pubDurable # BatchItems
                        THEN SUBSET pubWritten
                        ELSE {pubDurable}
    /\ keptMarker \in IF pubPhase = "marker_written"
                         THEN {FALSE, TRUE}
                         ELSE {markerDurable}
    /\ holders' = {}
    /\ visible' = {}
    /\ pending' = IF retained = "none" THEN NoKey ELSE pending
    /\ tail' = retained
    /\ pubPhase' = "idle"
    /\ pubWritten' = {}
    /\ pubDurable' = keptBatch
    /\ markerWritten' = keptMarker
    /\ markerDurable' = IF markerDurable THEN TRUE ELSE FALSE
    /\ UNCHANGED <<owner, durable, acknowledged, committedBatch, ackedPublish>>

Close(c) ==
    /\ c \in holders /\ tail = "none" /\ pubPhase = "idle"
    /\ holders' = {}
    /\ visible' = {}
    /\ UNCHANGED <<owner, tail, pending, durable, acknowledged,
                   pubPhase, pubWritten, pubDurable, markerWritten, markerDurable,
                   committedBatch, ackedPublish>>

Next ==
    \E c \in Clients:
        \/ Open(c)
        \/ Reject(c)
        \/ Reset(c)
        \/ \E key \in Keys: StartWrite(c, key)
        \/ FinishWrite(c)
        \/ Sync(c)
        \/ Acknowledge(c)
        \/ WriteBatch(c)
        \/ SyncBatch(c)
        \/ WriteMarker(c)
        \/ SyncMarker(c)
        \/ AckPublish(c)
        \/ \E retained \in {"none", "torn", "complete"}, keptBatch \in SUBSET BatchItems, keptMarker \in BOOLEAN:
               Crash(c, retained, keptBatch, keptMarker)
        \/ Close(c)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ holders \subseteq Clients
    /\ owner \in Fingerprints
    /\ tail \in {"none", "partial", "torn", "complete", "synced"}
    /\ pending \in Keys \cup {NoKey}
    /\ (tail = "none") = (pending = NoKey)
    /\ durable \subseteq Results /\ acknowledged \subseteq Results /\ visible \subseteq Results
    /\ pubPhase \in {"idle", "batch_written", "batch_synced", "marker_written", "marker_synced"}
    /\ pubWritten \subseteq BatchItems
    /\ pubDurable \subseteq BatchItems
    /\ committedBatch \subseteq BatchItems
    /\ markerWritten \in BOOLEAN /\ markerDurable \in BOOLEAN /\ ackedPublish \in BOOLEAN

ExclusiveLock == Cardinality(holders) <= 1
FingerprintIsolation == \A c \in holders : Fp(c) = owner
NoForeignResult == \A r \in visible : r[1] = owner
NoIncompleteResult == visible \subseteq durable /\ (tail \in {"torn", "partial"} => <<owner, pending>> \notin visible)
AcknowledgedResultsSurvive == acknowledged \subseteq durable /\ (holders # {} => acknowledged \subseteq visible)
\* A committed final generation must contain every report record (no torn batch behind a marker).
CommittedBatchComplete == (markerDurable \/ markerWritten \/ committedBatch # {}) => (RecoverCommitted = BatchItems)
\* Once PublishFinalWithMeta has returned nil, the committed generation survives any crash.
AcknowledgedPublishSurvives == ackedPublish => (markerDurable /\ committedBatch = BatchItems)
=============================================================================