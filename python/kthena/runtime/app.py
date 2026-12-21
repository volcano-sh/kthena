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

import argparse
import functools
import json
import logging
import os
from contextlib import asynccontextmanager
from typing import Optional

import asyncio
import httpx
import uvicorn
from fastapi import BackgroundTasks
from fastapi import FastAPI, APIRouter, Request, HTTPException
from fastapi.responses import Response
from starlette.concurrency import run_in_threadpool
from starlette.responses import JSONResponse, StreamingResponse

from kthena.downloader.app import load_config
from kthena.downloader.downloader import download_model
from kthena.runtime.collect import process_metrics
from kthena.runtime.drain import DrainManager
from kthena.runtime.events import get_event_publisher, EventType
from kthena.runtime.kv_cache_manager import (
    get_vllm_kv_cache_handler,
    get_sglang_kv_cache_handler,
)
from kthena.runtime.memory_kv_manager import (
    MemoryKVCacheManager,
    RouterStream,
    RouterStreamUnavailable,
    get_memory_kv_manager,
)
from kthena.runtime.redis_client import get_redis_client
from kthena.runtime.standard import MetricStandard, EngineType
from kthena.runtime.zmq_subscriber import get_vllm_zmq_subscriber
from kthena.runtime.sglang_zmq_subscriber import get_sglang_zmq_subscriber
from kthena.runtime.tensorrtllm_kv_events import get_tensorrtllm_kv_event_poller

# KV event sync backend: "redis" writes standardized block hashes to Redis;
# "memory" streams them directly to registered router instances.
KV_SYNC_MODE_REDIS = "redis"
KV_SYNC_MODE_MEMORY = "memory"


def get_kv_event_sync_mode() -> str:
    mode = os.getenv("KV_EVENT_SYNC_MODE", KV_SYNC_MODE_REDIS).lower()
    if mode not in (KV_SYNC_MODE_REDIS, KV_SYNC_MODE_MEMORY):
        logging.getLogger(__name__).warning(
            "Invalid KV_EVENT_SYNC_MODE %r, falling back to %r", mode, KV_SYNC_MODE_REDIS)
        return KV_SYNC_MODE_REDIS
    return mode


class AppState:
    def __init__(self):
        self.client: Optional[httpx.AsyncClient] = None
        self.redis_client = None
        self.event_publisher = None
        self.vllm_zmq_subscriber = None
        self.sglang_zmq_subscriber = None
        self.tensorrtllm_kv_poller = None
        self.metric_standard: Optional[MetricStandard] = None
        self.drain_manager: Optional[DrainManager] = None
        self.drain_only = False
        self.engine_base_url: Optional[str] = None
        self.engine_metrics_url: Optional[str] = None
        self.pod_identifier: Optional[str] = None
        self.model_name: Optional[str] = None
        self.kv_sync_mode: str = KV_SYNC_MODE_REDIS
        self.memory_kv_manager = None


TIMEOUT = float(os.getenv("REQUEST_TIMEOUT", "30.0"))

logging.basicConfig(level=logging.INFO)


def _log_subscriber_task_exception(name: str):
    def _callback(task: "asyncio.Task") -> None:
        if task.cancelled():
            return
        exc = task.exception()
        if exc is not None:
            logging.getLogger(__name__).error(
                "%s background task exited with exception: %s", name, exc, exc_info=exc)

    return _callback


logger = logging.getLogger(__name__)

router = APIRouter()


def get_app_state(app: FastAPI) -> AppState:
    if not hasattr(app.state, 'app_state'):  # type: ignore
        setattr(app.state, 'app_state', AppState())  # type: ignore
    return getattr(app.state, 'app_state')  # type: ignore


