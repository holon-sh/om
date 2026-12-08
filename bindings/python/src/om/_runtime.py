from __future__ import annotations

import asyncio
import importlib.metadata
import json
import os
import platform
import socket
import struct
import sys
import tempfile
import threading
import urllib.error
import urllib.request
from collections.abc import AsyncIterator, Awaitable, Callable, Iterable, Iterator
from concurrent.futures import Future, wait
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

    def close() -> None:
        if not resp.isclosed():
            sock = socket.socket(fileno=resp.fileno())
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            finally:
                sock.detach()
        resp.close()

    return HttpStream(resp.status, _headers_dict(resp.headers), chunks(), close)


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


# --- Optional httpx adapters (duck-typed, no httpx dependency) ---


def _httpx_kwargs(request: HttpRequest) -> dict[str, Any]:
    return {
        "headers": [(k, v) for k, vs in request.headers.items() for v in vs],
        "content": request.body,
        "follow_redirects": False,
    }


def _httpx_response(resp: Any) -> HttpResponse:
    return HttpResponse(resp.status_code, _headers_from_pairs(resp.headers.multi_items()), resp.content)


def httpx_transport(client: Any) -> Transport:
    """Adapt an httpx.Client into a synchronous om Transport (with redirects disabled)."""

    def send(request: HttpRequest) -> HttpResponse:
        return _httpx_response(client.request(request.method, request.url, **_httpx_kwargs(request)))

    return send


def httpx_async_transport(client: Any) -> AsyncTransport:
    """Adapt an httpx.AsyncClient into an asynchronous om AsyncTransport (with redirects disabled)."""

    async def send(request: HttpRequest) -> HttpResponse:
        return _httpx_response(await client.request(request.method, request.url, **_httpx_kwargs(request)))

    return send


def httpx_stream_transport(client: Any) -> StreamTransport:
    """Adapt an httpx.Client into a synchronous streaming om StreamTransport."""

    def send(request: HttpRequest) -> HttpStream:
        cm = client.stream(request.method, request.url, **_httpx_kwargs(request))
        resp, closed = cm.__enter__(), False

        def close() -> None:
            nonlocal closed
            if not closed:
                closed = True
                if (stream := resp.extensions.get("network_stream")) and not resp.is_closed and resp.http_version != "HTTP/2":
                    try:
                        stream.get_extra_info("socket").shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass
                cm.__exit__(None, None, None)

        return HttpStream(resp.status_code, _headers_from_pairs(resp.headers.multi_items()), resp.iter_bytes(), close)

    return send


def httpx_async_stream_transport(client: Any) -> AsyncStreamTransport:
    """Adapt an httpx.AsyncClient into an asynchronous streaming om AsyncStreamTransport."""

    async def send(request: HttpRequest) -> AsyncHttpStream:
        cm = client.stream(request.method, request.url, **_httpx_kwargs(request))
        resp, closed = await cm.__aenter__(), False

        async def aclose() -> None:
            nonlocal closed
            if not closed:
                closed = True
                await cm.__aexit__(None, None, None)

        return AsyncHttpStream(
            resp.status_code, _headers_from_pairs(resp.headers.multi_items()), resp.aiter_bytes(), aclose
        )

    return send


# --- Framed wire helpers: [uint32 LE metaLen][JSON meta][raw body] ---


def _encode_frame(payload: dict[str, Any], body: bytes = b"") -> bytes:
    meta = json.dumps(payload, separators=(",", ":")).encode("utf-8")
    return struct.pack("<I", len(meta)) + meta + body


def _decode_frame(raw: bytes) -> tuple[dict[str, Any], bytes]:
    if not raw:
        return {}, b""
    meta_len = struct.unpack_from("<I", raw, 0)[0]
    return json.loads(raw[4 : 4 + meta_len]), raw[4 + meta_len :]


def _is_timeout(exc: BaseException) -> bool:
    if isinstance(exc, TimeoutError):
        return True
    if isinstance(exc, urllib.error.URLError) and isinstance(exc.reason, TimeoutError):
        return True
    timeout_exc = getattr(sys.modules.get("httpx"), "TimeoutException", None)
    return isinstance(timeout_exc, type) and isinstance(exc, timeout_exc)


def _decode_request(raw: dict[str, Any], body: bytes) -> HttpRequest:
    return HttpRequest(raw["method"], raw["url"], raw.get("headers") or {}, body or None, bool(raw.get("stream", False)))


def _resume_error(task_id: int, exc: Exception) -> dict[str, Any]:
    return {"task": task_id, "error": str(exc) or type(exc).__name__, "timeout": _is_timeout(exc)}


def _finish(step: dict[str, Any], body: bytes) -> tuple[Any, bytes]:
    if step.get("state") == "done":
        return step.get("result"), body
    raise OMError(step.get("error", "unknown om error"), code=step.get("code") or None)


