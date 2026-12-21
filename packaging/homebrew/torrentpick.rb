class Torrentpick < Formula
  desc "Pure-Go multi-torrent selective downloader with live TUI, daemon, and agent CLI"
  homepage "https://github.com/wjkoh/torrentpick"
  url "https://github.com/wjkoh/torrentpick/archive/refs/tags/v0.1.0.tar.gz"
  sha256 "c4f5e6f40d4f260a892165732a79503865fb631cb20354e9c16df399f7feccaf"
  license "Apache-2.0"
  head "https://github.com/wjkoh/torrentpick.git", branch: "main"

  depends_on "go" => :build

  def install
    ENV["CGO_ENABLED"] = "0"
    ldflags = %W[
      -s -w
      -X main.version=v#{version}
    ]
    system "go", "build", *std_go_args(ldflags:), "./cmd/torrentpick"
  end

  test do
    assert_match "torrentpick v#{version}", shell_output("#{bin}/torrentpick --version")
  end
end
