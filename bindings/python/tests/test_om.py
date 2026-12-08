import asyncio
import json
import struct
import threading
import time
from collections.abc import AsyncIterator, Iterator
from pathlib import Path
from types import SimpleNamespace

import pytest
from wasmtime import Caller, FuncType, Linker, ValType

import om
from om import (
    AsyncHttpStream,
    BearerToken,
    Document,
    HttpRequest,
    HttpResponse,
    HttpStream,
    OMError,
    Runtime,
    discover,
    httpx_async_stream_transport,
    httpx_async_transport,
    httpx_stream_transport,
    httpx_transport,
)

ROOT = Path(__file__).resolve().parents[3]
WIDGETS_YAML = (ROOT / "testdata" / "widgets.yaml").read_bytes()


def test_openapi_compile_roundtrip_and_call() -> None:
    seen: list[HttpRequest] = []

    def mock_transport(req: HttpRequest) -> HttpResponse:
        seen.append(req)
        return HttpResponse(200, {"Content-Type": ["application/json"]}, b'"widget-ok"')

    with om.compile_openapi(WIDGETS_YAML).document as doc:
        model = doc.to_json()

    with Document.from_json(model, server="https://override.example.test/api") as doc:
        assert doc.title == "Widgets"
        assert doc.server == "https://override.example.test/api"
        assert "_constructor" in [t["name"] for t in doc.tools().tools]
        assert [t["name"] for t in doc.iter_tools()] == [t["name"] for t in doc.tools().tools]
        assert doc.tool("_constructor") is not None
        assert doc.tool("missing") is None

        with pytest.raises(OMError) as exc:
            doc.tools(cursor="bad")
        assert exc.value.code == -32602

        result = doc.call_tool(
            "_constructor",
            {"id": "a/b"},
            inputs={"OM_WIDGET_KEY": "secret"},
            transport=mock_transport,
        )
        assert not result.get("isError")
        assert result["content"] == [{"type": "text", "text": '"widget-ok"'}]
        assert seen[0].url == "https://override.example.test/api/widgets/a%2Fb"
        assert seen[0].headers["X-Widget-Key"] == ["secret"]

        def timeout_transport(_: HttpRequest) -> HttpResponse:
            raise TimeoutError("timed out")

        timed_out = doc.call_tool(
            "_constructor",
            {"id": "abc"},
            inputs={"OM_WIDGET_KEY": "secret"},
            transport=timeout_transport,
        )
        assert timed_out["isError"] is True


def test_call_tool_async_and_handle_mcp_async() -> None:
    async def run() -> None:
        async def mock_async(_: HttpRequest) -> HttpResponse:
            return HttpResponse(200, {"Content-Type": ["application/json"]}, b'"async-ok"')

        with om.compile_openapi(WIDGETS_YAML).document as doc:
            result = await doc.call_tool_async(
                "_constructor", {"id": "abc"}, inputs={"OM_WIDGET_KEY": "secret"}, transport=mock_async
            )
            assert not result.get("isError")
            assert result["content"] == [{"type": "text", "text": '"async-ok"'}]

            body = json.dumps(
                {
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "tools/call",
                    "params": {
                        "_meta": {
                            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
                            "io.modelcontextprotocol/clientCapabilities": {},
                        },
                        "name": "_constructor",
                        "arguments": {"id": "abc"},
                    },
                }
            ).encode()
            resp = await doc.handle_mcp_async(
                "POST",
                headers={
                    "Content-Type": "application/json",
                    "Accept": "application/json, text/event-stream",
                    "MCP-Protocol-Version": "2026-07-28",
                    "Mcp-Method": "tools/call",
                    "Mcp-Name": "_constructor",
                },
                body=body,
                inputs={"OM_WIDGET_KEY": "secret"},
                transport=mock_async,
            )
            assert resp.status == 200
            assert json.loads(resp.body)["result"]["content"] == [{"type": "text", "text": '"async-ok"'}]

    asyncio.run(run())


