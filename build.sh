#!/bin/sh
# Собирает агент в install/ и рутины в plugins/ вместе с контрольными суммами.
set -eu
root=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
platforms="darwin/arm64 darwin/amd64 linux/amd64"

build() {
  module=$1
  name=$2
  dest=$3
  mkdir -p "$dest"
  (
    cd "$module"
    for pair in $platforms; do
      os=${pair%%/*}
      arch=${pair#*/}
      out="$dest/${name}-${os}-${arch}"
      echo "build $out"
      CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -o "$out" .
    done
  )
}

build "$root/src/goagent" agent "$root/install"
build "$root/routines/hello" hello "$root/plugins"
build "$root/routines/gitbackup" gitbackup "$root/plugins"
build "$root/routines/spotlight" spotlight "$root/plugins"
build "$root/routines/finder" finder "$root/plugins"
build "$root/routines/notify" notify "$root/plugins"
build "$root/routines/look" look "$root/plugins"

(
  cd "$root/install"
  shasum -a 256 agent-darwin-arm64 agent-darwin-amd64 agent-linux-amd64 > SHA256SUMS
)

for pair in $platforms; do
  os=${pair%%/*}
  arch=${pair#*/}
  for name in hello gitbackup spotlight finder notify look; do
    f="$root/plugins/${name}-${os}-${arch}"
    shasum -a 256 "$f" | awk '{print $1}' > "$f.sha256"
  done
done
cp "$root/routines/hello/plugin.json" "$root/plugins/hello.plugin.json"
cp "$root/routines/gitbackup/plugin.json" "$root/plugins/gitbackup.plugin.json"
cp "$root/routines/spotlight/plugin.json" "$root/plugins/spotlight.plugin.json"
cp "$root/routines/finder/plugin.json" "$root/plugins/finder.plugin.json"
cp "$root/routines/notify/plugin.json" "$root/plugins/notify.plugin.json"
cp "$root/routines/look/plugin.json" "$root/plugins/look.plugin.json"

echo "ok"
