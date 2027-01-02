# dns

> This repository is checked out as the `dns/` submodule of [GameplanePanel/Gameplane](https://github.com/GameplanePanel/Gameplane) (spec 046, DNS record managers). Paths such as `docs/`, `operator/`, `api/`, `charts/` and `web/` below refer to that repository.

The **dns** component publishes DNS records for Gameplane GameServers. It has two
binaries:

| Binary | Image | Role |
|---|---|---|
| hub | `dns-hub` (`Dockerfile.hub`) | cluster-side hub that the operator and API talk to; it routes each zone to the manager that owns it |
| manager | `dns-manager` (`Dockerfile.manager`) | one manager per DNS provider, which reads and writes records in that provider's zones; `--provider zone` is the hidden-primary zone manager that serves hosted zones to their secondaries |

Gameplane installs both from the add-on chart `gameplane-dns`; see the
[DNS guide](https://github.com/GameplanePanel/Gameplane/blob/master/docs/dns.md).

Managers speak an mTLS HTTP/JSON protocol to the hub. Ownership of each record set is
recorded in a marker TXT record so that a manager only changes records that Gameplane
created.

How it behaves today (protocol, ownership marker, zone manager, adding a
provider) is in [`specs.md`](specs.md).

## Building and testing

This is its own Go module, outside Gameplane's `go.work`:

```sh
go build ./...          # inside a Gameplane checkout: GOWORK=off go build ./...
```

That compile check is the only one to run locally: tests, lint and coverage run
in CI. CI (`.github/workflows/ci.yaml`) runs Gameplane's shared `go-component.yaml`
workflow: lint, race tests with the `.testcoverage.yml` gate, govulncheck, the
two image builds and, on pull requests, the Gameplane kind e2e tests that the
pointer bump would select. The images are built and published from the Gameplane repository
root (`make image-dns-hub`, `make image-dns-manager`), because the Dockerfiles copy
`dns/...` from that build context. Contributor rules: [`AGENTS.md`](AGENTS.md).
