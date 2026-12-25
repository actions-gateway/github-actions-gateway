#!/usr/bin/env bash
#
# prepare-restored-cache.sh — make a Go build cache that actions/cache restored
# safe for a CI gate to use. Run it straight after the restore step, hit or miss.
#
# Cached test results are expired, so every test runs: a replayed pass would
# hide a flake, or a change to an input Go's cache key misses. The trim clock is
# reset, because the first go command otherwise deletes every entry last used
# more than five days ago (go 1.27.5), and a restore keeps the old timestamps.
#
# Usage: scripts/go/prepare-restored-cache.sh
set -euo pipefail
shopt -s inherit_errexit

main() {
	local cache
	cache="$(go env GOCACHE)"
	mkdir -p "$cache"
	date +%s >"$cache/trim.txt"
	go clean -testcache
}

main "$@"
