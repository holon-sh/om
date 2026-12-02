"""Serves the document at $BENCH_SPEC with FastMCP on the port given, for bench/run.sh."""

import json
import os
import sys

import httpx2
from fastmcp import FastMCP

api = httpx2.AsyncClient(base_url=os.environ["BENCH_API"], verify=os.environ["SSL_CERT_FILE"], auth=("u", "p"))
with open(os.environ["BENCH_SPEC"]) as document:
    server = FastMCP.from_openapi(openapi_spec=json.load(document), client=api, name="bench")
server.run(transport="http", host="127.0.0.1", port=int(sys.argv[1]), show_banner=False)
