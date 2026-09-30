"""The macOS sidecar's cloud-STT client must match the shared one.

``sidecar/server.py`` carries its own copy of transcribe_with_gateway and the
warm-start wiring rather than importing ``sidecars/shared``. That duplication is
deliberate (the frozen macOS build bundles only ``sidecar/``) but it is exactly
how Windows once shipped with no entitlement checking — so the same scenarios
that pin the shared client in ``sidecars/shared/tests/test_stt_gateway.py`` run
here against the macOS copy.

Skipped where parakeet-mlx is not installed (server.py imports it at module
level), which is every non-Mac checkout.
"""
import base64
import io
import os
import struct
import sys
import wave

import pytest

from sidecars.shared.tests import gateway_stub

pytest.importorskip("parakeet_mlx", reason="macOS sidecar deps not installed")

sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__)))))
import lease as mac_lease   # noqa: E402  — sidecar/lease.py, the mirrored copy
import server as mac        # noqa: E402  — sidecar/server.py
import warmstart as mac_warmstart  # noqa: E402  — sidecar/warmstart.py

KEY = "sf_a_paired_device_key"
AUDIO = b"RIFF....fake wav bytes...."


@pytest.fixture
def gateway(monkeypatch, tmp_path):
    server, handle = gateway_stub.serve(mac, mac_lease, monkeypatch, tmp_path)
    yield handle
    server.shutdown()
    server.server_close()


# --- client-level parity with the shared copy ---------------------------------

def test_success_returns_transcript(gateway):
    gateway.replies(200, {"transcript": "hello world", "lease": gateway.issue_lease(KEY)})
    assert mac.transcribe_with_gateway(AUDIO, key=KEY) == "hello world"


def test_audio_and_format_reach_the_wire(gateway):
    gateway.replies(200, {"transcript": "x"})
    mac.transcribe_with_gateway(AUDIO, key=KEY, fmt="wav")
    body = gateway.last_request()
    assert base64.b64decode(body["audio"]) == AUDIO
    assert body["format"] == "wav"


def test_no_key_is_not_connected(gateway):
    with pytest.raises(mac.NotEntitled) as exc:
        mac.transcribe_with_gateway(AUDIO, key="")
    assert exc.value.code == "not_connected"


def test_empty_audio_returns_empty_without_network(gateway):
    gateway.replies(500, {"error": "should not be reached"})
    assert mac.transcribe_with_gateway(b"", key=KEY) == ""
    assert gateway.last_request() is None


@pytest.mark.parametrize("status, error", [(402, "trial_expired"), (401, "revoked"), (403, "forbidden")])
def test_refusal_raises_not_entitled(gateway, status, error):
    gateway.replies(status, {"error": error, "message": "Nope."})
    with pytest.raises(mac.NotEntitled):
        mac.transcribe_with_gateway(AUDIO, key=KEY)


def test_outage_with_valid_lease_reports_failure(gateway):
    gateway.bank_lease(KEY)
    gateway.replies(503, {"error": "upstream"})
    assert mac.transcribe_with_gateway(AUDIO, key=KEY) is None


def test_silence_is_an_empty_transcript_not_a_failure(gateway):
    gateway.replies(200, {"transcript": "", "lease": gateway.issue_lease(KEY)})
    assert mac.transcribe_with_gateway(AUDIO, key=KEY) == ""


def test_outage_without_lease_refuses(gateway):
    gateway.replies(503, {"error": "upstream"})
    with pytest.raises(mac.NotEntitled) as exc:
        mac.transcribe_with_gateway(AUDIO, key=KEY)
    assert exc.value.code == "unreachable"


# --- the route, with STT stubbed and the download prevented -------------------

from fastapi.testclient import TestClient  # noqa: E402


class _FakeResult:
    def __init__(self, text):
        self.text = text


class _FakeModel:
    def __init__(self, text="hello world"):
        self._text = text

    def transcribe(self, path):
        return _FakeResult(self._text)


def _wav_bytes(seconds=1.0, rate=16000):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(struct.pack("<h", 0) * int(rate * seconds))
    return buf.getvalue()


