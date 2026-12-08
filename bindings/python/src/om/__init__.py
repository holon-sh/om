from __future__ import annotations

import asyncio
import json
import weakref
from collections.abc import Iterator, Mapping, Sequence
from dataclasses import dataclass
from typing import Any

from . import discover
from ._runtime import (
    AsyncHttpStream,
    AsyncMCPStream,
    AsyncStreamTransport,
    AsyncTransport,
    HttpRequest,
    HttpResponse,
    HttpStream,
    MCPStream,
    OMError,
    Runtime,
    StreamTransport,
    Transport,
    default_runtime,
    httpx_async_stream_transport,
    httpx_async_transport,
    httpx_stream_transport,
    httpx_transport,
)
from .discover import Offer

__all__ = [
    "APIKeyHeader",
    "AsyncHttpStream",
    "AsyncMCPStream",
    "AsyncStreamTransport",
    "AsyncTransport",
    "Authorization",
    "BearerToken",
    "Compiled",
    "Credential",
    "Document",
    "HttpRequest",
    "HttpResponse",
    "HttpStream",
    "Input",
    "MCPResponse",
    "MCPStream",
    "OMError",
    "Offer",
    "Omission",
    "Runtime",
    "StreamTransport",
    "ToolsPage",
    "Transport",
    "compile_graphql",
    "compile_openapi",
    "compile_openapi_async",
    "discover",
    "httpx_async_stream_transport",
    "httpx_async_transport",
    "httpx_stream_transport",
    "httpx_transport",
    "introspect",
    "introspect_async",
]

_EPHEMERAL_COMPILE_BYTES = 512 * 1024


@dataclass(frozen=True)
class Authorization:
    issuer: str
    scopes: tuple[str, ...] = ()


@dataclass(frozen=True)
class Input:
    name: str
    default: str | None = None
    choices: tuple[str, ...] | None = None
    authorization: Authorization | None = None

    @classmethod
    def _from_wire(cls, raw: dict[str, Any]) -> Input:
        auth = raw.get("authorization")
        choices = raw.get("choices")
        return cls(
            name=raw["name"],
            default=raw.get("default"),
            choices=tuple(choices) if choices is not None else None,
            authorization=Authorization(auth["issuer"], tuple(auth.get("scopes") or ()))
            if auth is not None
            else None,
        )


@dataclass(frozen=True)
class Omission:
    operation: str
    reason: str

    def __str__(self) -> str:
        return f"{self.operation}: {self.reason}"


@dataclass(frozen=True)
class BearerToken:
    def _to_wire(self) -> dict[str, str]:
        return {"kind": "bearer"}


@dataclass(frozen=True)
class APIKeyHeader:
    name: str

    def _to_wire(self) -> dict[str, str]:
        return {"kind": "apiKeyHeader", "name": self.name}


Credential = BearerToken | APIKeyHeader


@dataclass(frozen=True)
class ToolsPage:
    tools: list[dict[str, Any]]
    next_cursor: str | None = None
    cache_scope: str | None = None


@dataclass(frozen=True)
class MCPResponse:
    status: int
    headers: dict[str, list[str]]
    body: bytes


def _as_bytes(value: bytes | bytearray | str) -> bytes:
    return value.encode("utf-8") if isinstance(value, str) else bytes(value)


def _as_str(value: bytes | bytearray | str) -> str:
    return value if isinstance(value, str) else bytes(value).decode("utf-8")


def _pick_inputs(names: Sequence[str], inputs: Mapping[str, str] | None) -> dict[str, str]:
    if not inputs:
        return {}
    return {name: str(inputs[name]) for name in names if name in inputs}


def _om_inputs(inputs: Mapping[str, str] | None) -> dict[str, str]:
    if not inputs:
        return {}
    return {k: str(v) for k, v in inputs.items() if k.startswith("OM_")}


def _normalize_headers(headers: Mapping[str, str | Sequence[str]] | None) -> dict[str, list[str]]:
    if not headers:
        return {}
    return {k: [v] if isinstance(v, str) else [str(item) for item in v] for k, v in headers.items()}


def _close_handle(runtime: Runtime, handle: int) -> None:
    try:
        runtime.call({"op": "close_document", "document": handle})
    except Exception:
        pass


