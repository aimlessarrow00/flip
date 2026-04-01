# flip

Soak-tested deployments on top of Docker Compose. Flip deploys a new container version alongside the existing one, monitors it for errors during a grace period, and automatically rolls back if the error rate exceeds a threshold.

## How it works

1. **Candidate launch** -- Flip creates a candidate container with the new image, connected to the same Compose networks.
2. **Health check** -- If the service defines a health check, Flip waits for the candidate to become healthy before proceeding.
3. **Soak period** -- Both the original and the candidate run side-by-side. Flip tails the candidate's logs and counts error-level entries, HTTP 5xx responses, DLQ mentions, and uncaught exceptions.
4. **Promote or rollback** -- If the error rate stays below the threshold, the original is stopped, `images.env` is updated, and `docker compose up` recreates the service with the new image. If the threshold is breached, the candidate is removed and the original keeps serving.

### Candidate-only mode

For workers or services that shouldn't run in parallel, use `--candidate-only`. Flip stops the original *before* starting the candidate and rolls back automatically if something goes wrong.

### Network mask mode

With `--network-mask`, the candidate container is given the same DNS alias as the original inside the Compose network, so other services route traffic to both during the soak period.

## Install

```bash
go install github.com/aimlessarrow00/flip/cmd/flip@latest
```

Or build from source:

```bash
make build     # produces ./bin/flip
```

## Usage

```
flip deploy <service> --image <image> [flags]
flip deploy <service> --tag <tag>     [flags]
flip deploy ls
flip deploy stop <service>
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-f, --file` | `docker-compose.yml` | Path to docker-compose file |
| `-i, --image` | | Full image reference (e.g. `registry.example.com/app:v2`) |
| `-t, --tag` | | New tag for the current image (mutually exclusive with `--image`) |
| `--grace` | `15m` | Observation period (`30s`, `15m`, `1h`) |
| `--max-errors` | `5` | Max errors/min before rollback |
| `-w, --watch` | `false` | Watch deployment logs in foreground |
| `--candidate-only` | `false` | Stop original before starting candidate |
| `--network-mask` | `false` | Candidate shares the original's DNS alias |

### Examples

Deploy a new image and watch the rollout:

```bash
flip deploy api --image registry.example.com/api:v2 --watch
```

Bump just the tag (resolved from `images.env`):

```bash
flip deploy api --tag v3
```

Deploy a worker with candidate-only mode (no parallel run):

```bash
flip deploy worker --image registry.example.com/worker:v2 --candidate-only
```

List and stop active deployments:

```bash
flip deploy ls
flip deploy stop api
```

## images.env

Flip reads and writes an `images.env` file next to your `docker-compose.yml`. This file maps services to their current image, using the convention `IMAGE_<SERVICE>=<image>:<tag>` (hyphens become underscores, uppercased). When a deploy succeeds, Flip updates this file so that subsequent `docker compose up` commands use the promoted image.

## Requirements

- Docker with Compose v2
- Go 1.25+ (for building from source)
