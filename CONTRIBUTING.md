# Development checks

Use a current stable Go toolchain (1.26 or newer for the linter), a C compiler,
`pkg-config`, and the Opus development headers. Install Make and Node.js 24 LTS
with npm for the checks. The app itself does not need Node.js.

Run these commands from the repository root. No OpenAI API key is required.

| Command | What it does |
| --- | --- |
| `make lint` | Runs golangci-lint on Go packages and Biome on the web code, including inline scripts and styles. |
| `make format-check` | Shows formatting differences and fails without writing changes. |
| `make format` | Applies gofmt and goimports through golangci-lint, then formats the web code with Biome. |
| `go test -race ./...` | Runs Go tests with the race detector. |

The Makefile pins golangci-lint and Biome. The first run downloads and caches
the tools with `go run` and `npx`, so it can take a few minutes. When updating
Biome, also update the schema version in `biome.json`.