def test_graphql_introspect_compile_and_call() -> None:
    schema_payload = json.dumps(
        {
            "data": {
                "__schema": {
                    "queryType": {"name": "Query"},
                    "types": [
                        {
                            "kind": "OBJECT",
                            "name": "Query",
                            "fields": [{"name": "hello", "args": [], "type": {"kind": "SCALAR", "name": "String"}}],
                        },
                        {"kind": "SCALAR", "name": "String"},
                    ],
                }
            }
        }
    ).encode()

    def mock_graphql(req: HttpRequest) -> HttpResponse:
        assert req.headers["Authorization"] == ["Bearer tok"]
        body = (req.body or b"").decode()
        if "IntrospectionFields" in body:
            return HttpResponse(200, {"Content-Type": ["application/json"]}, b'{"data":{"__schema":{"types":[]}}}')
        if "IntrospectionQuery" in body:
            return HttpResponse(200, {"Content-Type": ["application/json"]}, schema_payload)
        return HttpResponse(200, {"Content-Type": ["application/json"]}, b'{"data":{"hello":"hi"}}')

    schema = om.introspect(
        "https://api.example.test/graphql",
        credential=BearerToken(),
        inputs={"OM_TOKEN": "tok"},
        transport=mock_graphql,
    )
    compiled = om.compile_graphql(
        "https://api.example.test/graphql",
        schema,
        {"hello.graphql": "query Hello { hello }"},
        credential=BearerToken(),
    )
    with compiled.document as doc:
        result = doc.call_tool("Hello", inputs={"OM_TOKEN": "tok"}, transport=mock_graphql)
        assert not result.get("isError")
        assert result["structuredContent"] == {"data": {"hello": "hi"}}


def test_discover_sync_and_async() -> None:
    def mock_discovery(req: HttpRequest) -> HttpResponse:
        if req.url == "https://api.example.test":
            return HttpResponse(200, {"Link": ['</openapi.yaml>; rel="service-desc"']}, b"")
        if req.url == "https://api.example.test/openapi.yaml":
            return HttpResponse(200, {"Content-Type": ["application/openapi+yaml"]}, WIDGETS_YAML)
        return HttpResponse(404, {})

    found = discover.offers("https://api.example.test", transport=mock_discovery)
    assert [o.url for o in found] == ["https://api.example.test/openapi.yaml"]
    expected = (WIDGETS_YAML, "https://api.example.test/openapi.yaml")
    assert discover.get(found[0].url, transport=mock_discovery) == expected

    async def run_async() -> None:
        async def async_mock(req: HttpRequest) -> HttpResponse:
            return mock_discovery(req)

        assert await discover.offers_async("https://api.example.test", transport=async_mock) == found
        assert await discover.get_async(found[0].url, transport=async_mock) == expected

    asyncio.run(run_async())


def test_compile_openapi_external_ref_transport() -> None:
    spec = (
        'openapi: "3.1.0"\ninfo: {title: Pets, version: "1.0"}\nservers: [{url: "https://api.example.test"}]\n'
        'paths:\n  /pets/{id}:\n    get:\n      operationId: getPet\n'
        '      parameters: [{$ref: "https://api.example.test/schemas/params.yaml#/id"}]\n'
        '      responses: {"200": {description: ok, content: {application/json: {schema: {type: string}}}}}\n'
    )
    external_params = b"id: {name: id, in: path, required: true, schema: {type: integer}}\n"
    seen: list[str] = []

    def mock_transport(req: HttpRequest) -> HttpResponse:
        seen.append(req.url)
        if req.url == "https://api.example.test/schemas/params.yaml":
            return HttpResponse(200, {"Content-Type": ["application/yaml"]}, external_params)
        return HttpResponse(404, {})

    with pytest.raises(OMError):
        om.compile_openapi(spec)

    with om.compile_openapi(spec, transport=mock_transport).document as doc:
        tool = doc.tool("getPet")
        assert tool is not None
        assert tool["inputSchema"]["properties"]["id"]["type"] == "integer"

    async def run_async() -> None:
        async def async_transport(req: HttpRequest) -> HttpResponse:
            return mock_transport(req)

        with (await om.compile_openapi_async(spec, transport=async_transport)).document as doc:
            assert doc.tool("getPet") is not None

    asyncio.run(run_async())
    assert seen == ["https://api.example.test/schemas/params.yaml"] * 2


