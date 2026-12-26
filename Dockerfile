# The judge: compilers (runtimes/) + grading engine (VNOI-Admin/judge-server, a
# DMOJ fork) + the CLAOJ agent.
ARG RUNTIMES=ghcr.io/claoj/claoj-judge-runtimes:latest

FROM golang:1.25-alpine AS agent
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /claoj-judge .

FROM ${RUNTIMES}
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
ARG ENGINE_COMMIT=2375961747a412db42e63dc13a8010ba4df68e29
COPY engine/ /tmp/engine/
RUN mkdir /judge /problems; \
    curl -fsSL "https://github.com/VNOI-Admin/judge-server/archive/${ENGINE_COMMIT}.tar.gz" | tar xz -C /judge --strip-components=1; \
    # GO executor with a shared, prebuilt std cache (see engine/GO.py).
    cp /tmp/engine/GO.py /judge/dmoj/executors/GO.py; \
    cp /tmp/engine/checker_guard.py /judge/dmoj/utils/; \
    /tmp/engine/patch; \
    python3 -m venv --prompt=DMOJ /env; \
    /env/bin/pip3 install --no-cache-dir -r /tmp/engine/requirements.txt; \
    # Not for the CPU of the CI runner (the default): it dies with SIGILL on an older judge host.
    cd /judge; DMOJ_TARGET_ARCH=$JUDGE_MARCH /env/bin/pip3 install --no-cache-dir --no-build-isolation --no-deps -e .; \
    mkdir -p /usr/lib/fpc; cp asset/Windows.pas /usr/lib/fpc/; fpc -Fe/dev/stderr -O2 /usr/lib/fpc/Windows.pas
# Crates of the RUST executor, so a submission compiles without network.
RUN mkdir -p /tmp/rust/src; cd /tmp/rust; \
    sed '/^CARGO_TOML/,/^"""/!d;//d' /judge/dmoj/executors/RUST.py > Cargo.toml; \
    sed '/^TEST_PROGRAM/,/^"""/!d;//d' /judge/dmoj/executors/RUST.py > src/main.rs; \
    chown -R judge: .; runuser -u judge -- /home/judge/.cargo/bin/cargo fetch; \
    # The env must match GO.py's get_compile_env, or the cache is not used.
    runuser -u judge -- env CGO_ENABLED=0 GOPATH=/nonexistent-path GOCACHE=/home/judge/.cache/go-build go build std; \
    cd /; rm -rf /tmp/rust /tmp/engine
RUN set +u; HOME=~judge; . ~judge/.profile; \
    runuser -u judge -w PATH -- /env/bin/dmoj-autoconf -V > /judge-runtime-paths.yml; \
    echo '  crt_x86_in_lib32: true' >> /judge-runtime-paths.yml
COPY engine/judge.yml /judge/judge.yml
COPY smoke-test /usr/local/bin/
COPY --from=agent /claoj-judge /usr/local/bin/claoj-judge
# Runs as root: the engine's entry script drops to the judge user itself.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/claoj-judge"]
