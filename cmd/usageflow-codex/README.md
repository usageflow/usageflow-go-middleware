# UsageFlow for Codex

UsageFlow connects the native Codex CLI to the policies in your UsageFlow account. Codex manages its ChatGPT login.

## Install on macOS

Install [Codex CLI](https://learn.chatgpt.com/docs/codex/cli) and sign in with ChatGPT. The Homebrew preview builds from the UsageFlow CLI repository and requires the Xcode Command Line Tools.

```bash
brew tap usageflow/preview https://github.com/usageflow/usageflow-go-middleware.git
brew install --HEAD usageflow/preview/usageflow
```

If Homebrew prompts for trust, use `brew trust --formula usageflow/preview/usageflow` to trust this formula, then retry the install.

From the project you want to work on, run:

```bash
usageflow codex
```

On first launch, enter the code from your terminal on the UsageFlow Console approval page. Approval currently requires a UsageFlow account admin and a plan that includes Vibe workflows. The CLI saves the approved installation in macOS Keychain and starts Codex.

Run `usageflow codex status` to verify the connection or `usageflow codex disconnect` to revoke this installation. Use `usageflow codex -- -m <model>` to pass a supported model to Codex. Run `brew uninstall usageflow/preview/usageflow` to remove the preview binaries.

## Build from source

From the repository root, build and install both commands to the same Go binary directory:

```bash
CGO_ENABLED=1 go install ./cmd/usageflow ./cmd/usageflow-codex
usageflow codex --version
```

The standalone `usageflow-codex` command also supports the existing manual test configuration using `USAGEFLOW_API_KEY`, `USAGEFLOW_WORKFLOW`, and `USAGEFLOW_IDENTITY`. Keep the key in your local environment.

The bridge evaluates UsageFlow policy for normal interactive turns. It measures usage across each supported turn, and a reservation is an estimate. Start a new conversation for the preview. Some internal Codex activities and resumed threads are outside the preview's supported metering.

## Updates

For Homebrew installs, `usageflow-codex` checks once a day for a newer release and asks `Update now? [Y/n]` before starting. Yes runs `brew update` and `brew upgrade`, then restarts with the same arguments. The question is only asked in an interactive terminal. Set `USAGEFLOW_NO_UPDATE_CHECK=1` to turn the check off.
