FROM msys2:minimal
RUN echo 'appuser:x:1001:1001:App User:/home/user:/usr/bin/bash' >> /etc/passwd && \
    echo 'appgroup:x:1001:' >> /etc/group
CMD ["/usr/bin/bash", "-c", "getent passwd appuser && getent group appgroup"]
