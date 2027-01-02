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
import subprocess
import sys
import unittest
from unittest.mock import MagicMock, patch

from kthena.downloader.base import get_downloader
from kthena.downloader.downloader import download_model
from kthena.downloader.s3 import S3Downloader


# Kept here because the tests patch subprocess.Popen.
REAL_POPEN = subprocess.Popen


def fake_aws(script):
    """Return a Popen replacement that runs a Python script instead of the AWS CLI."""
    return lambda cmd, **kwargs: REAL_POPEN([sys.executable, "-c", script], **kwargs)


class TestDownloadModel(unittest.TestCase):
    def setUp(self):
        self.source = "s3://fake_bucket/fake_path"
        self.output_dir = "/tmp/models"
        self.credentials = {"access_key": "fake_ak", "secret_key": "fake_sk"}
        self.mock_downloader = MagicMock()

    def tearDown(self):
        pass

    @patch("kthena.downloader.downloader.get_downloader")
    def test_download_model_s3(self, mock_get_downloader):
        mock_get_downloader.return_value = self.mock_downloader

        download_model(self.source, self.output_dir, self.credentials)

        mock_get_downloader.assert_called_once_with(self.source, self.credentials, 8)
        self.mock_downloader.download_model.assert_called_once_with(self.output_dir)

    @patch("kthena.downloader.downloader.get_downloader")
    def test_s3_download_model_invalid_source(self, mock_get_downloader):
        self.mock_downloader.download_model.side_effect = ValueError(
            "Invalid bucket name"
        )
        mock_get_downloader.return_value = self.mock_downloader

        with self.assertRaises(ValueError) as context:
            download_model(self.source, self.output_dir, self.credentials)

        self.assertIn("Invalid bucket name", str(context.exception))
        mock_get_downloader.assert_called_once_with(self.source, self.credentials, 8)

    @patch("kthena.downloader.downloader.get_downloader")
    def test_s3_download_model_invalid_access_key(self, mock_get_downloader):
        self.mock_downloader.download_model.side_effect = ValueError(
            "InvalidAccessKeyId"
        )
        mock_get_downloader.return_value = self.mock_downloader

        with self.assertRaises(ValueError) as context:
            download_model(self.source, self.output_dir, self.credentials)

        self.assertIn("InvalidAccessKeyId", str(context.exception))
        mock_get_downloader.assert_called_once_with(self.source, self.credentials, 8)

    @patch("kthena.downloader.downloader.get_downloader")
    def test_s3_download_model_invalid_secret_key(self, mock_get_downloader):
        self.mock_downloader.download_model.side_effect = ValueError(
            "SignatureDoesNotMatch"
        )
        mock_get_downloader.return_value = self.mock_downloader

        with self.assertRaises(ValueError) as context:
            download_model(self.source, self.output_dir, self.credentials)

        self.assertIn("SignatureDoesNotMatch", str(context.exception))
        mock_get_downloader.assert_called_once_with(self.source, self.credentials, 8)

    @patch("kthena.downloader.downloader.get_downloader")
    def test_s3_download_model_network_error(self, mock_get_downloader):
        self.mock_downloader.download_model.side_effect = ConnectionError(
            "Failed to establish connection to server"
        )
        mock_get_downloader.return_value = self.mock_downloader

        with self.assertRaises(ConnectionError) as context:
            download_model(self.source, self.output_dir, self.credentials)

        self.assertIn(
            "Failed to establish connection to server", str(context.exception)
        )
        mock_get_downloader.assert_called_once_with(self.source, self.credentials, 8)

    @patch.object(S3Downloader, "_check_source_has_files")
    @patch("kthena.downloader.s3.S3Downloader._build_sync_command")
    @patch("subprocess.Popen")
    def test_s3_download_implementation(self, mock_popen, mock_build_cmd, mock_check):
        process_mock = MagicMock()
        process_mock.stdout.readline.side_effect = ["output1", "output2", ""]
        process_mock.poll.return_value = 0
        process_mock.stderr.readlines.return_value = []
        mock_popen.return_value = process_mock
        mock_build_cmd.return_value = [
            "aws",
            "s3",
            "sync",
            "s3://fake_bucket/fake_path",
            "/tmp/models",
        ]

        downloader = S3Downloader(
            model_uri=self.source,
            access_key="fake_ak",
            secret_key="fake_sk",
            endpoint=None,
        )

        downloader.download(self.output_dir)
        mock_build_cmd.assert_called_once_with(
            "s3://fake_bucket/fake_path", self.output_dir
        )
        mock_popen.assert_called_once()

    def test_s3_download_rejects_partial_static_credentials(self):
        for access_key, secret_key in [(None, "fake_sk"), ("fake_ak", None)]:
            downloader = S3Downloader(
                model_uri=self.source,
                access_key=access_key,
                secret_key=secret_key,
                endpoint=None,
            )

            with self.assertRaises(ValueError) as context:
                downloader.download(self.output_dir)

            self.assertIn("must be provided together", str(context.exception))

    @patch.object(S3Downloader, "_check_source_has_files")
    @patch.object(S3Downloader, "_execute_command")
    def test_s3_download_uses_default_credential_chain(self, mock_execute, mock_check):
        downloader = S3Downloader(model_uri=self.source)
        credential_env = {
            "AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/kthena-downloader",
            "AWS_WEB_IDENTITY_TOKEN_FILE": "/var/run/secrets/eks.amazonaws.com/serviceaccount/token",
        }

        with patch.dict(os.environ, credential_env, clear=True):
            downloader.download(self.output_dir)

        mock_execute.assert_called_once()
        _, env = mock_execute.call_args.args
        self.assertEqual(env["AWS_ROLE_ARN"], credential_env["AWS_ROLE_ARN"])
        self.assertEqual(
            env["AWS_WEB_IDENTITY_TOKEN_FILE"],
            credential_env["AWS_WEB_IDENTITY_TOKEN_FILE"],
        )
        self.assertNotIn("AWS_ACCESS_KEY_ID", env)
        self.assertNotIn("AWS_SECRET_ACCESS_KEY", env)

    @patch("kthena.downloader.s3.subprocess.Popen")
    @patch.object(S3Downloader, "_execute_command")
    def test_s3_download_fails_when_source_has_no_files(self, mock_execute, mock_popen):
        mock_popen.side_effect = fake_aws("")

        with self.assertRaises(FileNotFoundError) as context:
            S3Downloader(model_uri=self.source).download(self.output_dir)

        self.assertIn(self.source, str(context.exception))

    @patch("kthena.downloader.s3.subprocess.Popen")
    @patch.object(S3Downloader, "_execute_command")
    def test_s3_download_succeeds_when_source_has_files(self, mock_execute, mock_popen):
        mock_popen.side_effect = fake_aws(
            "print('(dryrun) download: s3://fake_bucket/fake_path/config.json')"
        )

        S3Downloader(model_uri=self.source).download(self.output_dir)

        mock_execute.assert_called_once()
        command = mock_popen.call_args.args[0]
        self.assertIn("--dryrun", command)
        self.assertIn(self.source, command)

    @patch("kthena.downloader.s3.subprocess.Popen")
    @patch.object(S3Downloader, "_execute_command")
    def test_s3_download_succeeds_when_source_check_errors(self, mock_execute, mock_popen):
        mock_popen.side_effect = fake_aws("import sys; sys.exit('timeout')")

        with self.assertLogs("kthena.downloader.logger", level="WARNING") as logs:
            S3Downloader(model_uri=self.source).download(self.output_dir)

        self.assertIn("timeout", "\n".join(logs.output))

    def test_get_s3_downloader(self):
        downloader = get_downloader(self.source, self.credentials)
        self.assertIsInstance(
            downloader, S3Downloader, "Should return S3Downloader instance"
        )


if __name__ == "__main__":
    unittest.main()