class Document:
    """An immutable compiled API model held in-process in the om WASM runtime."""

    def __init__(
        self,
        runtime: Runtime,
        handle: int,
        *,
        title: str,
        version: str,
        description: str,
        server: str,
        inputs: tuple[Input, ...],
    ) -> None:
        self._runtime = runtime
        self._handle = handle
        self.title = title
        self.version = version
        self.description = description
        self.server = server
        self.inputs = inputs
        self._finalizer = weakref.finalize(self, _close_handle, runtime, handle)

    @classmethod
    def _from_meta(cls, runtime: Runtime, meta: dict[str, Any]) -> Document:
        return cls(
            runtime,
            int(meta["document"]),
            title=meta.get("title", ""),
            version=meta.get("version", ""),
            description=meta.get("description", ""),
            server=meta.get("server", ""),
            inputs=tuple(Input._from_wire(i) for i in (meta.get("inputs") or ())),
        )

    @classmethod
    def from_json(
        cls,
        model: bytes | str | Mapping[str, Any],
        *,
        server: str | None = None,
        runtime: Runtime | None = None,
    ) -> Document:
        """Load a serialized Document JSON model, optionally overriding its server URL."""
        rt = runtime or default_runtime()
        payload: dict[str, Any] = {"op": "load_document"}
        if server is not None:
            payload["server"] = server
        raw = json.dumps(dict(model)).encode("utf-8") if isinstance(model, Mapping) else _as_bytes(model)
        return cls._from_meta(rt, rt.call(payload, body=raw))

    def close(self) -> None:
        self._finalizer()

    def __enter__(self) -> Document:
        return self

    def __exit__(self, *args: object) -> None:
        self.close()

    def to_json(self) -> bytes:
        _, body = self._runtime.call_frame({"op": "document_json", "document": self._handle})
        return body

    def tools(self, cursor: str = "") -> ToolsPage:
        payload: dict[str, Any] = {"op": "document_tools", "document": self._handle}
        if cursor:
            payload["cursor"] = cursor
        res = self._runtime.call(payload)
        return ToolsPage(
            tools=res.get("tools") or [],
            next_cursor=res.get("nextCursor") or None,
            cache_scope=res.get("cacheScope") or None,
        )

    def iter_tools(self) -> Iterator[dict[str, Any]]:
        """Yield every tool in the document across all pages."""
        cursor: str | None = ""
        while cursor is not None:
            page = self.tools(cursor)
            yield from page.tools
            cursor = page.next_cursor

    def tool(self, name: str) -> dict[str, Any] | None:
        res = self._runtime.call({"op": "document_tool", "document": self._handle, "name": name})
        return res.get("tool")

    def _call_payload(
        self,
        name: str,
        arguments: Mapping[str, Any] | None,
        inputs: Mapping[str, str] | None,
    ) -> dict[str, Any]:
        return {
            "op": "call_tool",
            "document": self._handle,
            "name": name,
            "arguments": dict(arguments) if arguments is not None else {},
            "inputs": _pick_inputs([i.name for i in self.inputs], inputs),
        }

    def call_tool(
        self,
        name: str,
        arguments: Mapping[str, Any] | None = None,
        *,
        inputs: Mapping[str, str] | None = None,
        transport: Transport | None = None,
    ) -> dict[str, Any]:
        return self._runtime.call(self._call_payload(name, arguments, inputs), transport=transport)

    async def call_tool_async(
        self,
        name: str,
        arguments: Mapping[str, Any] | None = None,
        *,
        inputs: Mapping[str, str] | None = None,
        transport: AsyncTransport | None = None,
    ) -> dict[str, Any]:
        return await self._runtime.call_async(
            self._call_payload(name, arguments, inputs), transport=transport
        )

    def _mcp_payload(
        self,
        method: str,
        path: str,
        headers: Mapping[str, str | Sequence[str]] | None,
        inputs: Mapping[str, str] | None,
        *,
        stream: bool = False,
        search: bool = False,
    ) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "op": "handle_mcp",
            "document": self._handle,
            "method": method,
            "path": path,
            "headers": _normalize_headers(headers),
            "inputs": _pick_inputs([i.name for i in self.inputs], inputs),
        }
        if stream:
            payload["stream"] = True
        if search:
            payload["search"] = True
        return payload

    @staticmethod
    def _parse_mcp(res: dict[str, Any], body: bytes) -> MCPResponse:
        return MCPResponse(status=int(res["status"]), headers=res.get("headers") or {}, body=body)

    def handle_mcp(
        self,
        method: str = "POST",
        *,
        path: str = "/mcp",
        headers: Mapping[str, str | Sequence[str]] | None = None,
        body: bytes = b"",
        inputs: Mapping[str, str] | None = None,
        search: bool = False,
        transport: Transport | None = None,
    ) -> MCPResponse:
        res, resp_body = self._runtime.call_frame(
            self._mcp_payload(method, path, headers, inputs, search=search),
            body=body,
            transport=transport,
        )
        return self._parse_mcp(res, resp_body)

    async def handle_mcp_async(
        self,
        method: str = "POST",
        *,
        path: str = "/mcp",
        headers: Mapping[str, str | Sequence[str]] | None = None,
        body: bytes = b"",
        inputs: Mapping[str, str] | None = None,
        search: bool = False,
        transport: AsyncTransport | None = None,
    ) -> MCPResponse:
        res, resp_body = await self._runtime.call_frame_async(
            self._mcp_payload(method, path, headers, inputs, search=search),
            body=body,
            transport=transport,
        )
        return self._parse_mcp(res, resp_body)

    def handle_mcp_stream(
        self,
        method: str = "POST",
        *,
        path: str = "/mcp",
        headers: Mapping[str, str | Sequence[str]] | None = None,
        body: bytes = b"",
        inputs: Mapping[str, str] | None = None,
        search: bool = False,
        transport: StreamTransport | None = None,
    ) -> MCPStream:
        return self._runtime.stream(
            self._mcp_payload(method, path, headers, inputs, stream=True, search=search),
            body=body,
            transport=transport,
        )

    async def handle_mcp_stream_async(
        self,
        method: str = "POST",
        *,
        path: str = "/mcp",
        headers: Mapping[str, str | Sequence[str]] | None = None,
        body: bytes = b"",
        inputs: Mapping[str, str] | None = None,
        search: bool = False,
        transport: AsyncStreamTransport | None = None,
    ) -> AsyncMCPStream:
        return await self._runtime.stream_async(
            self._mcp_payload(method, path, headers, inputs, stream=True, search=search),
            body=body,
            transport=transport,
        )


