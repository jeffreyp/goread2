.PHONY: all build lint test test-quick test-race test-datastore validate-config clean dev dev-login build-js build-css build-frontend docs deploy-monitoring deploy-monitoring-dashboard deploy-monitoring-usage-dashboard deploy-monitoring-alerts help

# Default target - build everything
all: build-frontend build test-quick
	@echo "✅ Complete build finished successfully!"

# Default target when just typing 'make'
.DEFAULT_GOAL := all

# Show help information
help:
	@echo "🛠️  GoRead2 Build System"
	@echo ""
	@echo "Available targets:"
	@echo "  all                Build frontend, service, and run tests (default)"
	@echo "  build              Build the Go application binary"
	@echo "  lint               Run golangci-lint to check code quality"
	@echo "  build-js           Build minified JavaScript files"
	@echo "  build-css          Build minified CSS files"
	@echo "  build-frontend     Build all frontend assets (JS + CSS)"
	@echo "  test               Run all tests with coverage (CI/pre-deploy)"
	@echo "  test-quick         Run tests using Go cache — fast for dev iteration"
	@echo "  test-race          Run Go tests with race detector — use before merging concurrent code changes"
	@echo "  test-datastore     Run all tests, including Datastore tests, against a temporary emulator"
	@echo "  docs               Check markdown files for broken relative links and anchors"
	@echo "  validate-config    Validate application configuration"
	@echo "  validate-build     Validate config + build frontend + build app"
	@echo "  deploy-monitoring  Deploy monitoring dashboards and alerts"
	@echo "  clean              Remove all build artifacts"
	@echo "  dev                Start development server"
	@echo "  dev-login          Start development server with a local sign-in instead of Google OAuth"
	@echo "  help               Show this help message"
	@echo ""
	@echo "Frontend build requirements:"
	@echo "  - Node.js and npm must be installed"
	@echo "  - Dependencies are installed automatically via 'npm install'"
	@echo ""
	@echo "Deployment is automated via GitHub Actions — see docs/deployment.md:"
	@echo "  - Staging: automatic on every push to main"
	@echo "  - Production: gh workflow run deploy-prod.yml (requires approval)"

# Build the application
build:
	@echo "🔨 Building GoRead2..."
	go build -ldflags "-X main.version=$(shell date +%Y.%m.%d)" -o goread2 .

# Run linter
lint:
	@echo "🔍 Running linter..."
	golangci-lint run --timeout=3m
	golangci-lint run --timeout=3m --build-tags devlogin ./internal/handlers/...

# Install npm dependencies if needed
node_modules: package.json package-lock.json
	@echo "📦 Installing npm dependencies..."
	@command -v npm >/dev/null 2>&1 || (echo "❌ npm not found. Please install Node.js" && exit 1)
	npm install
	@touch node_modules

# Build minified JavaScript files
build-js: node_modules
	@echo "📦 Building minified JavaScript..."
	@command -v npm >/dev/null 2>&1 || (echo "❌ npm not found. Please install Node.js" && exit 1)
	npx terser web/static/js/app.js -o web/static/js/app.min.js --compress --mangle
	npx terser web/static/js/modals.js -o web/static/js/modals.min.js --compress --mangle
	npx terser web/static/js/account.js -o web/static/js/account.min.js --compress --mangle
	npx terser web/static/js/animations.js -o web/static/js/animations.min.js --compress --mangle
	npx terser web/static/js/animations-integration.js -o web/static/js/animations-integration.min.js --compress --mangle
	cp node_modules/dompurify/dist/purify.min.js web/static/js/purify.min.js
	@echo "✅ JavaScript minification completed"

# Build minified CSS files
build-css: node_modules
	@echo "🎨 Building minified CSS..."
	@command -v npm >/dev/null 2>&1 || (echo "❌ npm not found. Please install Node.js" && exit 1)
	npx csso web/static/css/styles.css --output web/static/css/styles.min.css
	@echo "✅ CSS minification completed"

# Build all frontend assets
build-frontend: build-js build-css
	@echo "✅ Frontend build completed"

