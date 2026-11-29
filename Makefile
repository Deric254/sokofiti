.PHONY: init up up-all down test vet check acid invariants demo signup test-models tunnel

init: ## Generate dev signing keys and secrets into .env (once)
	@test ! -f .env || { echo ".env exists; delete it to regenerate"; exit 1; }
	@cd backend && go run ./cmd/sokotool keygen > ../.env
	@echo "INTERNAL_API_TOKEN=$$(openssl rand -hex 24)" >> .env
	@echo "JWT_SECRET=$$(openssl rand -hex 32)" >> .env
	@echo "OTP_PEPPER=$$(openssl rand -hex 32)" >> .env
	@echo "POSTGRES_PASSWORD=$$(openssl rand -hex 24)" >> .env
	@echo "Wrote .env"

up: ## Start the core stack (everything the app needs to run)
	docker compose up -d --build --wait

up-all: ## Core stack plus the optional analytics (ClickHouse) and model-runner services
	docker compose --profile analytics --profile models up -d --build --wait

down:
	docker compose --profile analytics --profile models --profile later down

vet:
	cd backend && gofmt -l . | (! grep .) && go vet ./...

check: vet ## Fast pre-push gate: format, vet, image pins and unit tests (no database needed)
	bash scripts/check_images.sh --static
	cd backend && go test -count=1 -timeout 10m ./...

acid: ## The ACID suite on real PostgreSQL with -race: isolation, idempotency, crash recovery, replay, migrations. Needs TEST_DATABASE_URL (and ACID_PG_BIN=/usr/lib/postgresql/16/bin for the backup/restore test)
	cd backend && go test -race -count=1 -timeout 15m ./internal/acid ./internal/store ./migrations

invariants: ## Check the live database's invariants (needs the stack up; exits 1 on any violation)
	@set -a; . ./.env; set +a; cd backend && DATABASE_URL="postgres://postgres:$$POSTGRES_PASSWORD@localhost:5432/sokofiti?sslmode=disable" go run ./cmd/sokotool invariants

test: vet ## Unit tests; set TEST_DATABASE_URL and TEST_REDIS_URL to include integration tests
	cd backend && go test -p 1 -race -count=1 -timeout 25m ./...  # -p 1: integration tests share one database

demo: ## Post a signed event and read the derived state back
	@set -a; . ./.env; set +a; \
	ID=$$(uuidgen | tr A-Z a-z); \
	EV=$$(cd backend && go run ./cmd/sokotool sign user.created $$ID '{"phone":"+254791360805","display_name":"Deric"}'); \
	curl -fsS -XPOST localhost:8080/v1/events -H 'Content-Type: application/json' -d "$$EV"; echo; \
	sleep 2; curl -fsS localhost:8081/v1/state/users/$$ID -H "Authorization: Bearer $$INTERNAL_API_TOKEN"; echo

test-models: ## Model-runner tests + Go<->ONNX live tests (needs: pip install -r tools/modelrunner/requirements-dev.txt)
	cd tools/modelrunner && python3 -m unittest -v test_server
	bash tools/modelrunner/live_test.sh

signup: ## Sign up through the public API (dev: the OTP is printed in the api logs)
	@read -p "Phone (e.g. 0791360805): " P; \
	curl -fsS -XPOST localhost:8082/v1/auth/otp -H 'Content-Type: application/json' -d "{\"phone\":\"$$P\"}"; echo; \
	sleep 1; docker compose logs api --since 10s 2>&1 | grep -o 'Your SokoFiti code is [0-9]*' | tail -1; \
	read -p "Code: " C; read -p "Name: " N; \
	curl -fsS -XPOST localhost:8082/v1/auth/signup -H 'Content-Type: application/json' \
	  -d "{\"phone\":\"$$P\",\"code\":\"$$C\",\"display_name\":\"$$N\",\"accept_terms\":true}"; echo

tunnel: ## Expose the local API on a free public https URL for live phone testing (needs cloudflared; see docs/LIVE_TEST.md)
	@command -v cloudflared >/dev/null || { echo "cloudflared not found. Install it first: see docs/LIVE_TEST.md"; exit 1; }
	@curl -fsS localhost:8082/healthz >/dev/null 2>&1 || echo "note: the API did not answer on :8082; run 'make up' first"
	cloudflared tunnel --url http://localhost:8082