@asynccontextmanager
async def lifespan(app: FastAPI):
    state = get_app_state(app)
    state.client = httpx.AsyncClient(
        limits=httpx.Limits(
            max_keepalive_connections=200,
            keepalive_expiry=60,
            max_connections=300,
        ),
        timeout=httpx.Timeout(TIMEOUT),
        follow_redirects=True,
    )

    if state.drain_only:
        async with state.client:
            yield
        return

    state.kv_sync_mode = get_kv_event_sync_mode()
    if state.kv_sync_mode == KV_SYNC_MODE_MEMORY:
        state.memory_kv_manager = get_memory_kv_manager()
        state.redis_client = None
        logger.info("KV event sync mode: memory (stream to registered routers)")
    else:
        try:
            redis_client = get_redis_client()
            await redis_client.connect()
            state.redis_client = redis_client
            logger.info("Redis client initialized successfully")
        except Exception as e:
            logger.warning("Failed to initialize Redis client:%s",e)
            state.redis_client = None

    try:
        event_publisher = get_event_publisher()
        state.event_publisher = event_publisher

        pod_identifier = state.pod_identifier
        model_name = state.model_name

        engine = state.metric_standard.engine if state.metric_standard else None

        if pod_identifier and model_name and engine in (
                EngineType.VLLM, EngineType.TENSORRTLLM):
            # TensorRT-LLM buffered events are normalized to vLLM event types.
            vllm_kv_cache_handler = get_vllm_kv_cache_handler(state.memory_kv_manager)
            for event_type in (
                EventType.VLLM_BLOCK_STORED,
                EventType.VLLM_BLOCK_REMOVED,
                EventType.VLLM_ALL_BLOCKS_CLEARED,
            ):
                event_publisher.subscribe(event_type, vllm_kv_cache_handler)
            if engine == EngineType.VLLM:
                logger.info("vLLM KV-cache event handler registered")
            else:
                logger.info("TensorRT-LLM KV-cache event handler registered (vLLM-compatible)")
        elif pod_identifier and model_name and engine == EngineType.SGLANG:
            sglang_kv_cache_handler = get_sglang_kv_cache_handler(state.memory_kv_manager)
            for event_type in (
                EventType.SGLANG_BLOCK_STORED,
                EventType.SGLANG_BLOCK_REMOVED,
                EventType.SGLANG_ALL_BLOCKS_CLEARED,
            ):
                event_publisher.subscribe(event_type, sglang_kv_cache_handler)
            logger.info("SGLang KV-cache event handler registered")
        else:
            logger.info("Pod identifier or model name not provided, skipping event handler registration")

        await event_publisher.start()
        logger.info("Event publisher started successfully")

    except Exception as e:
        logger.error("Failed to initialize event system: %s",e )
        state.event_publisher = None

    state.vllm_zmq_subscriber = None
    state.sglang_zmq_subscriber = None
    state.tensorrtllm_kv_poller = None

    if (state.metric_standard and
            state.metric_standard.engine == EngineType.VLLM and
            state.pod_identifier and
            state.model_name):

        try:
            vllm_zmq_subscriber = get_vllm_zmq_subscriber(
                state.pod_identifier,
                state.model_name
            )
            vllm_task = asyncio.create_task(vllm_zmq_subscriber.start())
            vllm_task.add_done_callback(_log_subscriber_task_exception("vLLM ZMQ subscriber"))
            state.vllm_zmq_subscriber = vllm_zmq_subscriber
            logger.info("vLLM ZMQ subscriber initialized successfully")
        except Exception as e:
            logger.warning("Failed to initialize vLLM ZMQ subscriber: %s", e)
    elif (state.metric_standard and
          state.metric_standard.engine == EngineType.SGLANG and
          state.pod_identifier and
          state.model_name):
        try:
            sglang_zmq_subscriber = get_sglang_zmq_subscriber(
                state.pod_identifier,
                state.model_name
            )
            sglang_task = asyncio.create_task(sglang_zmq_subscriber.start())
            sglang_task.add_done_callback(_log_subscriber_task_exception("SGLang ZMQ subscriber"))
            state.sglang_zmq_subscriber = sglang_zmq_subscriber
            logger.info("SGLang ZMQ subscriber initialized successfully")
        except Exception as e:
            logger.warning("Failed to initialize SGLang ZMQ subscriber: %s", e)
    elif (state.metric_standard and
          state.metric_standard.engine == EngineType.TENSORRTLLM and
          state.pod_identifier and
          state.model_name and
          state.engine_base_url):
        try:
            poller = get_tensorrtllm_kv_event_poller(
                state.engine_base_url,
                state.pod_identifier,
                state.model_name,
                client=state.client,
            )
            poller_task = asyncio.create_task(poller.start())
            poller_task.add_done_callback(
                _log_subscriber_task_exception("TensorRT-LLM KV event poller"))
            state.tensorrtllm_kv_poller = poller
            logger.info("TensorRT-LLM KV event poller initialized successfully")
        except Exception as e:
            logger.warning("Failed to initialize TensorRT-LLM KV event poller: %s", e)

    yield

    cleanup_tasks = []

    if state.vllm_zmq_subscriber:
        cleanup_tasks.append(('vLLM ZMQ subscriber', state.vllm_zmq_subscriber.stop()))

    if state.sglang_zmq_subscriber:
        cleanup_tasks.append(('SGLang ZMQ subscriber', state.sglang_zmq_subscriber.stop()))

    if state.tensorrtllm_kv_poller:
        cleanup_tasks.append(('TensorRT-LLM KV event poller', state.tensorrtllm_kv_poller.stop()))

    if state.event_publisher:
        cleanup_tasks.append(('Event system', state.event_publisher.stop()))

    if state.memory_kv_manager:
        cleanup_tasks.append(('Memory KV manager', state.memory_kv_manager.close()))

    if state.redis_client:
        cleanup_tasks.append(('Redis client', state.redis_client.disconnect()))

    if state.client:
        cleanup_tasks.append(('HTTP client', state.client.aclose()))

    for name, task in cleanup_tasks:
        try:
            await asyncio.wait_for(task, timeout=5.0)
            logger.info(f"{name} stopped")
        except asyncio.TimeoutError:
            logger.warning(f"{name} cleanup timed out")
        except Exception as e:
            logger.error(f"Error stopping {name}: {e}")