# Check markdown files for broken relative links and anchors.
# External http(s) links are ignored (see .markdown-link-check.json) to
# keep this from flaking on network issues or third-party outages.
docs: node_modules
	@echo "📚 Checking documentation links and anchors..."
	@command -v npm >/dev/null 2>&1 || (echo "❌ npm not found. Please install Node.js" && exit 1)
	@for f in README.md CONTRIBUTING.md monitoring/README.md docs/*.md; do \
		npx markdown-link-check --config .markdown-link-check.json "$$f" || exit 1; \
	done
	@echo "📝 Checking documentation style and doc-to-code references..."
	@node scripts/check-docs-style.js
	@echo "✅ Documentation check completed"

# Run tests
test:
	@echo "🧪 Running tests..."
	./test.sh

# Run tests quickly using Go's test cache (no coverage output)
# Uses same env vars as test.sh; sub-second when nothing has changed.
test-quick:
	@echo "⚡ Running tests (cached)..."
	@GOOGLE_CLOUD_PROJECT="" \
	GOOGLE_CLIENT_ID="test_client_id" \
	GOOGLE_CLIENT_SECRET="test_client_secret" \
	GOOGLE_REDIRECT_URL="http://localhost:8080/auth/callback" \
	go test ./...

# Run tests with the Go race detector enabled.
# Slower than test-quick (~2x), but catches data races in concurrent code.
# CI already runs with -race; use this locally before merging changes to
# FeedScheduler, DomainRateLimiter, RequestCache, or any other shared state.
test-race:
	@echo "🏁 Running tests with race detector..."
	@GOOGLE_CLOUD_PROJECT="" \
	GOOGLE_CLIENT_ID="test_client_id" \
	GOOGLE_CLIENT_SECRET="test_client_secret" \
	GOOGLE_REDIRECT_URL="http://localhost:8080/auth/callback" \
	go test -race ./...

# Run the full test suite against a Firestore emulator in Datastore mode that is
# started for the run and always shut down afterwards, so the Datastore-gated
# tests run instead of skipping. Requires gcloud with the
# cloud-firestore-emulator component and a Java 21+ JRE. Set DATASTORE_EMULATOR_PORT to change the port.
test-datastore:
	@echo "🧪 Running tests against a Datastore emulator..."
	./scripts/with-datastore-emulator.sh ./test.sh

# Validate configuration
validate-config:
	@echo "🔍 Validating configuration..."
	go run cmd/validate-config/main.go

# Validate and build (recommended before deployment)
validate-build: validate-config build-frontend build
	@echo "✅ Validation and build completed"

# Clean build artifacts
clean:
	@echo "🧹 Cleaning up..."
	rm -f goread2
	rm -f web/static/js/*.min.js
	rm -f web/static/css/*.min.css

# Development server with validation
dev: validate-config
	@echo "🔧 Starting development server..."
	go run main.go

# Development server built with the devlogin tag: /auth/login opens a local
# form that signs in as any typed Google ID. Placeholder OAuth credentials
# satisfy startup checks, a fixed tombstone key makes deleted-account
# re-sign-in testable, and subscriptions default to off. Values already in
# the environment take precedence. See docs/testing.md.
dev-login: export GOOGLE_CLIENT_ID ?= dev-login
dev-login: export GOOGLE_CLIENT_SECRET ?= dev-login
dev-login: export GOOGLE_REDIRECT_URL ?= http://localhost:8080/auth/callback
dev-login: export ACCOUNT_TOMBSTONE_KEY ?= dev-login-tombstone-key
dev-login: export SUBSCRIPTION_ENABLED ?= false
dev-login: validate-config
	@echo "🔧 Starting development server with dev login..."
	go run -tags devlogin main.go

# Deploy Cloud Monitoring dashboard
deploy-monitoring-dashboard:
	@echo "📊 Deploying monitoring dashboard..."
	./monitoring/deploy-dashboard.sh

# Deploy the Cloud Monitoring usage dashboard (signups, active users, subscriptions, feeds)
deploy-monitoring-usage-dashboard:
	@echo "📊 Deploying usage dashboard..."
	./monitoring/deploy-dashboard.sh monitoring/dashboard-usage.json

# Deploy Cloud Monitoring alerting policies
deploy-monitoring-alerts:
	@echo "🚨 Deploying alerting policies..."
	./monitoring/deploy-alerts.sh

# Deploy all monitoring (dashboards + alerts)
deploy-monitoring: deploy-monitoring-dashboard deploy-monitoring-usage-dashboard deploy-monitoring-alerts
	@echo "✅ All monitoring resources deployed"