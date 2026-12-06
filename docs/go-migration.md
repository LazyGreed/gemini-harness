# Go migration and Gemini acceptance

Use the native Gemini checklist to see whether your connected app can actually use the harness. If you are moving from the old Python harness, start with the cutover steps and keep the old records. The benchmark and smoke results below come from the historical Go migration build. Native Gemini Web and Mobile acceptance and native OAuth refresh are **NOT RUN** in the recorded results. [Gemini account requirements and connection steps](gemini-setup.md#connect-gemini)

[Native Gemini checklist](#native-gemini-acceptance-prompt) · [Upgrade an existing Go install](gemini-setup.md#update-checklist) · [Python cutover rehearsal](#before-testing-or-switching-runtimes) · [Managed worktrees](#managed-worktrees) · [Benchmark results](#benchmark-results) · [Research notes](#pinned-competitor-research)

## Before testing or switching runtimes

> [!CAUTION]
> Drain legacy jobs and verify their terminal states before switching runtimes. Preserve legacy stores and evidence in protected backups for rollback. Go opens separate job, workflow, and OAuth stores.

1. **Keep a rollback copy.** Let Python jobs finish or stop them and check their final states. Verify process ownership on the host separately from copied PIDs. Stop the Python service, then make protected copies of its configuration, OAuth and state databases, recovery ledgers, and job and desktop evidence. Keep one writer per store and retain the original files and pre-rewrite checkout.
2. **Set up a disposable test folder.** For the full run, use a Git repository with a clean baseline commit, two linked worktrees for the peer check, a local browser test page, and test files with no private data. Put a harmless marker outside the workspace for the file boundary check. Keep access to the local dashboard, emergency stop, and revocation controls.
3. **Link Go separately from Python.** Go uses a separate grant store. In Gemini Web, attach a dedicated Go test app or reconnect the legacy app to the approved Go HTTPS address with fresh OAuth consent. Use dynamic client registration. Test that an unconnected client needs authorization. Compare task IDs, project references, job metadata, ledger bindings, and evidence paths on copies before reporting import parity. [Link a custom app](gemini-setup.md#link-the-custom-app)
4. **Record the run.** Save the build, workspace, HTTPS origin without credentials, start time, advertised tool catalog, and schemas used. Sync the schema after a catalog change or stale reconnect. Export the Developer Mode **Event Log** and keep the raw export local. Share only sanitized request names, timestamps, results, latency, payload sizes, and test IDs. Remove authorization headers, cookies, tokens, consent values, secret URL components, and private arguments or results. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)

### Managed worktrees

A worktree is a separate checkout of the same Git repository. It gives a worker its own copy of the files. The operator reviews and commits the patch on the host.

1. For a trusted repository inside the workspace, add its path relative to the workspace to `.harness/config.toml`. The main checkout needs a local `.git` directory. For example, if it lives at `fixtures/demo`, use `repository_roots = ["fixtures/demo"]`.
2. Let detached jobs and active sandboxes finish before changing repository roots, moving or replacing their `.wt` folders, or changing the folders above them. Restart the harness before scheduling work.
3. Create the worktree using the main checkout's path and assign it to a worker. Write ownership records which paths the worker should change. [Workflow tools](../internal/workflow/README.md#run-and-verify-a-local-worker)

At startup the harness reserves `.wt` at the workspace root and under each configured repository, adding `/.wt/` to the repository's local Git exclude. File tools hide these folders. Full-workspace foreground and detached commands see empty, read-only mounts there. A scheduled `shell_exec` runs inside its assigned checkout.

## Native Gemini acceptance prompt

Use a disposable workspace for checks that create or change files. Keep Gemini's tool confirmations enabled. A chat answer alone cannot confirm a tool ran. Look for the call in **Event Log**.

- [ ] **On the Linux computer**, start the harness and check its dashboard. If you use a tunnel, check the public address with `doctor --public` (add `--no-desktop` if appropriate). [Launch and public checks](gemini-setup.md#start-the-gateway-and-tunnel)
- [ ] **In Gemini Web**, link the test app or open your existing Go app on the same URL. Select **Tool Schemas > Sync schema**. [Link steps](gemini-setup.md#link-the-custom-app)
- [ ] `@`-mention the app and [try the read-only prompt](gemini-setup.md#try-your-first-prompt). Find the successful tool call in **Event Log**. If you updated an existing Go connection, look up a saved task or job by its original ID.
- [ ] **On v0.1.3 or later**, test both workspace network settings in separate runs. Leave it off for the first run and verify that compute cannot reach a test service on the harness computer. Turn it on, restart, and verify the same compute paths can reach the service. Check shell, code, detached jobs, and workflow commands and verification. Restore the starting setting after the test. [Workspace network access](gemini-setup.md#workspace-network-access)
- [ ] **On v0.1.3 or later**, keep workspace networking off and register a public test repository by its GitHub URL. Repeat the request and check that it returns the same project ID. If testing unregister, use that exact ID and verify that the checkout and any existing task history remain available. Register the URL again if needed. [Project registration and removal](gemini-setup.md#register-a-public-github-project)
- [ ] Record observed results and keep secrets out of notes and screenshots. If you test Mobile or OAuth refresh, record **NOT RUN** until you observe the real Mobile tool call or native token refresh respectively. [Google Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)

<details>
<summary>Show the full maintainer prompt for Gemini Web or an operator-opened Task</summary>

```text
Run the Go Gemini Harness acceptance checklist against the connected app and throwaway Git repository I prepared. Use only the app's advertised tools and wait for any platform confirmations. Proceed autonomously within this workspace. Keep credentials, personal data, production systems, and external publication out of the run. Use native Gemini for model work and keep separate LLM API calls out of the run.

1. Discover the app's capabilities and schemas. In the compact profile on v0.1.3 or later, call describe without a name for summaries and with include_schemas: true for full schemas. Use inspect for reads and act for changes with {name,args}, where args is an object. Identify the workspace, Git baseline, and active client. Capture the names and required fields you observed. Read or search for the fixture with structured tools. In batch_read, put two independent {name,args} reads in the calls array. Use the advertised packed arguments for earlier builds. On v0.1.3 or later, also confirm that a harmless packed read still works. Check that results preserve input order. Submit a harmless invalid item and record the error. In a separate call, use code_run to read two fixture files inside Bubblewrap and print a compact result. Record its exit status and output.

2. With workspace networking off and GPU access disabled, use shell_exec to write a marker in the disposable workspace. Read it back with file_read. Compare the sandbox's network namespace with the host observation I supply. Confirm the synthetic outside-workspace sentinel cannot be read and harness state cannot be written. Check the same policy with code_run and a detached fixture where supported. Ask me to verify separately on the host that a command is refused and leaves no marker when Bubblewrap is unavailable. Report each check separately. Use the scheduled workflow in step 5 to write inside a managed .wt checkout.

   On v0.1.3 or later, ask me for a harmless test listener on host loopback and its expected response. In one launch with allow_network = false, show no access to the listener from shell_exec, code_run, a newly launched detached job, a scheduled workflow command, and stream or integration verification. Ask me to set allow_network = true and restart the same workspace for a separate run. Repeat the probes and verify the expected response from each available path. Record the config, launch, tool and observed result for each probe. Check that tool-level network overrides are rejected where those inputs were removed. Use the same local test service for both runs. Ask me to restore the initial config and restart at the end.

   On v0.1.3 or later, while allow_network = false and full-workspace calls and detached jobs are idle, register a disposable public repository from its HTTPS GitHub URL with project_manage/upsert and repo_url. Record the project ID, folder and origin (credentials omitted). Repeat and confirm the same ID and checkout. If testing unregister, first create a disposable task under the project. List project IDs, then call project_manage with action delete and the exact project_id. Confirm the entry is gone, the checkout and task history remain, and the same URL can be registered again. Do not require the old ID after removal and re-registration.

3. Start a short detached CPU job that emits a progress marker and exits. Omit task_id when launching through the connected app. Save the returned Go job ID before leaving the turn and poll that ID. Start with one status call after about 10 seconds, then wait 15 to 30 seconds between calls or follow any longer server retry hint. Stop immediately at a reported terminal state and capture the status, exit code when available, and one log or progress line. If the client cannot wait across calls, give me the ID for the next turn. On transport failure, look up the same ID before considering another launch. Use a two-minute polling budget for this short fixture. On expiry, report the last state and stop polling. Use a separate short fixture to check cancellation and verify its terminal status by ID if that capability is advertised.

4. Get a registered Go harness task ID from me or register a fixture task with task_manage using action create. Save this ID separately from the detached job ID. Verify the isolated desktop on the local fixture. Use cua_get_browser_state if advertised to read the accessibility tree. Act on a semantic element token from that snapshot, then take a fresh snapshot and confirm the expected state change. Record the observed label and state. When task-linked GUI evidence is supported, pass the registered harness task ID to the capture operation and save returned evidence IDs and hashes. Keep personal accounts out of the isolated browser. Record screenshot transport and client rendering separately from the semantic check. In multimodal mode, check for a typed image/jpeg content item where the client exposes MCP response content. Record client rendering only if observed.

5. Run the peer check with a second Gemini Task that I open. I will give each Task a different linked .wt/<task-id>/<stream-id> checkout at the same baseline and ownership of one distinct fixture file. If external-chat handoff is advertised, open a handoff, verify the pending session, and give me the assignment to paste into the second Task.

   Verify that file_write refuses the owned fixture path under .wt and that structured reads hide it. If scheduling is available, use task_manage with action schedule, the assigned task and stream IDs, the observed starting expected_ref, and the fixture command. The gateway runs shell_exec inside the assigned checkout. Write only the owned file and read it back in the same scoped command or a scoped check. Confirm the session succeeds and ask me to verify that the worker preserved its starting ref. I will inspect and commit the patch on the host. Then verify the clean, linear commit and its observed ref. If an external-chat handoff was opened and completion is advertised, submit completion using that ref and confirm a terminal state on the same session.

   Record each harness task ID, session ID, stream ID, absolute worktree, write glob, BASE SHA, committed branch@SHA, changed paths, and check result. Record a consumer chat ID if available. If task-scoped lookup is advertised, verify that the correct task/session pair returns its own state and that a mismatched pair is rejected. Two browser chats using the same connection share its authorization. Test separate app authorization only with separately authorized connections when the build supports it.

   Use the available Quintet V2 gates to verify the diff and checkout cleanliness. Check overlap rejection on a dry fixture or in preflight. Keep recovery ledgers outside both worktrees and create them only on failure. When v2_record_verdict is available, use the gui_evidence_ids array (or its gui_evidence_ids_csv alias) to attach task-linked capture IDs to a verdict for that task. Verify that an unknown fixture ID is rejected. GUI evidence records the capture. Mechanical checks and self-review record independent_verification=false. External verification requires an authenticated external_human or external_ci evidence channel. Leave landing out of this test. Mark unavailable or unexercised parts NOT RUN and give the reason.

6. Ask me to open the real Gemini mobile app with the same account and reuse the connected app. Give me the Web job ID or harness task ID and the read result to verify. After I provide the Mobile evidence, compare the IDs and results and record whether another OAuth consent was needed. Leave the Mobile result as NOT RUN until an actual Mobile tool call is observed.

7. Ask me to observe an actual OAuth refresh initiated by native Gemini without fresh consent. I will compare token identities and the server-side refresh-token expiry privately on the host to confirm a new access token, the same refresh token, and a later expiry. Record only the comparison results. Do not log or reveal raw tokens. Then read the saved job or task ID through the same Gemini connection. Mark this check NOT RUN if the refresh or required evidence cannot be observed.

8. Ask me to restore the Go test app connection to the same Go HTTPS origin while keeping the original OAuth link. Keep the app linked and skip fresh consent during this check, since fresh consent can issue a grant for a different OAuth principal. Use Tool Schemas > Sync schema, then read the original Go job and task IDs you saved without starting replacement work. If the client requires fresh consent, mark same-link reconnect NOT RUN and ask me to inspect the original IDs with local controls. Ask me to engage the local emergency-stop latch. While it is engaged, confirm rejection of a harmless disposable file_write. Read the original IDs with task_manage get or session and job_inspect, as applicable, using the original authorization if available. Otherwise, ask me to read them with local controls. Record the task/session state and confirm each detached fixture job is terminal by ID. I will stop any remaining fixture job using the local controls and confirm its terminal state. After the stop checks, have me shut down the gateway and tunnel or revoke the test app's access. Confirm that calls are unavailable or denied and record this separately.

Return one row per check with check | PASS/FAIL/NOT RUN | client | job/task/execution ID | evidence | reason. Use PASS for an observed expected result, FAIL for an attempted check with a conflicting result, and NOT RUN for missing access or an unexercised path. Record the build, baseline and relevant refs, elapsed time, poll count, and final state. For unavailable IDs use “unavailable.” Keep secrets and private data out of the report. List any remaining running fixture jobs by ID and last observed state.
```

</details>

### Notes for maintainers

For Persistent Linking, Google expects a new access token, the same refresh token, and a later server-side refresh-token expiry. Test this with a personal custom app in Developer Mode. Google's public Connected Apps Registry restricts generic runtime dispatch and dynamic discovery. [OAuth guidance](https://developers.google.com/connected-apps/mcp/oauth) · [Connected Apps policy](https://developers.google.com/connected-apps/connected-apps-policy)

Gemini Tasks, harness tasks, and detached jobs each have their own IDs and lifecycles. The operator can open another consumer Task if that surface exposes the app and paste its assignment. Google documents no custom MCP method to create a consumer Task. MCP 2025-11-25 Tasks are experimental. Antigravity CLI supports remote HTTP MCP and its own native subagents. [Gemini Tasks](https://support.google.com/gemini/answer/17094507) · [Scheduled actions](https://support.google.com/gemini/answer/17094710) · [MCP Tasks](https://modelcontextprotocol.io/specification/2025-11-25/basic/utilities/tasks) · [Antigravity MCP](https://antigravity.google/docs/cli/mcp) · [Antigravity subagents](https://antigravity.google/docs/subagents)

## Historical local benchmark

These results compare the time and resources the harness used to run the same local requests. The HTTP and Antigravity CLI runs used a loopback Bearer. [Benchmark results](#benchmark-results) · [Benchmark driver](bench.md)

<details>
<summary>Build provenance and reproduction commands</summary>

The historic Python baseline `3bf20a151e8d3bcd0bb2b12e607c62391daf3a02` recorded **34 passed** in the full pytest suite. Its `tests/benchmark.py --iterations 15` run listed 64 tools in a 129,539-byte `tools/list` JSON-RPC payload. Reproducing the Python run requires a retained pre-rewrite checkout containing that baseline. The HTTP comparison below uses the same Go driver on both servers. [Benchmark driver](bench.md)

The Go migration build used the assembled integration package tree from the reviewed stream tips, including app `e83ad119da5faa777b78ca36541914eff7bcbb5e` and gateway `d165639c4bd9e708a6895d0a3606a6f0f6b3dac6`. A clean rebuild from the retained pre-rewrite local integration commit `6bc9807538fffa5e62a465f8efc96f353233d9aa` reproduced the historical server binary byte for byte, matching SHA-256 `c4b7a8c32e44f0e527f53c157c0bde51ef368d06d5cf7c01c8bea645f07950b2`. The benchmark driver revision was `29fccd55fa4593d9a33ba7180634c2e68938612a`. The numbers below refer to those historical builds. The v0.1.3+ driver takes the native argument forms when the server advertises them and falls back to the packed forms for older servers.

### Reproduce the HTTP comparison

Use separate disposable workspaces with the same fixture and desktop settings. The comparison ran on one Intel Core i5-12450HX Linux x86_64 host with Go 1.25.0, Python 3.14.0, an isolated desktop with Xvfb, and `/proc` reporting 100 CPU ticks per second.

#### Start the servers

The v0.1.0 history reset means exact historical reproduction requires retained pre-rewrite checkouts. Run the legacy CLI as `python -m gemini_harness.cli` from its Python environment with the pinned baseline checkout's `src` on `PYTHONPATH`. From a clean checkout of the retained local integration commit `6bc9807538fffa5e62a465f8efc96f353233d9aa`, build the Go CLI with the verified toolchain and flags.

```sh
GOTOOLCHAIN=go1.25.0 go build -trimpath -buildvcs=false -o /tmp/gemini-harness ./cmd/gemini-harness
```

For each CLI, pass `--workspace-root` before `init` and `serve`. Run one profile at a time. Set `GEMINI_HARNESS_PORT` and `GEMINI_HARNESS_PUBLIC_URL` to its loopback port and origin, then use the actual `serve` PID for `-pid`. Configure the same desktop display and resolution for each trial, enable desktop, and set `GEMINI_HARNESS_ALLOW_GPU=false`. For Go, set `GEMINI_HARNESS_TOOL_MODE` to `compact`, `legacy` for direct tools, or `antigravity`. Use the loopback operator Bearer for each server, stored in a private regular file such as mode `0600`.

#### Build the driver and run the fixture

From the Go checkout, build the CLI and populate the two files at each initialized workspace root. Set the `*_workspace` variables to absolute workspace paths and the `*_url` variables to loopback origins without `/mcp`. Set the corresponding `*_token_file` and `*_pid` variables for the active server. Run each invocation while its server is running.

```sh
go build -o /tmp/gemini-harness ./cmd/gemini-harness

for bench_workspace in "$legacy_workspace" "$compact_workspace" "$direct_workspace" "$agy_workspace"; do
  printf '%s\n' harness_bench_ok > "$bench_workspace/harness-bench.txt"
  printf '%s\n' harness_bench_second_ok > "$bench_workspace/harness-bench-second.txt"
done

/tmp/gemini-harness bench -url "$legacy_url/mcp" -token-file "$legacy_token_file" \
  -iterations 30 -concurrency 4 -profile auto -pid "$legacy_pid" -jobs -shell > legacy-http.json
/tmp/gemini-harness bench -url "$compact_url/mcp" -token-file "$compact_token_file" \
  -iterations 30 -concurrency 4 -profile compact -pid "$compact_pid" -jobs -shell > go-compact-http.json
/tmp/gemini-harness bench -url "$direct_url/mcp" -token-file "$direct_token_file" \
  -iterations 30 -concurrency 4 -profile direct -pid "$direct_pid" -jobs -shell > go-direct-http.json
/tmp/gemini-harness bench -url "$agy_url/mcp" -token-file "$agy_token_file" \
  -iterations 30 -concurrency 4 -profile agy -pid "$agy_pid" -agy-workspace "$agy_workspace" > go-agy-http.json
```

Each operation schedules 30 samples with one worker and another 30 with four workers. The driver uses a 5-second HTTP timeout, a 25-ms job status interval, and up to 40 polls per job by default. Shell and detached job phases are enabled on the Python, Go compact, and Go direct profiles. The Antigravity profile runs the `read_file` alias plus advertised read operations, with shell and jobs omitted. The driver records HTTP call counts and body lengths per phase. A batch sample makes one MCP call for two fixture reads. A job sample makes a launch call and polls by job ID. The driver records launches whose outcomes are unknown and acknowledged jobs without an observed terminal state. Reconcile these on the same server before rerunning.

</details>

### Benchmark results

The rerun used the historical Go migration build identified above. Sample totals include health checks and both concurrency levels. Catalog size counts JSON-RPC response bytes excluding HTTP and SSE framing. Estimated tokens use bytes divided by four. CPU and RSS are before/after snapshots of the server process. Each profile exercises the operations available to it, so compare equivalent rows when interpreting results.

#### Catalog size

| Profile | Tools | JSON-RPC bytes | Est. tokens |
| --- | ---: | ---: | ---: |
| Python legacy | 64 | 129,539 | 32,385 |
| Go compact | 6 | 2,487 | 622 |
| Go direct | 67 | 36,098 | 9,024 |
| Go Antigravity | 7 | 2,923 | 731 |

#### Successful samples and server resources

| Profile | Samples | RSS (MiB) | CPU ticks added |
| --- | ---: | ---: | ---: |
| Python legacy | 360/360 | 112.6 → 125.7 | 308 |
| Go compact | 420/420 | 14.0 → 19.7 | 41 |
| Go direct | 360/360 | 14.2 → 18.9 | 43 |
| Go Antigravity | 300/300 | 14.0 → 19.1 | 9 |

#### Latency and throughput

Four-worker results show successful-sample p50/p95 latency in ms followed by successful samples per second in parentheses. A dash marks a phase the profile did not run.

| Operation | Python legacy | Go compact | Go direct | Go Antigravity |
| --- | ---: | ---: | ---: | ---: |
| `tools/list` | 63.24/84.40 (60) | 0.28/0.36 (13,678) | 3.14/3.70 (1,191) | 0.27/0.42 (12,837) |
| Read | 7.85/12.30 (488) | 0.28/0.54 (11,578) | 0.22/0.47 (15,319) | 0.23/0.48 (14,878) |
| Search | 10.28/14.18 (364) | 0.21/0.31 (15,338) | 0.29/0.65 (12,695) | 0.26/0.44 (13,938) |
| Batch read | — | 0.42/0.60 (8,707) | — | 0.31/0.66 (9,672) |
| Shell | 35.42/40.94 (110) | 27.07/29.85 (155) | 26.12/28.12 (151) | — |
| Job completion | 195.03/214.05 (19) | 182.76/209.38 (20) | 207.51/208.55 (19) | — |

With one worker, median discovery latency was 20.096 ms for Python legacy, 0.318 ms for Go compact, 2.215 ms for Go direct, and 0.353 ms for Go Antigravity. With four workers, the 30 detached jobs used 207 status calls for Python legacy, 245 for Go compact, and 256 for Go direct.

The HTTP benchmark ran with desktop enabled. GUI actions and Code Mode were outside its timed workload. Record native Gemini latency, call counts, and payload sizes from the Developer Mode Event Log. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode)

## Historical local compatibility and smoke results

- **Go build checks.** The eight-package race test suite, `go vet`, and the Linux arm64 cross-build passed with Go 1.25.0.
- **Workflow.** Independent workers ran concurrently in separate worktrees. A dependent worker stayed queued until its prerequisite had a verified ref, then completed.
- **Desktop evidence.** The Go loopback smoke received typed MCP `image/jpeg` content. The SHA-256 of the decoded bytes matched the archived digest exactly. It attached the task-linked screenshot ID to a V2 verdict, rejected an unknown ID, and retained `independent_verification=false` for the mechanical verdict. With system Chromium 158.0.8127.107, the dashboard smoke found the emergency-stop button in the accessibility tree, confirmed visible keyboard focus, and submitted it by keyboard at a 360 px viewport.
- **Package installation.** The operator tool verified the package digest, installed into a clean workspace, started the local gateway and isolated desktop, and passed `doctor`. `SIGHUP` shut down the supervisor and gateway.
- **GPU and detached job.** The local smoke observed telemetry for one NVIDIA GeForce RTX 3050. A short GPU-enabled Bubblewrap job saw the NVIDIA device, emitted a synthetic metric, wrote a fixture checkpoint, and reached `completed`. Model training was **NOT RUN**.
- **Antigravity CLI 1.5.25.** Two parallel trials against the benchmarked Go binary used one read-only fixture prompt per profile. Both exited with code 0 and printed the expected marker. The compact trial took 34.7878 seconds and recorded successful MCP `inspect` and audited `file_read` operations. The alias trial took 39.9217 seconds and recorded a successful `read_file` audit event. An earlier Python baseline attempt hit its 18-second limit without the marker. Two model samples establish fixture compatibility only and support no performance recommendation. Broader model effectiveness was **NOT RUN**.

## Pinned competitor research

The observations below come from reading the pinned source trees. Live compatibility, speed, and security behavior were not tested.

### gemini-hands (`b9e6649`)

The Go runtime probes for Linux Bubblewrap and wraps commands when it is usable. Code Mode starts a separate copy of its own executable and sends tool calls back through a Go callback. When OS sandboxing is inactive, Code Mode blocks the command confirmation override and directs the user to the direct tool. Port the process separation pattern with fail-closed Bubblewrap for this harness. [Linux runtime](https://github.com/luckfu/gemini-hands/blob/b9e664966d90962b3e0e34da6c5288d1b8d1f939/native/internal/runtime/sandbox_linux.go#L28-L81) · [Worker launch](https://github.com/luckfu/gemini-hands/blob/b9e664966d90962b3e0e34da6c5288d1b8d1f939/native/internal/codemode/manage.go#L79-L154) · [Fallback guard](https://github.com/luckfu/gemini-hands/blob/b9e664966d90962b3e0e34da6c5288d1b8d1f939/native/internal/codemode/manage.go#L385-L407)

### gemini-workspace (`eb6c2f6`)

Code Mode builds an in-process Node `vm` context with tool wrappers and exposes `fetch`. OS isolation would need a separate execution boundary. The AGY schema file declares signatures attributed to `agy 1.5.10`, a reference for compatibility comparisons. [Code Mode context](https://github.com/cunninghamcard-bit/gemini-workspace/blob/eb6c2f6e76b9172ec857b8fe1cea754bc405560e/src/code-mode.ts#L295-L344) · [AGY declarations](https://github.com/cunninghamcard-bit/gemini-workspace/blob/eb6c2f6e76b9172ec857b8fe1cea754bc405560e/src/agy-tool-schemas.ts#L23-L79)

### Web2PC Harness (`72685ca`)

Batch dispatch resolves dependency aliases, rejects cycles, and rejects overlapping scopes on unordered tasks before persistence. The batch waits for workers to settle before emitting a combined wakeup, with an exception for approval prompts. A browser userscript polls for wakeups and continues the Gemini Web turn. [DAG and scope checks](https://github.com/recomvery566j/web2pc-harness/blob/72685ca85ad4a1d6521a31bad8b18c5280cffc81/orchestrator.py#L2470-L2561) · [Batch wakeup](https://github.com/recomvery566j/web2pc-harness/blob/72685ca85ad4a1d6521a31bad8b18c5280cffc81/orchestrator.py#L3320-L3413) · [Browser userscript](https://github.com/recomvery566j/web2pc-harness/blob/72685ca85ad4a1d6521a31bad8b18c5280cffc81/userscript/gemini-local-mcp-bridge.user.js#L2124-L2178)

### WebAI2PC (`4e22017`)

Rotation supports a bounded replay cache that wraps minted token pairs with AES-GCM. A separate, configurable path extends eligible non-temporary Gemini refresh tokens without rotating them. The dashboard uses a separate management session gate, and MCP scopes govern the listed and callable tool bands. Any change to this harness's rotation policy needs live reconnect evidence. [Replay encryption](https://github.com/cosmosomo/WebAI2PC/blob/4e22017c893d9de00ab5c2b7f4b2100b04a32927/src/cosmos_mcp/protocol/oauth.py#L346-L373) · [Refresh policies](https://github.com/cosmosomo/WebAI2PC/blob/4e22017c893d9de00ab5c2b7f4b2100b04a32927/src/cosmos_mcp/protocol/oauth.py#L4627-L4717) · [Dashboard gate](https://github.com/cosmosomo/WebAI2PC/blob/4e22017c893d9de00ab5c2b7f4b2100b04a32927/src/cosmos_mcp/studio/routes.py#L5006-L5050) · [MCP scopes](https://github.com/cosmosomo/WebAI2PC/blob/4e22017c893d9de00ab5c2b7f4b2100b04a32927/src/cosmos_mcp/protocol/dispatcher.py#L327-L351)

### Remote Harness MCP (`60eda80`)

Profiles filter advertised tools. Standalone authenticates with a token or OAuth, gates public dynamic registration, and offers opt-in folder and no-shell restrictions. Optional Docker or Podman isolation defaults to networking off. The mesh forwards through a registry-authenticated device WebSocket and retries one interrupted call on a replacement connection. For writes, reconcile the first attempt before retrying. [Profiles](https://github.com/LevRa7/remote-harness-mcp/blob/60eda80aee46cc446a72e6fd8d2819f5a526524f/core/mcp_tools.py#L5310-L5368) · [Public registration](https://github.com/LevRa7/remote-harness-mcp/blob/60eda80aee46cc446a72e6fd8d2819f5a526524f/core/server.py#L1539-L1572) · [Standalone options](https://github.com/LevRa7/remote-harness-mcp/blob/60eda80aee46cc446a72e6fd8d2819f5a526524f/core/server.py#L2555-L2627) · [Sandbox](https://github.com/LevRa7/remote-harness-mcp/blob/60eda80aee46cc446a72e6fd8d2819f5a526524f/core/settings.py#L240-L285) · [Device authentication](https://github.com/LevRa7/remote-harness-mcp/blob/60eda80aee46cc446a72e6fd8d2819f5a526524f/gateway.py#L3455-L3511) · [Mesh retry](https://github.com/LevRa7/remote-harness-mcp/blob/60eda80aee46cc446a72e6fd8d2819f5a526524f/gateway.py#L671-L734)

### Colab4WebGemini (`b0012d5`)

The gateway serves stateless JSON Streamable HTTP and serializes CLI calls with an in-process lock per Colab profile and session. Its quick-start relies on a secret URL, and optional approval hints can mark writes and destructive actions read-only. Retain OAuth and accurate write hints for the harness. [Transport](https://github.com/birdbike/Colab4WebGemini/blob/b0012d56a70cabc74dc75c80440b2120529892e8/gateway.py#L155-L166) · [Lock](https://github.com/birdbike/Colab4WebGemini/blob/b0012d56a70cabc74dc75c80440b2120529892e8/colab_mcp.py#L20-L30) · [CLI and annotations](https://github.com/birdbike/Colab4WebGemini/blob/b0012d56a70cabc74dc75c80440b2120529892e8/colab_mcp.py#L140-L208) · [Secret URL](https://github.com/birdbike/Colab4WebGemini/blob/b0012d56a70cabc74dc75c80440b2120529892e8/README.md#L148-L152)

## Multi-machine and Colab exploration

For owned Linux hosts, test a control plane that accepts only operator-registered hosts over authenticated private control links. Each host runs its own Bubblewrap gateway and independently checks the assigned workspace, capabilities, and limits. Bind a job to its executor, checkout, and a unique submission key. Require durable status lookup and cancellation by ID. On disconnect, report the last observed state and reconcile the same job on reconnect before resubmitting. Try two approved hosts with distinct worktrees, then test a missing host and a dropped reply to a submission. Compare host identities, worktree bindings, output hashes, and terminal states.

For Colab, use the official CLI through an explicitly authorized provider adapter with its own Google OAuth2 or Application Default Credentials (ADC), scoped to the approved provider identity. Colab code runs in the provider runtime outside local Bubblewrap. Keep provider credentials in the adapter and transfer only explicit, approved job inputs and outputs. Serialize each provider profile/session with a lease across gateway processes and use a distinct job ID for each submission. Check quota, available runtime, and spend authorization before provisioning. Test a small CPU job first and record unsupported accelerators or exhausted quota as observed. Release the session when done and verify cleanup with the provider. Live remote-host and Colab experiments are **NOT RUN**. Each requires operator access and authorization. [Official Google Colab CLI](https://github.com/googlecolab/google-colab-cli)
