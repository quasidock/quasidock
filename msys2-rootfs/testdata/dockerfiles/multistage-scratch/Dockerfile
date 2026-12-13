FROM msys2:base AS builder
RUN pacman-key --init && \
    pacman-key --populate msys2 && \
    pacman -Sy --noconfirm mingw-w64-ucrt-x86_64-jq && \
    mkdir -p /dist && \
    cp /ucrt64/bin/jq.exe /ucrt64/bin/libjq-*.dll /ucrt64/bin/libonig-*.dll /ucrt64/bin/libgcc_s_seh-1.dll /ucrt64/bin/libwinpthread-1.dll /dist/

FROM scratch
COPY --from=builder /dist/ /
ENTRYPOINT ["/jq.exe", "--version"]
