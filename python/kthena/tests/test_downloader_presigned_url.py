# Copyright The Volcano Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import os
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from kthena.downloader.base import get_downloader, is_presigned_url
from kthena.downloader.presigned_url import (
    DEFAULT_FILENAME,
    PresignedURLDownloader,
)

AWS_URL = (
    "https://model-bucket.s3.amazonaws.com/models/qwen3.tar.gz"
    "?X-Amz-Signature=abc123&X-Amz-Expires=3600"
)
GCS_URL = "https://storage.googleapis.com/bucket/model.bin?X-Goog-Signature=abc"
AZURE_URL = "https://account.blob.core.windows.net/container/model.bin?sig=abc"


class TestPresignedURLDetection(unittest.TestCase):
    def test_detects_supported_signature_parameters(self):
        for url in (AWS_URL, GCS_URL, AZURE_URL):
            with self.subTest(url=url):
                self.assertTrue(is_presigned_url(url))

    def test_rejects_other_sources(self):
        for url in (
            "s3://model-bucket/models/qwen3",
            "https://huggingface.co/Qwen/Qwen3-0.6B",
            "https://example.com/model.bin",
            "not-a-url",
        ):
            with self.subTest(url=url):
                self.assertFalse(is_presigned_url(url))


class TestPresignedURLDownloader(unittest.TestCase):
    def test_get_downloader_routes_presigned_urls(self):
        downloader = get_downloader(
            AWS_URL, {"access_key": "fake_ak", "secret_key": "fake_sk"}
        )
        self.assertIsInstance(downloader, PresignedURLDownloader)

    def test_rejects_non_presigned_url(self):
        with self.assertRaises(ValueError):
            PresignedURLDownloader("https://example.com/model.bin")

    def test_filename_comes_from_url_path(self):
        self.assertEqual(
            PresignedURLDownloader._filename_from_url(AWS_URL), "qwen3.tar.gz"
        )

    def test_encoded_separators_cannot_escape_output_dir(self):
        url = "https://bucket.s3.amazonaws.com/..%2F..%2Fetc%2Fpasswd?X-Amz-Signature=x"
        self.assertEqual(PresignedURLDownloader._filename_from_url(url), "passwd")
        self.assertEqual(
            PresignedURLDownloader._filename_from_url(
                "https://bucket.s3.amazonaws.com/?X-Amz-Signature=x"
            ),
            DEFAULT_FILENAME,
        )

    def test_download_streams_body_to_named_file(self):
        body = b"model bytes"
        response = MagicMock()
        response.__enter__.return_value.read.side_effect = [body, b""]

        with tempfile.TemporaryDirectory() as output_dir:
            with patch(
                "kthena.downloader.presigned_url.urlopen", return_value=response
            ) as mocked_urlopen:
                PresignedURLDownloader(AWS_URL).download(output_dir)

            mocked_urlopen.assert_called_once_with(AWS_URL)
            target = os.path.join(output_dir, "qwen3.tar.gz")
            with open(target, "rb") as downloaded:
                self.assertEqual(downloaded.read(), body)


if __name__ == "__main__":
    unittest.main()
