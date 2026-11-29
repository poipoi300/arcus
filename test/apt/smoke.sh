#!/bin/sh
# Runs arcus as an unprivileged user in disposable Debian and Ubuntu
# containers. Run through 'make apt-test', which builds bin/arcus first.
set -eu

bin=$(cd "$(dirname "$0")/../../bin" && pwd)
work=$(mktemp -d)
pulled=
cleanup() {
	if [ -s "$work/cid" ]; then
		docker rm -f "$(cat "$work/cid")" >/dev/null 2>&1 || :
	fi
	for image in $pulled; do
		docker image rm "$image"
	done
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

for image in ubuntu:24.04 debian:13; do
	echo "== $image =="
	if ! docker image inspect "$image" >/dev/null 2>&1; then
		docker pull "$image"
		pulled="$pulled $image"
	fi
	docker run --rm --pull=never --cidfile "$work/cid" -i \
		--mount "type=bind,src=$bin/arcus,dst=/usr/local/bin/arcus,readonly" \
		"$image" sh -se <<'GUEST'
export LC_ALL=C DEBIAN_FRONTEND=noninteractive
apt-get -q update
apt-get -qy install --no-install-recommends sudo procps gawk mawk busybox

test_user=$(getent passwd 65534 | cut -d: -f1)
test_home=$(mktemp -d)
printf '%s ALL=(root) NOPASSWD: /usr/local/bin/arcus\n' "$test_user" > /etc/sudoers.d/arcus-test
chmod 0440 /etc/sudoers.d/arcus-test

module=$test_home/.config/arcus/modules/editor
mkdir -p "$module/home"
printf '[packages]\napt = ["nano"]\n' > "$module/module.toml"
printf 'module settings\n' > "$module/home/.nanorc"
printf 'original settings\n' > "$test_home/.nanorc"
chown -R "$test_user" "$test_home"

arcus() {
	runuser -u "$test_user" -- env HOME="$test_home" /usr/local/bin/arcus "$@"
}
status() {
	dpkg-query -W -f '${db:Status-Abbrev}' "${1:-nano}"
}

if [ "$(status 2>/dev/null || :)" = "ii " ]; then
	echo "expected a fresh system without nano" >&2
	exit 1
fi
arcus on -y editor
test "$(status)" = "ii "
apt-mark showmanual | grep -Fx nano
test "$(cat "$test_home/.nanorc")" = 'module settings'

cp "$test_home/.local/state/arcus/host.toml" "$test_home/before-hold.toml"
apt-mark hold nano
if arcus off -y editor > "$test_home/held.log" 2>&1; then
	echo "expected a held package to block the plan" >&2
	exit 1
fi
grep -F 'checking removal of nano' "$test_home/held.log"
grep -iF 'held packages were changed' "$test_home/held.log"
test "$(status)" = "hi "
test "$(cat "$test_home/.nanorc")" = 'module settings'
cmp "$test_home/before-hold.toml" "$test_home/.local/state/arcus/host.toml"
apt-mark unhold nano
echo "PASS: held nano refused at plan time before home teardown"

arcus off -y editor
test "$(status)" = "rc "
test -f /etc/nanorc
test "$(cat "$test_home/.nanorc")" = 'original settings'
echo "PASS: nano installed, marked manual and removed; configuration retained and home file restored"

module=$test_home/.config/arcus/modules/library
mkdir -p "$module/home"
printf '[packages]\napt = ["libncursesw6", "mawk"]\n' > "$module/module.toml"
printf 'module settings\n' > "$module/home/.library"
chown -R "$test_user" "$module"
arcus on -y library
apt-mark showmanual | grep -Fx libncursesw6
arcus off -y library
test "$(dpkg-query -W -f '${db:Status-Abbrev}' libncursesw6)" = "ii "
test "$(dpkg-query -W -f '${db:Status-Abbrev}' procps)" = "ii "
test "$(dpkg-query -W -f '${db:Status-Abbrev}' gawk)" = "ii "
test "$(dpkg-query -W -f '${db:Status-Abbrev}' mawk 2>/dev/null || :)" != "ii "
apt-mark showauto | grep -Fx libncursesw6
test ! -e "$test_home/.library"
test ! -L "$test_home/.library"
echo "PASS: library module removed, libncursesw6 kept for procps and marked auto"
echo "PASS: mawk removed while gawk still provides awk for base-files"

modules=$test_home/.config/arcus/modules
host_file=$test_home/.local/state/arcus/host.toml
mkdir -p "$modules/dot/home" "$modules/tool"
touch "$modules/dot/module.toml"
printf 'module settings\n' > "$modules/dot/home/.dotrc"
printf '[packages]\napt = ["busybox-static"]\n' > "$modules/tool/module.toml"
chown -R "$test_user" "$modules/dot" "$modules/tool"
arcus on -y dot
printf 'modules = ["tool"]\n' > "$host_file"
cp "$host_file" "$test_home/before-conflict.toml"
for command in plan 'apply -y'; do
	if arcus $command > "$test_home/conflict.log" 2>&1; then
		echo "expected busybox-static to conflict with unowned busybox" >&2
		exit 1
	fi
	grep -F 'checking installation of busybox-static' "$test_home/conflict.log"
	grep -iF 'remove is disabled' "$test_home/conflict.log"
done
test "$(status busybox)" = "ii "
test "$(status busybox-static 2>/dev/null || :)" != "ii "
test "$(cat "$test_home/.dotrc")" = 'module settings'
cmp "$test_home/before-conflict.toml" "$host_file"
echo "PASS: conflicting busybox-static refused at plan time before home teardown"

printf 'modules = ["dot"]\n' > "$host_file"
printf '[packages]\napt = ["busybox"]\n' > "$modules/dot/module.toml"
arcus apply -y
printf 'modules = ["tool"]\n' > "$host_file"
arcus apply -y
test "$(status busybox 2>/dev/null || :)" != "ii "
test "$(status busybox-static)" = "ii "
test ! -L "$test_home/.dotrc"
arcus off -y tool
echo "PASS: busybox-static installed when the plan also removes owned busybox"

mkdir -p "$modules/lib" "$modules/app"
printf '[packages]\napt = ["libjq1", "mawk"]\n' > "$modules/lib/module.toml"
printf '[packages]\napt = ["jq"]\n' > "$modules/app/module.toml"
chown -R "$test_user" "$modules/lib" "$modules/app"
arcus on -y lib
apt-mark showmanual | grep -Fx libjq1
test "$(status mawk)" = "ii "
printf 'modules = ["app"]\n' > "$host_file"
arcus plan > "$test_home/switch.log"
grep -F 'remove apt packages: mawk; keep libjq1, which other packages need, as dependencies' "$test_home/switch.log"
arcus apply -y
test "$(status jq)" = "ii "
test "$(status libjq1)" = "ii "
test "$(status mawk 2>/dev/null || :)" != "ii "
test "$(status gawk)" = "ii "
apt-mark showauto | grep -Fx libjq1
echo "PASS: switching to jq keeps libjq1 auto and removes mawk while gawk provides awk"

module=$test_home/.config/arcus/modules/essential
mkdir -p "$module/home"
printf '[packages]\napt = ["coreutils"]\n' > "$module/module.toml"
printf 'module settings\n' > "$module/home/.essential"
chown -R "$test_user" "$module"
arcus on -y essential
cp "$test_home/.local/state/arcus/host.toml" "$test_home/before-essential.toml"
if arcus off -y essential > "$test_home/essential.log" 2>&1; then
	echo "expected an Essential package to block the plan" >&2
	exit 1
fi
grep -F 'checking removal of coreutils' "$test_home/essential.log"
grep -iF 'essential packages were removed' "$test_home/essential.log"
test "$(dpkg-query -W -f '${db:Status-Abbrev}' coreutils)" = "ii "
test "$(cat "$test_home/.essential")" = 'module settings'
cmp "$test_home/before-essential.toml" "$test_home/.local/state/arcus/host.toml"
echo "PASS: Essential coreutils refused at plan time before home teardown"
GUEST
	rm -f "$work/cid"
done
