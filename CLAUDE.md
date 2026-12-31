# Working in this repository

AgentGate is a Go gateway in front of GPU model servers. Read `README.md` for what it does and `docs/design.md` for how a request flows, the design choices, and which piece owns which folder.

## Commands

- `make test`: unit and end-to-end tests with the race detector.
- `make verify`: builds and runs the real programs, then checks them from outside with `curl`.
- `make load`: runs the real programs under a k6 load test, then checks nothing is left held.
- `go test ./test/failure -v`: kills the real programs in mid-request and shows what clients see.
- `make scale`: compares the scaling rules on simulated load. Run it after a change to `internal/autoscale`.
- `make scale-learn`: trains a model to say which quiet agents still count and compares it with the ten-minute clock, on made-up loads and on recorded conversations (`docs/autoscaling-ml.md`). An experiment: the autoscaler does not use it. Three minutes. Run it after a change to `internal/autoscale/learn`.
- `make scale-real`: plays the same load against the simulator and against the real gateway, autoscaler and fake servers, and fails where they differ. Takes six minutes. Run it after a change to the simulator, the autoscaler's loop, or how the gateway admits and routes.
- `make soak`: kills the real autoscaler, the gateway and servers at random under load, and fails if a server is left running with nobody to stop it. Eight minutes, or `SOAK=1h make soak`. Run it after a change to the autoscaler's loop or to how it records the servers it started.
- `make lint`: gofmt, `go vet`, golangci-lint.
- `make check`: all of the above. Run it before opening a pull request.
- `make model`: checks the model of two gateways sharing slots through Redis (`formal/Slots.tla`), in every order of events. Needs Java. Run it after a change to `internal/admission/line.go` or `internal/admission/redisstore`. The `check-slot-model` skill has the steps.
- `make k8s-verify`: runs everything on a local Kubernetes cluster and checks it from outside (`docs/kubernetes.md`). Needs Docker, kind, kubectl and helm. Run it after a change to `deploy/`, to how a program starts or stops, or to the heartbeat. In a Claude cloud session, set `KIND_CONFIG=deploy/kind-restricted.yaml`.
- `make dashboards-verify`: runs everything with Prometheus and Grafana beside it and checks from outside that every panel draws something and that the alerts it can stage fire or go pending (`docs/monitoring.md`). Needs Docker. Three minutes. Run it after a change to `deploy/monitoring`, to a metric's name or labels, or to what a `/metrics` page reports. In a Claude cloud session, start Docker first (`dockerd &`).
- `make dashboards-test`: holds each alert to its limit, in a few seconds. Run it after a change to `deploy/monitoring/rules`.
- `make redis`, then `make test-redis`: also run the tests that need Redis.
- `make redis`, then `make verify-redis`: `make verify` through the Redis-backed waiting line.

## Rules

- **Prove it by running it.** Passing tests are not proof that a change to the request path works. Run `make verify`, and add a check to `scripts/local.sh` when you add behaviour a client can see. Put the output in the pull request. The `verify` skill has the steps.
- **Test behaviour, not implementation.** Tests state what a client or operator can observe: HTTP replies, `/metrics`, `/debug/admission`, the fake server's `/fake/stats`. A new test should fail when the behaviour is broken on purpose. Check that it does.
- **Make the smallest complete change.** Prefer less code. Do not add an interface, option or package until something uses it.
- **Stay in your piece's folders** (see "Who owns what" in `docs/design.md`). A change to a shared contract (`internal/core`, `internal/admission/admission.go`, `admissiontest`, `internal/openai`, metric names) goes in its own small pull request first.
- **Every waiting line passes `admissiontest`.** Add new promises, such as priorities, to that suite so every implementation is held to them.
- **Pick the best-supported design, and write down why.** If the plan leaves something open, or a proposal in it turns out not to be the best, do not wait for an answer. Choose the option the evidence best supports, and measure the alternatives on the fake servers where that settles it. Record the choice, the evidence and the alternatives in `docs/open-questions.md`, so that Alan can overrule it. Do not settle it silently. Anything that cannot be undone, or that spends money, still goes to Alan first.
- **Names have their own types.** A server ID, a source name, a gateway ID, a request ID and a lease ID are each a Go type of their own (`internal/core`, `internal/admission`), so that one cannot be passed for another. Turn a plain string into one only where it enters the program, and give a new kind of name its own type. `make lint` checks that a switch over a type with a fixed set of values names every value.
- **No real keys in git.** The repository is public. Real keys go in `config.yaml` (ignored) or in environment variables named by `key_env`.
- **Keep the project name out of code.** Programs, environment variables and metric names say "gateway".
- **Write for a reader new to the code.** Comments explain why, in plain words.
- Commit titles follow Conventional Commits (`feat:`, `fix:`, `test:`, `docs:`, `ci:`, `chore:`).
