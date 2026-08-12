#!/usr/bin/env bash
#
# preflight.sh — step 0 of the feature loop. Checks BOTH halves of the repo.
#
# WHY THIS EXISTS
# ---------------
# Three environmental faults cost roughly 170k tokens and several hours across
# the two feature-loop runs, and not one of them was a code or design problem:
#
#   * the host went to sleep and killed two full agent attempts
#   * port 8080 belonged to an unrelated server, so the API silently moved to
#     :8081 and half the configuration pointed at the wrong place
#   * a stale worker from a previous run competed for the asynq queue
#
# A fourth was discovered mid-suite instead of up front: E2E is unrunnable at
# the shipped RATE_LIMIT_IP_PER_MIN=10, where 17 specs die on a 429 from signup
# rather than on anything they were testing.
#
# A fifth is live right now: migrations 0005 and 0006 are not applied to the
# development database, so GET /v1/imports answers
# `relation "import_jobs" does not exist`. docker-compose mounts ./migrations
# into /docker-entrypoint-initdb.d, which Postgres runs ONLY on the first boot
# of a fresh volume, and there is no runtime migrator (open question 11) — so a
# migration added after the database was created never reaches it.
#
# Each of those becomes one line of output here.
#
# CONTRACT
#   Read-only. This script never writes to a database, never starts or stops a
#   container, and never edits a file. Its only database access is
#   `select to_regclass(...)`. It reports, and it prints the command to run when
#   something needs fixing — including for the unapplied migrations, which it
#   deliberately does NOT try to apply.
#
#   exit 0  — good, or good-with-warnings. Warnings are things you must read;
#             they do not stop a run.
#   exit 1  — BLOCKED. Something makes a run impossible: no docker daemon (the
#             whole Go suite is testcontainers-backed), no Go toolchain, or a
#             broken migration sequence. Do not dispatch.
#
# USAGE
#   scripts/preflight.sh              # full report
#   scripts/preflight.sh --quiet      # only warn/BLOCK lines and the verdict
#
#   PREFLIGHT_PSQL="..."   override how the read-only schema probe reaches the
#                          database. Defaults to `psql` on PATH, then to
#                          `docker compose exec -T postgres psql`. The command
#                          receives one SQL statement as its last argument and
#                          must print the bare result.

set -uo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
api="${root}/e-commerce-api"
web="${root}/e-commerce-web"
compose_file="${api}/docker-compose.yml"

quiet=0
[[ ${1:-} == --quiet ]] && quiet=1

# ---------------------------------------------------------------------------
# Output
# ---------------------------------------------------------------------------

if [[ -t 1 ]]; then
	RED=$'\033[31m' GREEN=$'\033[32m' YELLOW=$'\033[33m'
	BOLD=$'\033[1m' DIM=$'\033[2m' RESET=$'\033[0m'
else
	RED='' GREEN='' YELLOW='' BOLD='' DIM='' RESET=''
fi

warnings=0
blocks=0

section() { printf '\n%s%s%s\n' "${BOLD}" "$1" "${RESET}"; }
ok() { ((quiet)) || printf '  %sok%s    %s\n' "${GREEN}" "${RESET}" "$1"; }
info() { ((quiet)) || printf '  %s      %s%s\n' "${DIM}" "$1" "${RESET}"; }
warn() {
	printf '  %swarn%s  %s\n' "${YELLOW}" "${RESET}" "$1"
	warnings=$((warnings + 1))
}
block() {
	printf '  %sBLOCK%s %s\n' "${RED}" "${RESET}" "$1"
	blocks=$((blocks + 1))
}
fix() { printf '        %s%s%s\n' "${DIM}" "$1" "${RESET}"; }

# tcp_open host port — true if something is listening. Uses bash's /dev/tcp so
# there is no dependency on nc, whose flags differ across platforms.
tcp_open() {
	(exec 3<>"/dev/tcp/$1/$2") >/dev/null 2>&1
}

# env_value FILE KEY — the value of KEY= in a dotenv file, or empty.
env_value() {
	[[ -f $1 ]] || return 0
	grep -E "^$2=" "$1" 2>/dev/null | head -1 | cut -d= -f2-
}

printf '%spre-flight%s  %s\n' "${BOLD}" "${RESET}" "${root}"

# ---------------------------------------------------------------------------
# 1. Host sleep
# ---------------------------------------------------------------------------
#
# The signal that matters is whether a caffeinate process is HELD for the
# duration of the run. pmset's aggregate PreventUserIdleSystemSleep flag is not
# a substitute: Handoff, Bluetooth advertisement and a dozen other transient
# daemons raise it for seconds at a time, so it reads as 1 on an idle laptop
# that will absolutely go to sleep ten minutes from now.

