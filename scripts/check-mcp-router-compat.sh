#!/usr/bin/env bash

# Checks the working tree's GraphQL schema against the DevProd MCP router's upstream main branch.
# Set ROUTER_DIR to check against the committed revision of a local router checkout instead.
set -o errexit
set -o nounset
set -o pipefail

if [ -n "${GOROOT:-}" ]; then
    export PATH="$GOROOT/bin:$PATH"
fi

evergreen_dir="$(git rev-parse --show-toplevel)"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/mcp-router-compat.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT

router_checkout="$scratch/devprod-mcp-router"
if [ -n "${ROUTER_DIR:-}" ]; then
    if [ ! -d "$ROUTER_DIR" ]; then
        echo "DevProd MCP router checkout not found at '$ROUTER_DIR'." >&2
        exit 1
    fi
    git clone --quiet --depth 1 --no-local -- "$ROUTER_DIR" "$router_checkout"
elif ! git clone --quiet --depth 1 --branch main -- \
    https://github.com/10gen/devprod-mcp-router.git "$router_checkout"; then
    echo "Set ROUTER_DIR to a local checkout of 10gen/devprod-mcp-router to run the check without cloning from GitHub." >&2
    exit 1
fi

# The router's genqlient.yaml reads the schema from a sibling Evergreen directory.
mkdir -p "$scratch/evergreen/graphql"
ln -s "$evergreen_dir/graphql/schema" "$scratch/evergreen/graphql/schema"

cd "$router_checkout"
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
