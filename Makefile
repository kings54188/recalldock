SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := templ

TEMPL_VERSION := v0.3.1001
TEMPL_CMD := go run github.com/a-h/templ/cmd/templ@$(TEMPL_VERSION)
CORE_GO_PACKAGES := ./cmd/recalldock ./internal/opsstore ./internal/gateway ./internal/store ./internal/mcp ./internal/server ./internal/project
QUALITY_GO_VERSION := $(shell sed -n 's/^go /go/p' go.mod)
QUALITY_CMD := GOTOOLCHAIN=$(QUALITY_GO_VERSION) python3 -I -B tools/quality.py

.PHONY: templ gate-fast gate-full export-dry quality-bench quality-coverage quality-static quality-lint quality-vuln

# Each command prints its retained /tmp report path. These gates stay separate
# so gate-fast remains offline after the normal Go dependency cache is warm.
quality-bench:
	$(QUALITY_CMD) bench

quality-coverage:
	$(QUALITY_CMD) coverage

quality-static:
	$(QUALITY_CMD) staticcheck

quality-lint:
	$(QUALITY_CMD) golangci

quality-vuln:
	$(QUALITY_CMD) vuln

templ:
	$(TEMPL_CMD) generate ./internal/cloud/dashboard/...

gate-fast:
	@echo "==> gofmt"
	@test -z "$$(git ls-files -z '*.go' | xargs -0 gofmt -l)" || { \
		echo "gofmt required for:"; git ls-files -z '*.go' | xargs -0 gofmt -l; exit 1; }
	@echo "==> go vet"
	@go vet ./...
	@echo "==> core go test"
	@go test -count=1 $(CORE_GO_PACKAGES)
	@echo "==> templ generated files"
	@for src in internal/cloud/dashboard/*.templ; do \
		generated="$${src%.templ}_templ.go"; \
		if ! diff -u "$$generated" <($(TEMPL_CMD) generate -f "$$src" -stdout); then \
			echo "generated templ mismatch: $$generated (run make templ)"; exit 1; \
		fi; \
	done
	@echo "==> three host SKILL.md copies"
	@first=''; count=0; \
	for skill in integrations/host-plugins/plugins/*/skills/selective-memory/SKILL.md; do \
		test -f "$$skill" || continue; \
		count=$$((count + 1)); \
		if test -z "$$first"; then first="$$skill"; \
		elif ! cmp -s "$$first" "$$skill"; then echo "SKILL.md mismatch: $$first $$skill"; exit 1; fi; \
	done; \
	test "$$count" -eq 3 || { echo "expected exactly 3 selective-memory SKILL.md files, got $$count"; exit 1; }
	@echo "==> export tests"
	@python3 -I -B tools/test_export_public.py
	@echo "==> quality infrastructure regressions"
	@python3 -I -B tools/test_quality.py
	@echo "==> synthetic guard canary"
	@python3 -I -B tools/guardcanary.py
	@echo "==> private AI flow tests"
	@if test -f tools/test_ai_flow.py; then \
		python3 -I -B tools/test_ai_flow.py; \
	elif test -f tools/ai-flow.py; then \
		echo "[GATE-SKIP:test_ai_flow] tools/test_ai_flow.py is missing (HARD BLOCK)" >&2; \
		exit 1; \
	else \
		echo "[GATE-SKIP:test_ai_flow] skipped: private tools/ai-flow.py not present in this checkout."; \
	fi

