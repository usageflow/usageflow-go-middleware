class Usageflow < Formula
  desc "UsageFlow CLI for Codex and Claude Code policy and Go instrumentation"
  homepage "https://usageflow.io"
  head "https://github.com/usageflow/usageflow-go-middleware.git", branch: "main"

  depends_on "go" => :build
  depends_on :macos

  resource "usageflow-claude" do
    url "https://github.com/usageflow/claude.git", branch: "main"
  end

  def install
    ENV["CGO_ENABLED"] = "1"
    system "go", "build", "-trimpath", "-o", bin/"usageflow", "./cmd/usageflow"
    system "go", "build", "-trimpath", "-o", bin/"usageflow-codex", "./cmd/usageflow-codex"
    resource("usageflow-claude").stage do
      system "go", "build", "-trimpath", "-o", bin/"usageflow-claude", "."
    end
  end

  test do
    assert_match "usageflow-codex", shell_output("#{bin}/usageflow codex --version")
    assert_match "usageflow-claude", shell_output("#{bin}/usageflow claude --version")
  end
end
