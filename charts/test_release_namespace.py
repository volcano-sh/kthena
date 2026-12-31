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

"""Run with python charts/test_release_namespace.py (requires Helm and PyYAML)."""

import subprocess
import unittest
from pathlib import Path

import yaml


class ReleaseNamespaceTest(unittest.TestCase):
    def test_namespace_survives_yaml_decoding(self):
        chart = Path(__file__).resolve().parent / "kthena"
        for namespace in ("2027", "no", "kthena-system"):
            with self.subTest(namespace=namespace):
                rendered = subprocess.check_output([
                    "helm", "template", "demo", str(chart), "--namespace", namespace,
                    "--set", "networking.enabled=true,workload.enabled=true",
                    "--set", "networking.kthenaRouter.tokenizerService.enabled=true",
                    "--set", "networking.kthenaRouter.tokenizerService.mode=standalone",
                ])
                resources = [obj for obj in yaml.safe_load_all(rendered) if obj]
                self.assertTrue(any(obj["kind"] == "Deployment" for obj in resources))
                for obj in resources:
                    metadata = obj["metadata"]
                    with self.subTest(kind=obj["kind"], name=metadata["name"]):
                        if "namespace" in metadata or obj["kind"] == "Deployment":
                            self.assertEqual(metadata["namespace"], namespace)
                        for subject in obj.get("subjects", []):
                            if subject["kind"] == "ServiceAccount":
                                self.assertEqual(subject["namespace"], namespace)
                        for webhook in obj.get("webhooks", []):
                            service = webhook["clientConfig"]["service"]
                            self.assertEqual(service["namespace"], namespace)


if __name__ == "__main__":
    unittest.main()
