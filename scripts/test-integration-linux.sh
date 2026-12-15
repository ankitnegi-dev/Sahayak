#!/bin/sh
# Run the integration suite in a Linux container, like CI does.
#
# Linux is the deployment target. A Windows-only pass is not parity: ffmpeg,
# path errors and file permissions behave differently on Linux. This script
# uses the same Go image, database 15 and container command as CI.
set -eu

repo=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$repo"

image=parentbot-linux-test:local
db_url=${TEST_DATABASE_URL:-postgres://parentbot:parentbot@host.docker.internal:5432/parentbot_test?sslmode=disable}
redis_url=${TEST_REDIS_URL:-redis://host.docker.internal:6379/15}

db_name=$(printf '%s' "$db_url" | sed -E 's#^[^:]+://[^/]+/([^?]+).*#\1#')
case "$db_name" in
*_test) ;;
*)
	echo "refusing to run: TEST_DATABASE_URL must name a database ending in _test (got '$db_name')" >&2
	exit 2
	;;
esac

docker compose up -d --wait

exists=$(docker compose exec -T postgres psql -U parentbot -d postgres -tAc \
	"SELECT 1 FROM pg_database WHERE datname = '$db_name'")
case "$exists" in
*1*) ;;
*) docker compose exec -T postgres createdb -U parentbot "$db_name" ;;
esac

docker build -t "$image" -f scripts/linux-test.Dockerfile .

docker run --rm \
	-v "$repo:/src" \
	-v parentbot-gomod:/go/pkg/mod \
	-v parentbot-gocache:/root/.cache/go-build \
	-w /src \
	-e "TEST_DATABASE_URL=$db_url" \
	-e "TEST_REDIS_URL=$redis_url" \
	"$image" \
	sh -c "ffmpeg -version >/dev/null && goose -dir migrations postgres '$db_url' up && go test -count=1 -tags integration -race -p 1 -timeout 600s ./..."
