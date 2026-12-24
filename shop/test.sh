#!/usr/bin/env bash
# Runs inside the Go container of "make test".
set -euo pipefail
cd "$(dirname "$0")"

unformatted=$(gofmt -l . ../load/crowd)
[[ -z $unformatted ]] || { echo "not formatted: $unformatted" >&2; exit 1; }
go vet ./...

ready=
for _ in {1..60}; do
  if (exec 3<>/dev/tcp/ticket-platform-test-db/5432) 2>/dev/null; then ready=1; break; fi
  sleep 1
done
[[ $ready ]] || { echo "the test database did not start" >&2; exit 1; }

go test -race -count=1 ./...
echo "Share of seats that bots got:"
go test -count=1 -v -run TestBots . | grep "% of the seats"

cd ../load/crowd
go vet .
