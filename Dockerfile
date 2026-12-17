ARG BASE_IMAGE=poxenstudio/mynexus_base:latest
ARG GO_IMAGE=golang:1.25-alpine
ARG NODE_IMAGE=node:22-alpine
ARG GOPROXY=https://proxy.golang.org,direct
ARG NPM_REGISTRY=https://registry.npmjs.org

FROM ${GO_IMAGE} AS core-build
ARG GOPROXY
ENV GOPROXY=${GOPROXY}
WORKDIR /src/core-api
COPY core-api/go.mod core-api/go.sum ./
RUN go mod download
COPY core-api/cmd ./cmd
COPY core-api/internal ./internal

RUN CGO_ENABLED=0 go build -o /out/mynexus-api ./cmd/mynexus-api
FROM ${NODE_IMAGE} AS web-build
ARG NPM_REGISTRY
WORKDIR /src/web-ui
COPY web-ui/package.json web-ui/package-lock.json ./
RUN npm config set registry ${NPM_REGISTRY} && \
    npm ci
COPY web-ui/ ./
RUN npm run build

FROM ${BASE_IMAGE}

ARG VERSION=dev
LABEL org.opencontainers.image.title="MyNexus" \
      org.opencontainers.image.description="Integrated MyNexus application image" \
      org.opencontainers.image.authors="poxenstudio <poxenstudio@gmail.com>" \
      org.opencontainers.image.vendor="poxenstudio" \
      org.opencontainers.image.version="${VERSION}" \
      maintainer="poxenstudio <poxenstudio@gmail.com>"

ENV MYNEXUS_CONFIG_PATH=/config/config.yaml \
    MYNEXUS_IN_DOCKER=1 \
    HOME=/home/nexus

WORKDIR /app

COPY --from=core-build /out/mynexus-api /app/mynexus-api
COPY --from=web-build /src/web-ui/dist /usr/share/nginx/html
COPY worker/assets /app/assets
COPY worker/src /app/worker/src
COPY docker/default-config.yaml /usr/share/mynexus/default-config.yaml
COPY docker/nginx.conf /etc/nginx/sites-available/default
COPY docker/supervisord.conf /etc/supervisor/conf.d/mynexus.conf
COPY docker/entrypoint.sh /usr/local/bin/mynexus-entrypoint

RUN groupadd --gid 1000 nexus \
    && useradd --uid 1000 --gid nexus --create-home --home-dir /home/nexus --shell /usr/sbin/nologin nexus \
    && mkdir -p /home/nexus \
    && chmod +x /usr/local/bin/mynexus-entrypoint \
    && mkdir -p /data /config /run/nginx \
    && sed -i \
        -e 's|^#\? *user .*|user nexus;|' \
        -e 's|^pid .*|pid /run/nginx/nginx.pid;|' \
        -e 's|^error_log .*|error_log stderr;|' \
        -e 's|^\([[:space:]]*\)access_log .*|\1access_log off;|' \
        /etc/nginx/nginx.conf \
    && chown -R nexus:nexus /app /usr/share/mynexus /usr/local/bin/mynexus-entrypoint \
    && chown -R nexus:nexus /usr/share/nginx/html /run/nginx /var/cache/nginx /var/lib/nginx

USER root

EXPOSE 80 443
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8080/healthz', timeout=3)" || exit 1
ENTRYPOINT ["/usr/local/bin/mynexus-entrypoint"]