# --- Runtime, shared Engine/Module, and stat-keyed AOT cache ---


_default_lock = threading.Lock()
_default_runtime: Runtime | None = None
_module_lock = threading.Lock()
_module_cache: dict[tuple[Path, Path | None], tuple[Engine, Module]] = {}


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


def _load_module(wasm_path: Path, cache_dir: Path | None) -> tuple[Engine, Module]:
    key = (wasm_path.resolve(), cache_dir.resolve() if cache_dir is not None else None)
    with _module_lock:
        if cached := _module_cache.get(key):
            return cached

    engine = Engine()
    if cache_dir is None:
        pair = (engine, Module.from_file(engine, str(wasm_path)))
        with _module_lock:
            return _module_cache.setdefault(key, pair)

    st = wasm_path.stat()
    try:
        wt_ver = importlib.metadata.version("wasmtime")
    except importlib.metadata.PackageNotFoundError:
        wt_ver = "unknown"

    cache_path = cache_dir / f"om-{st.st_size}-{st.st_mtime_ns}-wt{wt_ver}-{sys.platform}-{platform.machine()}.cwasm"
    module: Module | None = None
    try:
        module = Module.deserialize_file(engine, str(cache_path))
    except (WasmtimeError, OSError):
        pass

    if module is None:
        module = Module.from_file(engine, str(wasm_path))
        try:
            _write_cache(cache_path, module.serialize())
        except WasmtimeError:
            pass

    pair = (engine, module)
    with _module_lock:
        return _module_cache.setdefault(key, pair)


class Runtime:
    """In-process wasmtime host for the om WASI reactor module."""

    def __init__(
        self,
        wasm_path: str | os.PathLike[str] | None = None,
        *,
        cache_dir: str | os.PathLike[str] | Literal[False] | None = None,
        _engine_module: tuple[Engine, Module] | None = None,
    ) -> None:
        if _engine_module is not None:
            engine, module = _engine_module
        else:
            path = _resolve_wasm(wasm_path)
            if not path.is_file():
                raise FileNotFoundError(f"om WASM module not found at {path}; run ./scripts/build-wasm.sh")
            engine, module = _load_module(path, _resolve_cache_dir(cache_dir))

        self._engine = engine
        self._module = module
        self._lock = threading.Lock()
        self._store = Store(engine)
        wasi = WasiConfig()
        wasi.inherit_stderr()
        self._store.set_wasi(wasi)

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

    def spawn(self) -> Runtime:
        """Create an isolated Runtime Store sharing this Runtime's compiled Engine and Module."""
        return Runtime(_engine_module=(self._engine, self._module))

    def _raw(self, fn: Any, payload: dict[str, Any], body: bytes = b"") -> tuple[dict[str, Any], bytes]:
        encoded = _encode_frame(payload, body)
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
                return {}, b""
            try:
                raw = bytes(self._memory.read(self._store, out_ptr, out_ptr + out_len))
            finally:
                if out_ptr:
                    self._free(self._store, out_ptr)
        return _decode_frame(raw)

    def _cancel(self, task_id: int) -> None:
        try:
            self._raw(self._resume_fn, {"task": task_id, "cancel": True})
        except Exception:
            pass

    def call_frame(
        self, payload: dict[str, Any], *, body: bytes = b"", transport: Transport | None = None
    ) -> tuple[Any, bytes]:
        send = transport or urllib_transport
        step, step_body = self._raw(self._call_fn, payload, body)
        active: int | None = step.get("task") if step.get("state") == "http" else None
        try:
            while step.get("state") == "http":
                active = task_id = int(step["task"])
                try:
                    resp = send(_decode_request(step["request"], step_body))
                    r_meta, r_body = {"task": task_id, "status": resp.status, "headers": resp.headers}, resp.body
                except Exception as exc:
                    r_meta, r_body = _resume_error(task_id, exc), b""
                step, step_body = self._raw(self._resume_fn, r_meta, r_body)
                active = step.get("task") if step.get("state") == "http" else None
        except BaseException:
            if active is not None:
                self._cancel(active)
            raise
        return _finish(step, step_body)

    async def call_frame_async(
        self, payload: dict[str, Any], *, body: bytes = b"", transport: AsyncTransport | None = None
    ) -> tuple[Any, bytes]:
        send = transport or default_async_transport
        step, step_body = await asyncio.to_thread(self._raw, self._call_fn, payload, body)
        active: int | None = step.get("task") if step.get("state") == "http" else None
        try:
            while step.get("state") == "http":
                active = task_id = int(step["task"])
                try:
                    resp = await send(_decode_request(step["request"], step_body))
                    r_meta, r_body = {"task": task_id, "status": resp.status, "headers": resp.headers}, resp.body
                except Exception as exc:
                    r_meta, r_body = _resume_error(task_id, exc), b""
                step, step_body = await asyncio.to_thread(self._raw, self._resume_fn, r_meta, r_body)
                active = step.get("task") if step.get("state") == "http" else None
        except BaseException:
            if active is not None:
                await asyncio.to_thread(self._cancel, active)
            raise
        return _finish(step, step_body)

    def call(self, payload: dict[str, Any], *, body: bytes = b"", transport: Transport | None = None) -> Any:
        return self.call_frame(payload, body=body, transport=transport)[0]

    async def call_async(
        self, payload: dict[str, Any], *, body: bytes = b"", transport: AsyncTransport | None = None
    ) -> Any:
        return (await self.call_frame_async(payload, body=body, transport=transport))[0]

    def stream(
        self, payload: dict[str, Any], *, body: bytes = b"", transport: StreamTransport | None = None
    ) -> MCPStream:
        s = MCPStream(self, payload, body, transport or urllib_stream_transport)
        s._open()
        return s

    async def stream_async(
        self, payload: dict[str, Any], *, body: bytes = b"", transport: AsyncStreamTransport | None = None
    ) -> AsyncMCPStream:
        s = AsyncMCPStream(self, payload, body, transport or default_async_stream_transport)
        await s._open()
        return s


