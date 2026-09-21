"""Opt-in engineering telemetry for the Python sidecar.

PostHog product analytics stays on the gateway. Sentry receives only
unexpected exceptions and safe component metadata; request bodies, audio,
transcripts, screenshots, and authorization headers are never attached.
"""

import hashlib
import os

try:
    import sentry_sdk
    from sentry_sdk.integrations.fastapi import FastApiIntegration
except ImportError:  # Optional in local/dev test environments.
    sentry_sdk = None
    FastApiIntegration = None


def _env(name: str) -> str:
    return os.environ.get(name, "").strip()


def _enabled(name: str) -> bool:
    return _env(name).lower() in {"1", "true", "yes", "on"}


def _sample_rate() -> float:
    try:
        value = float(_env("SENTRY_TRACES_SAMPLE_RATE"))
    except ValueError:
        return 0.0
    return value if 0.0 <= value <= 1.0 else 0.0


def user_id(device_key: str) -> str:
    """Return the stable, non-secret identity shared with gateway analytics."""
    key = device_key.strip()
    return hashlib.sha256(key.encode("utf-8")).hexdigest() if key else ""


def set_user(device_key: str) -> None:
    """Attach the authenticated device identity to sidecar Sentry events."""
    if sentry_sdk is None:
        return
    identity = user_id(device_key)
    sentry_sdk.set_user({"id": identity} if identity else None)


def init_sentry() -> bool:
    dsn = _env("SENTRY_DSN")
    if sentry_sdk is None or not _enabled("SENTRY_ENABLED") or not dsn:
        return False

    options = {
        "dsn": dsn,
        "environment": _env("SENTRY_ENVIRONMENT") or None,
        "release": _env("SENTRY_RELEASE") or None,
        "send_default_pii": False,
        "integrations": [FastApiIntegration()],
    }
    if _enabled("SENTRY_TRACES_ENABLED"):
        options["traces_sample_rate"] = _sample_rate()
    sentry_sdk.init(**{key: value for key, value in options.items() if value is not None})
    return True
