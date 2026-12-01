#!/bin/sh
# Runs flakehunt on kombu's Redis integration tests. Run from the repo root:
# ./benchmarks/kombu/run.sh (extra flags go to flakehunt run).
#
# Each trial gets its own Redis, and the tests find it through REDIS_HOST and
# REDIS_6379_TCP. A suite run takes about 3 minutes with nothing added, but
# every Redis command waits on the network, so latency slows it down a lot: at
# 150ms one run took 21 minutes. 10 and 50ms are closer to a slow CI runner
# and keep runs a reasonable length, so they replace the default 50 and 150.

# IMAGE picks a different build, e.g. IMAGE=flakehunt-kombu-fixed

./flakehunt run --image "${IMAGE:-flakehunt-kombu}" \
  --service-image redis:7-alpine \
  --service-port 6379 \
  --service-health "redis-cli ping" \
  --service-env 'REDIS_HOST={host}' \
  --service-env 'REDIS_6379_TCP={port}' \
  --latency-levels 0,10,50 \
  --timeout 30m \
  "$@"
