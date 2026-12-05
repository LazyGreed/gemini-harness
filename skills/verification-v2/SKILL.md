---
name: verification-v2
description: Bind linked worktrees, ownership, mechanical evidence, and recovery records to Git revisions.
---

# Verification V2

## Plan and verify a stream

1. Create linked checkouts with `worktree_manage` using `action = "create"`. Use `v2_stream_plan` with `action = "define_stream"` to bind each stream to its checkout, base ref, write globs, and dependencies. Run `preflight`. In compact mode use `describe` for current arguments, `inspect` for reads, and `act` for mutations.
2. Have a trusted operator inspect and commit the patch on the host. The checkout sandbox masks `.git`, including the linked-worktree pointer. Call `v2_verify_stream` with `task_id`, `stream_id`, `worktree_path`, `base_ref`, `write_globs_csv`, and `check_commands_json`. Include the observed `branch@commit` as `expected_ref` to pin the check to that commit. The verifier checks ownership and runs the shell checks in a read-only Bubblewrap checkout. Write globs audit observable paths after a worker exits and validate commits at verification.
3. Record the verdict with `v2_record_verdict` and bind it to the observed ref, base, and `mechanical_evidence_id`. The public Go tool accepts `self_review` and `mechanical_only`, both with `independent_verification = false`. Keep any authorized human or CI evidence separately. The operator controls landing.

## Recover after a failure

Open `recovery_ledger` on the first recorded failure using `baseline`. Reserve each retry with `begin` and conclude it with `finish`. Reconcile in-flight attempts after restart. The Go ledger lives in workflow state outside the linked worktrees. Respect the pinned attempt limit and change strategy after two stagnant attempts.