@router.get("/health", tags=["Health"])
async def health_check() -> JSONResponse:
    return JSONResponse(
        content={"status": "healthy", "service": "runtime"},
        status_code=200
    )


@router.post("/kvcache/routers/register", tags=["KVCache"])
async def register_router(request: Request) -> StreamingResponse:
    """Register a router instance and stream KV events to it.

    Request body:
    - router_id: str - Unique identifier of the router instance; a new
      registration replaces the stream of the same router

    The response is an application/x-ndjson stream that stays open until the
    router closes it. Every line is a JSON object
    {"model_name": str, "events": [...]} with stored/removed/cleared events of
    standardized block hashes. The stream starts with the full block set as
    stored events, and carries an empty heartbeat line when it is otherwise
    idle. Events always belong to this runtime's pod: the router attributes
    them to the pod it connected to.
    """
    state = get_app_state(request.app)
    if state.kv_sync_mode != KV_SYNC_MODE_MEMORY or state.memory_kv_manager is None:
        raise HTTPException(
            status_code=409,
            detail="Runtime is not in memory KV event sync mode "
                   "(set KV_EVENT_SYNC_MODE=memory)")

    try:
        body = await request.json()
    except Exception:
        raise HTTPException(status_code=400, detail="Invalid JSON body")
    if not isinstance(body, dict):
        raise HTTPException(
            status_code=400, detail="Request body must be a JSON object")

    router_id = body.get("router_id")
    if not isinstance(router_id, str) or not router_id:
        raise HTTPException(
            status_code=400, detail="router_id must be a non-empty string")

    manager = state.memory_kv_manager
    try:
        stream = manager.open_stream(router_id)
    except RouterStreamUnavailable as e:
        raise HTTPException(status_code=503, detail=str(e))
    return _RouterStreamResponse(manager, stream)


