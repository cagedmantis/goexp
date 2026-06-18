# mcp-gomote

An [MCP](https://modelcontextprotocol.io) (Model Context Protocol) server that
bridges an LLM to the Go project's [`gomote`](https://pkg.go.dev/golang.org/x/build/cmd/gomote)
remote build-and-test environment. It speaks JSON-RPC 2.0 over stdio and exposes
a small, security-reviewed set of tools backed by the
[`gomoteclient`](../../gomoteclient) package (which never invokes a shell).

## Tools

| Tool | Purpose | Arguments |
|------|---------|-----------|
| `list_instances` | List active buildlets | – |
| `create_instance` | Create a buildlet | `builder_type` |
| `run_command` | Run a command on a buildlet (no shell) | `instance_id`, `command`, `args[]`, `dir?` |
| `download_file` | Download files as a tar archive | `instance_id`, `output_path`, `remote_dir?` |

## Security model (summary)

This server hands an LLM control over remote execution, so it is deliberately
conservative. See [SECURITY notes below](#security-hardening).

- **No shell.** Commands are executed via `os/exec` with each argument as a
  distinct token; there is no shell-metacharacter injection surface.
- **Boundary validation.** Instance IDs and builder types are regex-validated;
  command tokens reject control characters and oversized input.
- **Path confinement.** `download_file` writes only inside a configured
  directory; `..`, absolute paths, and control characters are rejected.
- **No leakage.** Internal errors, local paths, and environment details are
  logged to stderr only; the LLM receives generic messages. Output is size-capped.
- **Limits.** A configurable cap bounds how many instances the server may create.

---

## 1. System requirements & installation

**Requirements**

- Go 1.25 or newer.
- The `gomote` CLI must be installed, on `PATH`, and **authenticated** (run
  `gomote create` once interactively to complete login). This server uses your
  existing gomote credentials; it does not handle authentication itself.
- Network access to the Go build coordinator.

> ⚠️ `gomote` provisions **real, billable** buildlets. Set
> `GOMOTE_MCP_MAX_INSTANCES` and prefer `GOMOTE_MCP_ALLOWED_BUILDERS` to limit
> what the model can create, and destroy instances when done.

**Build**

```sh
# From this module:
go build -o mcp-gomote ./cmd/mcp-gomote

# Or install into $GOBIN / $GOPATH/bin:
go install argc.dev/goexp/cmd/mcp-gomote@latest
```

Note the absolute path of the resulting binary; the integrations below need it.

**Configuration (environment variables)**

| Variable | Default | Meaning |
|----------|---------|---------|
| `GOMOTE_MCP_DOWNLOAD_DIR` | `./gomote-downloads` | Directory `download_file` is confined to. |
| `GOMOTE_MCP_ALLOWED_BUILDERS` | _(any)_ | Comma-separated allowlist of builder types. |
| `GOMOTE_MCP_MAX_INSTANCES` | `8` | Max instances the server may create. |

**Manual smoke test**

```sh
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | ./mcp-gomote
```

You should see an `initialize` result followed by the four tool definitions.
(Diagnostics go to stderr; stdout carries only protocol messages.)

---

## 2. Claude Desktop integration

Edit `claude_desktop_config.json`:

- **macOS:** `~/Library/Application Support/Claude/claude_desktop_config.json`
- **Windows:** `%APPDATA%\Claude\claude_desktop_config.json`
- **Linux:** `~/.config/Claude/claude_desktop_config.json`

Add an entry under `mcpServers` (use the **absolute** path to the binary):

```json
{
  "mcpServers": {
    "gomote": {
      "command": "/absolute/path/to/mcp-gomote",
      "args": [],
      "env": {
        "PATH": "/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin",
        "GOMOTE_MCP_DOWNLOAD_DIR": "/absolute/path/to/gomote-downloads",
        "GOMOTE_MCP_ALLOWED_BUILDERS": "gotip-linux-amd64,gotip-linux-arm64",
        "GOMOTE_MCP_MAX_INSTANCES": "4"
      }
    }
  }
}
```

Then fully restart Claude Desktop. The `gomote` tools appear in the tools (🔌)
menu.

> **Tip:** Claude Desktop launches servers with a minimal environment. Set
> `PATH` explicitly so the `gomote` binary is discoverable, and ensure `HOME`
> resolves to the account that holds your gomote credentials (it does when
> launched as your user).

---

## 3. Google Antigravity integration

Google Antigravity supports custom MCP servers over stdio using the same
`command` / `args` / `env` schema as other MCP clients. The product is new and
its UI evolves, so confirm the exact location against Antigravity's current MCP
documentation; the steps below reflect the standard flow.

1. Build the binary (Section 1) and note its absolute path.
2. Open Antigravity and go to **Settings → MCP / Tools → Manage MCP servers**
   (often an "Add custom server" or "Edit config (JSON)" action).
3. Add the server. If Antigravity exposes a JSON config, use:

   ```json
   {
     "mcpServers": {
       "gomote": {
         "command": "/absolute/path/to/mcp-gomote",
         "args": [],
         "env": {
           "PATH": "/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin",
           "GOMOTE_MCP_DOWNLOAD_DIR": "/absolute/path/to/gomote-downloads",
           "GOMOTE_MCP_ALLOWED_BUILDERS": "gotip-linux-amd64,gotip-linux-arm64",
           "GOMOTE_MCP_MAX_INSTANCES": "4"
         }
       }
     }
   }
   ```

   If it uses a form instead, fill in:
   - **Transport / Type:** `stdio` (command-based)
   - **Command:** `/absolute/path/to/mcp-gomote`
   - **Args:** _(none)_
   - **Environment:** the variables above
4. Save and reload/restart Antigravity, then enable the `gomote` server. Its
   tools become available to the agent.

> The same environment caveats apply: set `PATH` so `gomote` is found, and run
> Antigravity as the user whose gomote credentials should be used.

---

## Security hardening

This server was built secure-by-construction; the notable mitigations and the
naive mistakes they prevent:

- **Command injection** → never shell out. `run_command` passes `command` plus
  `args[]` as separate tokens to `gomoteclient`, which execs the binary directly.
  A naive `sh -c "gomote run … " + userInput` would be trivially exploitable.
- **Argument/flag smuggling** → `instance_id` and `builder_type` are
  regex-validated; tokens reject `NUL`/`CR`/`LF`; counts and lengths are bounded.
- **Path traversal** → `download_file` resolves `output_path` against the
  configured directory and rejects anything that escapes it (`..`, absolute
  paths, control characters).
- **Information disclosure** → operational failures are logged to stderr and
  returned to the model as generic messages (`fail()`), so local paths, gomote
  auth errors, and environment variables never reach the LLM context. Remote
  command stdout/stderr *is* returned (that is the tool's purpose) but is
  size-capped to protect the context window.
- **Resource abuse** → `GOMOTE_MCP_MAX_INSTANCES` caps instance creation;
  `GOMOTE_MCP_ALLOWED_BUILDERS` can restrict builder types.

## Protocol notes

- Transport: newline-delimited JSON-RPC 2.0 over stdio (one message per line).
- Requests are handled concurrently; `notifications/cancelled` cancels the
  matching in-flight tool call, and each call is bounded by a timeout.
- MCP protocol version: `2024-11-05` (the client's requested version is echoed
  when provided).