def test_runtime_disk_cache_reuse_and_fallback(tmp_path: Path) -> None:
    cache_dir = tmp_path / "cache"
    blocker = tmp_path / "not-a-dir"
    blocker.write_bytes(b"x")

    for cfg in (cache_dir, cache_dir, False, blocker):
        rt = Runtime(cache_dir=cfg)
        with om.compile_openapi(WIDGETS_YAML, runtime=rt).document as doc:
            assert doc.title == "Widgets"
        with om.compile_openapi(WIDGETS_YAML, runtime=rt.spawn()).document as doc:
            assert doc.title == "Widgets"


def test_httpx_transport_adapters() -> None:
    calls: list[tuple[str, str, list[tuple[str, str]], bytes | None, bool]] = []
    closed_count = 0

    class FakeResp:
        status_code = 200
        content = b"ok"
        extensions: dict[str, object] = {}

        class headers:
            @staticmethod
            def multi_items() -> list[tuple[str, str]]:
                return [("Set-Cookie", "a=1"), ("Set-Cookie", "b=2")]

        def iter_bytes(self) -> Iterator[bytes]:
            yield from (b"c1", b"c2")

        async def aiter_bytes(self) -> AsyncIterator[bytes]:
            for c in (b"a1", b"a2"):
                yield c

        def close(self) -> None:
            nonlocal closed_count
            closed_count += 1

        async def aclose(self) -> None:
            self.close()

    class FakeClient:
        def build_request(self, m: str, u: str, *, headers: list[tuple[str, str]], content: bytes | None) -> SimpleNamespace:
            return SimpleNamespace(method=m.upper(), url=u, headers=headers, content=content)

        def send(self, r: SimpleNamespace, *, stream: bool, follow_redirects: bool) -> FakeResp:
            calls.append((r.method, r.url, r.headers, r.content, follow_redirects))
            return FakeResp()

    class FakeAsyncClient(FakeClient):
        async def send(self, r: SimpleNamespace, *, stream: bool, follow_redirects: bool) -> FakeResp:
            return super().send(r, stream=stream, follow_redirects=follow_redirects)

    req = HttpRequest("copy", "https://api.example.test/x", {"X-Tag": ["one", "two"]}, b"payload")
    resp = httpx_transport(FakeClient())(req)
    assert resp == HttpResponse(200, {"Set-Cookie": ["a=1", "b=2"]}, b"ok")

    stream = httpx_stream_transport(FakeClient())(req)
    assert list(stream.chunks) == [b"c1", b"c2"]
    stream.close()

    async def run_async() -> None:
        assert await httpx_async_transport(FakeAsyncClient())(req) == resp
        astream = await httpx_async_stream_transport(FakeAsyncClient())(req)
        assert [c async for c in astream.chunks] == [b"a1", b"a2"]
        await astream.aclose()

    asyncio.run(run_async())
    expected_call = ("copy", "https://api.example.test/x", [("X-Tag", "one"), ("X-Tag", "two")], b"payload", False)
    assert calls == [expected_call] * 4
    assert closed_count == 2


EVENTS_SPEC = (
    '{"openapi":"3.2.0","info":{"title":"Events","version":"1"},"servers":[{"url":"https://events.example.test"}],'
    '"paths":{"/ping":{"get":{"operationId":"ping","responses":{"200":{"description":"ok"}}}},'
    '"/updates":{"get":{"operationId":"updates","responses":{"200":{"description":"stream","content":'
    '{"text/event-stream":{"itemSchema":{"type":"object","properties":{"data":{"contentMediaType":"application/json","contentSchema":{"type":"object"}}}}}}}}}}}}'
)


def events_request(method: str, params: bytes = b"") -> tuple[dict[str, str], bytes]:
    headers = {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        "MCP-Protocol-Version": "2026-07-28",
        "Mcp-Method": method,
        "Mcp-Name": "updates",
    }
    body = (
        b'{"jsonrpc":"2.0","id":1,"method":"' + method.encode() + b'","params":{"_meta":'
        b'{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},'
        b'"name":"updates","arguments":{}' + params + b"}}"
    )
    return headers, body


