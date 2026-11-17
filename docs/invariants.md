# Invariants and exit codes: what proves each

The design spec (`spec.md` of the git-slot epic) fixes seven invariants, I1-I7, and the exit-code map 0..7. This file names the tests that fail when each one breaks, and the gaps where no test does. Test names are Go test functions (`go test -run '^Name$' ./...`); "gate" means the black-box check `verify-cli-contract.sh --profile tests/git-slot.env`.

`scripts/check-families.sh` proves that the contract's test families (`Plain`, `Submodule`, `Anchor`, `Rollback`, `Park`, `Squash`, `Discard`, `Lock`, `Detached`, `Hook`, `Stdout`, `ForbiddenArgv`) each name real tests and that every one of them passes.

## Invariants

| Invariant | What must hold | Proven by |
| --- | --- | --- |
| I1 Anchor | In an attached slot the parent and every initialized submodule are on the same local branch `b`; each submodule's `b` contains the gitlink the parent recorded when the slot was assigned; no member's `b` tracks `origin/<default>` | `TestAnchorUniformNoTrackRule` (create, keep, fast-forward, strip upstream, refuse a diverged branch with `anchor_conflict`), `TestAnchorDryRunPlansWhatTheRunApplies`, `TestSubmoduleMaterializeHardlinksWithoutAlternates` (`--no-track` in every member), `TestPlainIdempotentAssignRepairsMarkAndUpstream`, `TestPlainRemoteOnlyBranchStartsTheLocalBranch`, `TestAnchorDirtySubmoduleRefusesWithDirty`, `TestSubmoduleLsReportsMemberViolations` |
| I2 No loss | No command drops uncommitted changes or commits that reached no remote, except `park --discard --confirm <slot>`; the forbidden git argv forms never run | `TestForbiddenArgvRefused`, `TestForbiddenArgvDenylistOutranksAllowlist`, `TestForbiddenArgvDiscardNeedsCapability`, `TestForbiddenArgvUpdateRefIsRealCAS`, `TestRunnerRefusesForbiddenArgvBeforeExec`, `TestForbiddenArgvNoExecOutsideGitx` (no process outside gitx and hook), `TestParkUnpushedRefusesWithZeroChange`, `TestParkDirtyMemberRefuses`, `TestSubmoduleRemoveFreeSlot` (dirty submodule, store branches), `TestSubmoduleRemoveFreeSlotWithAnOrphanDir` (orphan with changes or commits nothing else reaches), `TestHookRejectedDestructivePreflightKeepsEverything`, `TestParkConfirmMismatchAndBranchTarget`, `TestSeamYesNeverConfirms` |
| I3 Warm | Ignored files survive every switch and release; no ecosystem directory list exists | `TestPlainAssignKeepsAnIgnoredFile` (assign refuses instead of overwriting, new and existing branch), `TestParkRefusesToOverwriteAnIgnoredFile`, `TestRollbackParkParentFailureSwitchesSubmodulesBack`, `TestDiscardAbandonKeepsIgnoredFilesAndOrphanDirs` (`clean` never gets `-x`), `TestCleanUntrackedKeepsLiteralDirsInRealGit`, `TestDecoupledReadsNoForeignConfig` (no ecosystem names in source) |
| I4 Release | After `park`, the parent is detached at origin's freshly fetched default tip, each submodule at the gitlink that tip records, and no member keeps `b` (deleted by CAS) | `TestParkDeliverMergedReleasesEveryMember`, `TestParkSquashMergedParentIsDelivered`, `TestSquashMergedSubmoduleIsDelivered`, `TestRunnerOpsSquashOracle`, `TestParkDeliverKeepsAnOrphanDir`, `TestDetachedByUserParkFollowsTheOrdinaryRules`, `TestForbiddenArgvUpdateRefIsRealCAS` |
| I5 Cap | With `max_slots = K` the pool never exceeds K slots (`pool_full`); unset or 0 grows on demand | `TestLockCapReturnsPoolFull`, `TestLockConcurrentAssignsRespectTheCap`, `TestParseMaxSlotsHasNoCeiling`, `TestLockSlotNumbersBounded` |
| I6 Exclusive | Locks live in `<git-common-dir>/git-slot/locks`, are non-blocking flocks polled up to `--wait` (then retryable `resource_locked` with `retry_after_ms`), and are taken only in the order `pool.lock -> slot-NN.lock` | `TestLockLayoutUnderCommonDir`, `TestLockOrderViolationsRefused`, `TestLockMoreOrderViolationsRefused`, `TestLockContentionTimesOutWithRetryHint`, `TestLockWaitBoundsTheHoldersSlotLock`, `TestLockParkWaitsForTheSlotLock`, `TestLockConcurrentAssignsOfOneBranchLeaveOneHolder`, `TestLockKernelReleasesOnClose`, `TestLockSIGKILLedHolderReleases`, `TestLockExternalRemoveIsRefusedByGit`, `TestHookApproveConcurrentApprovalsAllLand` (the approvals file's own lock) |
| I7 Decoupled | git-slot reads no other tool's config or environment; downstream policy goes through `pre-*` hooks reading the stdin plan | `TestDecoupledReadsNoForeignConfig` (env keys limited to `GIT_SLOT_STATE_DIR`, `GIT_SLOT_CD_FILE`, `GIT_SLOT_TRACE_ID`, `AGENT_TRACE_ID`; `os.Getenv` only in `internal/cli`; no foreign config names in source), `TestDecoupledCatchesPlantedViolations`, `TestParseRefusesUnknownKeys` (no `base`, `remote`, or `pool_dir` keys), `TestHookAssignStdinJSONAndEnv` (the plan reaches hooks on stdin) |

### Gaps

- I1: no test runs an assign whose submodule store's `core.worktree` points elsewhere *and* anchors through it; `TestSubmoduleSeedStoreWithDeletedWorktree` covers reads from slot 0's store, not a slot's own store whose checkout was deleted (the `reattach` path).
- I2: the CAS delete of a branch that moved between the proof and the delete (`update-ref -d` failing, the "released but kept" path) and an abandon whose switch refuses after the discard ran are not driven by a test; their argv shape is (`TestForbiddenArgvUpdateRefIsRealCAS`).
- I4: the offline fallback of park (origin unreachable) and park's auth refusal (exit 3) are not driven end to end; `TestPlainAuthRefusalIsExit3NotStale` covers assign's.
- I6: a true race between two processes producing `plan_changed` is simulated with a hook that moves the slot (`TestHookPlanChangedBetweenHooksAndLock`), not with two racing processes; real network concurrency is untested.

## Exit codes

| Exit | Name | Proven by |
| --- | --- | --- |
| 0 | ok (success, preview, idempotent no-op) | `TestPlainLifecycle`, `TestPlainLifecycleBinary`, `TestPlainIdempotentAssignEchoesStartPoint`, `TestHookDryRunRunsNoHooks`, `TestSkillInstallWritesOnlyAgentsWithoutClaudeDirAndIsIdempotent`, gate (JSON and no-config commands) |
| 1 | runtime | `TestSeamPanicIsInternalExit1WithRedactedDump`, `TestRunnerGitFailureIsTyped`, `TestRunnerCancellationIsTyped`, `TestRollbackIncompleteNamesTheRecovery`, `TestRollbackParentFailureUndoesSubmodules`, `TestWriteJSONEncodeFailureExits1` |
| 2 | usage | `TestSeamHostileIDsExit2`, `TestSeamMissingArgsAreUsageEnvelopes`, `TestMissingAndUnknownCommandsAreUsage`, `TestSeamYesNeverConfirms`, `TestSeamInteractiveVerbNeedsTerminal`, `TestUniversalRefusals`, gate (missing args, hostile ids, `-y` on remove, discard, and approve) |
| 3 | auth | `TestPlainAuthRefusalIsExit3NotStale`, `TestRunnerClassifiesAuthRefusals` |
| 4 | not_found | `TestPlainRefusals` (`remove 7`, `assign --slot 7`), `TestHookApproveNeedsTheExactDigest`, `TestHookRunVerb` (`hook run pre-park 9`) |
| 5 | conflict | `TestPlainRefusals`, `TestLockCapReturnsPoolFull`, `TestLockContentionTimesOutWithRetryHint`, `TestParkUnpushedRefusesWithZeroChange`, `TestAnchorDirtySubmoduleRefusesWithDirty`, `TestHookPreRejectionWritesNothing`, `TestHookPlanChangedBetweenHooksAndLock`, `TestHookPostCreateFailureLeavesTheSlotFree`, `TestSubmoduleRemoveFreeSlotWithAnOrphanDir` |
| 6 | hook_unapproved | `TestHookUnapprovedPreflightBeforeAnyWrite`, `TestHookVerifyRefusesEveryUnapprovedProjectHookAndWritesNothing`, `TestHookPlanChangedIsRetryableAndUnapprovedIsSix`, gate (`GUARD_CMDS`) |
| 7 | incomplete | `TestHookPostFailureAfterTargetIsExit7`, `TestSubmoduleCloneFailureIsExit7AndRetries` |
| 130/143 | killed by SIGINT/SIGTERM | `TestHookInterruptKillsTheGroupAndStillExitsBySignal` (git-slot kills the hook's process group, then dies of the same signal) |

`TestExitCodeMap` and `TestSchemaErrorsPublishesExitClassesAndCodes` pin the published map itself: eight classes 0..7 and the exit of every error code.

### Gaps

- 1: an assign or park refused by `--no-overwrite-ignore` (I3) exits 1 with `git_failed` rather than a dedicated exit-5 code; the tests assert the refusal and that nothing changed, not a specific code.
- SIGHUP is not tested.
