#!/bin/sh

set -eu

ROOT=$(git rev-parse --show-toplevel)
"$ROOT/scripts/local_checks.sh"
