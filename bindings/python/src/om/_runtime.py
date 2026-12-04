from __future__ import annotations

import asyncio
import base64
import hashlib
import importlib.metadata
import json
import os
import platform
import sys
import tempfile
import threading
import urllib.error
import urllib.request
from collections.abc import AsyncIterator, Awaitable, Callable, Iterable, Iterator
from contextlib import AbstractAsyncContextManager, AbstractContextManager
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Literal, Protocol

from wasmtime import Engine, Linker, Module, Store, WasiConfig, WasmtimeError

_BUNDLED_WASM = Path(__file__).with_name("_om.wasm")


class OMError(Exception):
    """Error returned by the om core library."""

    def __init__(self, message: str, *, code: int | None = None) -> None:
        super().__init__(message)
        self.code = code


async def _noop_aclose() -> None:
    pass


@dataclass(frozen=True)
class HttpRequest:
    method: str
    url: str
    headers: dict[str, list[str]]
    body: bytes | None = None
    stream: bool = False


@dataclass(frozen=True)
class HttpResponse:
    status: int
    headers: dict[str, list[str]]
    body: bytes = b""


@dataclass
class HttpStream:
    status: int
    headers: dict[str, list[str]]
    chunks: Iterator[bytes]
    close: Callable[[], None] = lambda: None


@dataclass
class AsyncHttpStream:
    status: int
    headers: dict[str, list[str]]
    chunks: AsyncIterator[bytes]
    aclose: Callable[[], Awaitable[None]] = _noop_aclose


class Transport(Protocol):
    """Synchronous HTTP transport. Must not follow redirects automatically."""

    def __call__(self, request: HttpRequest) -> HttpResponse: ...


class AsyncTransport(Protocol):
    """Asynchronous HTTP transport. Must not follow redirects automatically."""

    def __call__(self, request: HttpRequest) -> Awaitable[HttpResponse]: ...


class StreamTransport(Protocol):
    """Synchronous streaming HTTP transport. Must not follow redirects automatically."""

    def __call__(self, request: HttpRequest) -> HttpStream: ...


class AsyncStreamTransport(Protocol):
    """Asynchronous streaming HTTP transport. Must not follow redirects automatically."""

    def __call__(self, request: HttpRequest) -> Awaitable[AsyncHttpStream]: ...


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req: Any, fp: Any, code: int, msg: str, headers: Any, newurl: str) -> None:
        return None


_OPENER = urllib.request.build_opener(_NoRedirect())


def _headers_from_pairs(pairs: Iterable[tuple[str, str]]) -> dict[str, list[str]]:
    out: dict[str, list[str]] = {}
    for k, v in pairs:
        out.setdefault(k, []).append(v)
    return out


def _headers_dict(msg: Any) -> dict[str, list[str]]:
    return _headers_from_pairs(msg.items()) if msg is not None else {}


def _urllib_request(request: HttpRequest) -> urllib.request.Request:
    req = urllib.request.Request(url=request.url, data=request.body, method=request.method)
    for k, vs in request.headers.items():
        for v in vs:
            req.add_header(k, v)
    return req


def _read_http_error(err: urllib.error.HTTPError) -> tuple[int, dict[str, list[str]], bytes]:
    try:
        body = err.read()
    finally:
        err.close()
    return err.code, _headers_dict(err.headers), body


def urllib_transport(request: HttpRequest, *, timeout: float = 30.0) -> HttpResponse:
    """Default synchronous HTTP transport backed by stdlib urllib (redirects disabled)."""
    try:
        with _OPENER.open(_urllib_request(request), timeout=timeout) as resp:
            return HttpResponse(resp.status, _headers_dict(resp.headers), resp.read())
    except urllib.error.HTTPError as err:
        return HttpResponse(*_read_http_error(err))


async def default_async_transport(request: HttpRequest) -> HttpResponse:
    return await asyncio.to_thread(urllib_transport, request)


