# Compilers and interpreters of the CLAOJ judge, nothing else. Changes rarely.
#
# Every version is pinned: Debian packages come from snapshot.debian.org at a
# fixed date, the rest by version number. A rebuild gives the same toolchain,
# so a submission cannot start failing because some mirror moved on. To upgrade,
# change the dates/versions below and re-check every language before deploying.
FROM debian:sid-20250811

ARG DEBIAN_SNAPSHOT=20250825T000000Z
# Go and Java 21 were added later than the rest.
ARG DEBIAN_SNAPSHOT_JAVA_GO=20251128T140000Z
ARG SCRATCH_RUN_VERSION=0.1.5
ARG PYPY_VERSION=7.3.20
ARG PYPY3_PYTHON=3.11
ARG KOTLIN_VERSION=2.2.21
ARG RUST_VERSION=1.91.1

SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
ENV DEBIAN_FRONTEND=noninteractive

COPY use-snapshot /usr/local/sbin/
RUN use-snapshot "$DEBIAN_SNAPSHOT"; \
    apt-get install -y --no-install-recommends \
        curl file gcc g++ python3-full python3-pip python3-dev python3-setuptools python3-wheel cython3 \
        libseccomp-dev bzip2 gzip python2 fp-compiler libxtst6 tini ca-certificates-java \
        openjdk-8-jdk-headless openjdk-8-jre-headless; \
    mkdir -p /etc/perl; \
    use-snapshot "$DEBIAN_SNAPSHOT_JAVA_GO"; \
    apt-get install -y --no-install-recommends \
        openjdk-21-jdk-headless openjdk-21-jre-headless golang unzip; \
    apt-get clean; rm -rf /var/lib/apt/lists/*; \
    useradd -m judge

RUN cd /tmp; \
    curl -fsSL -o s.zip "https://github.com/VNOI-Admin/scratch-run/releases/download/${SCRATCH_RUN_VERSION}/scratch-run_${SCRATCH_RUN_VERSION}_linux_amd64.zip"; \
    unzip -q s.zip scratch-run -d /usr/bin; \
    curl -fsSL -o k.zip "https://github.com/JetBrains/kotlin/releases/download/v${KOTLIN_VERSION}/kotlin-compiler-${KOTLIN_VERSION}.zip"; \
    unzip -q k.zip; mv kotlinc /opt/kotlin; \
    for v in "2 2.7" "3 ${PYPY3_PYTHON}"; do set -- $v; \
        mkdir "/opt/pypy$1"; \
        curl -fsSL "https://downloads.python.org/pypy/pypy$2-v${PYPY_VERSION}-linux64.tar.bz2" | tar xj -C "/opt/pypy$1" --strip-components=1; \
        "/opt/pypy$1/bin/pypy" -mcompileall -q "/opt/pypy$1/lib" "/opt/pypy$1/lib-python" >/dev/null 2>&1 || true; \
        rm -f "/opt/pypy$1"/bin/python*; \
    done; \
    chmod a+rx /opt/pypy2/lib /opt/pypy2/lib/*.so*; \
    rm -f /tmp/*.zip

# "minimal": no docs, clippy or rustfmt.
RUN runuser judge -c "curl -fsSL https://sh.rustup.rs | sh -s -- -y --profile minimal --default-toolchain ${RUST_VERSION}"

# The judge user owns .cargo/bin, so it comes last: root must never find a
# system command there first.
ENV PATH="/opt/kotlin/bin:/opt/pypy2/bin:/opt/pypy3/bin:${PATH}:/home/judge/.cargo/bin"

# testlib and precompiled headers. GCC only uses a precompiled header when the
# target CPU flags match exactly, so the CPU is named here instead of "native"
# (this image is built on GitHub, not on the judge). The judge image tells the
# C and C++ executors to use the same value.
ARG JUDGE_MARCH=broadwell
ENV JUDGE_MARCH=${JUDGE_MARCH}
COPY testlib.h testlib_themis_cms.h /usr/include/
COPY precompile /usr/local/sbin/
RUN precompile
