.PHONY: check backend-check agent-check fmt lint \
        backend-build backend-test backend-fmt backend-fmt-check \
        agent-build agent-test agent-fmt agent-fmt-check backend-lint agent-lint \
        test-integration agent-integration db-up db-down db-status sqlc-generate \
        dev-up dev-down dev-reset dev-logs server-up server-down server-reset server-logs \
        api-test api-test-fresh web-e2e-backend flutter-check flutter-pigeon

COMPOSE_DEV := docker compose -f deploy/compose.dev.yml
COMPOSE_SERVER := $(COMPOSE_DEV) -f deploy/compose.server.yml

check: backend-check agent-check

fmt: backend-fmt agent-fmt

lint: backend-lint agent-lint

backend-check: backend-fmt-check backend-lint backend-build backend-test

agent-check: agent-fmt-check agent-lint agent-build agent-test

# Local stack: Postgres, Redis, NATS, migrations, backend on :8080.
dev-up:
	$(COMPOSE_DEV) up --build -d --wait

dev-down:
	$(COMPOSE_DEV) down

# Also deletes the database and NATS volumes.
dev-reset:
	$(COMPOSE_DEV) down -v

dev-logs:
	$(COMPOSE_DEV) logs -f backend

# The same stack on a server: nothing published beyond 127.0.0.1, production
# mode, secrets from deploy/.env (see deploy/README.md).
server-up:
	$(COMPOSE_SERVER) up --build -d --wait

server-down:
	$(COMPOSE_SERVER) down

# Also deletes the database and NATS volumes.
server-reset:
	$(COMPOSE_SERVER) down -v

server-logs:
	$(COMPOSE_SERVER) logs -f backend

# End-to-end API tests against the running stack (see backend/scripts/api).
api-test:
	bash backend/scripts/api/all.sh

api-test-fresh:
	bash backend/scripts/api/all.sh --fresh

# The web SDK in real browsers against the real backend: a throwaway stack
# (its own project name, ports and volumes), the tests, then the stack is
# removed. Needs Docker and `npm ci` in sdks/web.
WEB_E2E_COMPOSE := docker compose -p m-seismo-web-e2e -f deploy/compose.dev.yml
WEB_E2E_ENV := BACKEND_PORT=18080 POSTGRES_PORT=15432 COORDINATOR_PORT=19443 SEISMO_WORKER_ENABLED=false

web-e2e-backend:
	$(WEB_E2E_ENV) $(WEB_E2E_COMPOSE) up --build -d --wait || { $(WEB_E2E_ENV) $(WEB_E2E_COMPOSE) logs; $(WEB_E2E_ENV) $(WEB_E2E_COMPOSE) down -v; exit 1; }
	cd sdks/web && BACKEND_URL=http://localhost:18080 npm run test:e2e:backend; status=$$?; \
	  cd ../.. && $(WEB_E2E_ENV) $(WEB_E2E_COMPOSE) down -v; exit $$status

db-up:
	cd backend && $(MAKE) db-up

db-down:
	cd backend && $(MAKE) db-down

db-status:
	cd backend && $(MAKE) db-status

sqlc-generate:
	cd backend && $(MAKE) sqlc-generate

backend-build:
	cd backend && mkdir -p bin && go build -o bin/m-seismo .

backend-test:
	cd backend && go test ./...

# Disposable Postgres/Redis/NATS, Sentry HTTP integration, web and API regressions.
test-integration:
	python3 backend/scripts/test-integration.py

backend-fmt:
	cd backend && gofmt -w .

backend-fmt-check:
	@cd backend && out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

agent-build:
	cd agent && cargo build --locked

agent-test:
	cd agent && cargo test --locked

agent-fmt:
	cd agent && cargo fmt

agent-fmt-check:
	cd agent && cargo fmt --check

backend-lint:
	cd backend && golangci-lint run ./...

agent-lint:
	cd agent && cargo clippy --locked --all-targets -- -D warnings

# Flutter SDK (not part of the default check target).
flutter-check:
	cd sdks/flutter && flutter pub get
	cd sdks/flutter && dart format --set-exit-if-changed lib test pigeons example/lib example/integration_test
	cd sdks/flutter && flutter analyze
	cd sdks/flutter && flutter test

flutter-pigeon:
	cd sdks/flutter && dart run pigeon --input pigeons/messages.dart
	cd sdks/flutter && dart format lib/src/messages.g.dart
