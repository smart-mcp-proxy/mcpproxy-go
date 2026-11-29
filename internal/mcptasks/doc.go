// Package mcptasks models MCP tasks for mcpproxy (Spec 138, issue #2043).
//
// Two task protocols exist. The 2025-11-25 revision has tasks in the core
// protocol: a capabilities.tasks object, per-request params.task, a wrapped
// CreateTaskResult and the tasks/get, tasks/result, tasks/list and
// tasks/cancel methods. The 2026-07-28 revision moved them into the
// io.modelcontextprotocol/tasks extension: a flat CreateTaskResult with
// resultType "task", tasks/get carrying the outcome, tasks/update for input,
// tasks/cancel as an empty acknowledgement, and no tasks/result or tasks/list.
//
// mcp-go implements the 2025-11-25 shapes only. This package holds the names,
// shapes and rules of both eras in one place, with an era-neutral Task and a
// translation between the shapes, so that moving a leg of mcpproxy to the
// 2026 era is a translation rather than a feature. It is a leaf: it imports only the mcp-go
// protocol types and the standard library.
package mcptasks