# --- Streaming MCP responses ---


# A tick wakes the engine while it waits on a quiet upstream, so an [events/stream] heartbeat goes out on time.
#
# [events/stream]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
_TICK = 1.0


def _pull(chunks: Iterator[bytes]) -> Future[bytes | None]:
    pulled: Future[bytes | None] = Future()

    def run() -> None:
        try:
            pulled.set_result(next(chunks, None))
        except BaseException as exc:
            pulled.set_exception(exc)

    threading.Thread(target=run, daemon=True).start()
    return pulled


class _BaseMCPStream:
    def __init__(self, runtime: Runtime, payload: dict[str, Any], body: bytes) -> None:
        self._runtime = runtime
        self._payload = payload
        self._body = body
        self._task_id: int | None = None
        self._pending: bytes | None = None
        self._next: Future[bytes | None] | asyncio.Future[bytes | None] | None = None
        self._done = False
        self.status: int = 200
        self.headers: dict[str, list[str]] = {}

    def _on_write(self, step: dict[str, Any], body: bytes) -> bytes:
        self._task_id = int(step["task"])
        if step.get("status"):
            self.status = int(step["status"])
        if step.get("headers") is not None:
            self.headers = step["headers"]
        return body

    def _on_terminal(self, step: dict[str, Any], body: bytes) -> None:
        self._task_id = None
        self._done = True
        if step.get("state") != "done":
            _finish(step, body)

    def _take_pending(self) -> bytes | None:
        chunk, self._pending = self._pending, None
        return chunk

    def _reply(self, task_id: int) -> tuple[dict[str, Any], bytes]:
        if not self._next.done():
            return {"task": task_id, "more": True}, b""
        pulled, self._next = self._next, None
        try:
            chunk = pulled.result()
        except Exception as exc:
            return _resume_error(task_id, exc), b""
        return {"task": task_id, "more": chunk is not None}, chunk or b""


