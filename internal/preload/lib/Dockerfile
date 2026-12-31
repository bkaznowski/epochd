# Builds libepochd_preload_ARCH.so (amd64 and arm64) against glibc 2.35 (Ubuntu 22.04), the version
# Redpanda bundles. A library built against an older glibc loads on newer ones,
# not the reverse, so this is the compatibility floor. Run build.sh instead of
# using this directly; it exports the .so to internal/preload/.
#
# The one file also has to load under musl (Alpine). Two things in a default
# Ubuntu build would stop that, so they are switched off:
#
#   - Ubuntu's gcc enables _FORTIFY_SOURCE and the stack protector by default,
#     which turns dprintf into __dprintf_chk and so on; musl has no *_chk.
#   - Linking against libc records a DT_NEEDED on libc.so.6 (and versioned symbol
#     references), and musl's loader has no libc.so.6 to satisfy it. Linking with
#     -nodefaultlibs leaves the library with no dependencies at all: every symbol
#     it uses (dlsym, mmap, getenv, ...) is resolved from the process's own libc
#     when the library is loaded, which is how an LD_PRELOAD library normally
#     reaches libc anyway.
#
# -ftls-model=initial-exec keeps clock_gettime safe in a signal handler (see
# epochd_preload.c). It suits only a library that is there when the program starts,
# which a preloaded one is.
#
# The checks below fail the build if either regresses, and the verify-* stages
# load the finished library into a real glibc and a real musl system and check
# that it moves the clock.
FROM ubuntu:22.04 AS build
RUN apt-get update \
 && apt-get install -y --no-install-recommends gcc libc6-dev binutils \
        gcc-aarch64-linux-gnu libc6-dev-arm64-cross binutils-aarch64-linux-gnu \
 && rm -rf /var/lib/apt/lists/*
COPY epochd_preload.c Dockerfile /src/
# The verify stages run on the build host, so they cover its own architecture;
# internal/preload's tests load the embedded library on each architecture CI runs on.
# "|| exit 1" is needed because `set -e` does not act on a command that starts with "!".
RUN set -eu; mkdir /out; \
    for t in amd64: arm64:aarch64-linux-gnu-; do \
      arch=${t%%:*}; cross=${t#*:}; lib=/out/libepochd_preload_$arch.so; \
      ${cross}gcc -std=gnu11 -shared -fPIC -O2 -Wall -Wextra -Werror \
          -U_FORTIFY_SOURCE -D_FORTIFY_SOURCE=0 -fno-stack-protector \
          -nodefaultlibs -ftls-model=initial-exec \
          $([ $arch = arm64 ] && echo -mno-outline-atomics) \
          -Wl,--build-id=none -Wl,-z,relro,-z,now -s \
          -o $lib /src/epochd_preload.c; \
      echo "--- $arch: dynamic dependencies (must be none) ---"; \
      ! ${cross}readelf -d $lib | grep NEEDED || exit 1; \
      echo "--- $arch: undefined symbols ---"; \
      ${cross}nm -D --undefined-only $lib; \
      echo "--- $arch: must not need glibc-only helpers ---"; \
      ! ${cross}nm -D --undefined-only $lib | grep -E '_chk|__stack_chk|GLIBC_' || exit 1; \
    done; \
    cd /src; sha256sum epochd_preload.c Dockerfile > /out/libepochd_preload.sha256; \
    cd /out; sha256sum libepochd_preload_amd64.so libepochd_preload_arm64.so >> libepochd_preload.sha256

# Besides the libraries, libepochd_preload.sha256: the hashes of what they were built from
# and of the libraries themselves, so that a test notices an edit without a rebuild.
FROM scratch AS artifact
COPY --from=build /out/ /

# --- verification: load the library into real systems ------------------------
FROM ubuntu:22.04 AS verify-glibc
RUN apt-get update \
 && apt-get install -y --no-install-recommends gcc libc6-dev \
 && rm -rf /var/lib/apt/lists/*
ARG TARGETARCH
COPY --from=build /out/libepochd_preload_${TARGETARCH}.so /lib/libepochd_preload.so
COPY verify_load.sh verify_deadlines.sh deadline_test.c /
RUN sh /verify_load.sh /lib/libepochd_preload.so \
 && sh /verify_deadlines.sh /lib/libepochd_preload.so

FROM alpine:3.20 AS verify-musl
RUN apk add --no-cache gcc musl-dev
ARG TARGETARCH
COPY --from=build /out/libepochd_preload_${TARGETARCH}.so /lib/libepochd_preload.so
COPY verify_load.sh verify_deadlines.sh deadline_test.c /
RUN sh /verify_load.sh /lib/libepochd_preload.so \
 && sh /verify_deadlines.sh /lib/libepochd_preload.so
