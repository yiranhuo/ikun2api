# IKUN2api Docker Image

IKUN2api is an AI API Gateway Platform for distributing and managing AI product subscription API quotas.

## Quick Start

```bash
docker run -d \
  --name ikun2api \
  -p 8080:8080 \
  -e DATABASE_URL="postgres://user:pass@host:5432/ikun2api" \
  -e REDIS_URL="redis://host:6379" \
  ikun2api:1.0.0
```

## Docker Compose

```yaml
version: '3.8'

services:
  ikun2api:
    image: ikun2api:1.0.0
    ports:
      - "8080:8080"
    environment:
      - DATABASE_URL=postgres://postgres:postgres@db:5432/ikun2api?sslmode=disable
      - REDIS_URL=redis://redis:6379
    depends_on:
      - db
      - redis

  db:
    image: postgres:15-alpine
    environment:
      - POSTGRES_USER=postgres
      - POSTGRES_PASSWORD=postgres
      - POSTGRES_DB=ikun2api
    volumes:
      - postgres_data:/var/lib/postgresql/data

  redis:
    image: redis:7-alpine
    volumes:
      - redis_data:/data

volumes:
  postgres_data:
  redis_data:
```

## Startup and Database Recovery

IKUN2api runs database migrations while starting. PostgreSQL may still be
recovering briefly after a host or Docker daemon restart. The application
retries transient PostgreSQL startup and connection errors with bounded
exponential backoff, then continues startup when the database is ready.
Permanent errors such as invalid credentials, migration checksum mismatches,
SQL errors, and incompatible data fail immediately.

The Compose deployment also checks PostgreSQL readiness with both `pg_isready`
and a simple SQL query. `depends_on: condition: service_healthy` helps order a
fresh Compose start, but application-level retries are still required when
Docker restores existing containers after a host restart.

## Environment Variables

| Variable | Description | Required | Default |
|----------|-------------|----------|---------|
| `DATABASE_URL` | PostgreSQL connection string | Yes | - |
| `REDIS_URL` | Redis connection string | Yes | - |
| `PORT` | Server port | No | `8080` |
| `GIN_MODE` | Gin framework mode (`debug`/`release`) | No | `release` |

## Supported Architectures

- `linux/amd64`
- `linux/arm64`

## Tags

- `latest` - Latest stable release
- `x.y.z` - Specific version
- `x.y` - Latest patch of minor version
- `x` - Latest minor of major version

## Bundled Claude Code CLI

The runtime image ships the official Claude Code CLI (musl build) at
`/opt/claude-code/claude` (2.1.353 for linux/amd64 and linux/arm64). On first
start, when the database has no `slot_kernel_settings` row yet, the server
seeds a working slot-kernel + CRAG configuration pointing at this binary
(`enabled=true`, `telemetry.egress_block=true`, `egress.require_bound_proxy=true`,
`crag.enabled=true`, `crag.persona_preset=official_full`). No host mount such as
`/opt/crag-lab` is required and no glibc loader is needed on Alpine.

- Anthropic OAuth accounts must have a bound proxy; an account without one gets
  `503 slot_no_proxy` on the CRAG path (no direct egress fallback).
- Disable the first-start seed with `IKUN_SLOT_KERNEL_AUTOSEED=false`.
- Existing saved `slot_kernel_settings` are never overwritten.
- Build-time args: `CLAUDE_CODE_VERSION` (default `2.1.353`) and
  `CLAUDE_CODE_BASE_URL` (default `https://registry.npmjs.org`).

## Links

- [GitHub Repository](https://github.com/weishaw/ikun2api)
- [Documentation](https://github.com/weishaw/ikun2api#readme)
