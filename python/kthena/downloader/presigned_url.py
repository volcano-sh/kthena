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
import shutil
from urllib.parse import unquote, urlparse
from urllib.request import urlopen

from kthena.downloader.base import ModelDownloader, is_presigned_url
from kthena.downloader.logger import setup_logger

logger = setup_logger()

DEFAULT_FILENAME = "downloaded_model"


class PresignedURLDownloader(ModelDownloader):
    """Download a single model file through a time-limited presigned URL."""

    def __init__(self, url: str):
        super().__init__()
        if not is_presigned_url(url):
            raise ValueError(
                "A presigned URL must be an http(s) URL with a signature query parameter"
            )
        self.url = url

    @staticmethod
    def _filename_from_url(url: str) -> str:
        # The path is URL-decoded before taking the basename so encoded separators
        # cannot escape the output directory.
        path = unquote(urlparse(url).path)
        filename = os.path.basename(path.replace("\\", "/"))
        if filename in ("", ".", ".."):
            return DEFAULT_FILENAME
        return filename

    def download(self, output_dir: str):
        os.makedirs(output_dir, exist_ok=True)
        target = os.path.join(output_dir, self._filename_from_url(self.url))
        logger.info(f"Downloading presigned URL to {target}")
        try:
            with urlopen(self.url) as response, open(target, "wb") as output:
                shutil.copyfileobj(response, output)
        except Exception as e:
            logger.error(f"Error downloading presigned URL: {e}")
            raise
        logger.info(f"Download completed: {target}")

