# Hands the compiled contracts to the Go tests (internal/chain/simchain); part of `make build-contracts`.
import hashlib, json, pathlib

root = pathlib.Path(__file__).resolve().parent
into = root.parent / "internal/chain/simchain"
sources = {"SandboxServing": "SandboxServing.sol", "UpgradeableBeacon": "proxy/UpgradeableBeacon.sol", "BeaconProxy": "proxy/BeaconProxy.sol"}
for name in sources:
    code = json.loads((root / f"out/{name}.sol/{name}.json").read_text())["bytecode"]["object"]
    (into / f"{name}.bin").write_text(code.removeprefix("0x") + "\n")
(into / "sources.sha256").write_text("".join(
    f"{hashlib.sha256((root / 'src' / path).read_bytes()).hexdigest()}  {path}\n" for path in sources.values()))
