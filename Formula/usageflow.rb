class Usageflow < Formula
  desc "UsageFlow CLI for Codex policy and Go instrumentation"
  homepage "https://usageflow.io"
  head "https://github.com/usageflow/usageflow-go-middleware.git", branch: "main"

  depends_on "go" => :build
  depends_on :macos

  def install
    ENV["CGO_ENABLED"] = "1"
    system "go", "build", "-trimpath", "-o", bin/"usageflow", "./cmd/usageflow"
    system "go", "build", "-trimpath", "-o", bin/"usageflow-codex", "./cmd/usageflow-codex"
  end

  test do
    assert_match "usageflow-codex", shell_output("#{bin}/usageflow codex --version")
  end
end
