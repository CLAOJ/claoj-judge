# CLAOJ override of tiervnoj's dmoj/executors/GO.py (copied over it by
# claoj-judge/Dockerfile). Only change: GOCACHE.
#
# Upstream gives every compile a fresh, empty GOCACHE. Go >= 1.20 ships no
# prebuilt standard library, so each compile rebuilt runtime/fmt/os/... from
# source: ~10 s per submission, and past the 20 s limit when several judges
# self-test at once. The image now builds std into GOCACHE once (`go build std`
# in the Dockerfile) and every compile shares it (0.5 s). Cache entries are
# keyed by a hash of their inputs, so one compile cannot change what another
# gets; the cache lives in the container and resets when it is recreated.
import re
from typing import Dict, List

from dmoj.cptbox.filesystem_policies import RecursiveDir
from dmoj.error import CompileError
from dmoj.executors.base_executor import VersionFlags
from dmoj.executors.compiled_executor import CompiledExecutor

reinline_comment = re.compile(br'//.*?(?=[\r\n])')
recomment = re.compile(br'/\*.*?\*/', re.DOTALL)
repackage = re.compile(br'\s*package\s+main\b')


GOCACHE = '/home/judge/.cache/go-build'


def decomment(x: bytes) -> bytes:
    return reinline_comment.sub(b'', recomment.sub(b'', x))


class Executor(CompiledExecutor):
    ext = 'go'
    nproc = -1
    data_grace = 98304  # Go uses data segment for heap arena map
    address_grace = 786432
    command = 'go'
    syscalls = ['mincore', 'pselect6', 'mlock', 'setrlimit', 'eventfd2']
    compiler_syscalls = ['copy_file_range', 'setrlimit', 'pidfd_open', 'pidfd_send_signal', 'capget']
    compiler_time_limit = 20
    compiler_read_fs = [RecursiveDir(GOCACHE)]
    compiler_write_fs = [RecursiveDir(GOCACHE)]
    test_name = 'echo'
    test_program = """\
package main

import "os"
import "fmt"
import "bufio"

func main() {
    bio := bufio.NewReader(os.Stdin)
    text, _ := bio.ReadString(0)
    fmt.Print(text)
}"""

    def get_compile_env(self) -> Dict[str, str]:
        return {
            # Disable cgo, as it may be used for nefarious things, like linking
            # against arbitrary libraries.
            'CGO_ENABLED': '0',
            # Shared, prebuilt with std (see the top of this file). The
            # Dockerfile's `go build std` must use this same env, or its
            # cache entries won't match.
            'GOCACHE': GOCACHE,
            # We need to set GOPATH to something on Go 1.16+.
            'GOPATH': '/nonexistent-path',
        }

    def get_compile_args(self) -> List[str]:
        command = self.get_command()
        assert command is not None
        assert self._code is not None
        return [command, 'build', self._code]

    @classmethod
    def get_version_flags(cls, command: str) -> List[VersionFlags]:
        return ['version']

    def create_files(self, problem_id: str, source_code: bytes, *args, **kwargs) -> None:
        source_lines = decomment(source_code).strip().split(b'\n')
        if not repackage.match(source_lines[0]):
            raise CompileError(b'Your code must be defined in package main.\n')
        super().create_files(problem_id, source_code, *args, **kwargs)
