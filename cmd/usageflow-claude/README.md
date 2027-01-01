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

## Session intent (opt-in)

Off unless your account admin turns it on **and** you consent in the Console. The command tells you at
startup when it is on.

- The first prompt you type in a session (at most 2048 bytes) is sent to UsageFlow, which sends it to
  Anthropic to label the session and give it a short title. Later prompts are sent only if you also agreed
  to that. The title Claude Code gives the session is sent with it.
- The short description each sub-agent is started with is sent under the same agreement as later prompts,
  and UsageFlow keeps it.
- Reservations also carry session and agent ids, so the Console can match requests to sessions.
- Side calls, sub-agent prompts, tool results and `claude -p` runs are not sent. Nothing is logged here.

With it off, the gateway reads no message content and sends no session ids.

## Model by intent

A workflow can name a model for each kind of work, for example planning or implementation (Console,
**Workflows**, **Model by intent**). It needs session intent on, including later prompts.

- Each prompt you type is labelled before it is sent, so that request waits for the answer (at most 3.5
  seconds). This happens even for a prompt the workflow then blocks. Workflows without these rules never wait.
- The label stays with the tool calls that follow. Approving a plan counts as implementation. "continue" keeps
  the previous label.
- Only the main conversation is routed. Sub-agents, titles, compaction and `claude -p` keep their model.
- If the label cannot be had, or the chosen model refuses the request (for example, your plan needs usage
  credits for it), the request goes to the model you asked for, and the log says so.
- Changing model mid-session drops the prompt cache, and earlier thinking the new model cannot read.

## Usage rules that switch the model

A workflow rule such as "over 80% of the budget, route to Haiku" applies to every request, sub-agents and side
calls included, and beats **Model by intent**. Session intent is not needed.

- For an older model (Haiku 4.5, Sonnet 4.5, Opus 4.1) the settings it cannot take are dropped: effort,
  thinking, and output above 64K. Mid-conversation system messages and tool changes are folded in.
- If the rule's model is busy or rate limited (429, 529), Claude Code gets that answer and retries.
- If it cannot take the request at all (400, 403, 404), for example a conversation too long for it, the
  request goes to the model you asked for and the log says why. The limit is not enforced for that request.

## Status line

Claude Code shows the model you picked even when a request goes to another one, so a line at the bottom says
what answered: `UsageFlow · Haiku 4.5 · usage rule, instead of Sonnet 5.6`. It follows your conversation, not
sub-agents or side calls. A status line from your settings files stays above it. If you pass your own
`--settings`, ours is not added.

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
- Hold sizing is a flat `--reserve-tokens` estimate; a failed settle leaves the hold to expire.
- `usageflow claude` dispatch in `usageflow-go-middleware/cmd/usageflow` is not added; today run `usageflow-claude` directly.

## Updates

For Homebrew installs, `usageflow-claude` checks once a day for a newer release and asks `Update now? [Y/n]` before starting. Yes runs `brew update` and `brew upgrade`, then restarts with the same arguments. The question is only asked in an interactive terminal. Set `USAGEFLOW_NO_UPDATE_CHECK=1` to turn the check off.

## Tool activity

Each request reports which tools were offered, called and answered, for the Console's Tools page:
names, ids, sizes and labels, never arguments or results. Shell commands are labelled by what they do
unless the workflow's admin or `USAGEFLOW_TOOL_INTENT=0` turns that off. `USAGEFLOW_TOOL_ACTIVITY=0`
turns all of it off.