class _RouterStreamResponse(StreamingResponse):
    """Sends a router stream through MemoryKVCacheManager.serve, which
    cancels the response once the stream has ended but the response has
    not."""

    def __init__(self, manager: MemoryKVCacheManager, stream: RouterStream):
        super().__init__(manager.iter_stream(stream),
                         media_type="application/x-ndjson")
        self._manager = manager
        self._stream = stream

    async def __call__(self, scope, receive, send) -> None:
        await self._manager.serve(
            self._stream,
            functools.partial(super().__call__, scope, receive, send))


@router.get("/metrics", tags=["Metrics"])
async def get_metrics(request: Request) -> Response:
    try:
        state = get_app_state(request.app)

        response = await state.client.get(state.engine_metrics_url)
        response.raise_for_status()

        processed_content = await process_metrics(
            response.text,
            state.metric_standard
        )

        return Response(
            content=processed_content,
            media_type="text/plain; charset=utf-8"
        )

    except httpx.HTTPError as e:
        logger.error("Failed to fetch metrics: %s",e)
        raise HTTPException(
            status_code=502,
            detail=f"Failed to fetch metrics from engine: {str(e)}"
        )
    except Exception as e:
        logger.error("Error processing metrics: %s",e)
        raise HTTPException(
            status_code=500,
            detail=f"Error processing metrics: {str(e)}"
        )


async def drain(request: Request) -> JSONResponse:
    state = get_app_state(request.app)
    result = await state.drain_manager.drain(state.client)
    # HTTP lifecycle hooks may ignore the status code; 503 is for API clients.
    return JSONResponse({"status": result}, status_code=200 if result == "drained" else 503)


def create_application(args: argparse.Namespace) -> FastAPI:
    app = FastAPI(lifespan=lifespan)

    state = get_app_state(app)
    state.drain_only = getattr(args, "drain_only", False)
    if args.engine:
        state.metric_standard = MetricStandard(args.engine)
    state.engine_base_url = args.engine_base_url
    state.engine_metrics_url = args.engine_base_url + args.engine_metrics_path
    state.pod_identifier = args.pod
    state.model_name = args.model

    if state.drain_only:
        app.add_api_route("/health", health_check, methods=["GET"])
    else:
        app.include_router(router)

    if state.drain_only or "DRAIN_BUDGET_SECONDS" in os.environ:
        budget = int(os.getenv("DRAIN_BUDGET_SECONDS", "0"))
        buffer = int(os.getenv("DRAIN_BUFFER_SECONDS", "0"))
        if budget <= 0 or not 0 <= buffer <= 30:
            raise ValueError("Drain requires a positive budget and a KV buffer between 0 and 30 seconds")
        state.drain_manager = DrainManager(state.engine_metrics_url, state.metric_standard, budget, buffer)
        app.add_api_route("/drain", drain, methods=["GET"])

    logger.info("Application configured for engine: %s", args.engine)
    logger.info("Engine base URL: %s", args.engine_base_url)
    logger.info("Engine metrics URL: %s%s", args.engine_base_url, args.engine_metrics_path)
    logger.info("Pod: %s", args.pod)
    logger.info("Model: %s", args.model)

    return app


def parse_arguments() -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Metric Collector Service",
        formatter_class=argparse.ArgumentDefaultsHelpFormatter,
    )

    parser.add_argument("--drain-only", action="store_true", help="Serve only health and drain endpoints")
    parser.add_argument(
        "-E", "--engine",
        type=str,
        help="Inference engine name"
    )

    parser.add_argument(
        "-H", "--host",
        type=str,
        default="0.0.0.0",
        help="Host address to bind the server"
    )

    parser.add_argument(
        "-P", "--port",
        type=int,
        default=9000,
        help="Port number to bind the server"
    )

    parser.add_argument(
        "-B", "--engine-base-url",
        type=str,
        default="http://localhost:8000",
        help="Base URL of the engine server"
    )

    parser.add_argument(
        "-M", "--engine-metrics-path",
        type=str,
        default="/metrics",
        help="Metrics endpoint path"
    )

    parser.add_argument(
        "-I", "--pod",
        type=str,
        help="Pod identifier"
    )

    parser.add_argument(
        "-N", "--model",
        type=str,
        help="Model name"
    )

    args = parser.parse_args()
    if not args.drain_only and not (args.engine and args.pod and args.model):
        parser.error("--engine, --pod and --model are required unless --drain-only is set")
    return args


