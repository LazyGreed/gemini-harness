# Harness benchmark

Use the same synthetic workload to compare local MCP servers. The driver measures discovery payloads, transport latency, and harness throughput. Model call accuracy remains unmeasured. [Historical HTTP benchmark](../../docs/go-migration.md#historical-local-benchmark)

## Prepare the workspaces

Create these files in each disposable workspace. Set `bench_workspace` to its absolute path before running the commands.

```sh
printf '%s\n' harness_bench_ok > "$bench_workspace/harness-bench.txt"
printf '%s\n' harness_bench_second_ok > "$bench_workspace/harness-bench-second.txt"
```

Run one server at a time or use distinct free ports. The example uses two MCP ports, `8765` and `8775`, so neither uses the default dashboard port. Set `legacy_bench_token_file` and `candidate_bench_token_file` to private regular files with the corresponding server tokens (for example, mode `0600`). To use `GEMINI_HARNESS_BENCH_TOKEN` from the process environment, omit `-token-file`.

## Run a matched comparison

Use the verified `harness-bench` executable from the [release archive](../../docs/gemini-setup.md#download-and-verify-v010) or build it from the checkout. Adjust the executable path in the examples if using the archive.

```sh
go build -o /tmp/harness-bench cmd/harness-bench/main.go
/tmp/harness-bench -url http://127.0.0.1:8765/mcp \
  -token-file "$legacy_bench_token_file" -iterations 30 -concurrency 4 -shell -jobs \
  > legacy-bench.json
/tmp/harness-bench -url http://127.0.0.1:8775/mcp \
  -token-file "$candidate_bench_token_file" -iterations 30 -concurrency 4 -shell -jobs \
  > candidate-bench.json
```

`-pid` adds before and after Linux `/proc` samples for the target process. Use `-shell` and `-jobs` with servers that have Bubblewrap execution configured. Background samples write job records and logs to the server workspace.

## HTTP calls

| Operation | Request |
| --- | --- |
| Initialize | `POST` MCP `initialize`, then `notifications/initialized` using the negotiated version and any session ID. |
| Health | `GET /healthz` on the same origin. |
| Catalog | MCP `tools/list`, following advertised cursors. Timed catalogs must match the discovered tool names and input and output schemas. Tool order and JSON object key order may vary. |
| Read | `file_read` with `path`, `start_line: 1`, `max_lines: 1`. Compact JSON uses `inspect` with `{name, args_json}`. |
| Search | `file_search` for the literal marker in `harness-bench.txt`. |
| Batch | `batch_read` when advertised with `calls_json`, an encoded array of two `{name, args}` reads. |
| Shell | `shell_exec` with a fixed print command and network and GPU disabled. |
| Job | `job_start` with a fixed short sleep and print, then `job_inspect` by returned ID until terminal status or `-poll-attempts`. |

## Select the tool profile

`-profile auto` picks the advertised direct read or compact `inspect`. Use `-profile direct` or `-profile compact` to require a specific read shape. The compact profile uses advertised `inspect` for reads and `act` for shell or job start when those native tools are absent. `-profile agy -agy-workspace /absolute/server/workspace` uses an advertised `read_file` alias with `Path`, `StartLine`, and `EndLine`. If `run_command` is also advertised, `-shell` uses `CommandLine`, `toolSummary`, `WaitMsBeforeAsync`, and `IsDaemon` on that alias. Enable shell on an alias endpoint configured to sandbox its commands.

## Read the report

Each row gives the scheduled sample count (`samples`), `attempted_samples`, and `unstarted_samples`. Errors count attempted samples. Latency percentiles use successful samples, and throughput is successful samples per second of phase wall time. Jobs add poll count and poll latency. After poll exhaustion, polling failure, or interruption, `jobs_without_observed_terminal_status` lists acknowledged job IDs that the driver could still track. `unknown_job_launches` counts start requests with no usable acknowledgement after acquiring a connection. This includes lost responses and HTTP, RPC, or tool errors. Local validation failures before sending contribute zero. The driver prints its report after handling SIGINT or SIGTERM, and started jobs may continue running.

`request_body_bytes` counts serialized bodies for attempted requests. `response_body_bytes` counts bytes actually read from response bodies, including partial reads on errors and SSE read-ahead. Bodies rejected before reading contribute zero bytes. Both exclude HTTP headers and HTTP framing. Discovery tokens are estimated as JSON-RPC payload bytes divided by four, including the RPC envelope and excluding SSE framing. Alias declaration sizes reflect the MCP declarations served by the target. Use equivalent operations when comparing profiles.

Exit status `0` means all requested checks passed. `1` means a benchmark or report failed. `2` means invalid CLI or credential-file configuration. Use `-help` for timeout, polling, and load options.

> [!WARNING]
> A benchmark that stopped early may leave jobs running or job launches unresolved. Check the same server for these jobs before rerunning.

## Check the driver from source

```sh
go test -race cmd/harness-bench/main.go cmd/harness-bench/main_test.go
```
