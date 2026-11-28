# Contributing

Thanks for your interest in contributing to openkube!

## Development

```bash
go mod tidy
go build -o controller ./cmd/controller
go test ./...
```

Go 1.26+ is required (the module enforces this via `go.mod`).

## Guidelines

- Keep changes minimal and focused; one logical change per PR.
- Add or update tests for any behavior change. `internal/podspec` and
  `internal/k8s` are unit-testable without a cluster — use that.
- Do not add new dependencies without discussing it in an issue first.
- When adding a dependency, add its license to `THIRD_PARTY_NOTICES`.
- Never commit credentials, kubeconfigs, or real cluster endpoints. CI runs
  secret scanning (gitleaks) on every PR.
- Security-relevant changes (pod templates, auth, network policy) must update
  `docs/threat-model.md` if they change a trust boundary.

## Reporting issues

Open a GitHub issue with reproduction steps. For security vulnerabilities,
follow `SECURITY.md` instead.
