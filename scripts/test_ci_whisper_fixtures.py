"""Verify release fixture handling without downloading models or running inference."""

import hashlib
import importlib.util
import io
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import call, patch
from urllib.error import HTTPError


ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("smoke", ROOT / "native/whisper/smoke.py")
SMOKE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(SMOKE)


class FixtureTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.target = self.root / "fixture"
        self.digest = hashlib.sha256(b"ok").hexdigest()

    def test_build_sample_is_checked_locally_and_missing_sample_uses_temp_directory(self):
        with patch.dict(os.environ, WHISPER_TEST_SPEECH=str(self.target)), \
                patch.object(SMOKE.urllib.request, "urlopen") as fetch:
            self.target.write_bytes(b"bad")
            with self.assertRaisesRegex(RuntimeError, "checksum mismatch"):
                SMOKE.speech_fixture(self.root)
            fetch.assert_not_called()
            self.target.unlink()
            with patch.object(SMOKE, "download") as download:
                self.assertEqual(SMOKE.speech_fixture(self.root), self.root / "jfk.wav")
                self.assertIn(SMOKE.PIN["WHISPER_COMMIT"], download.call_args.args[0])

    @patch("time.sleep")
    @patch("urllib.request.urlopen")
    def test_transient_failures_retry_with_a_clean_file(self, fetch, sleep):
        class Interrupted(io.BytesIO):
            def read(self, size):
                if self.tell():
                    raise ConnectionResetError
                return super().read(size)

        fetch.side_effect = [HTTPError("url", 503, "busy", {}, None),
                             Interrupted(b"truncated"), io.BytesIO(b"ok")]
        SMOKE.download("url", self.target, self.digest)
        self.assertEqual(self.target.read_bytes(), b"ok")
        self.assertEqual(sleep.call_args_list, [call(2), call(4)])
        SMOKE.download("url", self.target, self.digest)
        self.assertEqual(fetch.call_count, 3)

    @patch("time.sleep")
    @patch("urllib.request.urlopen")
    def test_retry_limit_and_permanent_failures_leave_no_files(self, fetch, sleep):
        fetch.side_effect = TimeoutError
        with self.assertRaises(TimeoutError):
            SMOKE.download("url", self.target, self.digest)
        self.assertEqual(fetch.call_count, 4)
        self.assertEqual(sleep.call_args_list, [call(2), call(4), call(8)])
        self.assertEqual(list(self.root.iterdir()), [])
        fetch.side_effect = [HTTPError("url", 404, "missing", {}, None), io.BytesIO(b"bad")]
        with self.assertRaises(HTTPError):
            SMOKE.download("url", self.target, self.digest)
        with self.assertRaisesRegex(RuntimeError, "checksum mismatch"):
            SMOKE.download("url", self.target, self.digest)
        self.assertEqual(fetch.call_count, 6)
        self.assertEqual(list(self.root.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