section "1. host stays awake"

if [[ $(uname) == Darwin ]]; then
	if pgrep -x caffeinate >/dev/null 2>&1; then
		ok "caffeinate is running ($(pgrep -x caffeinate | tr '\n' ' ' | sed 's/ $//'))"
	else
		warn "no caffeinate process — a multi-hour agent run can be killed by system sleep"
		fix "caffeinate -dimsu &        # BEFORE the first dispatch, not after the second failure"
		fix "kill %1                    # when the run is done"
		if pmset -g 2>/dev/null | grep -qE '^ *sleep +[1-9]'; then
			fix "current idle sleep: $(pmset -g 2>/dev/null | grep -E '^ *sleep ' | tr -s ' ')"
		fi
	fi
	case "$(pmset -g ps 2>/dev/null | head -1)" in
	*Battery*) info "power source: battery — sleep risk is not theoretical" ;;
	esac
else
	info "not macOS ($(uname)) — skipping the sleep check"
fi

# ---------------------------------------------------------------------------
# 2. Docker
# ---------------------------------------------------------------------------
#
# This one really is blocking: every container-backed Go test goes through
# testcontainers, so with no daemon the suite does not run at all.

section "2. docker"

docker_ok=0
if ! command -v docker >/dev/null 2>&1; then
	block "docker is not installed or not on PATH"
elif ! docker info >/dev/null 2>&1; then
	block "the docker daemon is not reachable — the Go suite is entirely testcontainers-backed"
	fix "open -a Docker            # then wait for it to settle"
else
	docker_ok=1
	ok "docker daemon up ($(docker info --format '{{.ServerVersion}}' 2>/dev/null), $(docker info --format '{{.NCPU}}' 2>/dev/null) cpu, $(docker info --format '{{.MemTotal}}' 2>/dev/null | awk '{printf "%.1fG", $1/1073741824}') ram)"
fi

# ---------------------------------------------------------------------------
# 3. The development services
# ---------------------------------------------------------------------------
#
# The Go suite does not need these — it brings its own containers — but the API,
# the worker and the whole E2E layer do.
#
# Each service is checked at the port that the API actually dials AND against
# the state of the compose service, because those two can disagree. A native
# Homebrew Postgres on 5432 while the compose service sits `exited` looks
# healthy from the port's point of view and is a genuinely confusing place to
# debug from: `docker compose logs postgres` shows nothing, and applying a
# migration to the container leaves the API's database untouched.

section "3. development services"

compose_state() { # service -> running|exited|absent
	local s
	s=$(docker compose -f "${compose_file}" ps -a --format '{{.Service}} {{.State}}' 2>/dev/null |
		awk -v svc="$1" '$1==svc {print $2; exit}')
	printf '%s' "${s:-absent}"
}

check_service() { # label port
	local label=$1 port=$2 state open=0
	tcp_open 127.0.0.1 "${port}" && open=1
	state=absent
	((docker_ok)) && state=$(compose_state "${label}")

	if ((open)) && [[ ${state} == running ]]; then
		ok "${label} on :${port} (compose service running)"
	elif ((open)); then
		warn "${label}: :${port} is served by something OUTSIDE compose (compose service: ${state})"
		fix "that is legal — a native install works fine — but know which one you are looking at:"
		fix "  lsof -nP -iTCP:${port} -sTCP:LISTEN"
		fix "compose logs and compose exec will NOT show the process that is actually serving it"
	elif [[ ${state} == running ]]; then
		warn "${label}: the compose service is running but nothing answers on :${port}"
		fix "docker compose -f e-commerce-api/docker-compose.yml logs ${label}"
	else
		warn "${label} is not reachable on :${port} — the API, the worker and E2E need it"
		fix "docker compose -f e-commerce-api/docker-compose.yml up -d"
	fi
}

check_service postgres 5432
check_service redis 6379
check_service minio 9000
check_service mailpit 8025

# ---------------------------------------------------------------------------
# 4. Migration sequence (delegates to the guard)
# ---------------------------------------------------------------------------

section "4. migration sequence"

guard="${api}/scripts/check-migrations.sh"
if [[ -x ${guard} ]]; then
	guard_out=$("${guard}" 2>&1)
	guard_rc=$?
	if ((guard_rc == 0)); then
		ok "$(printf '%s' "${guard_out}" | head -1 | sed -E 's/^OK +//')"
	else
		block "the migration sequence is broken — fix it before anything is dispatched"
		printf '%s\n' "${guard_out}" | sed 's/^/        /'
	fi
