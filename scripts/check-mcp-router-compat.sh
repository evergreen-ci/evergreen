#!/usr/bin/env bash

# Checks the working tree's GraphQL schema against a local DevProd MCP router checkout.
# Set ROUTER_DIR if the router isn't checked out next to Evergreen.
set -o errexit
set -o nounset
set -o pipefail

if [ -n "${GOROOT:-}" ]; then
    export PATH="$GOROOT/bin:$PATH"
fi

evergreen_dir="$(git rev-parse --show-toplevel)"
router_dir="${ROUTER_DIR:-$evergreen_dir/../devprod-mcp-router}"

if [ ! -d "$router_dir" ]; then
    echo "DevProd MCP router checkout not found at '$router_dir'." >&2
    echo "Set ROUTER_DIR to a local checkout of 10gen/devprod-mcp-router." >&2
    exit 1
fi

scratch="$(mktemp -d "${TMPDIR:-/tmp}/mcp-router-compat.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT
git clone --quiet --depth 1 --no-local -- "$router_dir" "$scratch/devprod-mcp-router"

# The router's genqlient.yaml reads the schema from a sibling Evergreen directory.
mkdir -p "$scratch/evergreen/graphql"
ln -s "$evergreen_dir/graphql/schema" "$scratch/evergreen/graphql/schema"

cd "$scratch/devprod-mcp-router"
echo "Evergreen revision: $(git -C "$evergreen_dir" rev-parse HEAD)"
echo "DevProd MCP router revision: $(git rev-parse HEAD)"

fail() {
    echo "" >&2
    echo "FAIL: $1" >&2
    echo "If the schema is incompatible, keep the existing API with @deprecated or coordinate the change with the" >&2
    echo "DevProd MCP router team." >&2
    echo "See DEVPROD-44587." >&2
    exit 1
}

# The router's own checker adds a rule against deprecated references. Use standard validation here.
go run github.com/Khan/genqlient || fail "the router's GraphQL client could not be regenerated."
go build ./... || fail "the router does not build against the regenerated client."
go test ./backends/evergreen/... || fail "the router's Evergreen backend tests failed against the regenerated client."

echo "PASS: the DevProd MCP router is compatible with this schema."
