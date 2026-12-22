# Update these pinned references as part of reviewed dependency upgrades.
ARG WORKSPACE_IMAGE=debian:trixie-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2
ARG GO_IMAGE=golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868
ARG RUNTIME_IMAGE=alpine:3.23@sha256:ff7f0c727dd796aa36787bfcd9a64bf35a6ce72a73451b3359fde849b6703d63
ARG NODE_IMAGE=node:24.22.2-alpine3.23@sha256:9b69af715c7f9d038150b54ccccbaeffa9064bbc93e2904c29591ca097316af1
# Alpine packages every shipped Alpine stage must carry at least these versions
# of, until the pinned base images include them: busybox/ssl_client
# CVE-2026-140044, openssl CVE-2026-107494 and CVE-2026-124709 (HIGH). A
# minimum rather than `apk upgrade`, so a stale mirror fails the build.
ARG ALPINE_MINIMUMS="busybox>=1.37.0-r31 ssl_client>=1.37.0-r31 libcrypto3>=3.5.10-r0 libssl3>=3.5.10-r0"

# Console UI. Rebuilt from the lockfile so the image never trusts the committed bundle,
# then tested against that build. Some tests read files outside web/: the Go server's
# CSPs and run-record copies (internal/web), the agent report prompt
# (docs/factory) and the vendored UI SDK skill.
FROM ${NODE_IMAGE} AS console
WORKDIR /src/web
COPY web/package.json web/package-lock.json web/.npmrc ./
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund
COPY internal/web/ /src/internal/web/
COPY docs/factory/ /src/docs/factory/
COPY .claude/skills/ui-sdk/ /src/.claude/skills/ui-sdk/
COPY web/ ./
RUN npm run build && npm test

# Go module downloads retry up to three times, 15 s apart: the image job runs on
# one fresh runner pod, and a single TLS handshake timeout to the module proxy
# used to fail the whole build.
FROM ${GO_IMAGE} AS build
ARG VERSION=dev
ARG SOURCE_REVISION=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod for i in 1 2 3; do go mod download && break; test "$i" -lt 3 || exit 1; echo "Go module download failed, retry $i of 2 in 15 s" >&2; sleep 15; done
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
COPY --from=console /src/internal/web/dist/ internal/web/dist/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${SOURCE_REVISION}" -o /agent-project-controller ./cmd/agent-project-controller

FROM ${RUNTIME_IMAGE} AS runtime
ARG ALPINE_MINIMUMS
# git >= 2.52.1-r0: CVE-2026-105437, CVE-2026-111760, CVE-2026-114466 (HIGH). The
# minimum also keeps a cached layer or a stale mirror from shipping an older git.
RUN apk add --no-cache ca-certificates 'git>=2.52.1-r0' openssh-client ${ALPINE_MINIMUMS} \
    && apk upgrade --no-cache openssh-client openssh-client-common openssh-keygen \
    && addgroup -g 1000 agent && adduser -D -u 1000 -G agent agent
COPY --from=build /agent-project-controller /usr/local/bin/agent-project-controller
# The console embedded in the binary bundles UI SDK, React and OpenUI (third_party/README.md).
COPY third_party/licenses/ /usr/share/agent-project-controller/licenses/
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/agent-project-controller"]
CMD ["controller"]

# glovecell-voice (docs/voice.md): the Matrix voice service and approval gate.
# It needs no console bundle, so it builds without the Node stage. -tags goolm
# selects mautrix's pure-Go Olm, so the image stays CGO_ENABLED=0.
FROM ${GO_IMAGE} AS voice-build
ARG VERSION=dev
ARG SOURCE_REVISION=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod for i in 1 2 3; do go mod download && break; test "$i" -lt 3 || exit 1; echo "Go module download failed, retry $i of 2 in 15 s" >&2; sleep 15; done
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -tags goolm -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${SOURCE_REVISION}" -o /glovecell-voice ./cmd/glovecell-voice

