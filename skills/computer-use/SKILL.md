---
name: computer-use
description: Verify isolated desktop behavior using Cua accessibility snapshots and archived evidence.
---

# Computer use

## Check the desktop

Use `describe` to check the current operation schemas. In compact mode use `inspect` for reads and `act` for mutations. Call `desktop_manage` with `action = "status"`. Ask the operator to resolve missing desktop dependencies.

## Exercise a fixture

1. Open a self-contained `data:` page or an operator-provided fixture at `http://127.0.0.1:8766/` inside the isolated browser. The operator stages files in `.harness/private/desktop-fixtures/`. External egress, `cua_browser_set_input_files`, and `cua_browser_download` are unavailable.
2. Capture the accessibility tree or browser state and act on a semantic token from that snapshot. Use coordinates only when no semantic target is available.
3. Take a fresh snapshot after acting and report the observed change.

## Record evidence

For a screenshot, save the evidence ID, path, and digest. Use `desktop_manage` with `action = "list_evidence"` to list captures. To attach a screenshot to a V2 verdict, pass the existing harness `task_id` when capturing and use its returned `screenshot_evidence_id` in `gui_evidence_ids_csv` for that task. Record whether the client rendered the image separately from the semantic result.
