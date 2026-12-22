# Native extension protocol

This document describes protocol version 1, the JSON-lines contract between the
native host (`internal/extension`) and an extension executable. The machine
schema is `extension.schema.json`; this file covers behavior the schema cannot
express.

## Manifest

An extension is discovered as `<dir>/extension.json` or `extensions/*.json`.

| Field | Required | Rule |
|---|---|---|
| `name` | yes | `^[a-z][a-z0-9-]*$`, unique per directory |
| `version` | yes | non-empty string |
| `protocolVersion` | yes | exactly `1` |
| `command` | yes | relative path below the manifest directory; an executable file |
| `events` | no | subset of the known event names |
| `hostServices` | no | subset of the known host services |
| `tools` | no | declared tools, unique names |

Unknown keys are refused. A command ending in `.ts`, `.tsx`, `.js`, `.mjs`,
`.cjs`, `.mts`, or `.cts` is refused with a migration notice before any stat,
so the host never starts a JavaScript runtime. An absolute command path is
refused.

Each tool declares `name`, optional `label`, `description`, `schema`, and
`approval` (`read`, `write`, or `shell`). `schema` must be a JSON object.
Registered names are `ext__<extension>__<tool>`.

## Frames

One line is one JSON object. The maximum line is 4 MiB; a larger line ends the
connection. A malformed line is skipped and does not end the session.

| Direction | `type` | Required fields |
|---|---|---|
| host to extension | `initialize` | `version`, `requestId` |
| extension to host | `ready` | `version`, `requestId` |
| extension to host | `register_tools` | `requestId`, `tools` |
| host to extension | `tool_call` | `requestId`, `callId`, `name`, `arguments` |
| extension to host | `tool_update` | `requestId`, `callId`, `text` |
| extension to host | `tool_result` | `requestId`, `callId`, `content`, optional `isError` |
| host to extension | `tool_cancel` | `requestId`, `callId` |
| host to extension | `event` | `event`, `payload` |
| extension to host | `host_request` | `requestId`, `service`, optional `params`, optional `callId` |
| extension to host | `log` | `level` (`debug`, `info`, `warn`, `error`), `message` |
| host to extension | `shutdown` | `requestId` |

### Host requests and sessions

One host can serve several sessions at once, so a `host_request` made while
serving a tool call should echo that call's `callId`, the id on the `tool_call`
frame it received. The host then answers in that call's session: `artifact_append`
writes to that session's artifact directory and `session_metadata` describes
that session. A request with no `callId`, or one that names a call that is not
in flight, is answered for the host's own session. An extension written before
`callId` existed keeps working that way.

### Host replies

A reply to `host_request` is a `ready` frame. It carries the same `requestId`,
`version: 1`, and exactly one of:

```json
{"type":"ready","version":1,"requestId":"ext-1","result":{...}}
{"type":"ready","version":1,"requestId":"ext-1","error":{"code":"denied","message":"..."}}
```

The conformance suite uses this shape, so a host implementation that answers
with another frame type is not compatible.

## Lifecycle

1. The host validates the manifest and the executable.
2. On first tool call, or when the event dispatcher is created for a
   subscriber, the host spawns `command` in the manifest directory with a
   scrubbed environment.
3. The host sends `initialize` and requires `ready` and `register_tools` for
   that request id within the startup timeout (5 seconds by default).
   `ready.version` must be 1, and `register_tools` must name exactly the
   manifest's tools.
4. Tool calls are independent. `callId` identifies one call; updates and the
   result use the same id. A canceled call must answer exactly once, with
   `content: "cancelled"` and `isError: true`, after the host sends
   `tool_cancel`. A second result for the same `callId` is a protocol error.
5. `shutdown` ends the process. The host waits 2 seconds, then kills it.

There is no automatic restart. A process that exits or fails its handshake is
marked failed for the session; later calls return the recorded error. A call
in flight fails within half a second of the exit, even when a child of the
extension still holds its pipes, and the host kills what is left of the
extension's process group on exit and on shutdown.

## Host services

An extension may call a service only when the manifest lists it. An undeclared
call is answered with a `denied` error and recorded for diagnostics.

| Service | Params | Result |
|---|---|---|
| `config_read` | none | paths, model roles, approval mode, ignored keys |
| `credential_resolve` | `provider` | `provider`, `apiKey` |
| `artifact_append` | `name`, `content` | `path` |
| `notify` | `message` | `{}` |
| `session_metadata` | none | `sessionId`, `cwd`, `provider`, `model` |

Credential values are registered with the host redactor before they cross the
pipe. Extension `log` lines, stderr, and error strings are redacted. The child
environment contains only `PATH`, `HOME`, temporary-directory variables,
locale variables, `TERM`, `OMP_AGENT_DIR`, `USERPROFILE` and `SystemRoot`, plus
`PATHEXT` and `COMSPEC` on Windows.

## Events

Known events: `session_start`, `session_shutdown`, `agent_start`, `agent_end`,
`turn_start`, `turn_end`, `tool_call`, `tool_result`, `compaction`.

Delivery is ordered per extension. Each extension has a 64-event queue; when it
is full, the oldest queued event is dropped and counted. Emit never blocks the
turn loop.
An event the extension takes too long to read is skipped while none of it has
been written; one cut off midway fails the connection.

## Limits

| Limit | Value |
|---|---|
| frame size | 4 MiB |
| startup timeout | 5 seconds |
| shutdown grace | 2 seconds |
| cancellation grace | 2 seconds |
| tool call | 2 minutes unless the turn context ends first |
| log ring | 200 lines |
| stderr ring | 200 lines |

## Compatibility

The suite in `extensions/conformance` drives the Go reference extension
through this frame set. TypeScript
manifest input is refused by the host inventory command and produces no child
process.
