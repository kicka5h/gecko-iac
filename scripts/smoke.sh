#!/bin/sh
# End-to-end smoke test for a gecko binary built with `-tags geckotest`.
#
#   scripts/smoke.sh /path/to/gecko
#
# Drives hatch-free project creation, check, crawl, grip, an update, secrets,
# state inspection and molt against the built-in fake provider. Uses only
# POSIX sh so it runs in every Linux distribution image, including Alpine.
set -eu

GECKO=${1:?usage: smoke.sh /path/to/gecko}
case "$GECKO" in /*) ;; *) GECKO="$(pwd)/$GECKO" ;; esac

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
export GECKO_FAKE_DIR="$WORK/fake"
export NO_COLOR=1
export GECKO_SECRETS_PASSPHRASE="smoke-test-passphrase"
# Nothing may depend on a home directory.
unset HOME XDG_CACHE_HOME XDG_CONFIG_HOME || true

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'SMOKE TEST FAILED: %s\n' "$*" >&2; exit 1; }
count() { ls "$GECKO_FAKE_DIR" 2>/dev/null | wc -l | tr -d ' '; }

step "version"
"$GECKO" --version

step "hatch"
mkdir "$WORK/project" && cd "$WORK/project"
"$GECKO" hatch smoke --providers proxmox >/dev/null
[ -d .gecko ] || fail "hatch did not create .gecko"

# Replace the scaffold with a project for the fake provider. The file uses
# CRLF line endings on purpose: Scute files edited on Windows must work.
rm -rf dev staging prod ./*.scute
mkdir dev
printf 'territory "smoke"\r\nend\r\n\r\nhabitat "fake"\r\n  token: secret("api.token")\r\nend\r\n\r\nspawn "fake:thing" as "db"\r\n  size: 1\r\nend\r\n\r\nspawn "fake:thing" as "web"\r\n  needs: @db\r\n  size: 2\r\nend\r\n' > dev/main.scute

step "secrets"
printf 's3cr3t\n' | "$GECKO" hide set api.token >/dev/null || fail "hide set"
"$GECKO" hide list | grep -q "api.token" || fail "hide list does not show the secret"
if grep -q "s3cr3t" .gecko/secrets.gecko; then fail "the secret is stored in plain text"; fi

step "check"
"$GECKO" check >/dev/null || fail "check"

step "crawl"
"$GECKO" crawl >/dev/null || fail "crawl"
[ "$(count)" = 0 ] || fail "crawl created resources"

step "grip"
"$GECKO" grip --auto-approve >/dev/null || fail "grip"
[ "$(count)" = 2 ] || fail "grip should create 2 resources, found $(count)"
[ -f .gecko/state/main.dev.json ] || fail "no state file was written"
if grep -q "s3cr3t" .gecko/state/main.dev.json; then fail "the secret leaked into state"; fi
if ls .gecko/state/*.lock >/dev/null 2>&1; then fail "the state lock was not released"; fi

step "grip again (no changes)"
"$GECKO" grip --auto-approve >/dev/null || fail "second grip"
[ "$(count)" = 2 ] || fail "second grip changed the resource count"

step "update"
sed 's/size: 2/size: 3/' dev/main.scute > dev/main.scute.new && mv dev/main.scute.new dev/main.scute
"$GECKO" grip --auto-approve >/dev/null || fail "grip after edit"
grep -q '"size":3' "$GECKO_FAKE_DIR"/fake_thing__web.json || fail "the update did not reach the provider"

step "state"
"$GECKO" clutch list | grep -q "dev" || fail "clutch list does not show the state"

step "fmt"
"$GECKO" fmt >/dev/null || fail "fmt"
"$GECKO" check >/dev/null || fail "check after fmt"

step "molt"
"$GECKO" molt --auto-approve >/dev/null || fail "molt"
[ "$(count)" = 0 ] || fail "molt left $(count) resources behind"

printf '\nSMOKE TEST PASSED\n'
