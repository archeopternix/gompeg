# Repository instructions

- Never create unit or integration tests without the owner's explicit request.
- Keep elementary-stream packages independent and use the Go standard library.
- Use the pinned `go-astits/v3` dependency for transport parsing and muxing; keep dependencies reproducible.
- Process compressed data incrementally with bounded memory and `int64` offsets.
- Use integer or rational timing and preserve explicit buffer ownership.
- Do not decode, encode, alter media bytes, or claim unverified cut safety.
- Report unsupported syntax, uncertain cuts, and incomplete output explicitly; never silently discard media.
- Validate changes with `CGO_ENABLED=0`, `go fmt ./...`, `go build ./...`, and `go vet ./...`.
