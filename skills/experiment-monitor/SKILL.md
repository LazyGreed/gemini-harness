---
name: experiment-monitor
description: Launch, inspect, and stop detached sandboxed CPU and GPU jobs.
---

# Experiment monitor

## Launch a detached job

1. Call `gpu_status` before launching a job to inspect local GPU, CPU, memory, and disk capacity. In compact mode use `inspect` for reads and `act` to launch or stop work. Check live schemas with `describe`.
2. Submit through `job_start` and save its returned ID. Set `allow_gpu` explicitly for the workload. Keep the job ID in your own task notes. Leave `task_id` unset in MCP calls because the gateway does not authorize job-to-task associations. Emit one JSON object per log line, or supply a Go RE2 pattern such as `loss=(?P<loss>[0-9.]+)` through `metric_regex`.

## Poll or stop the existing job

Poll `job_inspect` by ID for status, process statistics, log tail, and metrics. Use `next_cursor` for incremental reads when available. After interruption or reconnect, look up the saved ID before resubmitting.

Use `job_control` with `action = "wait"` for a bounded wait or `"stop"` or `"kill"` to request cancellation. Confirm terminal status by ID. A stop request can return while the process is still active. An interrupted job can lack an exit code.