@pytest.fixture
def route(gateway, monkeypatch, request):
    # Fresh in-memory controller so a persisted cutover cannot leak across tests,
    # and never write warmstart.json to disk during the run.
    monkeypatch.setattr(mac, "_warmstart", mac_warmstart.WarmStartController(enabled=True))
    # The cloud route would otherwise spawn a real HuggingFace download thread.
    monkeypatch.setattr(mac, "_ensure_download_started", lambda: None)
    client = TestClient(mac.app)
    request.addfinalizer(client.close)

    def post(cleanup=True, allow_cloud=False, key=KEY, screen_image=None):
        headers = {"X-SunoFlow-Device-Key": f"Bearer {key}"} if key is not None else {}
        data = {"context": "", "screen": "", "allow_cloud": "true" if allow_cloud else "false"}
        if screen_image is not None:
            data["screen_image"] = screen_image
        return client.post(
            f"/transcribe?cleanup={'true' if cleanup else 'false'}",
            files={"file": ("audio.wav", _wav_bytes(), "audio/wav")},
            data=data,
            headers=headers,
        )

    return post


def test_cloud_route_serves_cloud_transcript(route, gateway, monkeypatch):
    monkeypatch.setattr(mac, "model", None)  # local not loaded → cloud route
    gateway.replies(200, {"transcript": "cloud raw", "cleaned": "CLEANED", "lease": gateway.issue_lease(KEY)})
    resp = route(cleanup=True, allow_cloud=True)
    assert resp.status_code == 200, resp.text
    assert resp.json()["raw"] == "cloud raw"
    assert resp.json()["cleaned"] == "CLEANED"
    assert gateway.last_request()["stt_source"] == "cloud"


def test_cloud_route_refuses_a_lapsed_account(route, gateway, monkeypatch):
    monkeypatch.setattr(mac, "model", None)
    gateway.replies(402, {"error": "trial_expired", "message": "Your free trial has ended."})
    resp = route(cleanup=True, allow_cloud=True)
    assert resp.status_code == 402
    assert resp.json() == {"error": "not_entitled", "message": "Your free trial has ended."}


def test_local_route_when_consent_off(route, gateway, monkeypatch):
    monkeypatch.setattr(mac, "model", _FakeModel("local words"))
    gateway.replies(200, {"cleaned": "LOCAL CLEANED", "lease": gateway.issue_lease(KEY)})
    resp = route(cleanup=True, allow_cloud=False)
    assert resp.json()["raw"] == "local words"
    assert resp.json()["cleaned"] == "LOCAL CLEANED"
    assert gateway.last_request()["stt_source"] == "local"


def test_a_large_screen_image_reaches_cleanup(route, gateway, monkeypatch):
    """The screenshot fallback must survive the multipart parser.

    It is a base64 JPEG, routinely larger than the 1 MB cap Starlette puts on a
    single non-file multipart field by default; at that default the whole
    dictation was rejected with "Part exceeded maximum size of 1024KB." before
    cleanup ran — dropping both the words and the screenshot.
    """
    monkeypatch.setattr(mac, "model", _FakeModel("local words"))
    gateway.replies(200, {"cleaned": "CLEANED", "lease": gateway.issue_lease(KEY)})
    screen_image = base64.b64encode(b"x" * (2 << 20)).decode()
    resp = route(cleanup=True, allow_cloud=False, screen_image=screen_image)
    assert resp.status_code == 200, resp.text
    assert resp.json()["cleaned"] == "CLEANED"
    assert gateway.last_request()["screen_image"] == screen_image


# --- internals the client-level tests above cannot reach ----------------------
#
# Everything above drives transcribe_with_gateway and the route's happy paths.
# Neither reaches the two fixes that were recently ported into the monolith, and
# a green run is exactly what let those fixes sit in the split tree while the
# frozen copy kept dropping dictation. These assert the monolith itself.

def test_warmstart_mirror_has_not_drifted():
    """sidecar/warmstart.py is a hand-kept mirror; prove it is still identical.

    The cloud-failure cooldown lives here, so a drifting copy silently loses the
    fix on whatever platform imports the stale one. Everything from the module
    docstring on must match byte for byte; only the "# MIRROR of ..." header
    above it may differ.
    """
    root = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
    shared = os.path.join(root, "sidecars", "shared", "warmstart.py")
    body = open(shared, encoding="utf-8").read()
    start = body.index('"""')
    mirror = open(mac_warmstart.__file__, encoding="utf-8").read()
    assert body[start:] == mirror[mirror.index('"""'):]