def urllib_stream_transport(request: HttpRequest, *, timeout: float | None = None) -> HttpStream:
    """Default synchronous streaming HTTP transport backed by stdlib urllib (redirects disabled)."""
    req = _urllib_request(request)
    open_timeout = timeout if timeout is not None else (None if request.stream else 30.0)
    try:
        resp = _OPENER.open(req, timeout=open_timeout) if open_timeout is not None else _OPENER.open(req)
    except urllib.error.HTTPError as err:
        status, headers, body = _read_http_error(err)
        return HttpStream(status, headers, iter((body,) if body else ()))

    def chunks() -> Iterator[bytes]:
        read = getattr(resp, "read1", resp.read)
        while data := read(8192):
            yield data

    return HttpStream(resp.status, _headers_dict(resp.headers), chunks(), resp.close)


async def default_async_stream_transport(request: HttpRequest) -> AsyncHttpStream:
    stream = await asyncio.to_thread(urllib_stream_transport, request)
    it = iter(stream.chunks)
    sentinel = object()

    async def achunks() -> AsyncIterator[bytes]:
        while (chunk := await asyncio.to_thread(next, it, sentinel)) is not sentinel:
            assert isinstance(chunk, bytes)
            yield chunk

    return AsyncHttpStream(
        stream.status, stream.headers, achunks(), lambda: asyncio.to_thread(stream.close)
    )


# --- Optional httpx adapters (structural protocols, no httpx dependency) ---


class _HttpxHeaders(Protocol):
    def multi_items(self) -> Iterable[tuple[str, str]]: ...


class _HttpxResponseBase(Protocol):
    @property
    def status_code(self) -> int: ...
    @property
    def headers(self) -> _HttpxHeaders: ...


class _HttpxResponse(_HttpxResponseBase, Protocol):
    @property
    def content(self) -> bytes: ...


class _HttpxStreamResponse(_HttpxResponseBase, Protocol):
    def iter_bytes(self) -> Iterator[bytes]: ...


class _HttpxAsyncStreamResponse(_HttpxResponseBase, Protocol):
    def aiter_bytes(self) -> AsyncIterator[bytes]: ...


class _HttpxClient(Protocol):
    def request(self, method: str, url: str, *, headers: list[tuple[str, str]], content: bytes | None, follow_redirects: bool) -> _HttpxResponse: ...


class _HttpxAsyncClient(Protocol):
    def request(self, method: str, url: str, *, headers: list[tuple[str, str]], content: bytes | None, follow_redirects: bool) -> Awaitable[_HttpxResponse]: ...


class _HttpxStreamClient(Protocol):
    def stream(self, method: str, url: str, *, headers: list[tuple[str, str]], content: bytes | None, follow_redirects: bool) -> AbstractContextManager[_HttpxStreamResponse]: ...


class _HttpxAsyncStreamClient(Protocol):
    def stream(self, method: str, url: str, *, headers: list[tuple[str, str]], content: bytes | None, follow_redirects: bool) -> AbstractAsyncContextManager[_HttpxAsyncStreamResponse]: ...


def _httpx_headers(headers: dict[str, list[str]]) -> list[tuple[str, str]]:
    return [(k, v) for k, vs in headers.items() for v in vs]


def _httpx_response(resp: _HttpxResponse) -> HttpResponse:
    return HttpResponse(resp.status_code, _headers_from_pairs(resp.headers.multi_items()), resp.content)


def httpx_transport(client: _HttpxClient) -> Transport:
    """Adapt an httpx.Client into a synchronous om Transport (with redirects disabled)."""

    def send(request: HttpRequest) -> HttpResponse:
        return _httpx_response(
            client.request(request.method, request.url, headers=_httpx_headers(request.headers), content=request.body, follow_redirects=False)
        )

    return send


def httpx_async_transport(client: _HttpxAsyncClient) -> AsyncTransport:
    """Adapt an httpx.AsyncClient into an asynchronous om AsyncTransport (with redirects disabled)."""

    async def send(request: HttpRequest) -> HttpResponse:
        return _httpx_response(
            await client.request(request.method, request.url, headers=_httpx_headers(request.headers), content=request.body, follow_redirects=False)
        )

    return send


