#!/usr/bin/env bash

# Checks that this checkout's GraphQL schema doesn't break or deprecate anything the DevProd MCP router uses. Set
# ROUTER_DIR to run it against a local router clone; this rewrites the router's generated client.
set -o errexit
set -o nounset
set -o pipefail

if [ -n "${GOROOT:-}" ]; then
    export PATH="$GOROOT/bin:$PATH"
fi

evergreen_dir="$(pwd)"
router_dir="${ROUTER_DIR:-$evergreen_dir/devprod-mcp-router}"

if [ ! -d "$router_dir" ]; then
    echo "DevProd MCP router checkout not found at '$router_dir'." >&2
    exit 1
fi

echo "Evergreen revision: $(git -C "$evergreen_dir" rev-parse HEAD)"
echo "DevProd MCP router revision: $(git -C "$router_dir" rev-parse HEAD)"

fail() {
    echo "" >&2
    echo "FAIL: $1" >&2
    echo "This change breaks or deprecates a GraphQL field, argument, input field, or enum value that the DevProd MCP" >&2
    echo "router uses. Coordinate with the router team so they stop using it before it is changed or deprecated." >&2
    echo "See DEVPROD-44587." >&2
    exit 1
}

cd "$router_dir"
bash scripts/check-evergreen-graphql.sh "$evergreen_dir/graphql/schema" -write ||
    fail "the router's GraphQL operations are not valid against this schema."
go build ./... || fail "the router does not build against the regenerated client."
go test ./backends/evergreen/... || fail "the router's Evergreen backend tests failed against the regenerated client."

echo "PASS: the DevProd MCP router is compatible with this schema."