# Bound of the graceful shutdown. Connections whose client does not read
# never close: closing them waits until the pending response data is sent.
GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS = 10


class _Server(uvicorn.Server):
    def __init__(self, config: uvicorn.Config):
        if config.timeout_graceful_shutdown is None:
            config.timeout_graceful_shutdown = GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS
        super().__init__(config)

    async def shutdown(self, sockets=None) -> None:
        # Router KV event streams never end on their own, and the server
        # waits for open requests to finish before shutting down.
        app_state = getattr(self.config.app.state, "app_state", None)
        if app_state is not None and app_state.memory_kv_manager is not None:
            await app_state.memory_kv_manager.close()
        await super().shutdown(sockets=sockets)


def main() -> None:
    try:
        args = parse_arguments()
        app = create_application(args)

        logger.info("Starting service on %s:%s", args.host, args.port)

        _Server(uvicorn.Config(
            app,
            host=args.host,
            port=args.port,
            log_level="info"
        )).run()

    except KeyboardInterrupt:
        logger.info("Service stopped by user")
    except Exception as e:
        logger.error("Failed to start service: %s",e)
        raise


@router.post("/v1/load_lora_adapter", tags=["LoRA"])
async def load_lora_adapter(request: Request, background_tasks: BackgroundTasks) -> JSONResponse:
    """
    Load LoRA adapter with integrated download capability.

    Request body should contain:
    - lora_name: str - Name of the LoRA adapter
    - source: str (optional) - Source URL for downloading (s3://, obs://, pvc://, or HuggingFace)
    - output_dir: str (optional) - Directory to download the adapter to
    - config: dict (optional) - Download configuration (access_key, secret_key, endpoint, hf_token, etc.)
    - max_workers: int (optional) - Number of parallel workers for download (default: 8)
    - async_download: bool (optional) - Whether to run download in background (default: False)
    """
    try:
        state = get_app_state(request.app)
        body = await request.json()
        # Extract parameters
        lora_name = body.get("lora_name")
        lora_path = body.get("output_dir")
        source = body.get("source")
        output_dir = body.get("output_dir")
        config = load_config(body.get("config", {}))
        max_workers = body.get("max_workers", 8)
        async_download = body.get("async_download", False)

        def download_and_load_task():
            try:
                logger.info(f"Downloading LoRA adapter from {source} to {output_dir}")
                download_model(source, output_dir, config, max_workers)
                logger.info("LoRA adapter download completed: %s -> %s", source, output_dir)

                # Load the adapter
                load_body = {
                    "lora_name": lora_name,
                    "lora_path": lora_path
                }

                # Make synchronous request to engine
                with httpx.Client(timeout=httpx.Timeout(TIMEOUT)) as sync_client:
                    response = sync_client.post(f"{state.engine_base_url}/v1/load_lora_adapter", json=load_body)
                    if response.status_code >= 400:
                        error_detail = f"HTTP {response.status_code}: {response.text}"
                        logger.error(f"Engine request failed: {error_detail}")
                        raise Exception(error_detail)
                    logger.info(f"LoRA adapter loaded successfully: {lora_name}")
                    return response.json()

            except Exception as e:
                logger.error("Error in download and load task: %s",e)
                raise

        if async_download:
            # Run download and load in background
            background_tasks.add_task(download_and_load_task)
            return JSONResponse(
                content={
                    "status": "started",
                    "message": "LoRA adapter download and load started in background",
                    "lora_name": lora_name,
                    "source": source,
                    "output_dir": output_dir
                },
                status_code=202
            )
        else:
            # Run synchronously but in a thread pool to avoid blocking the event loop
            logger.info(f"Downloading LoRA adapter from {source} to {output_dir}")

            # Run the blocking download_model function in FastAPI's optimized thread pool
            await run_in_threadpool(download_model, source, output_dir, config, max_workers)

            logger.info(f"LoRA adapter download completed: {source} -> {output_dir}")

            # Load the adapter
            load_body = {
                "lora_name": lora_name,
                "lora_path": lora_path
            }

            response = await state.client.post(f"{state.engine_base_url}/v1/load_lora_adapter", json=load_body)
            if response.status_code >= 400:
                error_detail = f"HTTP {response.status_code}: {response.text}"
                logger.error(f"Engine request failed: {error_detail}")
                raise HTTPException(status_code=response.status_code, detail=error_detail)

            try:
                response_content = response.json()
            except (json.JSONDecodeError, ValueError):
                response_content = {"message": response.text}

            return JSONResponse(content=response_content, status_code=response.status_code)

    except HTTPException:
        raise
    except Exception as e:
        logger.error(f"Error loading LoRA adapter: {e}")
        raise HTTPException(status_code=500, detail=str(e))