def httpx_stream_transport(client: _HttpxStreamClient) -> StreamTransport:
    """Adapt an httpx.Client into a synchronous streaming om StreamTransport."""

    def send(request: HttpRequest) -> HttpStream:
        cm = client.stream(request.method, request.url, headers=_httpx_headers(request.headers), content=request.body, follow_redirects=False)
        resp, closed = cm.__enter__(), False

        def close() -> None:
            nonlocal closed
            if not closed:
                closed = True
                cm.__exit__(None, None, None)

        return HttpStream(resp.status_code, _headers_from_pairs(resp.headers.multi_items()), resp.iter_bytes(), close)

    return send


def httpx_async_stream_transport(client: _HttpxAsyncStreamClient) -> AsyncStreamTransport:
    """Adapt an httpx.AsyncClient into an asynchronous streaming om AsyncStreamTransport."""

    async def send(request: HttpRequest) -> AsyncHttpStream:
        cm = client.stream(request.method, request.url, headers=_httpx_headers(request.headers), content=request.body, follow_redirects=False)
        resp, closed = await cm.__aenter__(), False

        async def aclose() -> None:
            nonlocal closed
            if not closed:
                closed = True
                await cm.__aexit__(None, None, None)

        return AsyncHttpStream(resp.status_code, _headers_from_pairs(resp.headers.multi_items()), resp.aiter_bytes(), aclose)

    return send


# --- Wire helpers ---


def _is_timeout(exc: BaseException) -> bool:
    if isinstance(exc, TimeoutError):
        return True
    if isinstance(exc, urllib.error.URLError) and isinstance(exc.reason, TimeoutError):
        return True
    timeout_exc = getattr(sys.modules.get("httpx"), "TimeoutException", None)
    return isinstance(timeout_exc, type) and isinstance(exc, timeout_exc)


def _decode_request(raw: dict[str, Any]) -> HttpRequest:
    body = base64.b64decode(raw["body"]) if raw.get("body") else None
    return HttpRequest(raw["method"], raw["url"], raw.get("headers") or {}, body, bool(raw.get("stream", False)))


def _resume_response(task_id: int, resp: HttpResponse) -> dict[str, Any]:
    payload: dict[str, Any] = {"task": task_id, "status": resp.status, "headers": resp.headers}
    if resp.body:
        payload["body"] = base64.b64encode(resp.body).decode("ascii")
    return payload


def _resume_stream_head(task_id: int, status: int, headers: dict[str, list[str]]) -> dict[str, Any]:
    return {"task": task_id, "status": status, "headers": headers, "more": True}


def _resume_chunk(task_id: int, chunk: bytes, *, more: bool) -> dict[str, Any]:
    payload: dict[str, Any] = {"task": task_id, "more": more}
    if chunk:
        payload["body"] = base64.b64encode(chunk).decode("ascii")
    return payload


def _resume_error(task_id: int, exc: Exception) -> dict[str, Any]:
    return {"task": task_id, "error": str(exc) or type(exc).__name__, "timeout": _is_timeout(exc)}


def _finish(step: dict[str, Any]) -> Any:
    if step.get("state") == "done":
        return step.get("result")
    raise OMError(step.get("error", "unknown om error"), code=step.get("code") or None)


# --- Runtime & AOT cache ---


_default_lock = threading.Lock()
_default_runtime: Runtime | None = None


def default_runtime() -> Runtime:
    global _default_runtime
    if _default_runtime is not None:
        return _default_runtime
    with _default_lock:
        if _default_runtime is None:
            _default_runtime = Runtime()
        return _default_runtime


def _resolve_wasm(wasm_path: str | os.PathLike[str] | None) -> Path:
    if wasm_path is not None:
        return Path(wasm_path)
    if env_path := os.environ.get("OM_WASM_PATH"):
        return Path(env_path)
    if _BUNDLED_WASM.is_file():
        return _BUNDLED_WASM
    parents = Path(__file__).resolve().parents
    if len(parents) > 4 and (dev := parents[4] / "build" / "om.wasm").is_file():
        return dev
    return _BUNDLED_WASM


def _resolve_cache_dir(cache_dir: str | os.PathLike[str] | Literal[False] | None) -> Path | None:
    if cache_dir is False or cache_dir == "":
        return None
    if cache_dir is not None:
        return Path(cache_dir)
    try:
        return Path(os.environ.get("XDG_CACHE_HOME") or (Path.home() / ".cache")) / "holon-om"
    except RuntimeError:
        return None


