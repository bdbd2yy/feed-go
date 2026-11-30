# Repository guide

## Program overview

`feedsystem_video_go` is a short-video feed application with accounts, video publishing, resumable uploads, likes, comments, follows, ranked and following feeds, topic tags, direct messages, and SSE notifications.

- Backend: Go (module version 1.24.5), Gin, GORM, and MySQL.
- Infrastructure: Redis for tokens, caching, timelines, popularity, and upload sessions; RabbitMQ for asynchronous event processing.
- Frontend: React 19, TypeScript, Vite 8, React Router 7, TanStack Query 5, Base UI, Tailwind CSS 4, and Phosphor Icons. Use npm with `frontend/package-lock.json`; Node.js 24 is recommended locally.
- Deployment: Docker Compose with separate API and worker processes and an Nginx-served frontend.

Read `README.md` for features, API routes, environment variables, and deployment; `frontend/README.md` for UI conventions and authentication/upload behavior; and `feedsystem_video_go项目设计.md` for the project design. Check implementation when design documentation differs from code.

## Code layout

- `backend/cmd/main.go`: API startup, configuration, database migration, and infrastructure connections.
- `backend/cmd/worker/main.go`: standalone RabbitMQ consumer process.
- `backend/internal/http/router.go`: API routes and middleware wiring.
- `backend/internal/account/`, `video/`, `social/`, `feed/`, and `message/`: domain handlers, services, repositories, and entities. Follow the existing organization when changing features.
- `backend/internal/worker/`: event consumers and supporting workers.
- `backend/internal/middleware/`: JWT, Redis, RabbitMQ, and rate limiting.
- `backend/internal/config/`, `db/`, `auth/`, `apierror/`, and `observability/`: shared infrastructure.
- `backend/configs/`: default, Docker, and local-with-Compose configurations.
- `frontend/src/App.tsx`: providers, routes, error boundary, and login protection.
- `frontend/src/pages/`, `components/`, and `hooks/`: screens and UI behavior.
- `frontend/src/api/`: API requests and response normalization.
- `frontend/src/lib/`: authentication, query caching, and chunked uploads.
- `frontend/src/components/ui/` and `styles/`: shared controls and theme tokens.
- `test/postman.json`: API collection; `.github/workflows/ci.yml`: CI checks.

## Local development

From the repository root, start infrastructure:

```sh
docker compose up -d mysql redis rabbitmq
```

Start API and worker in separate terminals, each from `backend/`:

```sh
env CONFIG_PATH=configs/config.compose-local.yaml go run ./cmd
```

```sh
env CONFIG_PATH=configs/config.compose-local.yaml go run ./cmd/worker
```

Start the frontend from the root:

```sh
npm --prefix frontend ci
npm --prefix frontend run dev
```

Alternatively, `./start.sh` starts dependencies, API, worker, and frontend; `docker compose up -d --build` builds and runs the full stack.

The frontend listens on port 5173 and the API on 8080. Vite proxies `/api` to the backend after removing that prefix, and proxies `/static` for media. If 5173 is busy, use `npm --prefix frontend run dev -- --port 5188 --strictPort`.

`GET /healthz` is the API health check. Local pprof defaults are 6060 for API and 6061 for worker. Local uploads live in `backend/.run/uploads`; Docker uses the `backend_uploads` volume. Use `.env.example` as the environment reference and keep credentials out of commits.

## Validation and conventions

For backend changes, format edited Go files with `gofmt`, then run from `backend/`:

```sh
go vet ./...
go test -race -count=1 ./...
```

For frontend changes, run from the root:

```sh
npm --prefix frontend run format:check
npm --prefix frontend test
npm --prefix frontend run build
```

CI runs backend vet/race tests and the frontend build. Run frontend tests and formatting checks locally as well. Existing frontend tests cover auth refresh concurrency and upload retries/resumption with mocked APIs. Documentation-only changes need diff and path checks rather than application tests.

Reuse shared UI controls and semantic theme tokens. Preserve accessible labels and keyboard interaction; check light/dark themes and mobile/desktop layouts for UI changes. Preserve shared token refresh and account-switch query-cache clearing. Uploads use 5 MB chunks, MD5 validation, concurrency limits, and resumption; coordinate protocol changes across backend and frontend.

## Local issues and domain documentation

These conventions are included here so they do not depend on ignored `docs/agents/` files.

- Issues/specs are local Markdown under `.scratch/<feature-slug>/`.
- Specs use `spec.md`; implementation issues use `issues/<NN>-<slug>.md`.
- Record triage state with `Status:` near the top. Canonical statuses are `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, and `wontfix`.
- Append conversation under `## Comments`. For wayfinding, use `map.md`, record dependencies as `Blocked by: NN, NN`, claim with `Status: claimed`, and resolve with an answer under `## Answer` and `Status: resolved`.
- When asked to publish to the issue tracker, create a file in the feature's `.scratch/` directory; when asked to fetch a ticket, read the referenced file.
- This is a single-context repository. Read root `CONTEXT.md` and relevant `docs/adr/` decisions when present; proceed silently when absent. Use glossary terminology and surface conflicts with existing ADRs explicitly.

## Environment preferences

The user's regular shell is Fish and operating system is Arch Linux. Prefer Fish-compatible commands and Arch conventions; label necessary Bash-specific commands. Prefer `rg`, `fd`, and `jq` when available.