FROM ${RUNTIME_IMAGE} AS voice
ARG ALPINE_MINIMUMS
RUN apk add --no-cache ca-certificates ${ALPINE_MINIMUMS} && addgroup -g 1000 agent && adduser -D -u 1000 -G agent agent
COPY --from=voice-build /glovecell-voice /usr/local/bin/glovecell-voice
COPY third_party/licenses/ /usr/share/agent-project-controller/licenses/
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/glovecell-voice"]
CMD ["serve"]

# herdr-core, the static release binary verified against its SHA-256; used by
# the workspace (each Herdr cell's hc server) and glove-hub (the hub).
FROM ${RUNTIME_IMAGE} AS herdr-core
RUN apk add --no-cache curl \
    && curl -fsSL https://releases.herdr.dev/core/0.1.19/herdr-core-linux-x86_64.tar.gz -o /tmp/herdr-core.tar.gz \
    && echo '4adcfb423d52f24c5cc4a1e2cd2fcad1f62d28bb77876ac472c29082a3eaa424  /tmp/herdr-core.tar.gz' | sha256sum -c - \
    && mkdir /opt/herdr-core \
    && tar xzf /tmp/herdr-core.tar.gz -C /opt/herdr-core \
    && rm /tmp/herdr-core.tar.gz

# glove-hub (docs/herdr.md): the in-cluster Herdr hub. Stock OpenSSH whose
# every login runs herdr-core connect, the hub's herdr-core, and this binary
# for herdr-via and the enroller. /etc/passwd comes from the chart.
FROM ${RUNTIME_IMAGE} AS glove-hub
ARG ALPINE_MINIMUMS
RUN apk add --no-cache ca-certificates openssh-server openssh-keygen ${ALPINE_MINIMUMS} \
    && apk upgrade --no-cache openssh-server openssh-keygen
COPY --from=herdr-core /opt/herdr-core /opt/herdr-core
RUN ln -s /opt/herdr-core/herdr-core /usr/local/bin/herdr-core \
    && ln -s /opt/herdr-core/herdr-core /usr/local/bin/hc \
    && hc --version
COPY --from=build /agent-project-controller /usr/local/bin/agent-project-controller
COPY third_party/licenses/ /usr/share/agent-project-controller/licenses/
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/agent-project-controller"]
CMD ["glove-hub-enroll"]

# session-hub (docs/session-hub.md): AHP-ACP Gateway, which lets several
# operator apps share one live agent session. Built here from a pinned upstream
# commit (the v0.2.2 release), never from upstream's image or npm tarball. Its
# dependencies come from upstream's lockfile, and upstream's own tests must pass
# before the image is assembled.
FROM ${NODE_IMAGE} AS session-hub-build
ARG AHP_ACP_GATEWAY_COMMIT=f01c188b3e24e187af0df1190a1285aca15b1bd4
RUN apk add --no-cache 'git>=2.52.1-r0'
WORKDIR /src
RUN git init -q . \
    && git fetch -q --depth 1 https://github.com/formulahendry/ahp-acp-gateway.git "${AHP_ACP_GATEWAY_COMMIT}" \
    && git checkout -q FETCH_HEAD \
    && test "$(git rev-parse HEAD)" = "${AHP_ACP_GATEWAY_COMMIT}"
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund --ignore-scripts
# ws 8.23.0 (CVE-2026-140009, HIGH): upstream's lockfile has 8.22.0. Pinned by
# its registry integrity; drop this once AHP_ACP_GATEWAY_COMMIT carries it.
ARG WS_VERSION=8.23.0
ARG WS_INTEGRITY=sha512-wCkmX8QMOrKjgO8HW2WyDbTSGeqkocxgDzS9iR79rEAexty6/2qzilx3Ag8Tqf9ykop3irLKle0MtVn5qjVnoQ==
RUN --mount=type=cache,target=/root/.npm npm install --no-audit --no-fund --ignore-scripts --save-exact "ws@${WS_VERSION}" \
    && node -e 'const p=require("./package-lock.json").packages["node_modules/ws"]; if (p.version!==process.argv[1]||p.integrity!==process.argv[2]) { console.error("ws", p.version, p.integrity); process.exit(1) }' "${WS_VERSION}" "${WS_INTEGRITY}"