gate-full:
	@echo "==> full go test"
	@go test -count=1 ./...
	@echo "==> core race tests"
	@go test -race -timeout=20m -count=1 $(CORE_GO_PACKAGES)
	@echo "==> HTTP E2E"
	@go test -count=1 -tags e2e ./internal/server/...
	@echo "==> Python release/install regressions"
	@python3 -I -B tools/test_install_local.py
	@python3 -I -B tools/test_gateway_migrate.py
	@python3 -I -B tools/test_release.py
	@echo "==> Windows cross-build"
	@GOOS=windows GOARCH=amd64 go build ./...
	@tmp="$$(mktemp -d "$${TMPDIR:-/tmp}/recalldock-gate-full.XXXXXX")"; \
	trap 'if test -n "$${tmp:-}" && test -d "$$tmp"; then rm -rf -- "$$tmp"; fi' EXIT; \
	skips_file="$$tmp/skips.txt"; \
	: > "$$skips_file"; \
	echo "==> Windows native package verification"; \
	case "$$(uname -s)" in \
	MINGW64_NT*|MSYS_NT*) \
		echo "verify-windows.py requires an existing package; run it in the Windows release job."; exit 1; \
		;; \
	*) \
		skip_msg="[GATE-SKIP:verify-windows] skipped on $$(uname -s); native Windows package verification runs in CI (windows-tests)."; \
		echo "$$skip_msg"; \
		printf '%s\n  -> Follow-up: covered by CI windows-tests; verify via `gh run watch --exit-status` after tag push.\n' "$$skip_msg" >> "$$skips_file"; \
		;; \
	esac; \
	echo "==> isolated smoke/eval regressions"; \
	go build -o "$$tmp/recalldock" ./cmd/recalldock; \
	mkdir -p "$$tmp/smoke-local" "$$tmp/smoke-gateway" "$$tmp/eval-retrieval" "$$tmp/eval-admission" "$$tmp/eval-gateway"; \
	python3 -I -B tools/smoke-local.py --binary "$$tmp/recalldock" --work-dir "$$tmp/smoke-local" --report "$$tmp/smoke-local.json"; \
	python3 -I -B tools/smoke-gateway.py --binary "$$tmp/recalldock" --report "$$tmp/smoke-gateway.json"; \
	python3 -I -B tools/eval-retrieval.py --binary "$$tmp/recalldock" --work-dir "$$tmp/eval-retrieval" --report "$$tmp/eval-retrieval.json"; \
	python3 -I -B tools/eval-admission.py --binary "$$tmp/recalldock" --work-dir "$$tmp/eval-admission" --report "$$tmp/eval-admission.json" --require-pass; \
	python3 -I -B tools/eval-gateway.py --binary "$$tmp/recalldock" --work-dir "$$tmp/eval-gateway" --report "$$tmp/eval-gateway.json"; \
	echo "==> security and public-export leak scan"; \
	python3 -I -B tools/export-public.py --output "$$tmp/public" >/dev/null; \
	if command -v gitleaks >/dev/null 2>&1; then \
		gitleaks dir "$$tmp/public" --config .gitleaks.toml --no-banner --redact --timeout 300; \
	else \
		echo "[GATE-SKIP:gitleaks] gitleaks is required but not installed (HARD BLOCK)" >&2; \
		exit 1; \
	fi; \
	if command -v opengrep >/dev/null 2>&1; then \
		opengrep scan --config .opengrep.yml --error --quiet "$$tmp/public"; \
	else \
		echo "[GATE-SKIP:opengrep] opengrep is required but not installed (HARD BLOCK)" >&2; \
		exit 1; \
	fi; \
	echo "==> release source verification"; \
	version="$$(sed -n 's/^## \([0-9][0-9.]*\).*/\1/p' CHANGELOG.md | head -n 1)"; \
	if test -n "$$version" && test -z "$$(git status --porcelain)" && git rev-parse -q --verify "refs/tags/v$$version" >/dev/null && test "$$(git rev-parse "refs/tags/v$$version^{commit}")" = "$$(git rev-parse HEAD)"; then \
		python3 -I -B tools/verify-release.py --version "$$version" --source-commit "$$(git rev-parse HEAD)" --tag-object "$$(git rev-parse "refs/tags/v$$version")" --source-only; \
	else \
		skip_msg="[GATE-SKIP:verify-release] skipped: dirty tree, untracked files, missing v$$version annotated tag, or tag does not point to HEAD."; \
		echo "$$skip_msg"; \
		printf '%s\n  -> Follow-up: covered by explicit verify-release.py after creating annotated tag v%s during release.\n' "$$skip_msg" "$${version:-<ver>}" >> "$$skips_file"; \
	fi; \
	echo "==> public export dry-run"; \
	$(MAKE) export-dry; \
	echo "============================================================"; \
	echo "=== GATE SKIP SUMMARY (non-blocking) ==="; \
	if test -s "$$skips_file"; then \
		cat "$$skips_file"; \
	else \
		echo "(none)"; \
	fi; \
	echo "============================================================"

export-dry:
	python3 -I -B tools/export-public.py --dry-run
