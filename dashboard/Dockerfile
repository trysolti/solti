# solti-dashboard — React SPA served by nginx; /v1, /auth, /internal,
# /healthz, /readyz, /metrics and /v2 proxy to solti-api; /tunnel and
# /view (WebSocket) proxy to solti-session-gateway (§10.1: same-host
# set).
FROM node:22-alpine AS build
WORKDIR /app
RUN corepack enable
COPY dashboard/package.json dashboard/pnpm-lock.yaml dashboard/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY dashboard/ ./
RUN pnpm build

FROM nginx:1.27-alpine
COPY deploy/docker-compose/nginx/dashboard.conf /etc/nginx/conf.d/default.conf
COPY --from=build /app/dist /usr/share/nginx/html
EXPOSE 80
