#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
proto=github.com/SimonWaldherr/HARP/harp
sdk=github.com/SimonWaldherr/HARP/harpserver
version=$(cd "$root/harpserver" && GOWORK=off go list -m -f '{{.Version}}' "$proto")
sdk_version=$(cd "$root" && GOWORK=off go list -m -f '{{.Version}}' "$sdk")

for dir in . demos/remote-helper-go demos/advanced-enterprise; do
    selected=$(cd "$root/$dir" && GOWORK=off go list -m -f '{{.Version}}' "$proto")
    [ "$selected" = "$version" ] || {
        printf '%s selects %s instead of %s\n' "$dir" "$selected" "$version" >&2
        exit 1
    }
    selected_sdk=$(cd "$root/$dir" && GOWORK=off go list -m -f '{{.Version}}' "$sdk")
    [ "$selected_sdk" = "$sdk_version" ] || {
        printf '%s selects SDK %s instead of %s\n' "$dir" "$selected_sdk" "$sdk_version" >&2
        exit 1
    }
done

# Resolve the exact protocol revision from Git, without relying on workspace
# replacements or on the revision already being published to a module proxy.
case "$version" in
    *-[0-9]*-*) revision=${version##*-} ;;
    *) revision="harp/$version" ;;
esac
git -C "$root" cat-file -e "$revision^{commit}"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/harp-compat.XXXXXX")
trap 'chmod -R u+w "$tmp"; rm -rf "$tmp"' EXIT HUP INT TERM
cache=$(go env GOMODCACHE)
env GOWORK=off GOPROXY=direct GOSUMDB=off GOMODCACHE="$tmp/modcache" \
    GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="url.file://$root.insteadOf" \
    GIT_CONFIG_VALUE_0=https://github.com/SimonWaldherr/HARP \
    go mod download "$proto@$version"

mkdir "$tmp/consumer"
cd "$tmp/consumer"
go mod init example.com/harp-compatibility >/dev/null
go mod edit -require="$sdk@$sdk_version" -replace="$sdk=$root/harpserver"
cat > compatibility_test.go <<'EOF'
package compatibility

import (
    "testing"
    pb "github.com/SimonWaldherr/HARP/harp"
    "github.com/SimonWaldherr/HARP/harpserver"
)

func TestSDKProtocol(t *testing.T) {
    _ = pb.HTTPUpload{RequestId: "test"}
    _ = pb.Registration{SupportsHttpTrailers: true, SupportsStreamingUploads: true}
    _ = harpserver.BackendServer{}
}
EOF

GOWORK=off GOSUMDB=off GOMODCACHE="$tmp/modcache" \
    GOPROXY="file://$tmp/modcache/cache/download,file://$cache/cache/download,${GOPROXY:-https://proxy.golang.org,direct}" \
    go test -mod=mod ./...
selected=$(GOWORK=off GOMODCACHE="$tmp/modcache" go list -m -f '{{.Version}}' "$proto")
[ "$selected" = "$version" ] || {
    printf 'External consumer selected %s instead of %s\n' "$selected" "$version" >&2
    exit 1
}
