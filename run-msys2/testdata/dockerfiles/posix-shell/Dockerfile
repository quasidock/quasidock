# syntax=docker/dockerfile:1
FROM msys2:minimal
ARG APP_VERSION=1.2.3
ENV APP_NAME=posix-demo
ENV PATH="/opt/mytool/bin:${PATH}"
WORKDIR /app
COPY input.txt /app/input.txt

RUN set -eu; \
    mkdir -p /opt/mytool/bin /var/lib/demo /etc/demo; \
    make_line() { echo "$1=$2"; }; \
    for i in 1 2 3; do \
      make_line "item_$i" "$(echo "val_$i" | sed 's/val/VAL/' | awk '{print toupper($0)}')"; \
    done > /etc/demo/items.conf; \
    echo "version=${APP_VERSION}" >> /etc/demo/items.conf; \
    tar -czf /var/lib/demo/bundle.tar.gz -C /app input.txt; \
    tar -xzf /var/lib/demo/bundle.tar.gz -C /var/lib/demo; \
    ln -s /etc/demo/items.conf /app/items.link

RUN <<'EOF'
set -eu
cat <<'SCRIPT' > /opt/mytool/bin/greet
#!/usr/bin/env bash
set -eu
echo "NAME=${APP_NAME}"
echo "PWD=$(pwd)"
echo "CONF_LINES=$(wc -l < /etc/demo/items.conf)"
echo "LINK_FIRST=$(head -n 1 /app/items.link)"
echo "TAR_CONTENT=$(cat /var/lib/demo/input.txt)"
echo "WHO=$(which greet)"
SCRIPT
chmod +x /opt/mytool/bin/greet
EOF

CMD ["/opt/mytool/bin/greet"]
