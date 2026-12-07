#!/usr/bin/env bash

# This script checks that Evergreen's GraphQL schema still works for the DevProd MCP router (10gen/devprod-mcp-router).
# It regenerates the router's GraphQL client from this checkout's schema, then builds the router and runs its Evergreen
# backend tests. It fails if the schema removes, changes, or deprecates anything the router's operations use.
#
# Run it from the root of the Evergreen checkout. In CI, the router is cloned as the devprod-mcp-router module. To run it
# locally against another clone, set ROUTER_DIR. The router's generated client is rewritten in place, so discard that
# change afterwards (git -C "$ROUTER_DIR" checkout .).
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