RUN npm run build && npm test && npm prune --omit=dev --ignore-scripts

# No npm, npx or corepack in the runtime image: the hub must never fetch an
# agent at run time. Every built-in agent is off in config/session-hub; in a
# cell the controller supplies the config (token and allowlisted agents).
FROM ${NODE_IMAGE} AS session-hub
ARG ALPINE_MINIMUMS
RUN apk add --no-cache ${ALPINE_MINIMUMS} \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack \
       /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /opt/yarn* /usr/local/bin/yarn /usr/local/bin/yarnpkg \
    && addgroup -g 1001 hub && adduser -D -u 1001 -G hub hub \
    && mkdir -p /var/lib/session-hub && chown 1001:1001 /var/lib/session-hub
COPY --from=session-hub-build /src/package.json /src/ahp-acp-gateway.default.json /src/LICENSE /opt/ahp-acp-gateway/
COPY --from=session-hub-build /src/dist/src/ /opt/ahp-acp-gateway/dist/src/
COPY --from=session-hub-build /src/node_modules/ /opt/ahp-acp-gateway/node_modules/
COPY config/session-hub/gateway.json /etc/session-hub/gateway.json
# session-hub-connect: each agent the gateway starts is this binary, which asks
# the cell's launcher container to run the allowlisted agent.
COPY --from=build /agent-project-controller /usr/local/bin/agent-project-controller
COPY third_party/licenses/ /usr/share/agent-project-controller/licenses/
RUN node /opt/ahp-acp-gateway/dist/src/cli.js --version | grep -qx 0.2.2
USER 1001:1001
ENTRYPOINT ["node", "/opt/ahp-acp-gateway/dist/src/cli.js"]
CMD ["--config", "/etc/session-hub/gateway.json"]

# GitHub CLI for the workspace, built from the pinned upstream module. The
# 2.103.3 release binary links golang.org/x/net v0.60.0 (CVE-2026-78661, fixed
# in v0.62.0), so the image gate fails on it. The source comes through the Go
# module proxy and is verified against the checksum database (GOSUMDB), as
# the controller's own dependencies are. Drop the `go get` and go back to the
# release tarball with its SHA-256 once a gh release ships x/net >= v0.64.0
# (CVE-2026-97044 and CVE-2026-97047 are fixed there).
FROM ${GO_IMAGE} AS gh-build
ARG GH_VERSION=2.103.3
RUN for i in 1 2 3; do dir="$(go mod download -json "github.com/cli/cli/v2@v${GH_VERSION}" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')"; test -z "$dir" || break; test "$i" -lt 3 || exit 1; echo "Go module download failed, retry $i of 2 in 15 s" >&2; sleep 15; done \
    && test -n "$dir" && cp -R "$dir" /src && chmod -R u+w /src
WORKDIR /src
RUN for i in 1 2 3; do go get golang.org/x/net@v0.64.0 && go mod download && break; test "$i" -lt 3 || exit 1; echo "Go module download failed, retry $i of 2 in 15 s" >&2; sleep 15; done \
    && CGO_ENABLED=0 go build -trimpath \
       -ldflags "-X github.com/cli/cli/v2/internal/build.Version=${GH_VERSION}" -o /gh ./cmd/gh \
    && /gh --version | grep -q "${GH_VERSION}"

# The gh binary alone. CI swaps this stage for a prebuilt builder base
# (ci/builder-bases.json, scripts/builder-bases.py) when its pin matches the
# stages above; every other build compiles it here.
FROM scratch AS gh
COPY --from=gh-build /gh /gh