@router.post("/v1/unload_lora_adapter", tags=["LoRA"])
async def unload_lora_adapter(request: Request) -> JSONResponse:
    try:
        state = get_app_state(request.app)
        body = await request.json()
        response = await state.client.post(f"{state.engine_base_url}/v1/unload_lora_adapter", json=body)
        if response.status_code >= 400:
            error_detail = f"HTTP {response.status_code}: {response.text}"
            logger.error(f"Engine request failed: {error_detail}")
            raise HTTPException(status_code=response.status_code, detail=error_detail)

        try:
            response_content = response.json()
        except (json.JSONDecodeError, ValueError):
            response_content = {"message": response.text}

        return JSONResponse(content=response_content, status_code=response.status_code)
    except HTTPException:
        raise
    except Exception as e:
        logger.error(f"Error unloading LoRA adapter: {e}")
        raise HTTPException(status_code=500, detail=str(e))


@router.post("/v1/download_model", tags=["Download"])
async def download_model_endpoint(request: Request, background_tasks: BackgroundTasks) -> JSONResponse:
    """
    Download model from various sources (S3, OBS, PVC, HuggingFace)

    Request body should contain:
    - source: str - Model source URL (s3://, obs://, pvc://, or HuggingFace model name)
    - output_dir: str - Local directory to save the model
    - config: dict - Configuration for the downloader (access_key, secret_key, endpoint, hf_token, etc.)
    - max_workers: int (optional) - Number of parallel workers for download (default: 8)
    - async_download: bool (optional) - Whether to run download in background (default: False)
    """
    try:
        body = await request.json()

        # Validate required parameters
        source = body.get("source")
        output_dir = body.get("output_dir")
        config = load_config(body.get("config", {}))
        max_workers = body.get("max_workers", 8)
        async_download = body.get("async_download", False)

        if not source:
            raise HTTPException(status_code=400, detail="Missing required parameter: source")
        if not output_dir:
            raise HTTPException(status_code=400, detail="Missing required parameter: output_dir")

        logger.info(f"Starting model download from {source} to {output_dir}")

        def download_task():
            try:
                download_model(source, output_dir, config, max_workers)
                logger.info(f"Model download completed successfully: {source} -> {output_dir}")
            except Exception as e:
                logger.error(f"Model download failed: {e}")
                raise

        if async_download:
            # Run download in background
            background_tasks.add_task(download_task)
            return JSONResponse(
                content={
                    "status": "started",
                    "message": "Model download started in background",
                    "source": source,
                    "output_dir": output_dir
                },
                status_code=202
            )
        else:
            # Run download synchronously but in FastAPI's optimized thread pool to avoid blocking the event loop
            await run_in_threadpool(download_model, source, output_dir, config, max_workers)
            logger.info(f"Model download completed successfully: {source} -> {output_dir}")

            return JSONResponse(
                content={
                    "status": "completed",
                    "message": "Model download completed successfully",
                    "source": source,
                    "output_dir": output_dir
                },
                status_code=200
            )

    except HTTPException:
        raise
    except Exception as e:
        logger.error(f"Error in download endpoint: {e}")
        raise HTTPException(status_code=500, detail=f"Download failed: {str(e)}")


if __name__ == "__main__":
    main()