else
	warn "migration guard missing or not executable: ${guard}"
fi

# ---------------------------------------------------------------------------
# 5. Are the migrations actually APPLIED?
# ---------------------------------------------------------------------------
#
# THE LIVE BUG. Migrations reach a database exactly once, through the compose
# initdb hook, on the first boot of an empty volume. Anything added afterwards
# — 0005 and 0006 — is sitting on disk unapplied, and there is no runtime
# migrator to fix that (open question 11).
#
# The probe is derived from the migration files themselves: every
# `create table X` is looked up with to_regclass. That keeps working for
# migrations that do not exist yet, and it is the only statement this script
# ever sends to a database.
#
# DETECT AND REPORT ONLY. Applying DDL to a live database is not this script's
# job. The fix is printed for a human to run.

section "5. migrations applied to the development database"

db_url=$(env_value "${api}/.env" DATABASE_URL)

# Resolve a read-only query command. PREFLIGHT_PSQL wins; then a local psql
# against DATABASE_URL; then psql inside the compose container.
psql_cmd=""
if [[ -n ${PREFLIGHT_PSQL:-} ]]; then
	psql_cmd=${PREFLIGHT_PSQL}
	info "schema probe: PREFLIGHT_PSQL override"
elif command -v psql >/dev/null 2>&1 && [[ -n ${db_url} ]]; then
	psql_cmd="psql ${db_url} -tAqc"
	info "schema probe: local psql against DATABASE_URL (${db_url%%\?*})"
elif ((docker_ok)) && [[ $(compose_state postgres) == running ]]; then
	psql_cmd="docker compose -f ${compose_file} exec -T postgres psql -U postgres -d ecommerce -tAqc"
	info "schema probe: psql inside the compose postgres container"
fi

probe() { ${psql_cmd} "$1" 2>/dev/null; }

if [[ -z ${psql_cmd} ]]; then
	warn "cannot probe the schema — no psql on PATH and the compose postgres service is not running"
	fix "install a psql client, or start the stack, or set PREFLIGHT_PSQL"
elif [[ $(probe 'select 1') != 1 ]]; then
	warn "the schema probe could not reach the database"
	fix "check DATABASE_URL in e-commerce-api/.env and that the server is up"
