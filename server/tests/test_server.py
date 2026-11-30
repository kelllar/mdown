"""The HTTP contract, exercised over a real socket on a real port.

The media engine is faked (no network, no ffmpeg), but the routing, CORS,
auth, rate limiting, streaming and JSON shapes are the production code.
"""

import dataclasses
import http.client
import json
import logging
import os
import shutil
import sys
import tempfile
import threading
import unittest
import urllib.error
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from mdown_api import engine, server as server_module, security
from mdown_api.config import Config

URL = "https://www.youtube.com/watch?v=test"
PUBLIC = ["93.184.216.34"]


class FakeEngine:
    def __init__(self):
        self.info = {
            "title": "A Test Clip",
            "duration": 60,
            "is_live": False,
            "thumbnail": "https://i.ytimg.com/vi/clip.jpg",
            "formats": [
                {"format_id": "18", "height": 360, "vcodec": "avc1", "acodec": "mp4a",
                 "filesize": 1000000},
                {"format_id": "137", "height": 1080, "vcodec": "avc1", "acodec": "none",
                 "filesize": 8000000},
                {"format_id": "140", "height": None, "vcodec": "none", "acodec": "mp4a",
                 "abr": 128, "filesize": 1000000},
            ],
        }
        self.media = {"height": 720, "duration": 60, "has_video": True, "has_audio": True,
                      "format_name": "mp4", "video_codec": "h264", "audio_codec": "aac",
                      "size": 2048}
        self.payload = b"x" * 2048

    def probe(self, url, timeout, cache_dir=None):
        return dict(self.info)

    downloaded = 0

    def download(self, url, **kwargs):
        FakeEngine.downloaded += 1
        path = os.path.join(kwargs["dest_dir"], "media.mp4")
        with open(path, "wb") as handle:
            handle.write(self.payload)
        return path

    def probe_file(self, path, timeout=30):
        return dict(self.media)


class ServerTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        logging.disable(logging.CRITICAL)

    @classmethod
    def tearDownClass(cls):
        logging.disable(logging.NOTSET)

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.fake = FakeEngine()
        FakeEngine.downloaded = 0

        self._saved = (engine.probe, engine.download, engine.probe_file,
                       engine.tools_available, security.resolve,
                       engine.thumb_data_url)
        self.thumb_calls = []
        engine.thumb_data_url = lambda url, **kwargs: (
            self.thumb_calls.append(url) or "data:image/jpeg;base64,AAAA")
        engine.probe = self.fake.probe
        engine.download = self.fake.download
        engine.probe_file = self.fake.probe_file
        engine.tools_available = lambda: {"yt-dlp": True, "ffmpeg": True, "ffprobe": True}
        security.resolve = lambda host, port: list(PUBLIC)
        engine.INFO_CACHE._data.clear()

        self.config = Config(
            port=0,          # let the OS pick, so the suite never collides with a tunnel
            work_dir=self.tmp,
            min_free_bytes=0,
            max_concurrent=2,
            max_queue=4,
            rate_limit_max=50,
            read_rate_max=10,
            cors_origins=["https://mdown.cc"],
        )
        self.server = server_module.ApiServer(self.config)
        self.port = self.server.server_address[1]
        self.base = "http://127.0.0.1:%d" % self.port
        # the tunnel URL must be absolute; point it at the test port
        self.server.RequestHandlerClass.config = dataclasses.replace(
            self.config, api_url=self.base + "/")
        self.thread = threading.Thread(target=self.server.serve_forever,
                                       kwargs={"poll_interval": 0.05}, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        (engine.probe, engine.download, engine.probe_file,
         engine.tools_available, security.resolve, engine.thumb_data_url) = self._saved
        shutil.rmtree(self.tmp, ignore_errors=True)

    # -- helpers -----------------------------------------------------------
    def call(self, method, path, body=None, headers=None):
        data = json.dumps(body).encode() if body is not None else None
        request = urllib.request.Request(self.base + path, data=data, method=method)
        request.add_header("Accept", "application/json")
        request.add_header("Origin", "https://mdown.cc")
        if data is not None:
            request.add_header("Content-Type", "application/json")
        for key, value in (headers or {}).items():
            request.add_header(key, value)
        try:
            with urllib.request.urlopen(request, timeout=20) as response:
                return response.status, dict(response.headers), response.read()
        except urllib.error.HTTPError as error:
            return error.code, dict(error.headers), error.read()

    def post(self, body, headers=None):
        status, hdrs, raw = self.call("POST", "/", body, headers)
        return status, hdrs, json.loads(raw or b"{}")

    # -- instance info -----------------------------------------------------
    def test_instance_info(self):
        status, headers, raw = self.call("GET", "/")
        self.assertEqual(status, 200)
        data = json.loads(raw)
        self.assertEqual(data["cobalt"]["version"], self.config.version)
        self.assertIn("youtube", data["cobalt"]["services"])
        self.assertIn("soundcloud", data["cobalt"]["services"])
        self.assertFalse(data["cobalt"]["apiKeyRequired"])
        self.assertEqual(data["limits"]["maxDuration"], 1800)
        self.assertEqual(data["limits"]["maxHeight"], 4320)
        self.assertTrue(data["cobalt"]["probe"])
        self.assertIn("imgur", data["cobalt"]["services"])
        self.assertEqual(headers.get("Content-Type"), "application/json; charset=utf-8")

    def test_health(self):
        status, _, raw = self.call("GET", "/health")
        self.assertEqual(status, 200)
        data = json.loads(raw)
        self.assertEqual(data["status"], "ok")
        self.assertTrue(data["checks"]["downloader"])
        self.assertNotIn("path", json.dumps(data).lower())

    def test_reads_are_rate_limited(self):
        for _ in range(self.config.read_rate_max):
            self.call("GET", "/health")
        status, headers, raw = self.call("GET", "/health")
        self.assertEqual(status, 429)
        self.assertIn("Retry-After", headers)
        self.assertEqual(json.loads(raw)["error"]["code"], "api.rate_limit")

    def test_reads_do_not_consume_the_download_window(self):
        for _ in range(self.config.read_rate_max):
            self.call("GET", "/health")
        status, _, data = self.post({"url": URL})
        self.assertEqual(status, 200)
        self.assertEqual(data["status"], "tunnel")

    # -- reports -----------------------------------------------------------
    def test_report_is_stored(self):
        status, _, raw = self.call("POST", "/report", {
            "note": "the video failed", "page": "/", "state": "up"})
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(raw)["status"], "ok")
        folder = os.path.join(self.tmp, "reports")
        names = os.listdir(folder)
        self.assertEqual(len(names), 1)
        with open(os.path.join(folder, names[0]), encoding="utf-8") as handle:
            line = handle.read()
        self.assertIn("the video failed", line)
        self.assertNotIn("127.0.0.1", line)   # no client address

    def test_report_needs_something(self):
        status, _, raw = self.call("POST", "/report", {"page": "/"})
        self.assertEqual(status, 400)
        self.assertIn("error", json.loads(raw))

    # -- probe: size and picture before any download -----------------------
    def probe(self, body, headers=None):
        status, hdrs, raw = self.call("POST", "/probe", body, headers)
        return status, hdrs, json.loads(raw or b"{}")

    def test_probe_returns_size_and_thumbnail(self):
        status, headers, data = self.probe({
            "url": URL, "downloadMode": "auto", "videoQuality": "1080"})
        self.assertEqual(status, 200)
        self.assertEqual(data["status"], "ok")
        self.assertEqual(data["title"], "A Test Clip")
        self.assertEqual(data["duration"], 60)
        self.assertEqual(data["estimate"]["height"], 1080)
        self.assertEqual(data["estimate"]["bytes"], 9000000)
        self.assertTrue(data["estimate"]["exact"])
        self.assertTrue(data["thumbnail"].startswith("data:image/jpeg;base64,"))
        self.assertEqual(self.thumb_calls, ["https://i.ytimg.com/vi/clip.jpg"])
        self.assertEqual(headers.get("RateLimit-Limit"), "60")

    def test_probe_estimates_audio_from_the_target_bitrate(self):
        _, _, data = self.probe({
            "url": URL, "downloadMode": "audio", "audioFormat": "mp3", "audioBitrate": "96"})
        self.assertEqual(data["estimate"]["bytes"], 96 * 125 * 60)
        self.assertIsNone(data["estimate"]["height"])

    def test_probe_refuses_a_private_thumbnail(self):
        self.fake.info["thumbnail"] = "http://169.254.169.254/latest/meta-data/"
        status, _, data = self.probe({"url": URL})
        self.assertEqual(status, 200)
        self.assertEqual(data["thumbnail"], "")
        self.assertEqual(self.thumb_calls, [])

    def test_probe_can_skip_the_picture(self):
        status, _, data = self.probe({"url": URL, "thumbnail": False})
        self.assertEqual(status, 200)
        self.assertEqual(data["thumbnail"], "")
        self.assertEqual(self.thumb_calls, [])

    def test_probe_flags_a_too_long_video(self):
        self.fake.info["duration"] = 3600
        _, _, data = self.probe({"url": URL})
        self.assertTrue(data["tooLong"])

    def test_probe_refuses_a_private_host(self):
        status, _, data = self.probe({"url": "http://127.0.0.1/secret"})
        self.assertIn(status, (400, 422))
        self.assertIn("error", data)

    def test_probe_needs_a_url(self):
        status, _, data = self.probe({"downloadMode": "auto"})
        self.assertEqual(status, 400)
        self.assertIn("error", data)

    # -- proxy headers -----------------------------------------------------
    def test_forwarded_for_uses_the_address_the_proxy_appended(self):
        original = self.server.RequestHandlerClass.config
        self.server.RequestHandlerClass.config = dataclasses.replace(
            self.config, trust_proxy=True)
        try:
            _, first, _ = self.call("POST", "/probe", {"url": URL}, {
                "X-Forwarded-For": "1.1.1.1, 203.0.113.9"})
            _, second, _ = self.call("POST", "/probe", {"url": URL}, {
                "X-Forwarded-For": "2.2.2.2, 203.0.113.9"})
        finally:
            self.server.RequestHandlerClass.config = original
        self.assertEqual(int(second["RateLimit-Remaining"]),
                         int(first["RateLimit-Remaining"]) - 1)

    def test_cloudflare_header_wins_only_from_a_local_proxy(self):
        original = self.server.RequestHandlerClass.config
        self.server.RequestHandlerClass.config = dataclasses.replace(
            self.config, trust_proxy=True)
        try:
            _, first, _ = self.call("POST", "/probe", {"url": URL}, {
                "CF-Connecting-IP": "203.0.113.77"})
            _, second, _ = self.call("POST", "/probe", {"url": URL}, {
                "CF-Connecting-IP": "203.0.113.77"})
            # a header that names a different bucket still holds down the first
            _, third, _ = self.call("POST", "/probe", {"url": URL}, {
                "CF-Connecting-IP": "203.0.113.77",
                "X-Forwarded-For": "1.2.3.4"})
        finally:
            self.server.RequestHandlerClass.config = original
        self.assertEqual(int(second["RateLimit-Remaining"]),
                         int(first["RateLimit-Remaining"]) - 1)
        self.assertEqual(int(third["RateLimit-Remaining"]),
                         int(second["RateLimit-Remaining"]) - 1)

    def test_cloudflare_header_is_ignored_from_a_public_peer(self):
        # the test client connects over loopback, so the header is believed
        # here; what must never happen is believing it from anyone at all,
        # which is what a client_address that is not public guards
        handler = self.server.RequestHandlerClass
        original = handler.config
        handler.config = dataclasses.replace(self.config, trust_proxy=False)
        try:
            _, first, _ = self.call("POST", "/probe", {"url": URL}, {
                "CF-Connecting-IP": "203.0.113.77"})
            _, second, _ = self.call("POST", "/probe", {"url": URL}, {
                "CF-Connecting-IP": "203.0.113.99"})
        finally:
            handler.config = original
        # with trust_proxy off both requests land in the same bucket
        self.assertEqual(int(second["RateLimit-Remaining"]),
                         int(first["RateLimit-Remaining"]) - 1)

    def test_unknown_route(self):
        status, _, raw = self.call("GET", "/nope")
        self.assertEqual(status, 404)
        body = json.loads(raw)
        self.assertEqual(body["error"]["code"], "api.content.video.unavailable")
        self.assertEqual(body["error"]["detail"], "no such endpoint")

    def test_unknown_post_route(self):
        status, _, raw = self.call("POST", "/nope", {"url": URL})
        self.assertEqual(status, 404)
        self.assertEqual(json.loads(raw)["error"]["detail"], "no such endpoint")

    def test_wrong_method_is_json_with_allow(self):
        for method in ("PUT", "DELETE", "PATCH"):
            status, headers, raw = self.call(method, "/")
            self.assertEqual(status, 405, method)
            self.assertIn("GET", headers.get("Allow", ""), method)
            self.assertEqual(json.loads(raw)["error"]["code"], "api.request.method")

    def test_oversized_body_is_413(self):
        big = b'{"url":"https://example.com/' + b"x" * (17 * 1024) + b'"}'
        request = urllib.request.Request(self.base + "/", data=big, method="POST")
        request.add_header("Content-Type", "application/json")
        request.add_header("Origin", "https://mdown.cc")
        try:
            urllib.request.urlopen(request, timeout=20)
            self.fail("expected an error")
        except urllib.error.HTTPError as error:
            self.assertEqual(error.code, 413)
            self.assertEqual(json.loads(error.read())["error"]["code"],
                             "api.request.too_large")

    def test_internal_errors_do_not_leak_their_detail(self):
        from mdown_api.errors import ApiError
        error = ApiError.internal("/tmp/mdown/tunnel/abc123 died")
        self.assertEqual(error.status, 500)
        self.assertNotIn("abc123", json.dumps(error.payload()))
        self.assertIn("abc123", error.detail)

    # -- cors --------------------------------------------------------------
    def test_preflight_allowed_origin(self):
        status, headers, _ = self.call("OPTIONS", "/", headers={
            "Origin": "https://mdown.cc",
            "Access-Control-Request-Method": "POST",
            "Access-Control-Request-Headers": "content-type",
        })
        self.assertEqual(status, 204)
        self.assertEqual(headers.get("Access-Control-Allow-Origin"), "https://mdown.cc")
        self.assertIn("POST", headers.get("Access-Control-Allow-Methods"))
        self.assertIn("Authorization", headers.get("Access-Control-Allow-Headers"))

    def test_preflight_foreign_origin_is_not_allowed(self):
        status, headers, _ = self.call("OPTIONS", "/", headers={
            "Origin": "https://evil.example",
            "Access-Control-Request-Method": "POST",
        })
        self.assertEqual(status, 204)
        self.assertIsNone(headers.get("Access-Control-Allow-Origin"))

    def test_post_carries_cors_header(self):
        _, headers, _ = self.post({"url": URL}, {"Origin": "https://mdown.cc"})
        self.assertEqual(headers.get("Access-Control-Allow-Origin"), "https://mdown.cc")

    # -- the download flow -------------------------------------------------
    def test_post_returns_tunnel_then_streams(self):
        self.fake.payload = b"y" * 5000
        status, headers, data = self.post({"url": URL, "downloadMode": "auto"})
        self.assertEqual(status, 200)
        self.assertEqual(data["status"], "tunnel")
        self.assertTrue(data["url"].startswith(self.base + "/tunnel/"))
        self.assertEqual(data["filename"], "A Test Clip.mp4")
        self.assertEqual(data["size"], 5000)
        self.assertIn("RateLimit-Remaining", headers)

        status, headers, body = self.call("GET", data["url"][len(self.base):])
        self.assertEqual(status, 200)
        self.assertEqual(headers.get("Content-Length"), "5000")
        self.assertEqual(headers.get("Content-Type"), "video/mp4")
        self.assertIn("attachment", headers.get("Content-Disposition"))
        self.assertIn("Test%20Clip", headers.get("Content-Disposition"))
        self.assertEqual(len(body), 5000)

    def test_audio_mode_returns_audio_content_type(self):
        self.fake.media = {"height": 0, "duration": 60, "has_video": False,
                           "has_audio": True, "format_name": "mp3"}
        self.fake.payload = b"a" * 100

        def download(url, **kwargs):
            path = os.path.join(kwargs["dest_dir"], "media.mp3")
            with open(path, "wb") as handle:
                handle.write(b"a" * 100)
            return path

        engine.download = download
        status, _, data = self.post({"url": URL, "downloadMode": "audio", "audioFormat": "mp3"})
        self.assertEqual(status, 200)
        self.assertTrue(data["filename"].endswith(".mp3"))
        status, headers, body = self.call("GET", data["url"][len(self.base):])
        self.assertEqual(status, 200)
        self.assertEqual(headers.get("Content-Type"), "audio/mpeg")

    def test_tunnel_token_is_unguessable_length(self):
        _, _, data = self.post({"url": URL})
        token = data["url"].rsplit("/", 1)[-1]
        self.assertGreaterEqual(len(token), 16)

    def test_tunnel_unknown_token(self):
        status, _, raw = self.call("GET", "/tunnel/" + "a" * 32)
        self.assertEqual(status, 404)
        self.assertEqual(json.loads(raw)["status"], "error")

    def test_tunnel_query_form(self):
        _, _, data = self.post({"url": URL})
        token = data["url"].rsplit("/", 1)[-1]
        status, _, _ = self.call("GET", "/tunnel?id=" + token)
        self.assertEqual(status, 200)

    # -- keep-alive hygiene ------------------------------------------------
    def test_rejected_post_does_not_poison_the_connection(self):
        """A 403 that never reads the body must not leave it in the socket.

        With HTTP/1.1 keep-alive the leftover bytes are parsed as the next
        request line, so the client gets a 501 with no CORS headers and sees
        "Failed to fetch" instead of the real error. Either drain the body or
        close the connection — never answer on a poisoned socket.
        """
        body = json.dumps({"url": URL})
        headers = {"Content-Type": "application/json", "Accept": "application/json"}
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)
        try:
            conn.request("POST", "/", body=body,
                         headers=dict(headers, Origin="https://evil.example"))
            first = conn.getresponse()
            first.read()
            self.assertEqual(first.status, 403)

            try:
                conn.request("POST", "/", body=body,
                             headers=dict(headers, Origin="https://mdown.cc"))
                second = conn.getresponse()
                payload = second.read()
            except (http.client.RemoteDisconnected, ConnectionResetError, BrokenPipeError):
                return  # closing the socket is a correct answer

            self.assertNotEqual(second.status, 501,
                                "the leftover body was parsed as a request line")
            self.assertIn(second.status, (200, 413, 422, 429),
                          "unexpected %s: %s" % (second.status, payload[:80]))
        finally:
            conn.close()

    def test_rejected_post_without_body_is_fine(self):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)
        try:
            conn.request("POST", "/", body="", headers={"Origin": "https://evil.example"})
            first = conn.getresponse()
            first.read()
            self.assertEqual(first.status, 403)
            conn.request("GET", "/health")
            second = conn.getresponse()
            second.read()
            self.assertEqual(second.status, 200)
        finally:
            conn.close()

    # -- range requests ----------------------------------------------------
    # A dropped connection on a 900 MB file used to mean starting again from
    # zero. These pin the resume contract.
    def _tunnel(self, payload=b"0123456789" * 500):
        self.fake.payload = payload
        _, _, data = self.post({"url": URL})
        return data["url"][len(self.base):], payload

    def test_full_download_advertises_ranges(self):
        path, payload = self._tunnel()
        status, headers, body = self.call("GET", path)
        self.assertEqual(status, 200)
        self.assertEqual(headers.get("Accept-Ranges"), "bytes")
        self.assertIsNone(headers.get("Content-Range"))
        self.assertEqual(body, payload)

    def test_range_returns_206_with_content_range(self):
        path, payload = self._tunnel()
        status, headers, body = self.call("GET", path, headers={"Range": "bytes=0-99"})
        self.assertEqual(status, 206)
        self.assertEqual(headers.get("Content-Length"), "100")
        self.assertEqual(headers.get("Content-Range"), "bytes 0-99/%d" % len(payload))
        self.assertEqual(body, payload[:100])

    def test_range_from_offset_to_end(self):
        path, payload = self._tunnel()
        start = len(payload) - 40
        status, headers, body = self.call("GET", path, headers={"Range": "bytes=%d-" % start})
        self.assertEqual(status, 206)
        self.assertEqual(headers.get("Content-Range"),
                         "bytes %d-%d/%d" % (start, len(payload) - 1, len(payload)))
        self.assertEqual(body, payload[start:])

    def test_range_suffix_serves_the_tail(self):
        path, payload = self._tunnel()
        status, _, body = self.call("GET", path, headers={"Range": "bytes=-25"})
        self.assertEqual(status, 206)
        self.assertEqual(body, payload[-25:])

    def test_range_past_the_end_is_416(self):
        path, payload = self._tunnel()
        status, headers, _ = self.call("GET", path, headers={"Range": "bytes=%d-" % (len(payload) + 10)})
        self.assertEqual(status, 416)
        self.assertEqual(headers.get("Content-Range"), "bytes */%d" % len(payload))

    def test_head_reports_size_without_a_body(self):
        path, payload = self._tunnel()
        status, headers, body = self.call("HEAD", path)
        self.assertEqual(status, 200)
        self.assertEqual(headers.get("Content-Length"), str(len(payload)))
        self.assertEqual(headers.get("Accept-Ranges"), "bytes")
        self.assertEqual(body, b"")

    # -- rejections --------------------------------------------------------
    def test_duration_limit_is_serverside(self):
        self.fake.info["duration"] = 1801
        status, _, data = self.post({"url": URL})
        self.assertEqual(status, 422)
        self.assertEqual(data["error"]["code"], "api.content.video.too_long")
        self.assertEqual(data["error"]["context"]["limit"], 1800)

    def test_resolution_is_serverside(self):
        self.fake.media["height"] = 8640
        status, _, data = self.post({"url": URL})
        self.assertEqual(status, 422)
        self.assertEqual(data["status"], "error")

    def test_invalid_scheme(self):
        status, _, data = self.post({"url": "javascript:alert(1)"})
        self.assertEqual(status, 400)
        self.assertEqual(data["error"]["code"], "api.url.invalid")

    def test_private_address(self):
        status, _, data = self.post({"url": "http://127.0.0.1:9000/"})
        self.assertEqual(status, 400)
        self.assertEqual(data["error"]["code"], "api.url.invalid")

    def test_missing_url(self):
        status, _, data = self.post({})
        self.assertEqual(status, 400)
        self.assertEqual(data["error"]["code"], "api.url.missing")

    def test_body_not_json(self):
        request = urllib.request.Request(self.base + "/", data=b"not json", method="POST")
        request.add_header("Content-Type", "application/json")
        request.add_header("Origin", "https://mdown.cc")
        try:
            urllib.request.urlopen(request, timeout=10)
            self.fail("expected an error")
        except urllib.error.HTTPError as error:
            self.assertEqual(error.code, 400)

    def test_post_from_a_foreign_origin_is_refused(self):
        status, _, data = self.post({"url": URL}, {"Origin": "https://evil.example"})
        self.assertEqual(status, 403)
        self.assertEqual(data["error"]["code"], "api.auth.origin")

    def test_post_without_an_origin_is_refused(self):
        # curl and friends send no Origin: they must say who they are or use a key
        data = json.dumps({"url": URL}).encode()
        request = urllib.request.Request(self.base + "/", data=data, method="POST")
        request.add_header("Content-Type", "application/json")
        try:
            urllib.request.urlopen(request, timeout=10)
            self.fail("expected a refusal")
        except urllib.error.HTTPError as error:
            self.assertEqual(error.code, 403)

    def test_reads_stay_open(self):
        status, _, _ = self.call("GET", "/")
        self.assertEqual(status, 200)

    def test_download_burst_is_limited(self):
        # config in this class allows 50 requests/min; the job bucket is separate
        self.server.RequestHandlerClass.job_limiter = server_module.RateLimiter(2, 60)
        codes = []
        for _ in range(3):
            status, _, data = self.post({"url": URL, "downloadMode": "auto"})
            codes.append((status, (data.get("error") or {}).get("context", {}).get("reason")))
        self.assertEqual(codes[0][0], 200)
        self.assertEqual(codes[1][0], 200)
        self.assertEqual(codes[2][0], 429)
        self.assertEqual(codes[2][1], "too_many_downloads")

    def test_burst_limit_does_not_block_reading(self):
        self.server.RequestHandlerClass.job_limiter = server_module.RateLimiter(1, 60)
        self.post({"url": URL})
        status, _, _ = self.post({"url": URL})
        self.assertEqual(status, 429)
        # health and instance info stay open
        self.assertEqual(self.call("GET", "/health")[0], 200)
        self.assertEqual(self.call("GET", "/")[0], 200)

    def test_multi_item_post_returns_a_picker(self):
        self.fake.info = {
            "title": "a playlist",
            "duration": None,
            "is_live": False,
            "entry_count": 3,
            "entries": [
                {"url": "https://www.youtube.com/watch?v=a", "title": "one", "thumb": "https://i/1.jpg"},
                {"url": "https://www.youtube.com/watch?v=b", "title": "two", "thumb": ""},
                {"url": "https://www.youtube.com/watch?v=c", "title": "three", "thumb": ""},
            ],
        }
        before = FakeEngine.downloaded
        status, _, data = self.post({"url": URL, "downloadMode": "auto"})
        self.assertEqual(status, 200)
        self.assertEqual(data["status"], "picker")
        self.assertEqual(len(data["picker"]), 3)
        self.assertEqual(data["picker"][0]["type"], "link")
        self.assertEqual(data["picker"][0]["url"], "https://www.youtube.com/watch?v=a")
        self.assertEqual(data["picker"][0]["name"], "one")
        # nothing was downloaded: a picker costs one metadata call, not media
        self.assertEqual(FakeEngine.downloaded, before)

    def test_single_entry_playlist_is_a_normal_download(self):
        self.fake.info = {
            "title": "just one",
            "duration": 60,
            "is_live": False,
            "entry_count": 1,
            "entries": [{"url": "https://x/1", "title": "one", "thumb": ""}],
        }
        status, _, data = self.post({"url": URL, "downloadMode": "auto"})
        self.assertEqual(status, 200)
        self.assertEqual(data["status"], "tunnel")

    def test_live_rejected(self):
        self.fake.info["is_live"] = True
        status, _, data = self.post({"url": URL})
        self.assertEqual(status, 422)
        self.assertEqual(data["error"]["code"], "api.content.video.live")


class AuthTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.fake = FakeEngine()
        self._saved = (engine.probe, engine.download, engine.probe_file,
                       engine.tools_available, security.resolve)
        engine.probe = self.fake.probe
        engine.download = self.fake.download
        engine.probe_file = self.fake.probe_file
        engine.tools_available = lambda: {"yt-dlp": True, "ffmpeg": True, "ffprobe": True}
        security.resolve = lambda host, port: list(PUBLIC)
        engine.INFO_CACHE._data.clear()

        self.config = Config(port=0, work_dir=self.tmp, min_free_bytes=0, api_key="secret-key",
                             cors_origins=["https://mdown.cc"])
        self.server = server_module.ApiServer(self.config)
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever,
                                       kwargs={"poll_interval": 0.05}, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        (engine.probe, engine.download, engine.probe_file,
         engine.tools_available, security.resolve) = self._saved
        shutil.rmtree(self.tmp, ignore_errors=True)

    def call(self, method, path, body=None, headers=None):
        data = json.dumps(body).encode() if body is not None else None
        request = urllib.request.Request(self.base + path, data=data, method=method)
        request.add_header("Content-Type", "application/json")
        for key, value in (headers or {}).items():
            request.add_header(key, value)
        try:
            with urllib.request.urlopen(request, timeout=20) as response:
                return response.status, response.read()
        except urllib.error.HTTPError as error:
            return error.code, error.read()

    def test_get_requires_key(self):
        status, raw = self.call("GET", "/")
        self.assertEqual(status, 401)
        self.assertEqual(json.loads(raw)["error"]["code"], "api.auth.apikey.missing")

    def test_wrong_key(self):
        status, raw = self.call("GET", "/", headers={"Authorization": "Api-Key nope"})
        self.assertEqual(status, 403)
        self.assertEqual(json.loads(raw)["error"]["code"], "api.auth.apikey.invalid")

    def test_correct_key(self):
        status, raw = self.call("GET", "/", headers={"Authorization": "Api-Key secret-key"})
        self.assertEqual(status, 200)
        self.assertTrue(json.loads(raw)["cobalt"]["apiKeyRequired"])

    def test_post_requires_key(self):
        status, _ = self.call("POST", "/", {"url": URL})
        self.assertEqual(status, 401)

    def test_health_is_open(self):
        status, _ = self.call("GET", "/health")
        self.assertEqual(status, 200)


if __name__ == "__main__":
    unittest.main()
