#!/usr/bin/env bash
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
version="${1:-0.3.2}"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "Invalid version" >&2; exit 1; }
export CGO_ENABLED=0 GOTOOLCHAIN=local GOWORK=off GOOS=linux GOARCH=amd64 GOAMD64=v1 GOFLAGS='' GOENV=off
[[ "$(go version)" == "go version go1.27.5 linux/amd64" ]] || { echo "Go 1.27.5 Linux amd64 required" >&2; exit 1; }
[[ "$(node --version)" == "v24.19.0" && "$(npm --version)" == "11.17.0" ]] || { echo "Node 24.19.0 / npm 11.17.0 required" >&2; exit 1; }
name="vod-automation-studio-$version-linux-amd64"
mkdir -p dist
[[ ! -e "dist/$name" && ! -e "dist/$name.tar.gz" && ! -e "dist/$name-SHA256SUMS.txt" ]] || { echo "Move existing release outputs aside first" >&2; exit 1; }
node packaging/bundle.mjs check-web-env
build_dir="$(mktemp -d "$root/dist/.stage-linux-XXXXXXXX")"
stage="$build_dir/$name"
mkdir "$stage"
source_freeze="$build_dir/source-before.sha256"
source_head="$(git rev-parse --verify HEAD)"
source_sha="$(node packaging/bundle.mjs capture-linux-source "$source_freeze")"
(
  cd web
  npm ci --no-audit --no-fund
  npm run check
  npm test
  npm run build -- --emptyOutDir
)
go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w" -o "$stage/vod-core" ./cmd/vod-core
go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w" -o "$stage/vod-maintenance" ./cmd/vod-maintenance
node packaging/bundle.mjs stage-web web/dist "$stage"
cp deploy/vod-automation.service deploy/README.md "$stage/"
node packaging/bundle.mjs finalize "$stage" linux-amd64 "$version" fresh "$(command -v go)" "$source_freeze" "$source_sha"
node scripts/pack-linux.mjs "$stage" "$build_dir/$name.tar.gz" "$source_sha"
node packaging/bundle.mjs verify-linux-delivery "$stage" "$version" "$source_sha"
node packaging/bundle.mjs check-linux-source "$source_freeze" "$source_sha"
[[ "$(git rev-parse --verify HEAD)" == "$source_head" ]] || { echo "Source HEAD changed during build" >&2; exit 1; }
(cd "$build_dir" && sha256sum -c "$name-SHA256SUMS.txt")
# Do not publish incomplete outputs; never overwrite another build.
for item in "$name" "$name.tar.gz" "$name-SHA256SUMS.txt"; do
  [[ ! -e "dist/$item" && ! -L "dist/$item" ]] || { echo "Output appeared during build: $item" >&2; exit 1; }
done
for item in "$name" "$name.tar.gz" "$name-SHA256SUMS.txt"; do
  mv -T --no-clobber "$build_dir/$item" "$root/dist/$item"
  [[ ! -e "$build_dir/$item" ]] || { echo "Could not publish $item without overwriting" >&2; exit 1; }
done
rm -- "$source_freeze"
rmdir "$build_dir"
(cd dist && sha256sum -c "$name-SHA256SUMS.txt")
