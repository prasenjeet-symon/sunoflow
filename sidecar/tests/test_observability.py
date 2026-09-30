"""The sidecar's Sentry events must carry nothing the user said, typed or holds.

``observability.init_sentry()`` is exactly what a production sidecar starts
Sentry with. These tests start it the same way, keep events in memory instead
of sending them, and fail a FastAPI app shaped like the sidecar's routes: the
device key in the header the app sends, the user's text in the request body and
in a local variable of the handler that fails.

With ``send_default_pii=False`` alone, the SDK attached all three.

Skipped where sentry-sdk is not installed — it is optional in dev and absent
from the Windows sidecar.
"""
import json
import os
import sys

import pytest

sentry_sdk = pytest.importorskip("sentry_sdk", reason="sentry-sdk not installed")

from fastapi import FastAPI, Form, Header  # noqa: E402
from fastapi.testclient import TestClient  # noqa: E402
from sentry_sdk.transport import Transport  # noqa: E402

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import observability  # noqa: E402  — sidecar/observability.py

KEY = "sf_a_paired_device_key"
SPOKEN = "meet doctor novak about the biopsy results"
TYPED = "Dear Dr. Novak, following up on"


class _Capture(Transport):
    """Keeps every event in memory instead of sending it."""

    def __init__(self):
        super().__init__()
        self.events = []

    def capture_envelope(self, envelope):
        self.events.extend(i.payload.json for i in envelope.items if i.type == "event")


@pytest.fixture
def sent(monkeypatch):
    monkeypatch.setenv("SENTRY_ENABLED", "1")
    monkeypatch.setenv("SENTRY_DSN", "https://public@example.invalid/1")
    assert observability.init_sentry()
    client = sentry_sdk.get_client()
    capture = _Capture()
    client.transport = capture
    yield capture.events
    # Leave the process with Sentry off, as every other test expects.
    client.close()
    sentry_sdk.get_global_scope().set_client(None)


def _failing_app():
    app = FastAPI()

    @app.post("/transcribe")
    async def transcribe(
        context: str = Form(""),
        device_key: str = Header("", alias="X-SunoFlow-Device-Key"),
    ):
        key = device_key.removeprefix("Bearer ").strip()
        observability.set_user(key)
        raw_text = SPOKEN  # noqa: F841  — what a failing route has in hand
        raise RuntimeError("inference failed")

    @app.post("/learn")
    async def learn(payload: dict):
        raise RuntimeError("could not save the correction")

    return TestClient(app, raise_server_exceptions=False)


def test_a_failed_dictation_reports_without_the_key_or_the_words(sent):
    resp = _failing_app().post(
        "/transcribe",
        data={"context": TYPED},
        headers={"X-SunoFlow-Device-Key": f"Bearer {KEY}"},
    )
    assert resp.status_code == 500
    assert len(sent) == 1
    event = json.dumps(sent[0])
    assert KEY not in event      # neither the header nor the handler's `key`
    assert SPOKEN not in event   # the handler's transcript
    assert TYPED not in event    # the form body
    # Who it happened to is still there, as the hash the gateway meters against.
    assert sent[0]["user"]["id"] == observability.user_id(KEY)


def test_a_failed_learn_reports_without_the_edit(sent):
    resp = _failing_app().post("/learn", json={"original": SPOKEN, "edited": TYPED})
    assert resp.status_code == 500
    assert len(sent) == 1
    event = json.dumps(sent[0])
    assert SPOKEN not in event
    assert TYPED not in event
