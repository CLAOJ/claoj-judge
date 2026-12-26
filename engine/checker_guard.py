"""Keeps a broken checker from holding the judge. It ends the submission with an
internal error (the setter's fault, not a WA) instead of failing test by test.
Installed as dmoj/utils/checker_guard.py; engine/patch wires it in."""

import resource
import time

from dmoj.checkers import bridged
from dmoj.error import InternalError

# Checker time per submission, all tests. The most seen on prod is about 23 s,
# loading the data included. One call that never returns is ended by the
# engine itself, after 60 s without a message from the worker.
TOTAL_SECONDS = 120
# A Python checker runs in the worker, outside the sandbox, and could take all
# memory of the host.
MEMORY_BYTES = 4 << 30


def run(grader, checker, *args, **kwargs):
    soft, hard = resource.getrlimit(resource.RLIMIT_AS)
    limit_memory = checker.func is not bridged.check  # that one runs in the sandbox
    if limit_memory:
        resource.setrlimit(resource.RLIMIT_AS, (MEMORY_BYTES, hard))
    start = time.monotonic()
    try:
        result = checker(*args, **kwargs)
    finally:
        if limit_memory:
            resource.setrlimit(resource.RLIMIT_AS, (soft, hard))
    grader.checker_seconds = getattr(grader, 'checker_seconds', 0) + time.monotonic() - start
    if grader.checker_seconds > TOTAL_SECONDS:
        raise InternalError(f'checker too slow: over {TOTAL_SECONDS} seconds in total')
    return result


def communicate(process, **kwargs):
    try:
        output = process.communicate(**kwargs)
    except BaseException:
        process.kill()  # e.g. endless output; the worker can't exit before it ends
        raise
    if process.is_tle:
        raise InternalError('checker timed out')
    return output
