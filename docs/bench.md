# Harness benchmark

Use this benchmark to compare how quickly two local harness servers answer the same test requests. It measures how much data the servers send, how long requests take, and how many succeed per second. It measures server work without calling a model. [Historical results](go-migration.md#benchmark-results)

[Prepare test files](#prepare-the-workspaces) · [Run the benchmark](#run-a-matched-comparison) · [Read the report](#read-the-report)

## Prepare the workspaces

Use one disposable workspace per server. In a Linux terminal, set `bench_workspace` to the full path to the first workspace, then run the commands below. Repeat with the second workspace before you compare the servers.

```sh
printf '%s\n' harness_bench_ok > "$bench_workspace/harness-bench.txt"
printf '%s\n' harness_bench_second_ok > "$bench_workspace/harness-bench-second.txt"
```

Run one server at a time, or start both on different free MCP and dashboard ports. The example uses MCP ports `8765` and `8775`. Start each server with the matching local origin and use the same sandbox settings on both. [Local setup and credentials](gemini-setup.md#use-a-local-mcp-client)

Put each server's local token in its own private file, for example with permissions `0600`. Set `legacy_bench_token_file` and `candidate_bench_token_file` to those file paths. To omit `-token-file`, set `GEMINI_HARNESS_BENCH_TOKEN` in the environment of the process running `gemini-harness bench`, using the token for the server it will measure.

## Run a matched comparison

Use the same `gemini-harness` executable to drive both benchmarks. Run the first command in a separate terminal while the first server is running. It saves the report as `legacy-bench.json`. [Install the release](gemini-setup.md#install-v011) · [Build from source](gemini-setup.md#build-from-source)

```sh
gemini-harness bench -url http://127.0.0.1:8765/mcp \
  -token-file "$legacy_bench_token_file" -iterations 30 -concurrency 4 -shell -jobs \
  > legacy-bench.json
```

With the second server running, repeat with its port and token file.

```sh
gemini-harness bench -url http://127.0.0.1:8775/mcp \
  -token-file "$candidate_bench_token_file" -iterations 30 -concurrency 4 -shell -jobs \
  > candidate-bench.json
```

`-pid` adds before and after Linux `/proc` samples for the target process. Use `-shell` and `-jobs` with servers that have Bubblewrap execution configured. Background samples write job records and logs to the server workspace.

## HTTP calls

<details>
<summary>Requests behind each measurement</summary>

| Operation | Request |
| --- | --- |
| Initialize | `POST` MCP `initialize`, then `notifications/initialized` using the negotiated version and any session ID. |
| Health | `GET /healthz` on the same origin. |
| Catalog | MCP `tools/list`, following advertised cursors. Timed catalogs must match the discovered tool names and input and output schemas. Tool order and JSON object key order may vary. |
| Read | `file_read` with `path`, `start_line: 1`, `max_lines: 1`. The v0.1.3+ driver uses `inspect` with `{name, args}` if advertised, or `{name, args_json}` on older servers. |
| Search | `file_search` for the literal marker in `harness-bench.txt`. |
| Batch | `batch_read` when advertised, using `calls` as an array of two `{name, args}` reads. The v0.1.3+ driver falls back to packed `calls_json` on older servers. |
| Shell | `shell_exec` with a fixed print command and GPU disabled. Keep workspace networking off for the comparison. |
| Job | `job_start` with a fixed short sleep and print, then `job_inspect` by returned ID until terminal status or `-poll-attempts`. |

</details>

## Select the tool profile

`-profile auto` picks the advertised direct read or compact `inspect`. Use `-profile direct` or `-profile compact` to require a specific read shape. The compact profile uses advertised `inspect` for reads and `act` for shell or job start when those native tools are absent. `-profile agy -agy-workspace /absolute/server/workspace` uses an advertised `read_file` alias with `Path`, `StartLine`, and `EndLine`. If `run_command` is also advertised, `-shell` uses `CommandLine`, `toolSummary`, `WaitMsBeforeAsync`, and `IsDaemon` on that alias. Enable shell on an alias endpoint configured to sandbox its commands.

## Read the report

- **Coverage.** `samples` is the planned count. Compare `attempted_samples`, `unstarted_samples`, and errors to see how much of a phase ran. Errors count attempted samples.
- **Speed.** Latency percentiles use successful samples. Throughput counts successful samples per second of phase wall time. Compare equivalent operations across servers.
- **Jobs.** The report adds poll latency and count. After an interruption, polling failure, or exhausted poll budget, `jobs_without_observed_terminal_status` lists known job IDs still needing a check. `unknown_job_launches` counts start requests with no usable acknowledgement after acquiring a connection, including lost responses and HTTP, RPC, or tool errors. Local validation failures before sending add zero. SIGINT or SIGTERM can stop the driver while jobs keep running.

<details>
<summary>How the driver counts bytes and estimates tokens</summary>

`request_body_bytes` counts serialized bodies for attempted requests. `response_body_bytes` counts bytes actually read from response bodies, including partial reads on errors and SSE read-ahead. Bodies rejected before reading contribute zero bytes. Both exclude HTTP headers and HTTP framing. Discovery tokens are estimated as JSON-RPC payload bytes divided by four, including the RPC envelope and excluding SSE framing. Alias declaration sizes reflect the MCP declarations served by the target. Use equivalent operations when comparing profiles.

</details>

Exit status `0` means all requested checks passed. `1` means a benchmark or report failed. `2` means invalid CLI or credential-file configuration. Use `-help` for timeout, polling, and load options.

> [!WARNING]
> A benchmark that stopped early may leave jobs running or job launches unresolved. Check the same server for these jobs before rerunning.

## Check the driver from source

```sh
go test -race ./internal/bench
```
