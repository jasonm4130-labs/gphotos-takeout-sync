#!/bin/sh
# gphotos-takeout-sync compatibility wrapper.
# Usage: sync.sh <drive|local>
set -eu
exec /usr/local/bin/gphotos-takeout-sync sync "$@"
