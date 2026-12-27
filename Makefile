.PHONY: build test test-contracts docker-build up down abigen tidy release-tools

build:
	go build ./cmd/billing/

test:
	go test ./...

# Run Solidity tests via Docker (requires Docker, and forge-std in contracts/lib:
# git clone --depth 1 https://github.com/foundry-rs/forge-std contracts/lib/forge-std)
test-contracts:
	docker run --rm \
		-v $(PWD)/contracts:/contracts \
		--entrypoint forge \
		ghcr.io/foundry-rs/foundry:latest \
		test --root /contracts -vv

# Compile contracts and extract ABIs
build-contracts:
	chmod -R 777 contracts
	docker run --rm \
		-v $(PWD)/contracts:/contracts \
		--entrypoint forge \
		ghcr.io/foundry-rs/foundry:latest \
		build --root /contracts
	cat contracts/out/SandboxServing.sol/SandboxServing.json | \
		python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d['abi'], indent=2))" \
		> contracts/abi/SandboxServing.json
	cat contracts/out/UpgradeableBeacon.sol/UpgradeableBeacon.json | \
		python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d['abi'], indent=2))" \
		> contracts/abi/UpgradeableBeacon.json
	cat contracts/out/BeaconProxy.sol/BeaconProxy.json | \
		python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d['abi'], indent=2))" \
		> contracts/abi/BeaconProxy.json
	python3 contracts/simcode.py

tidy:
	go mod tidy

# The command line tools of a release, eight files in dist/: attach them to the
# GitHub release under these names, the skills download the latest from there.
release-tools:
	@test -n "$(VERSION)" || { echo "usage: make release-tools VERSION=0.4.0"; exit 1; }
	@mkdir -p dist
	for tool in user provider; do for os in darwin linux; do for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath \
			-ldflags "-s -w -X main.version=$(VERSION)" \
			-o dist/0g-$${tool}_$${os}_$${arch} ./cmd/$$tool || exit 1; \
	done; done; done
	cd dist && shasum -a 256 0g-*

docker-build:
	docker build -t 0g-sandbox-billing .

up:
	docker compose up -d

down:
	docker compose down

# Generate Go bindings from ABI (requires abigen from go-ethereum toolchain)
abigen:
	$(shell go env GOPATH)/bin/abigen \
		--abi contracts/abi/SandboxServing.json \
		--pkg chain \
		--type SandboxServing \
		--out internal/chain/sandbox_serving.go
	$(shell go env GOPATH)/bin/abigen \
		--abi contracts/abi/UpgradeableBeacon.json \
		--pkg chain \
		--type UpgradeableBeacon \
		--out internal/chain/upgradeable_beacon.go
	@echo "Go bindings regenerated."
