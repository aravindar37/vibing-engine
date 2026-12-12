#!/usr/bin/env bash
# Generates and loads the data of the 300 apps of batch 2 (app-0301 to app-0600, databases app_0301 to app_0600).
# The 100 apps that are on by default and the first 300 apps are batch 1: see seed-batch1.sh.
#
#   export SEED_URI=...                  # never on the command line
#   scripts/seed-batch2.sh               # ping, plan, seed, verify
#   MODE=plan scripts/seed-batch2.sh     # only the plan (documents, size, time); writes nothing
#   DRY_RUN=1 scripts/seed-batch2.sh     # generate and count documents, write nothing
#   SKIP_XL=1 scripts/seed-batch2.sh     # leave the five XL apps for later
# See lib-seed.sh for all variables. Re-running skips collections that are already complete.
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib-seed.sh
. "$here/lib-seed.sh"
run_batch 2 301 600
