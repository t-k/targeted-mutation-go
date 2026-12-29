# Developer entry points. CI runs the same checks; see .github/workflows/ci.yml.
# The full suite builds and mutates many fixture modules and takes 10+ minutes,
# which exceeds go test's default 10-minute timeout, so always pass -timeout.

GO ?= go
PYTHON ?= python3
TEST_TIMEOUT ?= 30m
TLA2TOOLS ?= tla2tools

.PHONY: all test test-short test-race test-timing vet fmt-check check-pict check-mutants check-tla check

all: check

# Full suite, as CI runs it.
test:
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 ./...

# Quick loop: skips fixture campaigns that take 2s or more (testing.Short).
test-short:
	$(GO) test -short -timeout 10m ./...

test-race:
	$(GO) test -race -timeout $(TEST_TIMEOUT) -count=1 ./...

# Full suite with per-package elapsed time and a warning at 60% of the timeout.
test-timing:
	GO="$(GO)" $(PYTHON) scripts/go-test-timing.py --timeout $(TEST_TIMEOUT) --warn-ratio 0.6 -count=1 ./...

vet:
	$(GO) vet ./...

fmt-check:
	@out="$$(gofmt -l .)" || exit 1; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# Needs pict on PATH.
check-pict:
	$(PYTHON) scripts/check-pict.py

check-mutants:
	GO="$(GO)" $(PYTHON) scripts/check-mutants.py

