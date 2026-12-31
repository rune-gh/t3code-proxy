#!/bin/sh
# Start the hub with Docker Compose from any working directory.
set -eu

if [ "$#" -ne 0 ]; then
  echo "Usage: sh scripts/docker-build.sh" >&2
  exit 1
fi

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

printf '1) Run the published image\n2) Build from source and run\nEnter choice [1-2]: '
read -r choice
case "$choice" in
  1)
    docker compose up -d --remove-orphans --no-build
    ;;
  2)
    # Compose reads the exported build arguments from the environment.
    # shellcheck source=scripts/buildinfo.sh
    . "$root/scripts/buildinfo.sh"
    export T3CODE_PROXY_IMAGE="t3code-proxy:local"
    docker compose build
    docker compose up -d --remove-orphans --pull never
    ;;
  *)
    echo "Invalid choice. Enter 1 or 2." >&2
    exit 1
    ;;
esac
echo "Run 'docker compose logs -f' from the repository root to see the logs."