def _write_cache(cache_path: Path, data: bytes | bytearray) -> None:
    tmp_path: Path | None = None
    try:
        cache_path.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.NamedTemporaryFile(dir=cache_path.parent, prefix=".om-", suffix=".tmp", delete=False) as f:
            tmp_path = Path(f.name)
            f.write(data)
        os.replace(tmp_path, cache_path)
    except OSError:
        if tmp_path is not None:
            try:
                tmp_path.unlink(missing_ok=True)
            except OSError:
                pass


def _load_module(engine: Engine, wasm_path: Path, cache_dir: Path | None) -> Module:
    if cache_dir is None:
        return Module.from_file(engine, str(wasm_path))

    h = hashlib.sha256()
    with wasm_path.open("rb") as f:
        while chunk := f.read(1 << 20):
            h.update(chunk)
    try:
        wt_ver = importlib.metadata.version("wasmtime")
    except importlib.metadata.PackageNotFoundError:
        wt_ver = "unknown"

    cache_path = cache_dir / f"om-{h.hexdigest()[:16]}-wasmtime{wt_ver}-{sys.platform}-{platform.machine()}.cwasm"
    try:
        return Module.deserialize_file(engine, str(cache_path))
    except (WasmtimeError, OSError):
        pass

    module = Module.from_file(engine, str(wasm_path))
    try:
        _write_cache(cache_path, module.serialize())
    except WasmtimeError:
        pass
    return module


class Runtime:
    """In-process wasmtime host for the om WASI reactor module."""

    def __init__(
        self,
        wasm_path: str | os.PathLike[str] | None = None,
        *,
        cache_dir: str | os.PathLike[str] | Literal[False] | None = None,
    ) -> None:
        path = _resolve_wasm(wasm_path)
        if not path.is_file():
            raise FileNotFoundError(f"om WASM module not found at {path}; run ./scripts/build-wasm.sh")

        self._lock = threading.Lock()
        engine = Engine()
        module = _load_module(engine, path, _resolve_cache_dir(cache_dir))
        self._store = Store(engine)
        self._store.set_wasi(WasiConfig())

        linker = Linker(engine)
        linker.define_wasi()
        exports = linker.instantiate(self._store, module).exports(self._store)
        if "_initialize" in exports:
            exports["_initialize"](self._store)

        self._memory = exports["memory"]
        self._alloc = exports["om_alloc"]
        self._free = exports["om_free"]
        self._call_fn = exports["om_call"]
        self._resume_fn = exports["om_resume"]

    def _raw(self, fn: Any, payload: dict[str, Any]) -> dict[str, Any]:
        encoded = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        with self._lock:
            in_ptr = self._alloc(self._store, len(encoded))
            try:
                if encoded:
                    self._memory.write(self._store, encoded, in_ptr)
                packed = fn(self._store, in_ptr, len(encoded)) & 0xFFFFFFFFFFFFFFFF
            finally:
                if in_ptr:
                    self._free(self._store, in_ptr)
            out_ptr, out_len = (packed >> 32) & 0xFFFFFFFF, packed & 0xFFFFFFFF
            if out_len == 0:
                return {}
            try:
                raw = bytes(self._memory.read(self._store, out_ptr, out_ptr + out_len))
            finally:
                if out_ptr:
                    self._free(self._store, out_ptr)
        return json.loads(raw)

    def _cancel(self, task_id: int) -> None:
        try:
            self._raw(self._resume_fn, {"task": task_id, "cancel": True})
        except Exception:
            pass

    def call(self, payload: dict[str, Any], *, transport: Transport | None = None) -> Any:
        send = transport or urllib_transport
        step = self._raw(self._call_fn, payload)
        active: int | None = step.get("task") if step.get("state") == "http" else None
        try:
            while step.get("state") == "http":
                active = task_id = int(step["task"])
                try:
                    resume = _resume_response(task_id, send(_decode_request(step["request"])))
                except Exception as exc:
                    resume = _resume_error(task_id, exc)
                step = self._raw(self._resume_fn, resume)
                active = step.get("task") if step.get("state") == "http" else None
        except BaseException:
            if active is not None:
                self._cancel(active)
            raise
        return _finish(step)

    async def call_async(self, payload: dict[str, Any], *, transport: AsyncTransport | None = None) -> Any:
        send = transport or default_async_transport
        step = self._raw(self._call_fn, payload)
        active: int | None = step.get("task") if step.get("state") == "http" else None
        try:
            while step.get("state") == "http":
                active = task_id = int(step["task"])
                try:
                    resume = _resume_response(task_id, await send(_decode_request(step["request"])))
                except Exception as exc:
                    resume = _resume_error(task_id, exc)
                step = self._raw(self._resume_fn, resume)
                active = step.get("task") if step.get("state") == "http" else None
        except BaseException:
            if active is not None:
                self._cancel(active)
            raise
        return _finish(step)

    def stream(self, payload: dict[str, Any], *, transport: StreamTransport | None = None) -> MCPStream:
        s = MCPStream(self, payload, transport or urllib_stream_transport)
        s._open()
        return s

    async def stream_async(self, payload: dict[str, Any], *, transport: AsyncStreamTransport | None = None) -> AsyncMCPStream:
        s = AsyncMCPStream(self, payload, transport or default_async_stream_transport)
        await s._open()
        return s


