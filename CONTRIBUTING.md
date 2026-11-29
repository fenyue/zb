# Contributing

Thanks for your interest in zb. This document describes the development
conventions used by the project.

## Requirements

- Go 1.26+ (see `go.mod` for the exact version)
- Windows 10/11, macOS, or Linux (x86_64 / arm64)
- No cgo, no external runtime dependencies

## Build & test

```bash
go build ./...                 # compile all packages
go test ./...                  # full test suite (offline, no real user data)
bash scripts/test.sh          # incremental test runner (changed packages + reverse deps)
bash scripts/test.sh -a       # force full run
```

Before submitting a change:

1. `gofmt -l .` must print nothing.
2. `go vet ./...` must pass.
3. `go test ./...` must pass.
4. New behavior needs a test; bug fixes need a regression test that fails
   before the fix and passes after it.

## Code conventions

- Explicit error handling: never discard an error silently (`_ =` is not
  allowed for errors), no unchecked return values, no magic numbers in
  decision logic.
- Core logic must not depend on IO or framework types; keep adapters thin.
- Comments explain **why** and **invariants**, not what the code does.
- Source files are UTF-8 without BOM; MSVC-style `/utf-8` concerns do not
  apply, but keep `\n` line endings for Go sources (`go fmt` enforces it).
- SQL is always parameterized.
- Write paths go through a single transactional entry point; the MCP surface
  is read-only.

## Commit messages

Conventional Commits, with the body explaining **why**:

```
feat(guard): deny writes outside the project by default
fix(inject): keep stdout a single JSON line on panic
docs(readme): document the data root resolution order
```

Keep commits focused. Do not mix refactors with behavior changes.

## Security & privacy

- Never commit API keys, tokens, hostnames, internal IPs, or personal paths.
  Tests must use fabricated values (`user@host`, `192.0.2.x`, `C:/Users/user`).
- Test fixtures must be synthetic. Do not copy real knowledge-base or
  lessons entries into `testdata/`.
- Report security issues privately to the maintainers rather than opening a
  public issue.
