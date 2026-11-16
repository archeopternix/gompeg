# Repository instructions

- Never create unit or integration tests without the owner's explicit request.
- Implement one phase at a time from `gompeg_codex_specification.md`.
- Keep elementary-stream packages independent and use the Go standard library.
- Process compressed data incrementally with bounded memory and `int64` offsets.
- Do not decode, encode, alter media bytes, or claim unverified cut safety.
- Validate changes with `CGO_ENABLED=0`, `go fmt ./...`, `go build ./...`, and `go vet ./...`.
