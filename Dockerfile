# Multi-stage build: frontend (Vue/Vite) -> static assets, then the Python
# API that serves them. Mirrors the seaburr/tribal pattern.

# --- Stage 1: build the frontend ---
FROM node:26-slim AS frontend-build
WORKDIR /frontend
COPY frontend/package*.json ./
RUN npm ci
COPY frontend/ ./
COPY VERSION /VERSION
# What scripts/version.sh says (image.yml). A build without it shows the VERSION file's.
ARG PICOPAAS_VERSION=
# vite.config.ts outDir is "../static" (relative to /frontend), so this lands
# the build at /static, picked up by `COPY --from=frontend-build /static` below.
RUN PICOPAAS_VERSION="$PICOPAAS_VERSION" npm run build

# --- The Go server (docs/design/go-rewrite.md) ---
# `docker build --target server .` makes its image: one program, the frontend and the guides, and no operating system.
# image.yml builds it next to the Python image below, which production still runs.
FROM golang:1.27.5-alpine3.25 AS server-build
WORKDIR /src
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /api ./cmd/api

FROM scratch AS server
COPY --from=server-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=server-build /api /api
COPY LICENSE /LICENSE
COPY docs/ADMIN_GUIDE.md docs/START.md docs/USER_GUIDE.md docs/API.md docs/CLI.md docs/RECIPES.md /docs/
COPY --from=frontend-build /static /static
ENV ENVIRONMENT=production
USER 10001:10001
EXPOSE 8000
ENTRYPOINT ["/api"]
CMD ["-addr", "0.0.0.0:8000"]

# --- Stage 2: the API image ---
FROM python:3.15-slim

# Non-root by policy (docs/ARCHITECTURE.md decision: no root images). Fixed
# numeric uid/gid so Kubernetes runAsNonRoot / runAsUser checks can verify it
# without resolving a name inside the image.
RUN groupadd --gid 10001 app && \
    useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin app

WORKDIR /app

COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt

COPY app/ ./app/
COPY alembic/ ./alembic/
# Served to admins by GET /admin/docs/admin-guide (app/routers/admin_docs.py) and, for signed-in users, the rest by
# GET /docs-content/{key} (app/routers/docs.py). The frontend build no longer bundles them.
COPY docs/ADMIN_GUIDE.md docs/START.md docs/USER_GUIDE.md docs/API.md docs/CLI.md docs/RECIPES.md ./docs/
COPY alembic.ini ./
COPY entrypoint.sh ./
COPY --from=frontend-build /static ./static

RUN chmod +x ./entrypoint.sh && chown -R 10001:10001 /app

# Production by default: ENVIRONMENT=dev is the only mode allowed to run
# without SECRET_KEY/FERNET_KEY (app/config.py) and must never be the image
# default.
ENV ENVIRONMENT=production \
    PYTHONUNBUFFERED=1

USER 10001:10001

EXPOSE 8000

ENTRYPOINT ["./entrypoint.sh"]
