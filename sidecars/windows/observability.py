"""Opt-in engineering telemetry for the Python sidecar.

PostHog product analytics stays on the gateway. Sentry receives only
unexpected exceptions and safe component metadata; request bodies, audio,
transcripts, screenshots, the device key, and authorization headers are never
attached.
"""

import hashlib
import os

try:
    import sentry_sdk
    from sentry_sdk.integrations.fastapi import FastApiIntegration
    from sentry_sdk.scrubber import DEFAULT_DENYLIST, EventScrubber
except ImportError:  # Optional in local/dev test environments.
    sentry_sdk = None
    FastApiIntegration = None

# The app authenticates to the sidecar with this header, and its value is the
# device key itself — the credential the sidecar presents to the gateway.
DEVICE_KEY_HEADER = "x-sunoflow-device-key"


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
        # send_default_pii=False alone does not keep the user's words or key
        # out of an event. The SDK would still attach three things:
        #   - request bodies up to 10KB: a /learn edit, a dictionary entry;
        #   - every traceback frame's local variables, which in a route
        #     handler hold the transcript, the screen text and the key;
        #   - any request header its short built-in denylist does not name,
        #     which includes the device key the app sends on every request.
        "max_request_body_size": "never",
        "include_local_variables": False,
        "event_scrubber": EventScrubber(
            denylist=DEFAULT_DENYLIST + [DEVICE_KEY_HEADER], send_default_pii=False
        ),
        "integrations": [FastApiIntegration()],
    }
    if _enabled("SENTRY_TRACES_ENABLED"):
        options["traces_sample_rate"] = _sample_rate()
    sentry_sdk.init(**{key: value for key, value in options.items() if value is not None})
    return True
