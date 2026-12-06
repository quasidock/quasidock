FROM msys2:base AS builder
WORKDIR /src
RUN mkdir -p /out/bin && \
    printf '#!/usr/bin/env bash\necho "BUILT_BY_STAGE1=$(cat /out/meta.txt)"\n' > /out/bin/report && \
    chmod +x /out/bin/report && \
    curl --version | head -n 1 > /out/meta.txt

FROM msys2:minimal
WORKDIR /app
COPY --from=builder /out/bin/report /usr/local/bin/report
COPY --from=builder /out/meta.txt /out/meta.txt
CMD ["/usr/local/bin/report"]