def test_a_cloud_outage_stops_retrying_the_provider(route, gateway, monkeypatch):
    """A failed cloud call must engage the cooldown, not just return empty.

    Otherwise every subsequent dictation repeats the same failing provider call
    for as long as the outage lasts.
    """
    monkeypatch.setattr(mac, "model", None)  # local not loaded → cloud route
    gateway.bank_lease(KEY)
    gateway.replies(503, {"error": "upstream"})
    resp = route(cleanup=True, allow_cloud=True)
    assert resp.status_code == 200, resp.text
    # The provider is now presumed unhealthy: the next request waits instead of
    # paying for the same failing call.
    assert mac._warmstart.route(consent=True, model_loaded=False) == mac_warmstart.ROUTE_WAIT


def test_silence_leaves_the_cloud_open(route, gateway, monkeypatch):
    """An empty transcript is the provider hearing no speech, not an outage.

    A new install is pressed without speaking all the time; pausing the cloud
    over it dropped the next minute of dictation while the model downloaded.
    """
    monkeypatch.setattr(mac, "model", None)
    gateway.replies(200, {"transcript": "", "lease": gateway.issue_lease(KEY)})
    resp = route(cleanup=True, allow_cloud=True)
    assert resp.status_code == 200, resp.text
    assert resp.json()["raw"] == ""
    assert mac._warmstart.route(consent=True, model_loaded=False) == mac_warmstart.ROUTE_CLOUD


def test_shadow_silence_is_served_as_silence_and_not_scored(route, gateway, monkeypatch):
    """The cloud's "" stays authoritative over whatever local heard in a silent
    clip, and a clip with nothing in it is no evidence about the local model."""
    monkeypatch.setattr(mac, "model", _FakeModel("thank you"))
    gateway.replies(200, {"transcript": "", "lease": gateway.issue_lease(KEY)})
    resp = route(cleanup=True, allow_cloud=True)
    assert resp.json()["raw"] == ""
    assert mac._warmstart.snapshot()["samples"] == 0
    assert mac._warmstart.route(consent=True, model_loaded=True) == mac_warmstart.ROUTE_SHADOW


def test_shadow_cloud_outage_keeps_the_local_dictation(route, gateway, monkeypatch):
    """Cloud is authoritative during shadow — but a failure must not erase words.

    The local transcript already exists in this branch, so the dictation is
    preserved and handed to cleanup as local, not dropped.
    """
    monkeypatch.setattr(mac, "model", _FakeModel("local words"))
    gateway.bank_lease(KEY)
    gateway.replies(503, {"error": "upstream"})
    resp = route(cleanup=True, allow_cloud=True)
    assert resp.status_code == 200, resp.text
    assert resp.json()["raw"] == "local words"
    assert gateway.last_request()["stt_source"] == "local"
    assert mac._warmstart.route(consent=True, model_loaded=True) == mac_warmstart.ROUTE_LOCAL


class _FakeLoop:
    def __init__(self):
        self.posted = []

    def call_soon_threadsafe(self, fn):
        self.posted.append(fn)


def test_download_thread_publishes_the_load_on_the_loop(route, monkeypatch, tmp_path):
    """MLX must never be loaded from the downloader thread.

    Its default stream is thread-local, so a model loaded there is unusable by
    the loop thread that serves dictation — and the failure is silent, which is
    why the download worker's call site is pinned rather than trusted.
    """
    monkeypatch.setattr(mac, "MODEL_FILES", [])       # nothing to fetch
    monkeypatch.setattr(mac, "MODEL_DIR", str(tmp_path))
    monkeypatch.setattr(mac, "_dl_state", dict(mac._dl_state))
    loop = _FakeLoop()
    monkeypatch.setitem(mac._loop_holder, "loop", loop)
    loaded_directly = []
    monkeypatch.setattr(mac, "_load_model_now", lambda: loaded_directly.append(True))

    mac._run_download()

    assert loaded_directly == []                       # never on this thread
    assert loop.posted == [mac._load_model_on_loop]


def test_a_failed_post_download_load_is_recorded(monkeypatch):
    """The failure has to be reported, not merely printed: /health and
    /model/status read ``load_error`` to tell "not downloaded" from
    "downloaded, but it will not start"."""
    monkeypatch.setattr(mac, "load_error", "")
    monkeypatch.setattr(
        mac, "_load_model_now",
        lambda: (_ for _ in ()).throw(RuntimeError("Metal device lost")),
    )
    mac._load_model_on_loop()
    assert "Metal device lost" in mac.load_error