class MCPStream(_BaseMCPStream):
    """Synchronous streaming MCP HTTP response (supports SSE events/stream and unary responses)."""

    def __init__(self, runtime: Runtime, payload: dict[str, Any], body: bytes, send: StreamTransport) -> None:
        super().__init__(runtime, payload, body)
        self._send = send
        self._upstream: HttpStream | None = None
        self._upstream_it: Iterator[bytes] | None = None

    def _close_upstream(self) -> None:
        upstream, self._upstream, self._upstream_it, self._next = self._upstream, None, None, None
        if upstream is not None:
            try:
                upstream.close()
            except Exception:
                pass

    def _advance(self, step: dict[str, Any], body: bytes) -> bytes | None:
        try:
            while True:
                state = step.get("state")
                if state == "http":
                    self._close_upstream()
                    task_id = self._task_id = int(step["task"])
                    try:
                        upstream = self._send(_decode_request(step["request"], body))
                    except Exception as exc:
                        r_meta, r_body = _resume_error(task_id, exc), b""
                    else:
                        self._upstream, self._upstream_it = upstream, iter(upstream.chunks)
                        r_meta, r_body = {"task": task_id, "status": upstream.status, "headers": upstream.headers, "more": True}, b""
                    step, body = self._runtime._raw(self._runtime._resume_fn, r_meta, r_body)
                elif state == "http_read":
                    task_id = self._task_id = int(step["task"])
                    r_meta, r_body = self._read(task_id)
                    step, body = self._runtime._raw(self._runtime._resume_fn, r_meta, r_body)
                elif state == "write":
                    return self._on_write(step, body)
                else:
                    self._close_upstream()
                    self._on_terminal(step, body)
                    return None
        except BaseException:
            self.close()
            raise

    def _read(self, task_id: int) -> tuple[dict[str, Any], bytes]:
        if self._next is None:
            self._next = _pull(self._upstream_it)
        wait((self._next,), _TICK)
        return self._reply(task_id)

    def _open(self) -> None:
        step, body = self._runtime._raw(self._runtime._call_fn, self._payload, self._body)
        if first := self._advance(step, body):
            self._pending = first

    def __iter__(self) -> Iterator[bytes]:
        return self

    def __next__(self) -> bytes:
        if (pending := self._take_pending()) is not None:
            return pending
        while not self._done and self._task_id is not None:
            step, body = self._runtime._raw(self._runtime._resume_fn, {"task": self._task_id})
            if (chunk := self._advance(step, body)) is None:
                raise StopIteration
            if chunk:
                return chunk
        raise StopIteration

    def close(self) -> None:
        task_id, self._task_id, self._done, self._pending = self._task_id, None, True, None
        if task_id is not None:
            self._runtime._cancel(task_id)
        self._close_upstream()

    def __enter__(self) -> MCPStream:
        return self

    def __exit__(self, *args: object) -> None:
        self.close()


class AsyncMCPStream(_BaseMCPStream):
    """Asynchronous streaming MCP HTTP response (supports SSE events/stream and unary responses)."""

    def __init__(self, runtime: Runtime, payload: dict[str, Any], body: bytes, send: AsyncStreamTransport) -> None:
        super().__init__(runtime, payload, body)
        self._send = send
        self._upstream: AsyncHttpStream | None = None
        self._upstream_it: AsyncIterator[bytes] | None = None

    async def _close_upstream(self) -> None:
        if self._next is not None:
            self._next.cancel()
        upstream, self._upstream, self._upstream_it, self._next = self._upstream, None, None, None
        if upstream is not None:
            try:
                await upstream.aclose()
            except Exception:
                pass

    async def _advance(self, step: dict[str, Any], body: bytes) -> bytes | None:
        try:
            while True:
                state = step.get("state")
                if state == "http":
                    await self._close_upstream()
                    task_id = self._task_id = int(step["task"])
                    try:
                        upstream = await self._send(_decode_request(step["request"], body))
                    except Exception as exc:
                        r_meta, r_body = _resume_error(task_id, exc), b""
                    else:
                        self._upstream, self._upstream_it = upstream, upstream.chunks.__aiter__()
                        r_meta, r_body = {"task": task_id, "status": upstream.status, "headers": upstream.headers, "more": True}, b""
                    step, body = await asyncio.to_thread(self._runtime._raw, self._runtime._resume_fn, r_meta, r_body)
                elif state == "http_read":
                    task_id = self._task_id = int(step["task"])
                    r_meta, r_body = await self._read(task_id)
                    step, body = await asyncio.to_thread(self._runtime._raw, self._runtime._resume_fn, r_meta, r_body)
                elif state == "write":
                    return self._on_write(step, body)
                else:
                    await self._close_upstream()
                    self._on_terminal(step, body)
                    return None
        except BaseException:
            await self.aclose()
            raise

    async def _read(self, task_id: int) -> tuple[dict[str, Any], bytes]:
        if self._next is None:
            self._next = asyncio.ensure_future(anext(self._upstream_it, None))
        await asyncio.wait((self._next,), timeout=_TICK)
        return self._reply(task_id)

    async def _open(self) -> None:
        step, body = await asyncio.to_thread(self._runtime._raw, self._runtime._call_fn, self._payload, self._body)
        if first := await self._advance(step, body):
            self._pending = first

    def __aiter__(self) -> AsyncIterator[bytes]:
        return self

    async def __anext__(self) -> bytes:
        if (pending := self._take_pending()) is not None:
            return pending
        while not self._done and self._task_id is not None:
            step, body = await asyncio.to_thread(self._runtime._raw, self._runtime._resume_fn, {"task": self._task_id})
            if (chunk := await self._advance(step, body)) is None:
                raise StopAsyncIteration
            if chunk:
                return chunk
        raise StopAsyncIteration

    async def aclose(self) -> None:
        task_id, self._task_id, self._done, self._pending = self._task_id, None, True, None
        if task_id is not None:
            await asyncio.to_thread(self._runtime._cancel, task_id)
        await self._close_upstream()

    async def __aenter__(self) -> AsyncMCPStream:
        return self

    async def __aexit__(self, *args: object) -> None:
        await self.aclose()