@dataclass(frozen=True)
class Compiled:
    document: Document
    omitted: list[Omission]


def _compile_openapi_payload(location: str | None, *, fetch: bool) -> dict[str, Any]:
    payload: dict[str, Any] = {"op": "compile_openapi"}
    if location is not None:
        payload["location"] = location
    if fetch:
        payload["fetch"] = True
    return payload


def _parse_omissions(res: dict[str, Any]) -> list[Omission]:
    return [Omission(o["operation"], o["reason"]) for o in (res.get("omitted") or ())]


def _parse_compiled(rt: Runtime, res: dict[str, Any]) -> Compiled:
    return Compiled(document=Document._from_meta(rt, res), omitted=_parse_omissions(res))


def compile_openapi(
    data: bytes | bytearray | str,
    *,
    location: str | None = None,
    transport: Transport | None = None,
    runtime: Runtime | None = None,
) -> Compiled:
    raw = _as_bytes(data)
    rt = runtime or default_runtime()
    payload = _compile_openapi_payload(location, fetch=transport is not None)
    if runtime is None and len(raw) >= _EPHEMERAL_COMPILE_BYTES:
        tmp = rt.spawn()
        res = tmp.call(payload, body=raw, transport=transport)
        _, model = tmp.call_frame({"op": "document_json", "document": int(res["document"])})
        return Compiled(document=Document.from_json(model, runtime=rt), omitted=_parse_omissions(res))
    return _parse_compiled(rt, rt.call(payload, body=raw, transport=transport))


async def compile_openapi_async(
    data: bytes | bytearray | str,
    *,
    location: str | None = None,
    transport: AsyncTransport | None = None,
    runtime: Runtime | None = None,
) -> Compiled:
    raw = _as_bytes(data)
    rt = runtime or default_runtime()
    payload = _compile_openapi_payload(location, fetch=transport is not None)
    if runtime is None and len(raw) >= _EPHEMERAL_COMPILE_BYTES:
        tmp = await asyncio.to_thread(rt.spawn)
        res = await tmp.call_async(payload, body=raw, transport=transport)
        _, model = await tmp.call_frame_async({"op": "document_json", "document": int(res["document"])})
        meta = await rt.call_async({"op": "load_document"}, body=model)
        return Compiled(document=Document._from_meta(rt, meta), omitted=_parse_omissions(res))
    return _parse_compiled(rt, await rt.call_async(payload, body=raw, transport=transport))


def compile_graphql(
    endpoint: str,
    schema: bytes | bytearray | str,
    operations: Mapping[str, bytes | bytearray | str],
    *,
    credential: Credential | None = None,
    runtime: Runtime | None = None,
) -> Compiled:
    rt = runtime or default_runtime()
    payload: dict[str, Any] = {
        "op": "compile_graphql",
        "endpoint": endpoint,
        "operations": {name: _as_str(doc) for name, doc in operations.items()},
    }
    if credential is not None:
        payload["credential"] = credential._to_wire()
    return _parse_compiled(rt, rt.call(payload, body=_as_bytes(schema)))


def _introspect_payload(
    endpoint: str,
    credential: Credential | None,
    inputs: Mapping[str, str] | None,
) -> dict[str, Any]:
    payload: dict[str, Any] = {"op": "introspect", "endpoint": endpoint, "inputs": _om_inputs(inputs)}
    if credential is not None:
        payload["credential"] = credential._to_wire()
    return payload


def introspect(
    endpoint: str,
    *,
    credential: Credential | None = None,
    inputs: Mapping[str, str] | None = None,
    transport: Transport | None = None,
    runtime: Runtime | None = None,
) -> bytes:
    rt = runtime or default_runtime()
    _, body = rt.call_frame(_introspect_payload(endpoint, credential, inputs), transport=transport)
    return body


async def introspect_async(
    endpoint: str,
    *,
    credential: Credential | None = None,
    inputs: Mapping[str, str] | None = None,
    transport: AsyncTransport | None = None,
    runtime: Runtime | None = None,
) -> bytes:
    rt = runtime or default_runtime()
    _, body = await rt.call_frame_async(_introspect_payload(endpoint, credential, inputs), transport=transport)
    return body
