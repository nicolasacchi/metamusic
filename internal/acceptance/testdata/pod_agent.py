"""The real pod agent (worker/src/mmworker/agent.py) as TestAcceptance_Bulk_RealAgent's pod: standard library only, no GPU.

Real: the environment check, the poll loop and its supervisor thread, the take parser, process(), the start handshake, the
uploader and the Terminator, all over loopback HTTP. Replaced through the seams Agent offers: the weight download, the model
(FakePipeline), the wall clock (the test's, which runs faster) and the RunPod API's address.

A take's style steers its render with the markers of the Go simulator: fake:slow=<s>, fake:fail=worker_error."""

from __future__ import annotations

import os
import re
import sys
import time
from collections.abc import Callable
from pathlib import Path
from typing import Any

from mmworker import agent, engines, hubfetch
from mmworker.env import WEIGHTS_3B, WEIGHTS_VAE
from mmworker.pipeline import FakePipeline
from mmworker.terminate import Terminator

BASE, WALL, SCALE = (float(x) for x in os.environ["MM_TEST_CLOCK"].split(","))
AUDIO = Path(os.environ["MM_TEST_AUDIO"])


def clock() -> float:
    return BASE + (time.time() - WALL) * SCALE


def sleep(s: float) -> None:
    time.sleep(s / SCALE)


def fetch(repo: str, revision: str, hub: Path, **kw: Any) -> list[str]:
    if repo != WEIGHTS_3B or not hubfetch.REV_RE.match(revision) or not hub.is_absolute():
        raise ValueError(f"unexpected weights {repo}@{revision} in {hub}")
    return []


def load(env: dict[str, str]) -> Any:
    engines.preflight(env)
    files = {"result.json": b'{"truncated":{"abc":false,"semantic":false}}'}

    def render(kwargs: dict[str, Any], cancelled: Callable[[], bool]) -> None:
        slow = re.search(r"fake:slow=(\d+)", kwargs["style"])
        end = clock() + (int(slow[1]) if slow else 0)
        while clock() < end:
            if cancelled():
                raise RuntimeError("cancelled")
            time.sleep(0.01)
        if "fake:fail=worker_error" in kwargs["style"]:
            raise RuntimeError("simulated pipeline failure")
        flac = min(AUDIO.glob("*.flac"))  # every take gets its own audio: equal frames are DUPLICATE_AUDIO at ingest
        files["audio.flac"] = flac.read_bytes()
        flac.unlink()

    weights = {WEIGHTS_3B: env["MM_YUE2_3B_REVISION"], WEIGHTS_VAE: env["MM_YUE2_VAE_REVISION"]}
    return engines.adapt(FakePipeline(weights=weights, files=files, on_call=render))


def main() -> int:
    if os.environ["MODE"] != "agent":
        print(f"MODE={os.environ['MODE']}", file=sys.stderr)
        return 2
    term = Terminator(os.environ["RUNPOD_POD_ID"], os.environ["RUNPOD_API_KEY"], api=os.environ["MM_TEST_RUNPOD_API"],
                      clock=clock, sleep=sleep)
    return agent.Agent(os.environ, clock=clock, sleep=sleep, fetch=fetch, loader=load, terminator=term,
                       tick_s=agent.TICK_S / SCALE).run()


if __name__ == "__main__":
    sys.exit(main())
