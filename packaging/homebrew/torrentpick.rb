class Torrentpick < Formula
  desc "Pure-Go multi-torrent selective downloader with live TUI, daemon, and agent CLI"
  homepage "https://github.com/wjkoh/torrentpick"
  url "https://github.com/wjkoh/torrentpick/archive/refs/tags/v0.2.1.tar.gz"
  sha256 "e5d6b0ae3f1e09dff7a576f8c1257d68ec7d91f2e7b337e11f7577756630c8ed"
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
