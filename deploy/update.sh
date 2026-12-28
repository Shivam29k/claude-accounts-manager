#!/usr/bin/env bash
# Install a GitHub release of Claude Accounts Manager on a hub that runs the systemd user service.
#
#   deploy/update.sh              install the latest release
#   deploy/update.sh v2.0.1       install that release
#   deploy/update.sh --rollback   go back to the set that was installed before
#   deploy/update.sh --status     show the installed and latest versions
#
# It downloads every platform's binary (the hub hands them to other machines), checks them against
# the release's SHA256SUMS, keeps the current set for --rollback, restarts the service and rolls
# back on its own if the new version doesn't come up.
#
# Run it from a clone of the repository: it only installs a release whose tagged commit is already
# in that clone, so code that reached GitHub without passing through your copy (a stolen token, a
# repo worm) is refused. Pull first if you released from another machine; --force skips the check.
#
# Settings: CAM_LIB (install folder, default ~/.local/lib/claude-accounts-manager), CAM_SERVICE
# (default claude-accounts-manager.service), CAM_PORT (default 4330), CAM_REPO (default
# Shivam29k/claude-accounts-manager). Needs gh (signed in), curl, sha256sum and systemctl.
set -euo pipefail

LIB=${CAM_LIB:-$HOME/.local/lib/claude-accounts-manager}
SERVICE=${CAM_SERVICE:-claude-accounts-manager.service}
PORT=${CAM_PORT:-4330}
REPO=${CAM_REPO:-Shivam29k/claude-accounts-manager}
BIN=claude-accounts-manager
SRC=$(cd "$(dirname "$0")/.." && pwd)

die() { echo "update: $*" >&2; exit 1; }
say() { echo "update: $*"; }

installed() { "$LIB/$BIN" version 2>/dev/null || echo none; }

# Waits for the service to log that version $1 is listening and to answer on its port.
healthy() {
	local want=$1 since=$2 i
	for i in $(seq 1 30); do
		sleep 1
		systemctl --user is-active --quiet "$SERVICE" || continue
		journalctl --user -u "$SERVICE" --since "@$since" --no-pager -o cat 2>/dev/null |
			grep -qF "Claude Accounts Manager $want on " || continue
		[ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/")" != 000 ] && return 0
	done
	return 1
}

restart_and_check() {
	local want=$1 since
	since=$(date +%s)
	systemctl --user restart "$SERVICE"
	healthy "$want" "$since"
}

# Moves the files in $1 into $LIB, replacing what's there.
install_set() {
	local from=$1 f
	for f in "$from"/*; do
		cp -p "$f" "$LIB/.$(basename "$f").new"
		mv -f "$LIB/.$(basename "$f").new" "$LIB/$(basename "$f")"
	done
}

rollback() {
	[ -x "$LIB/previous/$BIN" ] || die "nothing to roll back to ($LIB/previous is empty)"
	local want
	want=$("$LIB/previous/$BIN" version)
	say "rolling back $(installed) -> $want"
	install_set "$LIB/previous"
	restart_and_check "$want" || die "the service didn't come back on $want either; see: journalctl --user -u $SERVICE"
	say "running $want"
}

case "${1:-}" in
--rollback) rollback; exit ;;
--status)
	echo "installed: $(installed)"
	echo "latest:    $(gh release view -R "$REPO" --json tagName -q .tagName 2>/dev/null || echo unknown)"
	[ -x "$LIB/previous/$BIN" ] && echo "rollback:  $("$LIB/previous/$BIN" version)"
	exit ;;
-h | --help) sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit ;;
esac

force=no
tag=
for a in "$@"; do
	case "$a" in
	--force) force=yes ;;
	v*) tag=$a ;;
	*) die "unknown argument: $a (see --help)" ;;
	esac
done

for c in gh curl sha256sum systemctl git; do command -v "$c" >/dev/null || die "$c is not installed"; done
[ -n "$tag" ] || tag=$(gh release view -R "$REPO" --json tagName -q .tagName) || die "no release found on $REPO"
want=${tag#v}

if [ "$(installed)" = "$want" ] && [ "$force" = no ]; then
	say "$tag is already installed"
	exit 0
fi

# The release's commit must already be in this clone.
sha=$(gh api "repos/$REPO/commits/$tag" -q .sha) || die "can't find the commit for $tag"
if ! git -C "$SRC" merge-base --is-ancestor "$sha" HEAD 2>/dev/null; then
	[ "$force" = yes ] || die "$tag is commit ${sha:0:7}, which isn't in $SRC. Review it and pull, or pass --force."
	say "warning: ${sha:0:7} isn't in $SRC; installing anyway (--force)"
fi

mkdir -p "$LIB"
work=$(mktemp -d "$LIB/.incoming.XXXXXX")
trap 'rm -rf "$work"' EXIT

say "downloading $tag"
gh release download "$tag" -R "$REPO" -D "$work" -p "$BIN-*" -p SHA256SUMS
(cd "$work" && sha256sum --quiet -c SHA256SUMS) || die "checksums don't match; nothing was changed"
chmod +x "$work/$BIN"-*
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported machine $(uname -m)" ;;
esac
cp -p "$work/$BIN-linux-$arch" "$work/$BIN"
got=$("$work/$BIN" version)
[ "$got" = "$want" ] || die "the $tag binary says it is $got; nothing was changed"

# Keep the current set for --rollback.
if [ -x "$LIB/$BIN" ]; then
	rm -rf "$LIB/previous.new"
	mkdir "$LIB/previous.new"
	cp -p "$LIB/$BIN" "$LIB"/SHA256SUMS "$LIB/$BIN"-* "$LIB/previous.new/" 2>/dev/null || true
	rm -rf "$LIB/previous"
	mv "$LIB/previous.new" "$LIB/previous"
fi
rm -f "$LIB/$BIN.prev" # the old single-file backup, replaced by previous/

old=$(installed)
install_set "$work"
say "installed $want (was $old); restarting $SERVICE"
if restart_and_check "$want"; then
	say "running $want"
else
	say "$want didn't come up; rolling back"
	rollback
	exit 1
fi
