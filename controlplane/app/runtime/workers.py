"""Bounded pool of daemon worker threads.

concurrent.futures pools are joined at interpreter exit, so a running job would
block a control-plane restart until it finished. Work here runs in daemon
threads instead: on shutdown the threads die, the job containers keep running,
and the next process re-attaches to them (see jobs.reconcile).
"""

import itertools
import logging
import threading

log = logging.getLogger(__name__)


class DaemonPool:
    def __init__(self, size: int, name: str):
        self._slots = threading.BoundedSemaphore(size)
        self._name = name
        self._ids = itertools.count(1)

    def submit(self, fn, *args) -> None:
        def run():
            with self._slots:
                try:
                    fn(*args)
                except Exception:  # noqa: BLE001 - keep the worker failure visible in logs
                    log.exception("%s worker failed", self._name)

        threading.Thread(target=run, daemon=True, name=f"{self._name}-{next(self._ids)}").start()
