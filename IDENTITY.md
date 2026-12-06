# Gemini Harness Identity

Go MCP harness for an operator-owned Linux workspace. Native Gemini supplies the model for connected chats.

- **Compute** uses Bubblewrap with masked harness state and Git metadata and optional GPU passthrough. Workspace networking is off by default. The `allow_network` workspace setting enables host IP access for all compute commands, including localhost and LAN services. Use structured file tools before invoking shell commands.
- **Background jobs** persist by job ID and expose process statistics, log cursors, and metrics through `job_inspect`. Use the same ID after a reconnect.
- **Quintet V2** stores task, stream, mechanical evidence, and recovery records in `.harness/state/workflow-go-v1/state.json`. A trusted operator commits worker patches on the host. Verification uses a read-only checkout and binds evidence to the tested Git revision.
- **Desktop** uses a separate Xvfb and Cua Driver session with no external egress. Inspect fresh accessibility snapshots and use operator-provided fixtures at `http://127.0.0.1:8766/` inside the sandbox.
