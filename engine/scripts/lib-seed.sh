#!/usr/bin/env bash
# Shared by seed-batch1.sh and seed-batch2.sh. Not meant to be run on its own.
#
# Environment (all optional except SEED_URI):
#   SEED_URI        connection string of a user that can write the app databases. Read by the seeder from the environment, so it never
#                   appears on a command line or in the process list. Not needed for DRY_RUN=1.
#   SEEDER          path of the seeder binary          (default: ./seeder, then /opt/simengine/seeder)
#   DEFS            path of app-definitions.json       (default: ../app-definitions.json, then /opt/simengine/app-definitions.json)
#   MODE            all | plan | seed | verify          (default: all = ping, plan, seed, verify)
#   SKIP_XL=1       leave the five XL apps (500,000+ documents) of the batch for later
#   APP_WORKERS     apps seeded in parallel            (default 4)
#   INSERT_WORKERS  concurrent inserts per collection  (default 2)
#   DRY_RUN=1       generate and count the documents, write nothing
#   EXTRA           extra seeder flags, for example "--resume" or "--drop --yes"
set -euo pipefail

find_first() { for f in "$@"; do [ -e "$f" ] && { echo "$f"; return 0; }; done; return 1; }

run_batch() {
  local batch="$1" first="$2" last="$3"
  local seeder defs apps mode manifest
  seeder="${SEEDER:-$(find_first ./seeder /opt/simengine/seeder || true)}"
  defs="${DEFS:-$(find_first ../app-definitions.json ./app-definitions.json /opt/simengine/app-definitions.json || true)}"
  [ -x "${seeder:-}" ] || { echo "seeder binary not found: build it (go build -o seeder ./cmd/seeder) or set SEEDER" >&2; exit 2; }
  [ -f "${defs:-}" ] || { echo "app-definitions.json not found: set DEFS" >&2; exit 2; }
  mode="${MODE:-all}"
  apps="batch:${batch}"
  [ "${SKIP_XL:-0}" = 1 ] && apps="${apps},-xl"
  manifest="${MANIFEST:-seed-manifest-batch${batch}.json}"
  if [ "${DRY_RUN:-0}" != 1 ] && [ "$mode" != plan ] && [ -z "${SEED_URI:-}" ]; then
    echo "SEED_URI is not set. Export it first, for example: read -rs SEED_URI; export SEED_URI" >&2
    exit 2
  fi
  echo "== batch ${batch}: apps app-$(printf %04d "$first") to app-$(printf %04d "$last"), selector '${apps}', mode ${mode}"
  common=(--defs "$defs" --apps "$apps")
  seedflags=("${common[@]}" --app-workers "${APP_WORKERS:-4}" --insert-workers "${INSERT_WORKERS:-2}" --manifest-out "$manifest")
  # shellcheck disable=SC2206
  extra=(${EXTRA:-})

  if [ "$mode" = all ]; then
    [ "${DRY_RUN:-0}" = 1 ] || "$seeder" ping
  fi
  if [ "$mode" = all ] || [ "$mode" = plan ]; then
    "$seeder" plan "${common[@]}"
  fi
  if [ "$mode" = all ] || [ "$mode" = seed ]; then
    if [ "${DRY_RUN:-0}" = 1 ]; then "$seeder" seed "${seedflags[@]}" --dry-run "${extra[@]}"
    else "$seeder" seed "${seedflags[@]}" "${extra[@]}"; fi
  fi
  if { [ "$mode" = all ] || [ "$mode" = verify ]; } && [ "${DRY_RUN:-0}" != 1 ]; then
    "$seeder" verify "${common[@]}"
  fi
  echo "== batch ${batch}: done"
}
