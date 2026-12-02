#!/bin/sh
# Measures om and other MCP servers of OpenAPI documents on Stripe's API, and redraws the chart in the README.
# It needs go, node, npm and uv, and installs the other servers under $BENCH_WORK.
#
#   bench/run.sh [runs]
set -eu
cd "$(dirname "$0")/.."
work=${BENCH_WORK:-${TMPDIR:-/tmp}/om-bench}
mkdir -p "$work"

[ -f "$work/stripe.json" ] || curl -fsSL -o "$work/stripe.json" \
	https://raw.githubusercontent.com/stripe/openapi/636b54c4a1a214229659b4244caff49a31d2cb4b/openapi/spec3.json
[ -d "$work/node_modules" ] || npm install --silent --prefix "$work" @ivotoby/openapi-mcp-server@1.18.0
for package in fastmcp==4.2.6 mcp-openapi-proxy==0.4.0 awslabs.openapi-mcp-server==1.1.9; do
	[ -d "$work/${package%%=*}" ] || {
		uv venv -q -p 3.12 "$work/${package%%=*}"
		uv pip install -q -p "$work/${package%%=*}" "$package"
	}
done
printf '{"Replace": {"%s/cmd/om/trust.go": "%s/bench/trust.go.txt"}}' "$PWD" "$PWD" >"$work/overlay.json"
go build -overlay "$work/overlay.json" -o "$work/om" ./cmd/om
go build -o "$work/bench" ./bench

# measure <name> <endpoint> <tool> <command> [flag]
measure() {
	"$work/bench" -name "$1" -url "$2" -tool "$3" -cmd "$4" ${5:-} -log "$work/server.log" -spec "$work/stripe.json" \
		-args '{"customer":"cus_1"}' -body '{"id":"cus_1","object":"customer","created":1700000000,"livemode":false}'
}
export OM_BASICAUTH_USERNAME=u OM_BASICAUTH_PASSWORD=p
for _ in $(seq "${1:-3}"); do
	measure holon-sh/om http://127.0.0.1:4101/mcp GetCustomersCustomer \
		"PORT=4101 $work/om serve -search=false \$BENCH_SPEC" -current
	measure ivo-toby/mcp-openapi-server stdio GetCustomersCustomer \
		"node $work/node_modules/@ivotoby/openapi-mcp-server/bin/mcp-server.js -t stdio -u \$BENCH_API -s \$BENCH_SPEC"
	measure PrefectHQ/fastmcp http://127.0.0.1:4102/mcp GetCustomersCustomer \
		"$work/fastmcp/bin/python bench/serve_fastmcp.py 4102"
	measure matthewhand/mcp-openapi-proxy stdio get_v1_customers_by_customer \
		"OPENAPI_SPEC_URL=file://\$BENCH_SPEC SERVER_URL_OVERRIDE=\$BENCH_API $work/mcp-openapi-proxy/bin/mcp-openapi-proxy"
	measure awslabs/mcp stdio GetCustomersCustomer \
		"$work/awslabs.openapi-mcp-server/bin/awslabs.openapi-mcp-server --spec-path \$BENCH_SPEC --api-url \$BENCH_API --log-level ERROR --allow-private-networks --allowed-spec-dirs \$(dirname \$BENCH_SPEC)"
done | tee "$work/results.tsv"
go run ./bench/chart <"$work/results.tsv"