# Optional coding environment. The controller and proxy can use the smaller runtime target.
FROM ${GO_IMAGE} AS toolchain
FROM ${WORKSPACE_IMAGE} AS workspace
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git openssh-client build-essential python3 nodejs npm curl jq ripgrep bash \
    && apt-get install -y --only-upgrade zlib1g libcares2 linux-libc-dev login.defs passwd \
    && for p in login.defs passwd; do dpkg --compare-versions "$(dpkg-query -W -f='${Version}' "$p")" ge 1:4.17.5-0+deb13u1 || exit 1; done \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 1000 agent && useradd -m -u 1000 -g 1000 agent
COPY --from=toolchain /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}" CGO_ENABLED=0
# Official musl package, verified against the release asset's SHA-256.
RUN curl -fsSL https://github.com/openai/codex/releases/download/rust-v0.159.0/codex-app-server-package-x86_64-unknown-linux-musl.tar.gz -o /tmp/codex.tar.gz \
    && echo 'de4f0638334bfe0b99ae1872983c574c5795fe709ce72a642d780befb46178ca  /tmp/codex.tar.gz' | sha256sum -c - \
    && mkdir /opt/codex && tar xzf /tmp/codex.tar.gz -C /opt/codex \
    && rm /tmp/codex.tar.gz \
    && ln -s /opt/codex/bin/codex-app-server /usr/local/bin/codex-app-server
# The CLI is a separate release asset; retain the complete app-server helpers alongside it.
RUN curl -fsSL https://github.com/openai/codex/releases/download/rust-v0.159.0/codex-x86_64-unknown-linux-musl.tar.gz -o /tmp/codex-cli.tar.gz \
    && echo '6e587a08cb39599816c598b07e17b4bcbf9d41b5c1c0793a4b632b6741e9cbc0  /tmp/codex-cli.tar.gz' | sha256sum -c - \
    && tar xzf /tmp/codex-cli.tar.gz -C /tmp \
    && mv /tmp/codex-x86_64-unknown-linux-musl /opt/codex/bin/codex \
    && ln -s /opt/codex/bin/codex /usr/local/bin/codex \
    && ln -s /opt/codex/bin/codex-code-mode-host /usr/local/bin/codex-code-mode-host \
    && rm /tmp/codex-cli.tar.gz \
    && codex --version
RUN curl -fsSL https://github.com/pingdotgg/t3code/releases/download/v0.1.9/t3-0.1.9-linux-x64.tar.gz -o /tmp/t3.tar.gz \
    && echo '0141025335da334759cecd8db3483e09772f3600ca03674698524e7d94291362  /tmp/t3.tar.gz' | sha256sum -c - \
    && mkdir /opt/t3 && tar xzf /tmp/t3.tar.gz -C /opt/t3 --strip-components=1 \
    && rm /tmp/t3.tar.gz
COPY scripts/apc-codex /usr/local/bin/apc-codex
# ACP adapters for the session hub (docs/session-hub.md), from a committed
# lockfile (every package checked against its integrity hash). Optional
# packages are omitted, so codex-acp's bundled Codex binaries never land here:
# the codex-acp wrapper runs the brokered apc-codex bridge instead.
COPY config/acp-adapters/package.json config/acp-adapters/package-lock.json /opt/acp-adapters/
RUN cd /opt/acp-adapters && npm ci --omit=optional --omit=dev --ignore-scripts --no-audit --no-fund \
    && rm -rf /root/.npm \
    && test ! -e node_modules/@openai/codex-linux-x64
