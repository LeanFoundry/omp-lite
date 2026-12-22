# omp-lite

A coding agent for the terminal in one 20.6 MB Linux binary. It is a native Go
port of [oh-my-pi](https://github.com/can1357/oh-my-pi) (omp) that needs no Bun,
Node or cgo, and it reads the omp profile you already have in `~/.omp`.

[Website](https://leanfoundry.github.io/omp-lite/) ·
[Documentation](https://leanfoundry.github.io/omp-lite/guide.html)

omp-lite is an independent project. It does not have every omp feature:
[docs/omp-differences.md](docs/omp-differences.md) lists what differs.

| | omp-lite 0.1.0 | omp 19.4.11 |
| --- | --- | --- |
| Binary | 20.6 MB, static | 322.6 MB, dynamic |
| `--version`, median of 15 runs | 3.8 ms | 11.5 ms |
| Peak memory of `--version` | 13.3 MB | 43.0 MB |

Measured on 2026-12-22 on linux/amd64.

## Install

Linux on amd64 or arm64. Only amd64 is tested.

Download an archive from the
[latest release](https://github.com/LeanFoundry/omp-lite/releases/latest), check
it with `sha256sum -c SHA256SUMS --ignore-missing`, then from the unpacked
directory:

```sh
install -Dm755 omp-lite ~/.local/bin/omp-lite
install -Dm644 models.json ~/.omp/agent/lite/models.json   # model list and prices
```

Or build it with Go 1.27 or newer:

```sh
git clone https://github.com/LeanFoundry/omp-lite
cd omp-lite
./scripts/build-native.sh      # writes bin/omp-lite
```

`go install` does not work, because the module uses vendored copies of its
dependencies. A source build has no model catalog;
`scripts/gen-models-catalog.ts` generates one from an oh-my-pi checkout with Bun 1.4.2 (1.5.0 fails).

## Start fresh

1. Give omp-lite a key. For a provider in the catalog, set its environment
   variable:

   ```sh
   export ANTHROPIC_API_KEY=...
   omp-lite models                 # what your keys can run
   ```

   For your own provider or a local server, describe it in
   `~/.omp/agent/models.yml`:

   ```yaml
   providers:
     acme:
       baseUrl: https://llm.example.com/v1
       api: openai-completions     # or openai-responses, anthropic-messages
       apiKey: ACME_API_KEY        # variable name, literal key or '!command'
       models:
         - id: chat-large
           contextWindow: 200000
           maxTokens: 16384
     local:
       baseUrl: http://127.0.0.1:8080/v1
       api: openai-completions
       auth: none                  # no key
       models:
         - id: my-model
   ```

2. Choose the default model in `~/.omp/agent/config.yml`:

   ```yaml
   modelRoles:
     default: acme/chat-large
   ```

3. Run it:

   ```sh
   omp-lite -doctor                        # checks the setup, sends nothing
   omp-lite                                # terminal interface
   omp-lite -p "Explain this repository"   # one prompt, then exit
   omp-lite --model local/my-model         # another model for this run
   ```

**Commands run without asking by default**, as in omp. To be asked first, put
this in `~/.omp/agent/config.yml`:

```yaml
tools:
  approvalMode: write   # or always-ask
```

## Coming from omp

Install omp-lite beside omp and run it; there is nothing to convert. Both can
stay installed.

| | |
| --- | --- |
| Shared with omp | `config.yml`, `models.yml`, stored logins, prompt history, skills, rules, `AGENTS.md`, `mcp.json` |
| Only in omp-lite | Everything under `~/.omp/agent/lite/`: sessions, memory, model list, extensions, logs. omp does not read it. |
| Not carried over | omp sessions, omp memories, TypeScript extensions |

- To change a setting for omp-lite only, put it in `~/.omp/agent/lite/config.yml`
  or `lite/models.yml`. These load after the shared files.
- omp-lite uses a subscription (OAuth) login until its token expires but cannot
  refresh it. Run omp to refresh it, or use an API key.
- `/login` in omp-lite stores API keys. It replaces the API keys omp stored for
  that provider and keeps OAuth logins. It needs the `agent.db` that omp creates,
  so without omp it points you to `models.yml`.
- `omp-lite -extensions` lists the extensions that cannot run and any native
  replacement it found.
- To go back, run `omp`. To remove omp-lite, delete the binary and
  `~/.omp/agent/lite/`.

## What it does

- **Models:** providers from the catalog or `models.yml`, over Chat Completions,
  Anthropic Messages or OpenAI Responses, with retries and fallback models.
- **Tools:** read, edit, search, shell, web fetch, Chrome over CDP, a Lua sandbox,
  todos, and subagents that can work in their own git worktree.
- **Memory:** optional local memory in SQLite.
- **Secrets:** keys and tokens it recognizes become placeholders before a request
  leaves the machine.
- **Extensions:** MCP servers over stdio or HTTP, and any executable that speaks
  JSON lines.
- **Other programs:** `--mode json` for scripts, `--mode rpc` for omp clients and
  `--mode acp` for editors such as Zed.

The [documentation](https://leanfoundry.github.io/omp-lite/guide.html) covers
configuration, every flag and troubleshooting. An offline copy is in
`docs/index.html`.

`web_search`, image generation, `rerank` and `embeddings` need a gateway that
serves them. Until you [name one in `config.yml`](https://leanfoundry.github.io/omp-lite/guide.html#tool-setup),
a call returns the setup steps.

## Develop

```sh
go vet ./... && go test -short ./...
```

[THIRD_PARTY.md](THIRD_PARTY.md) lists the vendored code.

## License

Apache-2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE). Parts that come from
oh-my-pi are under the MIT License.
