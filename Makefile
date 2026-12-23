GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
BIOME := npx --yes --ignore-scripts @biomejs/biome@2.6.11

.PHONY: lint format-check format

lint:
	$(GOLANGCI_LINT) run ./...
	$(BIOME) lint --error-on-warnings .

format-check:
	$(GOLANGCI_LINT) fmt --diff ./...
	$(BIOME) format .

format:
	$(GOLANGCI_LINT) fmt ./...
	$(BIOME) format --write .