COPY --chmod=0755 scripts/apc-codex-acp /usr/local/bin/codex-acp
# Stock Forgejo client. The wrapper supplies the enrolled Git identity per call.
RUN curl --http1.1 --retry 3 -fsSL https://codeberg.org/forgejo-contrib/forgejo-cli/releases/download/v0.6.0/forgejo-cli-x86_64-linux.tar.gz -o /tmp/fj.tar.gz \
    && echo 'ea559da5449b6dd7e0dd9f7ea51c906b575696f782edd606b52adcf773602742  /tmp/fj.tar.gz' | sha256sum -c - \
    && mkdir /opt/fj && tar xzf /tmp/fj.tar.gz -C /opt/fj \
    && rm /tmp/fj.tar.gz
COPY scripts/apc-fj.py /usr/local/bin/fj
# Stock kubectl for the opt-in per-cell cluster read (docs/cluster-read.md):
# the pinned upstream release, verified against its SHA-256. It does nothing
# without the kubeconfig the controller mounts into a listed cell.
RUN curl -fsSL https://dl.k8s.io/release/v1.36.6/bin/linux/amd64/kubectl -o /tmp/kubectl \
    && echo '29818b6729dc9262b692307470d0558d027725e738be5dd47c760261868a2634  /tmp/kubectl' | sha256sum -c - \
    && mkdir /opt/kubectl && mv /tmp/kubectl /opt/kubectl/kubectl && chmod 0755 /opt/kubectl/kubectl \
    && ln -s /opt/kubectl/kubectl /usr/local/bin/kubectl
# Official GitHub CLI for brokered GitHub projects. It runs with a placeholder GH_TOKEN
# that the project proxy replaces (docs/design/github-brokering.md).
COPY --from=gh --chmod=0755 /gh /usr/local/bin/gh
# Stock subscription clients, pinned independently of the application runtimes.
RUN curl -fsSL https://x.ai/cli/grok-1.0.46-linux-x86_64.zst -o /tmp/grok.zst \
    && echo '3d6fff352acd5658758f9b7b627313468e779c86fb259273df40eda5bac9d713  /tmp/grok.zst' | sha256sum -c - \
    && apt-get update && apt-get install -y --no-install-recommends zstd \
    && mkdir /opt/grok && unzstd -f -o /opt/grok/grok /tmp/grok.zst \
    && chmod 0755 /opt/grok/grok && rm /tmp/grok.zst \
    && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL https://downloads.cursor.com/lab/2026.10.19-6bbf2c4/linux/x64/agent-cli-package.tar.gz -o /tmp/cursor.tar.gz \
    && echo 'cf80cc18d8b33bf33e762353977ca1868cfc45290c92c0ffdcef83bb8b37b44f  /tmp/cursor.tar.gz' | sha256sum -c - \
    && mkdir /opt/cursor-agent && tar xzf /tmp/cursor.tar.gz -C /opt/cursor-agent --strip-components=1 \
    && rm /tmp/cursor.tar.gz
RUN curl -fsSL 'https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.4.7-R6101.1&file=muse-x86-linux' -o /tmp/muse \
    && echo '36e3dac91f56c15572b95be55d70ee9fd9685cd9ab49f747bab4746c8d7c2518  /tmp/muse' | sha256sum -c - \
    && mkdir /opt/muse && mv /tmp/muse /opt/muse/muse && chmod 0755 /opt/muse/muse
# OpenCode for operator-added API-key providers (docs/api-providers.md). The
# `opencode` launcher writes its config from /run/model/api-providers; the
# real API key stays at the project proxy. Official release asset, SHA-256 pinned.
RUN curl -fsSL https://github.com/anomalyco/opencode/releases/download/v2.4.5/opencode-linux-x64.tar.gz -o /tmp/opencode.tar.gz \
    && echo '51a439e5522d4dd05c2ac8e97cf3cfddeffdc3d4116f644acb901741d940fdff  /tmp/opencode.tar.gz' | sha256sum -c - \
    && mkdir /opt/opencode && tar xzf /tmp/opencode.tar.gz -C /opt/opencode \
    && rm /tmp/opencode.tar.gz \
    && /opt/opencode/opencode --version
