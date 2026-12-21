class Torrentpick < Formula
  desc "Pure-Go multi-torrent selective downloader with live TUI, daemon, and agent CLI"
  homepage "https://github.com/wjkoh/torrentpick"
  url "https://github.com/wjkoh/torrentpick/archive/refs/tags/v0.2.0.tar.gz"
  sha256 "11078f678beeaca2ed91e7d42ad6232885f5e7201fa59d2c50e3dc225eba814f"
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
