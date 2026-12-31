# Copyright The Volcano Authors.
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
import unittest
from unittest.mock import patch

from kthena.downloader.app import load_config


class TestLoadConfig(unittest.TestCase):
    @patch.dict(os.environ, {"HF_AUTH_TOKEN": "fallback"}, clear=True)
    def test_rejects_non_object_before_merging_environment(self):
        for value in ("[]", "null", '"text"', "42", "false"):
            with self.subTest(value=value):
                with self.assertRaisesRegex(ValueError, "JSON object"):
                    load_config(value)

    @patch.dict(os.environ, {"HF_AUTH_TOKEN": "fallback", "HF_REVISION": "main"}, clear=True)
    def test_explicit_settings_take_precedence(self):
        self.assertEqual(
            load_config('{"hf_token": "explicit"}'),
            {"hf_token": "explicit", "hf_revision": "main"},
        )
