import base64
from dataclasses import dataclass

from ._runtime import AsyncTransport, Runtime, Transport, default_runtime


@dataclass(frozen=True)
class Offer:
    url: str
    title: str | None = None
    api: str | None = None


def _parse_offers(res: dict) -> list[Offer]:
    return [
        Offer(url=o["url"], title=o.get("title"), api=o.get("api"))
        for o in (res.get("offers") or ())
    ]


def offers(
    target: str,
    *,
    transport: Transport | None = None,
    runtime: Runtime | None = None,
) -> list[Offer]:
    """Discover OpenAPI descriptions published by an HTTPS API URL."""
    rt = runtime or default_runtime()
    return _parse_offers(rt.call({"op": "discover_offers", "target": target}, transport=transport))


async def offers_async(
    target: str,
    *,
    transport: AsyncTransport | None = None,
    runtime: Runtime | None = None,
) -> list[Offer]:
    """Asynchronously discover OpenAPI descriptions published by an HTTPS API URL."""
    rt = runtime or default_runtime()
    res = await rt.call_async({"op": "discover_offers", "target": target}, transport=transport)
    return _parse_offers(res)


def get(
    target: str,
    *,
    transport: Transport | None = None,
    runtime: Runtime | None = None,
) -> tuple[bytes, str]:
    """Fetch an OpenAPI description at target and return (data, final_url)."""
    rt = runtime or default_runtime()
    res = rt.call({"op": "discover_get", "target": target}, transport=transport)
    return base64.b64decode(res["data"]), res["url"]


async def get_async(
    target: str,
    *,
    transport: AsyncTransport | None = None,
    runtime: Runtime | None = None,
) -> tuple[bytes, str]:
    """Asynchronously fetch an OpenAPI description at target and return (data, final_url)."""
    rt = runtime or default_runtime()
    res = await rt.call_async({"op": "discover_get", "target": target}, transport=transport)
    return base64.b64decode(res["data"]), res["url"]