COPY scripts/apc-opencode.py /usr/local/bin/opencode
# herdr-core (hc): headless runtime for Android/PC Herdr via a hub (docs/herdr.md).
# Inert until HERDR_CORE_ENABLED=true and OrchestratorClass herdr.
COPY --from=herdr-core /opt/herdr-core /opt/herdr-core
RUN ln -s /opt/herdr-core/herdr-core /usr/local/bin/herdr-core \
    && ln -s /opt/herdr-core/herdr-core /usr/local/bin/hc \
    && hc --version
COPY scripts/apc-provider.py /usr/local/bin/apc-provider
RUN ln -s apc-provider /usr/local/bin/grok \
    && ln -s apc-provider /usr/local/bin/cursor-agent \
    && ln -s apc-provider /usr/local/bin/muse
COPY --from=build /agent-project-controller /usr/local/bin/agent-project-controller
ENTRYPOINT ["/usr/local/bin/agent-project-controller"]
COPY third_party/licenses/ /usr/share/agent-project-controller/licenses/
COPY --chmod=0755 scripts/check-go-toolchain.sh /usr/local/bin/apc-check-go-toolchain
USER 1000:1000
RUN /usr/local/bin/apc-check-go-toolchain
CMD ["controller"]

# cloudflared for T3 Connect, built from the pinned upstream tag/commit. The
# 2026.10.7 release binary still links golang.org/x/net v0.61.0
# (CVE-2026-78661, fixed in v0.62.0), so the image gate would fail on it.
# Drop the `go get` once an upstream release ships x/net >= v0.64.0 and go
# back to the release binary with its published SHA-256.
FROM ${GO_IMAGE} AS cloudflared-build
ARG CLOUDFLARED_VERSION=2026.10.7
ARG UPSTREAM_REV=872b241f94871665c1c157adefcf90c11f0ead96
RUN apk add --no-cache git \
    && git clone --depth 1 --branch "${CLOUDFLARED_VERSION}" https://github.com/cloudflare/cloudflared /src \
    && test "$(git -C /src rev-parse HEAD)" = "${UPSTREAM_REV}"
WORKDIR /src
RUN for i in 1 2 3; do go get golang.org/x/net@v0.64.0 && go mod download && break; test "$i" -lt 3 || exit 1; echo "Go module download failed, retry $i of 2 in 15 s" >&2; sleep 15; done \
    && CGO_ENABLED=0 GOFIPS140=off go build -trimpath \
       -ldflags "-X main.Version=${CLOUDFLARED_VERSION}" -o /cloudflared ./cmd/cloudflared

# The cloudflared binary alone; a builder base in CI, like the gh stage.
FROM scratch AS cloudflared
COPY --from=cloudflared-build /cloudflared /cloudflared

# Trusted T3 Connect registrar. Project T3 servers and agent CLIs stay in workers.
FROM ${WORKSPACE_IMAGE} AS t3-controller
# glibc: CVE-2026-136270 (HIGH), fixed in 2.41-12+deb13u6. The workspace stage
# gets it through build-essential; this stage installs nothing that pulls it.
# login.defs and passwd: CVE-2026-150246 (HIGH), fixed in 1:4.17.5-0+deb13u1;
# the guard fails the build if the mirror still serves the older package.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && apt-get install -y --only-upgrade zlib1g libzstd1 libc6 libc-bin login.defs passwd \
    && dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libc6)" ge 2.41-12+deb13u6 \
    && for p in login.defs passwd; do dpkg --compare-versions "$(dpkg-query -W -f='${Version}' "$p")" ge 1:4.17.5-0+deb13u1 || exit 1; done \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 1000 agent && useradd -m -u 1000 -g 1000 agent
COPY --from=build /agent-project-controller /usr/local/bin/agent-project-controller
COPY --from=workspace /opt/t3 /opt/t3
COPY third_party/licenses/ /usr/share/agent-project-controller/licenses/
COPY --from=cloudflared --chmod=0755 /cloudflared /opt/t3/cloudflared
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/agent-project-controller"]
CMD ["controller"]

