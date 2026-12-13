FROM docker.io/library/node:22.15-bookworm-slim

# The node image ships a "node" user at uid 1000, which is the host user's
# uid on most Linux systems; paddock-init must create the agent at that uid,
# so the image gives it up. Nothing in the image runs as that user.
RUN userdel -r node

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        git python3 nftables iproute2 ca-certificates procps curl \
    && rm -rf /var/lib/apt/lists/*

RUN corepack enable
RUN curl -fsSL https://mise.jdx.dev/install.sh | MISE_INSTALL_PATH=/usr/local/bin/mise sh \
    && mise --version
