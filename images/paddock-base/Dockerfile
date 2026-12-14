ARG PADDOCK_PARENT=docker.io/library/node:22.15-bookworm-slim
FROM ${PADDOCK_PARENT}

# paddock-init creates the agent at the host's numeric uid, which is 1000 on
# most Linux hosts and on every devcontainer image that ships a user, so the id
# must be free. Nothing in the image runs as that user once it is gone.
RUN set -eu; \
    for u in $(getent passwd 1000 | cut -d: -f1); do \
        userdel -r "$u" >/dev/null 2>&1 || userdel "$u" >/dev/null 2>&1 || sed -i "/^$u:/d" /etc/passwd; \
    done; \
    for g in $(getent group 1000 | cut -d: -f1); do \
        groupdel "$g" >/dev/null 2>&1 || sed -i "/^$g:/d" /etc/group; \
    done; \
    if getent passwd 1000 >/dev/null; then \
        echo "paddock: cannot free uid 1000 in the base image" >&2; \
        exit 1; \
    fi

RUN command -v apt-get >/dev/null || { \
        echo "paddock: the base image must be Debian or Ubuntu based: no apt-get" >&2; \
        exit 1; \
    }

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        git python3 nftables iproute2 ca-certificates procps curl \
    && rm -rf /var/lib/apt/lists/*

RUN if command -v corepack >/dev/null; then corepack enable; fi
RUN curl -fsSL https://mise.jdx.dev/install.sh | MISE_INSTALL_PATH=/usr/local/bin/mise sh \
    && mise --version
