#!/bin/sh
# Runs flakehunt on ipykernel. Run from the repo root: ./benchmarks/ipykernel/run.sh
# (extra flags go to flakehunt run). One suite run takes about 100s with no limit,
# and longer at half a CPU, so the per-trial timeout is raised from 5m to 15m.

# IMAGE picks a different build, e.g. IMAGE=flakehunt-ipykernel-fixed

./flakehunt run --image "${IMAGE:-flakehunt-ipykernel}" --timeout 15m "$@"