# Needs a tla2tools wrapper (java -jar tla2tools.jar "$$@") on PATH.
check-tla:
	@set -e; dir="$$(mktemp -d)"; trap 'rm -rf "$$dir"' EXIT; \
	for model in Campaign SourceReplay Checkpoint Snapshot ProcessCleanup ProcessSignals ReviewV099Witness Suggestion SourceWitness Weakened ParallelRecheck FocusedRecheck KillRecovery DeferredBaseline; do \
		$(TLA2TOOLS) -workers 2 -metadir "$$dir/$$model" verification/tla/$$model.tla >"$$dir/$$model.log" 2>&1 || { cat "$$dir/$$model.log"; echo "TLC failed: $$model"; exit 1; }; \
		echo "$$model: ok"; \
	done; \
	for config in ProcessRetry ProcessRetryNoGrace ProcessRetryNoRetry; do \
		$(TLA2TOOLS) -workers 2 -metadir "$$dir/$$config" -config verification/tla/$$config.cfg verification/tla/ProcessRetry.tla >"$$dir/$$config.log" 2>&1 || { cat "$$dir/$$config.log"; echo "TLC failed: $$config"; exit 1; }; \
		echo "$$config: ok"; \
	done; \
	$(TLA2TOOLS) -workers 2 -metadir "$$dir/one-candidate" -config verification/tla/DeferredBaselineOneCandidate.cfg verification/tla/DeferredBaseline.tla >"$$dir/one-candidate.log" 2>&1 || { cat "$$dir/one-candidate.log"; echo "TLC failed: DeferredBaselineOneCandidate"; exit 1; }; \
	echo "DeferredBaselineOneCandidate: ok"; \
	$(TLA2TOOLS) -workers 2 -metadir "$$dir/baseline" -config internal/reporting/formal/BaselineSnapshot.cfg internal/reporting/formal/BaselineSnapshot.tla >"$$dir/baseline.log" 2>&1 || { cat "$$dir/baseline.log"; echo "TLC failed: BaselineSnapshot"; exit 1; }; \
	echo "BaselineSnapshot: ok"; \
	check_neg() { \
		if $(TLA2TOOLS) -workers 2 -metadir "$$dir/$$1" -config "verification/tla/$$1.cfg" "verification/tla/$$2.tla" >"$$dir/$$1.log" 2>&1; then \
			echo "TLC negative unexpectedly passed: $$1"; exit 1; \
		fi; \
		if ! grep -q "Invariant $$3 is violated" "$$dir/$$1.log"; then \
			cat "$$dir/$$1.log"; echo "TLC negative $$1 did not violate $$3"; exit 1; \
		fi; \
		echo "$$1 (neg -> $$3): ok"; \
	}; \
	check_neg SourceReplayFalseReject SourceReplay RejectedDoesNotRun; \
	check_neg SourceReplaySkipViability SourceReplay NoFalseVerdict; \
	check_neg SourceReplayNoBatchControl SourceReplay NoFalseVerdict; \
	check_neg CheckpointNoFirstSync Checkpoint CommittedBatchComplete; \
	check_neg CheckpointEarlyAck Checkpoint AcknowledgedPublishSurvives; \
	check_neg ProcessSignalsStartRace ProcessSignals ForcedExitNoSurvivor; \
	check_neg SnapshotSinceOnly Snapshot Parity; \
	sed 's/ControlOnly = TRUE/ControlOnly = FALSE/' verification/tla/IsolationControlOnly.cfg >"$$dir/Isolation.cfg"; \
	$(TLA2TOOLS) -workers 2 -metadir "$$dir/Isolation" -config "$$dir/Isolation.cfg" verification/tla/Isolation.tla >"$$dir/Isolation.log" 2>&1 || { cat "$$dir/Isolation.log"; exit 1; }; \
	echo "Isolation: ok"; \
	check_neg IsolationControlOnly Isolation NoFalseKill; \
	check_neg ParallelRecheckNoConfirm ParallelRecheck SerialVerdicts; \
	check_neg ParallelRecheckDirectSave ParallelRecheck SettledRecordsAreTrue; \
	check_neg ParallelRecheckTimeoutSave ParallelRecheck SettledRecordsAreTrue; \
	check_neg ParallelRecheckSerialResume ParallelRecheck SerialVerdicts; \
	check_neg ParallelRecheckSettleUnconfirmed ParallelRecheck SettledRecordsAreTrue; \
	check_neg ParallelRecheckBlameBystanders ParallelRecheck OnlyCollidersKnown; \
	check_neg ParallelRecheckNoRerunLimit ParallelRecheck RerunsWithinLimit; \
	check_neg ParallelRecheckKilledBeyondLimit ParallelRecheck ExplainedKillsAreConfirmed; \
	check_neg ParallelRecheckIgnoreControl ParallelRecheck LoadNeverKills; \
	check_neg ParallelRecheckMeanControl ParallelRecheck LoadNeverKills; \
	check_neg ParallelRecheckJointByDefault ParallelRecheck SerialVerdicts; \
	check_neg ParallelRecheckJointSave ParallelRecheck SettledRecordsAreTrue; \
	check_neg KillRecoveryNoControl KillRecovery NoFalseConfirmation; \
	check_neg KillRecoveryNoFirstInvalidation KillRecovery NoRejectedReuse; \
	check_neg KillRecoveryNoInvalidation KillRecovery NoRejectedReuse; \
	check_neg KillRecoveryConflatedDeadline KillRecovery OwnDeadlineDecides; \
	check_neg KillRecoveryExternalTimeout KillRecovery NoSignalConfirmation; \
	check_neg KillRecoveryNoSourceControl KillRecovery CorrectedVerdict; \
	check_neg KillRecoveryStaleReport KillRecovery NoStaleCompletion; \
	check_neg FocusedRecheckNoControl FocusedRecheck NoFalseTimeoutKill; \
	check_neg FocusedRecheckNoFallback FocusedRecheck NoMissedHang; \
	check_neg FocusedRecheckParallelKill FocusedRecheck NoFalseTimeoutKill; \
	check_neg FocusedRecheckUndercutExplicit FocusedRecheck ExplicitLimitDecides; \
	check_neg DeferredBaselineNoRerun DeferredBaseline CollisionsDoNotFail; \
	check_neg DeferredBaselineOverlap DeferredBaseline CollisionsDoNotFail; \
	check_neg DeferredBaselineUnheeded DeferredBaseline ReportNeedsSoundBaseline; \
	check_neg DeferredBaselineAdaptiveBuild DeferredBaseline LimitMeasuredAlone; \
	check_neg DeferredBaselineBesideOneReplay DeferredBaseline SerialVerdicts; \
	check_neg DeferredBaselineBesideSaves DeferredBaseline SavedAfterApproval; \
	check_neg DeferredBaselineBesideHelps DeferredBaseline ReportNeedsSoundBaseline; \
	check_neg ProcessRetryAnyPanic ProcessRetry NoFalseKillBeforeTestStart

check: vet test check-pict check-mutants check-tla