# --- Streaming MCP responses ---


class _BaseMCPStream:
    def __init__(self, runtime: Runtime, payload: dict[str, Any]) -> None:
        self._runtime = runtime
        self._payload = payload
        self._task_id: int | None = None
        self._pending: bytes | None = None
        self._done = False
        self.status: int = 200
        self.headers: dict[str, list[str]] = {}

    def _on_write(self, step: dict[str, Any]) -> bytes:
        self._task_id = int(step["task"])
        if step.get("status"):
            self.status = int(step["status"])
        if step.get("headers") is not None:
            self.headers = step["headers"]
        return base64.b64decode(step["body"]) if step.get("body") else b""

    def _on_terminal(self, step: dict[str, Any]) -> None:
        self._task_id = None
        self._done = True
        if step.get("state") != "done":
            _finish(step)

    def _cancel_task(self) -> None:
        task_id, self._task_id = self._task_id, None
        self._done = True
        self._pending = None
        if task_id is not None:
            self._runtime._cancel(task_id)

    def _take_pending(self) -> bytes | None:
        chunk, self._pending = self._pending, None
        return chunk

    def _ack_step(self) -> dict[str, Any] | None:
        if self._done or self._task_id is None:
            return None
        return self._runtime._raw(self._runtime._resume_fn, {"task": self._task_id})


class MCPStream(_BaseMCPStream):
    """Synchronous streaming MCP HTTP response (supports SSE events/stream and unary responses)."""

    def __init__(self, runtime: Runtime, payload: dict[str, Any], send: StreamTransport) -> None:
        super().__init__(runtime, payload)
        self._send = send
        self._upstream: HttpStream | None = None
        self._upstream_it: Iterator[bytes] | None = None

    def _close_upstream(self) -> None:
        upstream, self._upstream, self._upstream_it = self._upstream, None, None
        if upstream is not None:
            try:
                upstream.close()
            except Exception:
                pass

    def _advance(self, step: dict[str, Any]) -> bytes | None:
        try:
            while True:
                state = step.get("state")
                if state == "http":
                    self._close_upstream()
                    task_id = self._task_id = int(step["task"])
                    try:
                        upstream = self._send(_decode_request(step["request"]))
                    except Exception as exc:
                        resume = _resume_error(task_id, exc)
                    else:
                        self._upstream, self._upstream_it = upstream, iter(upstream.chunks)
                        resume = _resume_stream_head(task_id, upstream.status, upstream.headers)
                    step = self._runtime._raw(self._runtime._resume_fn, resume)
                elif state == "http_read":
                    task_id = self._task_id = int(step["task"])
                    if self._upstream_it is None:
                        resume = _resume_chunk(task_id, b"", more=False)
                    else:
                        try:
                            chunk = next(self._upstream_it)
                        except StopIteration:
                            self._close_upstream()
                            resume = _resume_chunk(task_id, b"", more=False)
                        except Exception as exc:
                            self._close_upstream()
                            resume = _resume_error(task_id, exc)
                        else:
                            resume = _resume_chunk(task_id, chunk, more=True)
                    step = self._runtime._raw(self._runtime._resume_fn, resume)
                elif state == "write":
                    return self._on_write(step)
                else:
                    self._close_upstream()
                    self._on_terminal(step)
                    return None
        except BaseException:
            self.close()
            raise

    def _open(self) -> None:
        if first := self._advance(self._runtime._raw(self._runtime._call_fn, self._payload)):
            self._pending = first

    def __iter__(self) -> Iterator[bytes]:
        return self

    def __next__(self) -> bytes:
        if (pending := self._take_pending()) is not None:
            return pending
        while (step := self._ack_step()) is not None:
            if (chunk := self._advance(step)) is None:
                raise StopIteration
            if chunk:
                return chunk
        raise StopIteration

    def close(self) -> None:
        self._cancel_task()
        self._close_upstream()

    def __enter__(self) -> MCPStream:
        return self

    def __exit__(self, *args: object) -> None:
        self.close()