# Agent Orchestrator (docs/agent-orchestrator.md): the daemon, its bundled
# tmux and its Claude chat runtime, taken from the pinned Linux release
# package and verified against the release asset's SHA-256. The layout under
# /opt/ao/resources matches the release, because AO finds tmux next to the
# daemon. AO 0.15.2's chat runtime pins five npm packages with HIGH/CRITICAL
# fixes available (MCP SDK, body-parser, fast-uri, proxy-addr, qs), so the
# reviewed lockfile in third_party/agent-orchestrator raises only those; the
# build fails if AO's patched Claude adapter changes. Drop the lockfile once
# an AO release ships the fixed versions. When AO_VERSION moves, also re-check
# the session hub slots' Chat launch arguments
# (internal/agentorchestrator/sessionhub.go, config/agent-orchestrator/).
FROM ${NODE_IMAGE} AS ao-release
ARG AO_VERSION=0.15.2
ARG AO_DEB_SHA256=88666d4e58b7536b1bc387158b5cd34e4c1030ff3674a1f010763cdcc3980b0c
RUN apk add --no-cache curl libarchive-tools \
    && curl -fsSL "https://github.com/OrchestratorInc/agent-orchestrator/releases/download/v${AO_VERSION}/agent-orchestrator-linux-x64.deb" -o /tmp/ao.deb \
    && echo "${AO_DEB_SHA256}  /tmp/ao.deb" | sha256sum -c - \
    && mkdir /tmp/ao && bsdtar -xf /tmp/ao.deb -C /tmp/ao data.tar.zst \
    && bsdtar -xf /tmp/ao/data.tar.zst -C /tmp/ao \
       ./usr/lib/agent-orchestrator/resources/daemon \
       ./usr/lib/agent-orchestrator/resources/tmux \
       ./usr/lib/agent-orchestrator/resources/acp-runtime \
    && mkdir /opt/ao && mv /tmp/ao/usr/lib/agent-orchestrator/resources /opt/ao/resources \
    && rm -rf /tmp/ao /tmp/ao.deb
COPY third_party/agent-orchestrator/acp-runtime/package.json third_party/agent-orchestrator/acp-runtime/package-lock.json /tmp/acp-fix/
WORKDIR /opt/ao/resources/acp-runtime
RUN before="$(find node_modules/@agentclientprotocol -type f -exec sha256sum {} + | sort | sha256sum)" \
    && cp /tmp/acp-fix/package.json /tmp/acp-fix/package-lock.json . \
    && npm install --omit=dev --omit=optional --ignore-scripts --no-audit --no-fund \
    && after="$(find node_modules/@agentclientprotocol -type f -exec sha256sum {} + | sort | sha256sum)" \
    && test "$before" = "$after" \
    && npm ls --omit=dev @modelcontextprotocol/sdk body-parser cross-spawn fast-uri proxy-addr qs \
    && rm -rf /tmp/acp-fix /root/.npm

# A Glovecell worker for OrchestratorClass ao: the workspace image plus AO.
# Kept out of the shared workspace image so other cells stay smaller.
FROM workspace AS ao-workspace
COPY --from=ao-release /opt/ao /opt/ao
# Session hub slots (docs/agent-orchestrator.md, "Session hub"): one script
# per AO Chat harness that can carry a hub agent. Real files, not links, so
# the script finds its slot from its own directory however AO resolves it.
# Used only in hub cells: the worker maps slots from the hub allowlist.
COPY --chmod=0755 config/agent-orchestrator/session-hub-slot.sh /opt/ao/session-hub/droid/droid
COPY --chmod=0755 config/agent-orchestrator/session-hub-slot.sh /opt/ao/session-hub/dsh/dsh
RUN /opt/ao/resources/daemon/ao version
