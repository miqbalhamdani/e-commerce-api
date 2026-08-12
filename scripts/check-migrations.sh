#!/usr/bin/env bash
#
# check-migrations.sh — migration contiguity guard.
#
# WHY THIS EXISTS
# ---------------
# golang-migrate tracks a SINGLE version integer. If 0006 is created and applied
# while 0005 does not yet exist, the database advances to version 6 and 0005 is
# NEVER applied when it later appears. The migration is silently stranded: no
# error, no warning, just a table that is missing in every environment that was
# already ahead of it.
#
# That failure mode is why migration-owning features have to be dispatched in a
# fixed order, and it is the kind of thing that is only noticed weeks later as
# `relation "..." does not exist`. This script makes it loud instead of silent.
#
# It fails on:
#   * a GAP        — 0001, 0002, 0004      (0003 will strand)
#   * a DUPLICATE  — two 0005_*.sql        (one of them never runs)
#   * a MALFORMED  — non-numeric or wrong-width prefix, or a missing name part
#
# USAGE
#   scripts/check-migrations.sh                 # checks ./migrations relative to repo root
#   scripts/check-migrations.sh path/to/dir     # checks an explicit directory
#
# Exit status: 0 = contiguous and well-formed, 1 = problem found (details on
# stderr), 2 = the directory itself is unusable.

set -uo pipefail

# ---------------------------------------------------------------------------
# Where to look
# ---------------------------------------------------------------------------

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "${script_dir}/.." && pwd)
dir=${1:-${repo_root}/migrations}

if [[ ! -d ${dir} ]]; then
	printf 'check-migrations: not a directory: %s\n' "${dir}" >&2
	exit 2
fi

# ---------------------------------------------------------------------------
# Output helpers — colour only when attached to a terminal
# ---------------------------------------------------------------------------

if [[ -t 1 ]]; then
	RED=$'\033[31m'
	GREEN=$'\033[32m'
	YELLOW=$'\033[33m'
	DIM=$'\033[2m'
	RESET=$'\033[0m'
else
	RED='' GREEN='' YELLOW='' DIM='' RESET=''
fi

problems=0

fail() {
	printf '%sFAIL%s %s\n' "${RED}" "${RESET}" "$1" >&2
	problems=$((problems + 1))
}

note() { printf '%s     %s%s\n' "${DIM}" "$1" "${RESET}" >&2; }

# ---------------------------------------------------------------------------
# Collect
# ---------------------------------------------------------------------------

shopt -s nullglob
files=("${dir}"/*.sql)
shopt -u nullglob

if ((${#files[@]} == 0)); then
	printf 'check-migrations: no *.sql files in %s\n' "${dir}" >&2
	exit 2
fi

# owners[n] holds the filename that claims sequence number n, so a duplicate is
# reported with BOTH offenders named rather than just a count. This is a sparse
# INDEXED array, not an associative one — macOS ships bash 3.2, which has no
# `declare -A`, and this script has to run on the development machine as-is.
owners=()
ordered=()

for path in "${files[@]}"; do
	name=$(basename -- "${path}")

	# The convention is NNNN_description.sql: exactly four digits, an
	# underscore, then a non-empty description. Anything else is malformed —
	# including 3- or 5-digit prefixes, which sort lexically in a way that
	# silently disagrees with numeric order once the sequence passes 9999 or
	# drops below 1000.
	if [[ ! ${name} =~ ^([0-9]{4})_([^/]+)\.sql$ ]]; then
		fail "malformed migration filename: ${name}"
		note "expected NNNN_description.sql (exactly four digits, underscore, name)"
		continue
	fi

	prefix=${BASH_REMATCH[1]}
	# Strip leading zeros for arithmetic without tripping bash's octal parsing.
	num=$((10#${prefix}))

	if [[ -n ${owners[${num}]:-} ]]; then
		fail "duplicate migration number ${prefix}: ${owners[${num}]} and ${name}"
		note "golang-migrate records one version per number; the second file never runs"
		continue
	fi

	owners[${num}]=${name}
	ordered+=("${num}")
done

if ((problems > 0)); then
	printf '\n%s%d problem(s) in %s%s\n' "${RED}" "${problems}" "${dir}" "${RESET}" >&2
	exit 1
fi

# ---------------------------------------------------------------------------
# Contiguity
# ---------------------------------------------------------------------------

IFS=$'\n' sorted=($(printf '%s\n' "${ordered[@]}" | sort -n))
unset IFS

first=${sorted[0]}
if ((first != 1)); then
	fail "sequence starts at $(printf '%04d' "${first}"), not 0001"
	note "a database at version 0 applies from $(printf '%04d' "${first}") onward and skips everything before it"
fi

expected=${first}
for num in "${sorted[@]}"; do
	if ((num > expected)); then
		# Report the whole run of missing numbers as one finding — a 3-wide gap
		# is one mistake, not three.
		missing=""
		n=${expected}
		while ((n < num)); do
			missing="${missing}$(printf '%04d' "${n}") "
			n=$((n + 1))
		done
		fail "gap before $(printf '%04d' "${num}") (${owners[${num}]}) — missing: ${missing% }"
		note "applying $(printf '%04d' "${num}") advances the db to version ${num}; the missing"
		note "migrations are then stranded forever, silently, when they appear"
	fi
	expected=$((num + 1))
done

# ---------------------------------------------------------------------------
# Verdict
# ---------------------------------------------------------------------------

if ((problems > 0)); then
	printf '\n%s%d problem(s) in %s%s\n' "${RED}" "${problems}" "${dir}" "${RESET}" >&2
	exit 1
fi

last=${sorted[${#sorted[@]} - 1]}
printf '%sOK%s   %d migrations, contiguous %04d..%04d %s(%s)%s\n' \
	"${GREEN}" "${RESET}" "${#sorted[@]}" "${first}" "${last}" "${DIM}" "${dir}" "${RESET}"

# A courtesy check that costs nothing: warn if the highest number is not the
# newest file by mtime. That usually means a number was reused or a file was
# renamed downward, which is legal here but worth a glance.
newest=$(ls -t "${dir}"/*.sql 2>/dev/null | head -1)
if [[ -n ${newest} ]]; then
	newest_num=$((10#$(basename -- "${newest}" | cut -c1-4)))
	if ((newest_num != last)); then
		printf '%sNOTE%s most recently modified file is %s but the highest number is %04d\n' \
			"${YELLOW}" "${RESET}" "$(basename -- "${newest}")" "${last}"
	fi
fi

exit 0
