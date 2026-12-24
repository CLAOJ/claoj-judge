# Agent + the v1 grading engine. Build the tiervnoj image first
# (CLAOJ/claoj-docker/judge/tiervnoj -> claoj/judge-tiervnoj).
ARG TIERVNOJ_IMAGE=claoj/judge-tiervnoj

FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /claoj-judge .

FROM ${TIERVNOJ_IMAGE}
# GO executor with a shared, prebuilt std cache (see tiervnoj/GO.py). The env
# here must match GO.py's get_compile_env, or the cache entries won't be hit.
COPY tiervnoj/GO.py /judge/dmoj/executors/GO.py
RUN runuser -u judge -- env CGO_ENABLED=0 GOPATH=/nonexistent-path \
        GOCACHE=/home/judge/.cache/go-build go build std
# `python -m compileall` puts the submission directory on sys.path, so a problem
# whose code is a stdlib module name (nt -> nt.py) runs the submission while
# compiling and times out as CE. Drop that entry first. `-I` would do the same
# but Python 2 and PyPy 2 share this command and don't have it.
RUN f=/judge/dmoj/executors/python_executor.py; \
    sed -i "s/'-m', 'compileall', '-q', self._dir\]/'-c', 'import sys; sys.path.pop(0); import compileall; sys.exit(not compileall.compile_dir(sys.argv[1], quiet=1))', self._dir]/" $f \
    && grep -q 'sys.path.pop(0)' $f && python3 -m py_compile $f
COPY --from=build /claoj-judge /usr/local/bin/claoj-judge
# Runs as root: the tiervnoj entry script drops to the judge user itself.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/claoj-judge"]
