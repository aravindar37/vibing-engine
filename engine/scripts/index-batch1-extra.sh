#!/usr/bin/env bash
# Creates the indexes of the 12 batch-1 apps that became indexed when the share of queries served by an index was raised to 60%
# (INDEXED_EXTRA in catalog/build_app_definitions.py). Run it once per Atlas cluster that already holds their data. It does not touch
# any document, and it keeps every index that already exists (--indexes-only --keep-extra-indexes).
#
# Environment: SEED_URI (connection string of a user that can create indexes in the app databases; never put it on a command line),
#   SEEDER (default ./seeder, then /opt/simengine/seeder), DEFS (default /opt/simengine/app-definitions.json, then ../app-definitions.json).
set -euo pipefail
find_first() { for f in "$@"; do [ -e "$f" ] && { echo "$f"; return 0; }; done; return 1; }
seeder="${SEEDER:-$(find_first ./seeder /opt/simengine/seeder || true)}"
defs="${DEFS:-$(find_first /opt/simengine/app-definitions.json ../app-definitions.json ./app-definitions.json || true)}"
[ -x "${seeder:-}" ] || { echo "seeder binary not found: set SEEDER" >&2; exit 2; }
[ -f "${defs:-}" ] || { echo "app-definitions.json not found: set DEFS" >&2; exit 2; }
[ -n "${SEED_URI:-}" ] || { echo "SEED_URI is not set" >&2; exit 2; }
apps="app-0014,app-0039,app-0057,app-0085,app-0103,app-0125,app-0149,app-0176,app-0200,app-0226,app-0250,app-0273"
"$seeder" ping
"$seeder" seed --defs "$defs" --apps "$apps" --indexes-only --keep-extra-indexes --manifest-out "${MANIFEST:-seed-manifest-index-extra.json}"
