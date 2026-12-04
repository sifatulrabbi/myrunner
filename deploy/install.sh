#!/bin/sh
set -eu

die() {
	echo "install.sh: $*" >&2
	exit 1
}

[ $# -eq 1 ] || die "usage: install.sh <release tag, e.g. v1.0.0>"
tag=$1

repo=sifatulrabbi/myrunner
label=${MYRUNNER_LABEL:-io.github.sifatulrabbi.myrunner}
config=${MYRUNNER_CONFIG:-$HOME/.config/myrunner/myrunner.yaml}
bin_dir=${MYRUNNER_BIN_DIR:-$HOME/.local/bin}
release_url=${MYRUNNER_RELEASE_URL:-https://github.com/$repo/releases/download/$tag}
log_dir=$HOME/Library/Logs/myrunner
plist=$HOME/Library/LaunchAgents/$label.plist
local_image=myrunner-base:release
domain=gui/$(id -u)

[ "$(uname -s)/$(uname -m)" = Darwin/arm64 ] || die "myrunner runs only on Apple silicon Macs"
container=$(command -v container) || die "Apple container is not installed (see the README's install section)"
[ -f "$config" ] || die "no config at $config; copy myrunner.example.yaml there and fill it in first"
config=$(cd "$(dirname "$config")" && pwd)/$(basename "$config")
grep -Eq "^[[:space:]]*image:[[:space:]]*[\"']?${local_image}[\"']?[[:space:]]*(#.*)?$" "$config" ||
	die "$config must set vm.image: $local_image, the tag this script gives the release's base image"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

download() {
	curl -fsSL -o "$tmp/$1" "$release_url/$1" || die "download $release_url/$1 failed"
}

echo "Downloading $tag"
download SHA256SUMS
binaries=
assets=$(awk '{print $2}' "$tmp/SHA256SUMS")
for asset in $assets; do
	case $asset in
	*/* | .*) die "SHA256SUMS names an unexpected asset: $asset" ;;
	myrunner.plist | base-image.txt) ;;
	*) binaries="$binaries $asset" ;;
	esac
	download "$asset"
done
(cd "$tmp" && shasum -a 256 -c SHA256SUMS) || die "checksums do not match SHA256SUMS"
for bin in $binaries; do chmod 0755 "$tmp/$bin"; done
[ "$("$tmp/myrunner" -version)" = "myrunner $tag" ] || die "the downloaded myrunner is not $tag"

image=$(cat "$tmp/base-image.txt")
case $image in
ghcr.io/*@sha256:*) ;;
*) die "base-image.txt names $image, not a ghcr.io image pinned by digest" ;;
esac

echo "Pulling $image"
"$container" system start --disable-kernel-install
"$container" image pull --platform linux/arm64 "$image"

if launchctl print "$domain/$label" >/dev/null 2>&1; then
	echo "Stopping the running myrunner"
	launchctl bootout "$domain/$label" || true
	while launchctl print "$domain/$label" >/dev/null 2>&1; do sleep 1; done
fi

"$container" image tag "$image" "$local_image" >/dev/null

mkdir -p "$bin_dir" "$log_dir" "$(dirname "$plist")"
for bin in $binaries; do
	cp "$tmp/$bin" "$bin_dir/.$bin.new"
	mv -f "$bin_dir/.$bin.new" "$bin_dir/$bin"
done

sed -e "s|@LABEL@|$label|" \
	-e "s|@MYRUNNER@|$bin_dir/myrunner|" \
	-e "s|@CONFIG@|$config|" \
	-e "s|@PATH@|$(dirname "$container"):/usr/bin:/bin:/usr/sbin:/sbin|" \
	-e "s|@LOG_DIR@|$log_dir|g" \
	"$tmp/myrunner.plist" >"$plist"
plutil -lint "$plist" >/dev/null || die "generated $plist is not a valid plist"

launchctl bootstrap "$domain" "$plist"
echo "myrunner $tag is running as $domain/$label, logging to $log_dir/myrunner.log"
echo "Base image: $image, tagged $local_image"

remove_previous_base_images() {
	refs=$("$container" image list -q) || return
	set --
	for ref in $refs; do
		case $ref in
		"$remote_repo":* | "$remote_repo"@*) set -- "$@" "$ref" ;;
		esac
	done
	if [ $# -gt 0 ]; then
		"$container" image delete "$@" >/dev/null || return
	fi
	"$container" image prune >/dev/null
}

remote_repo=${image%@*}
remove_previous_base_images ||
	echo "install.sh: warning: removing the previous base images failed; delete any $remote_repo image 'container image list' shows, then run 'container image prune'" >&2
