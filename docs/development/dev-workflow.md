# Development workflow

## Build
```sh
make build
```

## Format and vet
```sh
make fmt
make vet
```

## Lint
```sh
make lint
```

## Tests
```sh
make test
```

The tests with the build tag `integration` run the switchlet against a real Redis and
the CRD schemas against envtest. CI runs them in their own job:
```sh
SONIC_TEST_REDIS_SERVER=$(command -v redis-server) make test-integration
```
Without `SONIC_TEST_REDIS_SERVER` every test starts a Redis container with Docker,
which takes several minutes longer.

Every driver of a transaction table group (`txn.Group`) must pass the shared suite
in `internal/switchlet/txn/txntest`: it crashes the driver at each step of a generation
and of the rollback, and checks that the switch is back where it was. See
`TestNetworkTransactionGroupSuite` for how to run a driver under it.

Two intent compiler tests are bounded by default and can be run in full:

- `INTENT_PROPERTY=full` runs the randomized trust-rule test of the intent compiler with all six seeds instead of three (about a minute more). Run it before merging a change of `internal/controller/intent_*.go`:
  `INTENT_PROPERTY=full go test ./internal/controller/ -run TestControllers -ginkgo.focus 'random interleavings'`
- `INTENT_SCALE=<subnets>x<switches>` (for example `300x10`) runs the scale test, which is skipped otherwise:
  `INTENT_SCALE=300x10 go test ./internal/controller/ -run TestControllers -ginkgo.focus 'Intent scale'`

The end-to-end tests run in kind:
```sh
make test-e2e
```

## Virtual lab
The [virtual lab](https://github.com/kubermatic-labs/sonic-operator/blob/main/test/vlab/README.md) runs the manager and real
switchlets against SONiC virtual machines. It needs KVM. CI runs it every night and on
pull requests that are ready for review.
```sh
make vlab-up
make vlab-test
make vlab-down
```
Check changes to its scripts with `make vlab-lint`.

## API docs
```sh
make docs
```

## Codegen and manifests
```sh
make generate
make manifests
```
CI fails when generated files are stale. Commit them with the change that needs them.
