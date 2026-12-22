# Fixture manifest

All fixtures were captured on 2026-12-05 for the native M0 probes and M3
parity gates. They are synthesized from the current TypeScript source
and API shapes; no live gateway was called, so no credential, signed URL, user
prompt, or personal content is present. `example.test` and `cdn.example.test`
are reserved test names.

| Directory | Source behavior | Cases | Expected result |
| --- | --- | --- | --- |
| `openai-completions/cases.json` | `packages/ai` openai-completions SSE stream | text, thinking, tool call, usage, `[DONE]`, HTTP 400/408/429/500, malformed frame, truncated stream, network failure, mid-stream abort | Canonical event list per case; retryable only for network, 408, 429, 5xx, and truncation |
| `anthropic-messages/cases.json` | `packages/ai` anthropic-messages SSE stream | same case matrix, including `input_json_delta` assembly | Same canonical events as the OpenAI file |
| `web-search/cases.json` | Perplexity and Parallel search routes of a model gateway | perplexity and parallel success, empty, missing array, 400/408/429/500, malformed JSON, network failure | Limit default 10, clamp 1..20, retry only network/408/429/5xx, no secret in errors |
| `images/cases.json` | OpenAI-compatible images API | base64, URL, multipart edit, HTTP 400, invalid envelope, oversized input, bad magic | No retry of billed calls, 35 MiB input cap, HTTPS-only download, PNG/JPEG/WebP magic |

The 1x1 PNG is a fixed public-domain byte sequence used only for magic and
round-trip checks.
