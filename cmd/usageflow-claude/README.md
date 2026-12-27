# usageflow-claude

Runs the native **Claude Code** CLI through a local UsageFlow gateway so Ledger can approve, deny and
meter every model request. Sibling of the Codex companion (`usageflow-codex`); the pairing,
Keychain storage and Vibe reserve/settle contract are shared in shape.

```text
claude  --ANTHROPIC_BASE_URL=http://127.0.0.1:PORT/<token>-->  usageflow-claude gateway  --> api.anthropic.com
                                                                     |  request_for_allocation  (before forwarding)
                                                                     |  use_allocation         (from SSE usage)
                                                                     v
                                                               UsageFlow Ledger (wss)
```

- `usageflow-claude` finds `claude` (PATH, then `~/.local/bin`, `~/.claude/local`, Homebrew prefixes), starts a loopback
  gateway on a random port, and launches Claude Code with `ANTHROPIC_BASE_URL` pointing at it.
- Only `POST /v1/messages` is metered. Other routes (e.g. `count_tokens`) pass through.
- **Deny:** a denied reservation returns an Anthropic-shaped `403 permission_error` and nothing reaches Anthropic.
  **Policy outage:** fails closed (`503`).
- **Settle:** `message_start` / `message_delta` usage (input, output, cache create/read) is sent once per request,
  also on abort or upstream error.
- Claude Code's own credential (login or API key) is forwarded untouched. It is never read, stored or logged, and
  prompts and tool payloads are never logged. The UsageFlow key is stripped from the child environment.

## Install

```bash
brew tap usageflow/preview https://github.com/usageflow/usageflow-go-middleware.git
brew install --HEAD usageflow/preview/usageflow
usageflow claude            # from your project directory
usageflow claude status | disconnect
```

Local build: `go install ./cmd/usageflow-claude` (Go 1.23.1+, Xcode CLT for Keychain support on macOS).

## Manual mode (works today)

```bash
export USAGEFLOW_API_KEY=...  USAGEFLOW_WORKFLOW=claude-poc  USAGEFLOW_IDENTITY=me-claude-poc
usageflow-claude
```

## Status / not done

- **Browser pairing needs Ledger + Console work.** `pairing.go` targets `/api/v1/claude/device`, `/auth/claude` and
  `uf_claude_` keys, which do not exist yet (the Codex ones are `/codex/...`, `uf_codex_`). Until then, use manual mode.
- Not yet verified against the real Claude Code CLI (see `CLAUDE_CODE_GATEWAY_HANDOFF.md`): whether a saved
  subscription login is forwarded to a custom base URL, token-count and other routes the CLI needs, and retry behaviour.
  Unit tests use a fake Anthropic SSE upstream and a fake policy.
- No model rewriting by policy. Hold sizing is a flat `--reserve-tokens` estimate; a failed settle leaves the hold to expire.
- `usageflow claude` dispatch in `usageflow-go-middleware/cmd/usageflow` is not added; today run `usageflow-claude` directly.

## Updates

For Homebrew installs, `usageflow-claude` checks once a day for a newer release and asks `Update now? [Y/n]` before starting. Yes runs `brew update` and `brew upgrade`, then restarts with the same arguments. The question is only asked in an interactive terminal. Set `USAGEFLOW_NO_UPDATE_CHECK=1` to turn the check off.
