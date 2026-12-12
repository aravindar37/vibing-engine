#!/usr/bin/env bash
# Generates and loads the data of the 300 apps of batch 1 (app-0001 to app-0300, databases app_0001 to app_0300).
# Same options as seed-batch2.sh; see lib-seed.sh.
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib-seed.sh
. "$here/lib-seed.sh"
run_batch 1 1 300
