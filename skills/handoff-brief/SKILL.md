---
name: handoff-brief
description: Standard task handoff brief template (goal, scope, forbidden actions, acceptance commands) for delegating work across chats, subagents, Team Board, or task_manage/handoff.
---

# Handoff Brief

Use this template whenever delegating a bounded coding or verification task to another chat, subagent, or `task_manage(action="handoff")` session.

## Brief Template

```markdown
Goal: <one-sentence concrete outcome>

Scope:
- <owned file or glob, e.g. internal/workflow/**>

Forbidden:
- <out-of-scope paths, schema breaks, or disallowed actions>

Acceptance Commands:
- <exact deterministic command, e.g. go test -race ./internal/workflow/...>
```

## Using with `task_manage/handoff`

Pass the structured fields directly; `gemini-harness` stores `session.brief` and renders the canonical `handoff` text automatically (defaulting `goal` to `task.goal` and `scope` to `stream.write_globs`):

```json
{
  "name": "task_manage",
  "args": {
    "action": "handoff",
    "task_id": "<task_id>",
    "stream_id": "<stream_id>",
    "expected_ref": "<branch@sha>",
    "goal": "<concrete outcome>",
    "scope": ["internal/workflow/**"],
    "forbidden": ["do not modify go.mod", "do not change public MCP tool names"],
    "acceptance_commands": ["go vet ./...", "go test -race ./internal/workflow/..."]
  }
}
```

## Return Contract

When completing the brief (in chat, Team Board, or `task_manage(action="complete_handoff")`), report:

1. **Status:** `ok`, `partial`, or `blocked`
2. **Changed files / ref:** exact paths and `branch@sha`
3. **Acceptance results:** pass/fail per command from `Acceptance Commands`
4. **Blockers / follow-ups:** only if `partial` or `blocked`
