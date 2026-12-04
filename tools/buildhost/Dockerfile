# A local stand-in for the build host (release-workflow.md section 2), for contributors who do not have it.
# Debian trixie arm64 like the build host: its armhf GCC 14.2 builds the committed hook binaries
# byte for byte (tests/test_rootfs_overlay.sh compares them), gcc-13 (13.4, as the stock kernel) builds
# hfsplusx.ko, Go 1.27.1 is in /etc/profile.d/buildtools.sh.
#
# On an arm64 machine without 32-bit EL0 (Apple Silicon) armhf programs run through the container
# runtime's qemu-arm binfmt handler (Docker Desktop registers one). That is not the build host:
# see tools/buildhost/README.md for what it can and cannot verify.
FROM --platform=linux/arm64 debian:trixie
ARG GO_VERSION=1.27.1
ARG GO_SHA256=3450b45a3f9ee8568792736a5c5e70a1f2e9b36c35a8f74958c03e51d7d92bec
ENV DEBIAN_FRONTEND=noninteractive
RUN dpkg --add-architecture armhf \
    && apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl git xz-utils zstd patch file make cmake meson ninja-build pkg-config \
        python3 python3-venv bc flex bison kmod libssl-dev libelf-dev \
        gcc g++ gcc-arm-linux-gnueabihf g++-arm-linux-gnueabihf gcc-13-arm-linux-gnueabihf binutils-arm-linux-gnueabihf \
        libc6:armhf libc6-dev:armhf zlib1g-dev:armhf libbz2-dev:armhf \
        e2fsprogs dosfstools mtools util-linux fdisk iproute2 openssl systemd \
        qemu-user fuse3 gdb-multiarch sqlite3 libsqlite3-dev python3-numpy python3-scipy nodejs \
    && rm -rf /var/lib/apt/lists/*
# Not qemu-user-binfmt: a registered qemu-arm handler inside the container would win over the
# runtime's own and the release gate would take its emulated path (release-workflow.md).
RUN curl -fsSL -o /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-arm64.tar.gz" \
    && echo "${GO_SHA256}  /tmp/go.tgz" | sha256sum -c - \
    && tar -C /usr/local -xzf /tmp/go.tgz && rm /tmp/go.tgz \
    && printf 'export PATH=/usr/local/go/bin:$HOME/go/bin:$PATH\nexport GOTOOLCHAIN=local\n' > /etc/profile.d/buildtools.sh
ENV PATH=/usr/local/go/bin:/root/go/bin:$PATH GOTOOLCHAIN=local
WORKDIR /src
