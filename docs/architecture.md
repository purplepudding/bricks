# Architecture

Bricks is designed to be a customizable and pluggable engine. In basic cases, we fully intend that a deployment may
be used without any customization of Bricks's code by simply implementing the gRPC endpoints we expose to handle the
various points at which customization can occur.

Equally, as full source is included, customizations may be made to how it works as long as they comply with the agreed
license (AGPL3.0 or custom license).

## Overview

![Bricks System Context](diagrams/c4-context.png)

## Container View

Bricks is built upon a Microservice Architecture, and is intended to be deployed on Kubernetes. Using Kubernetes
provides service discovery, load balancing and automatic failure detection and recovery, along with many other features,
making Bricks a much more resilient and straightforward product to work with.

![Bricks](diagrams/c4-container-foundation.png)

## Deployment Models

Bricks can be deployed in two modes: an **all-in-one (monolith)** build that bundles every service into a single
artifact, or a **distributed** deployment where each service runs as its own Kubernetes unit. Both target the same
`bricks` namespace and share the same config/observability overlay conventions.

### All-in-One (Monolith)

The monolith is a single Go binary (`ghcr.io/purplepudding/bricks/monolith`) that bundles the auth, item, matchmaking,
persistence, settings and gateway services, plus an embedded NATS server (JetStream) and a Valkey sidecar for data
storage. It is deployed as one Deployment with six ClusterIP Services (gateway :8080, auth :8081, item :8084,
matchmaking :8085, persistence :8082, settings :8083).

![Monolith Deployment](diagrams/c4-deployment-monolith.png)

- **Simplest path to a running backend** — one image, one deployment, one config map.
- Observability is opt-in: enabled in the `dev` overlay (OTLP → Grafana Alloy receiver), disabled locally
  (`BRICKS_OBSERVABILITYENABLED=false`).
- Local runs via `mage dev monolith` / `skaffold dev`, with port-forward for each service.

### Distributed

The distributed mode deploys each service separately: `auth`, `gateway`, `item`, `matchmaking`, `persistence` and
`settings`, each as its own Deployment + ClusterIP Service in the `bricks` namespace, each with its own ConfigMap
(`*-config`) injected via `envFrom`. The gateway is exposed through an nginx Ingress (TLS via cert-manager) in the
dev overlay. Data services (`matchmaking`, `persistence`, `settings`) run their own Valkey instances
(`*-valkey:6379`); the monolith's single shared Valkey sidecar is replaced by these per-service instances.

![Distributed Deployment](diagrams/c4-deployment-distributed.png)

- **Independent scaling and failure isolation** — a crashing or overloading service does not take down the others.
- Each service has its own image tag (`v0.24.4` in `dev`, `:latest` locally) and its own observability config.
- Build/publish is per-service in the GitHub Actions matrix (`auth`, `gateway`, `item`, `matchmaking`, `persistence`,
  `settings`, `monolith`), each built with `ko` for amd64/arm64.

### Seeding the Queue Registry

The matchmaking supervisor serves exactly the queues the settings service's queue registry configures — one match
worker and one allocation loop per queue — and the registry never synthesizes a queue. An unseeded settings service
therefore leaves the supervisor running zero queues, so seeding settings before deploying matchmaking is a
deployment prerequisite, not an optional step.

The `seed-queues` command seeds the `default` queue configured to mirror the pre-change static behavior — a single
two-seat team, every other knob left to the registry's defaults that mirror today's code constants — so clients that
send no queue id keep enrolling on the `default` queue and matching exactly as before. The write is idempotent (the
settings store is merge-only and the seed carries a single key), so re-seeding replaces the same value and
preserves every other setting.

```sh
# Seeds the default queue at the settings service's in-cluster address — the address the supervisor
# reads. Use -addr to seed against a port-forwarded endpoint from a workstation.
go run ./matchmaking/cmd/seed-queues
```

## External Matchmaking

The matchmaking worker can delegate match resolution to an external service: Bricks sends each waiting
player's collected information over a unary RPC and keeps the service's view of the open match pool fresh
by pushing pool snapshots over a client-streaming synchronization RPC, validating every proposed match
update before accepting it. The contract is implemented by third parties; the full implementer guide —
contract surface, stream lifecycle, validation, failure handling, and observability expectations — lives
in [docs/external-matchmaking.md](external-matchmaking.md).

## External Server Allocation

Match completion is two-stage: a match publishes only once its game server is known. Matchmaking
reconciles one worker and one allocation loop per configured queue; when a queue's registry
configuration sets an allocator address, that queue's completed matches are enqueued onto the queue's
durable allocation stream (a JetStream stream mirroring the players queue's per-queue conventions)
instead of publishing them, and the queue's allocation loop dequeues each match, calls the external
allocator, attaches the returned server endpoint to the match, and publishes the result to every
seated player. Each allocation loop bounds in-flight allocations by the queue's configured allocator
concurrency, retries a failing call up to the queue's allocation retry cap, and reports its work
through spans and metrics under the `matchmaking-allocator` instrumentation scope. When allocation
fails persistently the match dissolves: every seated player is re-enqueued with a fresh wait budget
and informed on their open `RequestMatch` stream (`MatchDissolved`), after which matchmaking proceeds
as normal — no client reconnect logic required.

The allocation contract itself (`bricks.external.v1.allocator`) is implemented externally and
independently of match composition: it is a single unary RPC that takes the match's information and
returns the match with its allocated server endpoint, echoing the match id back so Bricks can verify the
response answers the allocation it issued. Bricks only requests an endpoint — placement policy (which
server, which region, capacity, lifecycle) is entirely the external service's concern — and the contract
obliges implementations to allocate at most one server per match, since queue redelivery can repeat an
allocation request. The full implementer guide — request/response semantics, the idempotency obligation,
failure handling, and observability expectations — lives in
[docs/external-server-allocation.md](external-server-allocation.md).

With no allocator address configured for a queue, that queue degrades gracefully and the allocation
stage does not exist: its completed matches publish immediately with no server attached, and no
allocation loop is started for the queue.