class AsyncMCPStream(_BaseMCPStream):
    """Asynchronous streaming MCP HTTP response (supports SSE events/stream and unary responses)."""

    def __init__(self, runtime: Runtime, payload: dict[str, Any], send: AsyncStreamTransport) -> None:
        super().__init__(runtime, payload)
        self._send = send
        self._upstream: AsyncHttpStream | None = None
        self._upstream_it: AsyncIterator[bytes] | None = None

    async def _close_upstream(self) -> None:
        upstream, self._upstream, self._upstream_it = self._upstream, None, None
        if upstream is not None:
            try:
                await upstream.aclose()
            except Exception:
                pass

    async def _advance(self, step: dict[str, Any]) -> bytes | None:
        try:
            while True:
                state = step.get("state")
                if state == "http":
                    await self._close_upstream()
                    task_id = self._task_id = int(step["task"])
                    try:
                        upstream = await self._send(_decode_request(step["request"]))
                    except Exception as exc:
                        resume = _resume_error(task_id, exc)
                    else:
                        self._upstream, self._upstream_it = upstream, upstream.chunks.__aiter__()
                        resume = _resume_stream_head(task_id, upstream.status, upstream.headers)
                    step = self._runtime._raw(self._runtime._resume_fn, resume)
                elif state == "http_read":
                    task_id = self._task_id = int(step["task"])
                    if self._upstream_it is None:
                        resume = _resume_chunk(task_id, b"", more=False)
                    else:
                        try:
                            chunk = await self._upstream_it.__anext__()
                        except StopAsyncIteration:
                            await self._close_upstream()
                            resume = _resume_chunk(task_id, b"", more=False)
                        except Exception as exc:
                            await self._close_upstream()
                            resume = _resume_error(task_id, exc)
                        else:
                            resume = _resume_chunk(task_id, chunk, more=True)
                    step = self._runtime._raw(self._runtime._resume_fn, resume)
                elif state == "write":
                    return self._on_write(step)
                else:
                    await self._close_upstream()
                    self._on_terminal(step)
                    return None
        except BaseException:
            await self.aclose()
            raise

    async def _open(self) -> None:
        if first := await self._advance(self._runtime._raw(self._runtime._call_fn, self._payload)):
            self._pending = first

    def __aiter__(self) -> AsyncIterator[bytes]:
        return self

    async def __anext__(self) -> bytes:
        if (pending := self._take_pending()) is not None:
            return pending
        while (step := self._ack_step()) is not None:
            if (chunk := await self._advance(step)) is None:
                raise StopAsyncIteration
            if chunk:
                return chunk
        raise StopAsyncIteration

    async def aclose(self) -> None:
        self._cancel_task()
        await self._close_upstream()

    async def __aenter__(self) -> AsyncMCPStream:
        return self

    async def __aexit__(self, *args: object) -> None:
        await self.aclose()
