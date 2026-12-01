#!/usr/bin/env bash
#
# Run the Go tests the way CI runs them: `go test -short -race` over every
# package in the module, quiet unless asked for more. CI spreads the same set
# over three shards to cut wall clock (see .github/scripts/test_shard.sh); the
# union of those shards is exactly `go list ./...`, which is what this runs.
#
# usage: ./test.sh [-v] [-p] [package ...] [-- <go test args>]
#
#   -v, --verbose   pass -v to go test and highlight test names and test files
#   -p, --profile   write CPU and memory profiles under ${PROFILE_DIR:-profile}
#   -h, --help      print this help
#
# Arguments that are not flags are passed to go test as package patterns, for
# example ./provider. Anything after -- goes to go test unchanged, so a single
# test runs like this:
#
#   ./test.sh ./provider -- -run TestDocumentedCliCommandsExist
#
# Environment: TEST_TIMEOUT bounds one `go test` run (default 20m). Profiles
# go under profile/, which .gitignore already excludes. Profiling runs one
# package at a time, because go test only writes a CPU or memory profile for a
# single package per run.

set -uo pipefail

usage() {
	cat <<'EOF'
usage: ./test.sh [-v] [-p] [package ...] [-- <go test args>]

Runs `go test -short -race` over every package in the module, the same set CI
tests in its shards. Output is one line per package; a failure prints its own
detail.

  -v, --verbose   pass -v to go test and colour test names and test files
  -p, --profile   write CPU and memory profiles under ${PROFILE_DIR:-profile}
  -h, --help      print this help

Non-flag arguments are package patterns for go test (default: go list ./...).
Arguments after -- go to go test unchanged, for example:

  ./test.sh ./provider -- -run TestDocumentedCliCommandsExist

Environment: TEST_TIMEOUT (default 20m), PROFILE_DIR (default profile).
EOF
}

verbose=0
profile=0
pkgs=()
extra=()

while [ $# -gt 0 ]; do
	case "$1" in
	-h | --help)
		usage
		exit 0
		;;
	-v | --verbose)
		verbose=1
		shift
		;;
	-p | --profile)
		profile=1
		shift
		;;
	--)
		shift
		extra=("$@")
		break
		;;
	-*)
		echo "test.sh: unknown option: $1" >&2
		usage >&2
		exit 2
		;;
	*)
		pkgs+=("$1")
		shift
		;;
	esac
done

# No package arguments means the whole module, which is the union of the CI
# shards. `./.github/scripts/test_shard.sh --verify` proves that union.
if [ "${#pkgs[@]}" -eq 0 ]; then
	while IFS= read -r pkg; do
		[ -n "$pkg" ] && pkgs+=("$pkg")
	done < <(go list ./...)
fi

if [ "${#pkgs[@]}" -eq 0 ]; then
	echo "test.sh: go list ./... returned no packages" >&2
	exit 1
fi

test_timeout="${TEST_TIMEOUT:-20m}"

go_flags=(-short -race -timeout "$test_timeout")
if [ "$verbose" -eq 1 ]; then
	go_flags+=(-v)
fi

# Print everything, with test names and test source files in colour.
highlight() {
	grep --color=always -e '^' -e '[[:space:]]*--- ' -e '[^[:space:]]*_test\.go'
}

# run_tests <label> <profile-dir-or-empty> <package>...
run_tests() {
	local label="$1"
	local profile_dir="$2"
	shift 2

	local -a args=("${go_flags[@]}")
	if [ -n "$profile_dir" ]; then
		mkdir -p "$profile_dir" || return 1
		export GORACE="log_path=$profile_dir/race halt_on_error=1"
		args+=(-cpuprofile "$profile_dir/cpu" -memprofile "$profile_dir/mem")
	fi
	if [ "${#extra[@]}" -gt 0 ]; then
		args+=("${extra[@]}")
	fi
	args+=("$@")

	echo "== $label"
	local rc
	if [ "$verbose" -eq 1 ]; then
		go test "${args[@]}" 2>&1 | highlight
		rc=${PIPESTATUS[0]}
	else
		go test "${args[@]}"
		rc=$?
	fi
	return "$rc"
}

failed=()

if [ "$profile" -eq 1 ]; then
	# One package per run, so each gets its own CPU and memory profile.
	for pkg in "${pkgs[@]}"; do
		slug=$(printf '%s' "$pkg" | tr '/.' '__')
		run_tests "$pkg" "${PROFILE_DIR:-profile}/$slug" "$pkg" || failed+=("$pkg")
	done
else
	run_tests "go test -short -race, ${#pkgs[@]} package(s)" "" "${pkgs[@]}" ||
		failed+=("${pkgs[*]}")
fi

if [ "${#failed[@]}" -eq 0 ]; then
	echo "PASS"
	exit 0
fi

echo "FAIL"
for f in "${failed[@]}"; do
	echo "  $f"
done
exit 1
