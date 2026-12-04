FROM msys2-base
ENV PATH="/ucrt64/bin:${PATH}"
RUN pacman-key --init && \
    pacman-key --populate msys2 && \
    pacman -Sy --noconfirm mingw-w64-ucrt-x86_64-jq && \
    pacman -Scc --noconfirm
CMD ["/usr/bin/bash", "-c", "echo '{\"ok\":true,\"tool\":\"jq\"}' | jq -r '.tool + \"=\" + (.ok|tostring)'"]