def test_handle_mcp_stream_sse_sync_and_async(monkeypatch: pytest.MonkeyPatch) -> None:
    sse_spec = EVENTS_SPEC
    req_headers, req_body = events_request("events/stream")

    skew = 0

    def clock_time_get(caller: Caller, clock: int, _precision: int, out: int) -> int:
        now = time.time_ns() if clock == 0 else time.monotonic_ns()
        caller["memory"].write(caller, struct.pack("<Q", now + skew), out)
        return 0

    define_wasi = Linker.define_wasi

    def define_wasi_with_fake_clock(linker: Linker) -> None:
        define_wasi(linker)
        linker.allow_shadowing = True
        i32 = ValType.i32()
        clock_type = FuncType([i32, ValType.i64(), i32], [i32])
        linker.define_func("wasi_snapshot_preview1", "clock_time_get", clock_type, clock_time_get, access_caller=True)

    def quiet(heard: threading.Event) -> None:
        nonlocal skew
        for _ in range(500):
            if heard.wait(0.01):
                return
            skew += 60_000_000_000
        pytest.fail("no heartbeat while the upstream was quiet")

    heartbeat = b"notifications/events/heartbeat"
    monkeypatch.setattr(Linker, "define_wasi", define_wasi_with_fake_clock)
    with om.compile_openapi(sse_spec, runtime=Runtime()).document as doc:
        heard, closed = threading.Event(), threading.Event()

        def sync_stream_transport(req: HttpRequest) -> HttpStream:
            assert req.stream is True

            def gen() -> Iterator[bytes]:
                yield b'id: 1\ndata: {"v":"ev1"}\n\n'
                quiet(heard)
                yield b'id: 2\ndata: {"v":"ev2"}\n\n'
                closed.wait()

            return HttpStream(200, {"Content-Type": ["text/event-stream"]}, gen(), closed.set)

        seen_sync = b""
        with doc.handle_mcp_stream("POST", headers=req_headers, body=req_body, transport=sync_stream_transport) as stream:
            for chunk in stream:
                seen_sync += chunk
                if heartbeat in chunk:
                    heard.set()
                if b"ev2" in chunk:
                    break
        assert b"ev2" in seen_sync
        assert closed.is_set()

        async def run_async() -> None:
            aclosed = False
            heard = threading.Event()

            async def async_stream_transport(_: HttpRequest) -> AsyncHttpStream:
                async def agen() -> AsyncIterator[bytes]:
                    yield b'id: 7\ndata: {"v":"ev7"}\n\n'
                    await asyncio.to_thread(quiet, heard)
                    yield b'id: 8\ndata: {"v":"ev8"}\n\n'

                async def aclose() -> None:
                    nonlocal aclosed
                    aclosed = True

                return AsyncHttpStream(200, {"Content-Type": ["text/event-stream"]}, agen(), aclose)

            chunks = b""
            async with await doc.handle_mcp_stream_async(
                "POST", headers=req_headers, body=req_body, transport=async_stream_transport
            ) as stream:
                async for chunk in stream:
                    chunks += chunk
                    if heartbeat in chunk:
                        heard.set()
            assert aclosed is True
            assert b"ev8" in chunks
            assert b'"resultType":"complete"' in chunks

        asyncio.run(run_async())


def test_handle_mcp_stream_poll() -> None:
    headers, body = events_request("events/poll", b',"cursor":"1000:0"')
    with om.compile_openapi(EVENTS_SPEC, runtime=Runtime()).document as doc:
        with pytest.raises(OMError, match="events/poll requires stream: true"):
            doc.handle_mcp("POST", headers=headers, body=body)

        closed = threading.Event()

        def quiet_transport(req: HttpRequest) -> HttpStream:
            assert req.stream is True and req.headers["Last-Event-Id"] == ["0"]

            def gen() -> Iterator[bytes]:
                yield b'id: 1\ndata: {"v":"ev1"}\n\n'
                closed.wait()

            return HttpStream(200, {"Content-Type": ["text/event-stream"]}, gen(), closed.set)

        with doc.handle_mcp_stream("POST", headers=headers, body=body, transport=quiet_transport) as stream:
            result = json.loads(b"".join(stream))["result"]
            assert stream.status == 200
        assert [event["data"] for event in result["events"]] == [{"data": '{"v":"ev1"}', "id": "1"}]
        assert result["cursor"].endswith(":1") and result["hasMore"] is False
        assert closed.is_set()