else
	unapplied=""
	applied=0
	for mig in "${api}"/migrations/*.sql; do
		[[ -e ${mig} ]] || continue
		mig_name=$(basename -- "${mig}")
		# Every table the migration creates. Matched at the start of a line so a
		# `create table` inside a comment or a function body is not counted.
		tables=$(grep -ioE '^[[:space:]]*create table[[:space:]]+(if not exists[[:space:]]+)?[a-z_.]+' "${mig}" |
			sed -E 's/.*[[:space:]]([a-z_.]+)$/\1/')
		[[ -z ${tables} ]] && continue

		missing=""
		for tbl in ${tables}; do
			if [[ $(probe "select to_regclass('${tbl}') is not null") != t ]]; then
				missing="${missing}${tbl} "
			fi
		done
		if [[ -n ${missing} ]]; then
			unapplied="${unapplied}${mig_name} "
			warn "${mig_name} is NOT applied — missing: ${missing% }"
		else
			applied=$((applied + 1))
		fi
	done

	if [[ -z ${unapplied} ]]; then
		ok "all ${applied} migrations are applied"
	else
		fix ""
		fix "WHY: migrations reach a database only through the compose initdb hook, which"
		fix "     Postgres runs ONLY on the first boot of an empty volume. There is no"
		fix "     runtime migrator (retrospective §6 item 1 / open question 11), so a"
		fix "     migration added after the database existed never reaches it."
		fix ""
		fix "SYMPTOM: GET /v1/imports answers 500 relation \"import_jobs\" does not exist, and"
		fix "     e2e/scenario-2-import-journey + e2e/import-wizard skip themselves with that"
		fix "     reason (e2e/support/stack.ts probes it live)."
		fix ""
		fix "FIX — RUN THIS YOURSELF. This script will not apply DDL to a live database."
		fix "     Runbook: e-commerce-web/e2e/README.md"
		fix ""
		if command -v psql >/dev/null 2>&1 && [[ -n ${db_url} ]]; then
			# DATABASE_URL is deliberately app_rw — NOBYPASSRLS and owner of
			# nothing, which is the whole point of it. Migrations create tables,
			# policies and roles, so they need a superuser. Print the superuser
			# form of the same URL rather than a placeholder nobody can act on.
			su_url=${db_url/\/\/app_rw:app_rw@/\/\/postgres:postgres@}
			fix "  # DATABASE_URL is app_rw, which owns nothing and cannot create policies."
			fix "  # Migrations need a SUPERUSER — adjust this URL if your local one differs:"
			fix "  SU='${su_url}'"
			for mig_name in ${unapplied}; do
				fix "  psql \"\$SU\" -v ON_ERROR_STOP=1 -f e-commerce-api/migrations/${mig_name}"
			done
			fix "  # ON_ERROR_STOP matters: a half-applied migration is worse than none."
		else
			for mig_name in ${unapplied}; do
				fix "  docker compose -f e-commerce-api/docker-compose.yml exec -T postgres \\"
				fix "    psql -U postgres -d ecommerce -v ON_ERROR_STOP=1 < e-commerce-api/migrations/${mig_name}"
			done
		fi
		fix ""
		fix "OR, if the development data is disposable, recreate the volume so initdb"
		fix "replays the whole directory in order:"
		fix "  docker compose -f e-commerce-api/docker-compose.yml down -v"
		fix "  docker compose -f e-commerce-api/docker-compose.yml up -d"
	fi
fi

# ---------------------------------------------------------------------------
# 6. The API port
# ---------------------------------------------------------------------------
#
# ADDR defaults to :8080, but 8080 on this machine has belonged to an unrelated
# server, so the API is run on :8081 and the web app is built for :8081. Report
# what is ACTUALLY listening rather than what is configured.

section "6. api port"

declared_addr=$(env_value "${api}/.env" ADDR)
declared_port=${declared_addr##*:}
declared_port=${declared_port:-8080}
info "e-commerce-api/.env declares ADDR=${declared_addr:-:8080}"

if command -v lsof >/dev/null 2>&1; then
	owner=$(lsof -nP -iTCP:8080 -sTCP:LISTEN 2>/dev/null | awk 'NR==2 {print $1" (pid "$2", user "$3")"}')
	if [[ -n ${owner} ]]; then
		warn "port 8080 is occupied by ${owner}"
		fix "the API cannot bind it — start it elsewhere and keep every consumer in step:"
		fix "  cd e-commerce-api && ADDR=:8081 go run ./cmd/api"
	else
		ok "port 8080 is free"
	fi
fi

# Which port actually answers as this API? /healthz returns {"status":...}.
api_port=""
if command -v curl >/dev/null 2>&1; then
	for port in 8081 8080 "${declared_port}"; do
		body=$(curl -fsS --max-time 2 "http://127.0.0.1:${port}/healthz" 2>/dev/null)
		case "${body}" in
		*'"status"'*)
			api_port=${port}
			case "${body}" in
			*degraded*) warn "the API on :${port} reports ${body} — it cannot reach its database" ;;
			*) ok "the API is live on :${port} — /healthz says ${body}" ;;
			esac
			break
			;;
		esac
	done
	if [[ -z ${api_port} ]]; then
		info "no API is running (nothing answers /healthz on 8081 or 8080)"
		info "start it with the E2E-safe environment:"
		info "  cd e-commerce-api && ADDR=:8081 \\"
		info "    RATE_LIMIT_IP_PER_MIN=2000 RATE_LIMIT_USER_PER_MIN=2000 RATE_LIMIT_MAIL_PER_HOUR=2000 \\"
		info "    go run ./cmd/api"
	fi
fi

# The web app bakes the API origin in at BUILD time. If it disagrees with the
# port the API is really on, every request fails in a way that reads like a
# routing bug rather than a configuration one.
web_api_url=$(env_value "${web}/.env" NEXT_PUBLIC_API_URL)
if [[ -n ${web_api_url} ]]; then
	web_port=${web_api_url##*:}
	if [[ -n ${api_port} && ${web_port} != "${api_port}" ]]; then
		warn "e-commerce-web/.env points at ${web_api_url} but the API answers on :${api_port}"
		fix "these must agree, and the web app must be REBUILT after any change to it"
	else
		ok "e-commerce-web/.env -> ${web_api_url}"
	fi
fi

# ---------------------------------------------------------------------------
# 7. Stale processes
# ---------------------------------------------------------------------------
#
# A worker left over from a previous run competes for the same asynq queue and
# will happily consume tasks the current run is waiting on. The symptom is a
# task that "disappears": enqueued, and never processed by the process you are
# watching.

section "7. stale processes"

stale=$(pgrep -fl 'ecworker|cmd/worker' 2>/dev/null)
if [[ -n ${stale} ]]; then
	count=$(printf '%s\n' "${stale}" | wc -l | tr -d ' ')
	if ((count > 1)); then
		warn "${count} worker processes are running — they compete for the same asynq queue"
	else
		warn "a worker is already running — make sure it is THIS tree's, not a previous run's"
	fi
	printf '%s\n' "${stale}" | sed 's/^/        /'
	fix "exactly one worker should run, built from the current checkout:"
	fix "  pkill -f 'ecworker|cmd/worker'   # then restart it"
else
	info "no worker is running"
	info "start one before any mail-dependent work: cd e-commerce-api && go run ./cmd/worker"
	info "(auth/mail.go only ENQUEUES; with no worker, signup hangs at email verification)"
fi

stale_api=$(pgrep -fl 'cmd/api' 2>/dev/null)
if [[ -n ${stale_api} ]] && (($(printf '%s\n' "${stale_api}" | wc -l) > 1)); then
	warn "more than one API process is running"
	printf '%s\n' "${stale_api}" | sed 's/^/        /'
fi

# ---------------------------------------------------------------------------
# 8. Rate limits
# ---------------------------------------------------------------------------
#
# Not a bug. The shipped default is the correct production value; it is simply
# incompatible with a suite where nearly every spec signs up its own throwaway
# organization through three unauthenticated requests.

section "8. rate limits (E2E prerequisite)"

ip_limit=$(env_value "${api}/.env" RATE_LIMIT_IP_PER_MIN)
mail_limit=$(env_value "${api}/.env" RATE_LIMIT_MAIL_PER_HOUR)
ip_limit=${ip_limit:-10}
mail_limit=${mail_limit:-3}

if ((ip_limit < 500)); then
	warn "RATE_LIMIT_IP_PER_MIN=${ip_limit} in e-commerce-api/.env — E2E CANNOT run at this value"
	fix "nearly every spec signs up a throwaway org, and signup/verify/login are three"
	fix "UNAUTHENTICATED requests each. At 10/min/IP the suite throttles from the fourth"
	fix "tenant onward and 17 specs fail with a 429 out of createTenant — not out of"
	fix "anything they were testing."
	fix ""
	fix "Override on the command line. Do NOT edit .env; its default is right for production:"
	fix "  cd e-commerce-api && ADDR=:8081 \\"
	fix "    RATE_LIMIT_IP_PER_MIN=2000 RATE_LIMIT_USER_PER_MIN=2000 RATE_LIMIT_MAIL_PER_HOUR=2000 \\"
	fix "    go run ./cmd/api"
else
	ok "RATE_LIMIT_IP_PER_MIN=${ip_limit} — high enough for the E2E suite"
fi
((mail_limit < 500)) && info "RATE_LIMIT_MAIL_PER_HOUR=${mail_limit} — raise it too for E2E"

# ---------------------------------------------------------------------------
# 9. Toolchain and the web half
# ---------------------------------------------------------------------------

section "9. toolchain and web workspace"

if command -v go >/dev/null 2>&1; then
	ok "go $(go version | awk '{print $3}' | sed 's/^go//')"
else
	block "go is not on PATH"
fi

if command -v node >/dev/null 2>&1; then
	ok "node $(node --version)"
else
	warn "node is not on PATH — the web half cannot be built or tested"
fi

if [[ -d ${web}/node_modules ]]; then
	ok "e-commerce-web/node_modules present"
else
	warn "e-commerce-web/node_modules is missing"
	fix "cd e-commerce-web && npm ci"
fi

if [[ -f ${web}/e2e/.env ]]; then
	ok "e2e/.env present"
else
	info "e2e/.env absent — only auth.spec.ts needs it (cp e2e/.env.example e2e/.env)"
fi

if tcp_open 127.0.0.1 3000; then
	ok "something is serving :3000"
else
	info "nothing on :3000 — E2E needs the PRODUCTION build: npm run build && npm run start"
	info "(a dev server does not enforce the production CSP, which is where a dead app hid once)"
fi

# ---------------------------------------------------------------------------
# Verdict
# ---------------------------------------------------------------------------

printf '\n'
if ((blocks > 0)); then
	printf '%sBLOCKED%s — %d blocking, %d warning(s). Do not dispatch.\n' \
		"${RED}" "${RESET}" "${blocks}" "${warnings}"
	exit 1
fi
if ((warnings > 0)); then
	printf '%sREADY, with %d warning(s)%s — read every one. Each has cost a run before.\n' \
		"${YELLOW}" "${warnings}" "${RESET}"
	exit 0
fi
printf '%sREADY%s — nothing to report.\n' "${GREEN}" "${RESET}"
exit 0
