#!/usr/bin/env python3
"""Verify and package the monitor plugin."""

import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile

ROOT = Path(__file__).resolve().parents[1]


def go_binary():
    if os.environ.get("MATTERMOST_GO"):
        return os.environ["MATTERMOST_GO"]
    if shutil.which("go"):
        return shutil.which("go")
    raise RuntimeError("Install Go 1.27.5 or set MATTERMOST_GO to its executable")


def build(go=None):
    go = go or go_binary()
    subprocess.run([go, "test", "-race", "./..."], cwd=ROOT, check=True)
    subprocess.run([go, "vet", "./..."], cwd=ROOT, check=True)
    manifest = json.loads((ROOT / "plugin.json").read_text())
    output = ROOT / "dist"
    output.mkdir(exist_ok=True)
    binary = output / "plugin"
    subprocess.run(
        [go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid= -X main.pluginVersion=" + manifest["version"], "-o", str(binary), "./server"],
        cwd=ROOT, check=True, env={**os.environ, "GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"},
    )
    archive = output / (manifest["id"] + "-" + manifest["version"] + ".tar.gz")
    entries = {"plugin.json": ((ROOT / "plugin.json").read_bytes(), 0o644), "server/plugin": (binary.read_bytes(), 0o755), "LICENSE": ((ROOT / "LICENSE").read_bytes(), 0o644)}
    with archive.open("wb") as raw, gzip.GzipFile(fileobj=raw, filename="", mode="wb", mtime=0) as compressed, tarfile.open(fileobj=compressed, mode="w") as package:
        for name, (data, mode) in sorted(entries.items()):
            entry = tarfile.TarInfo(manifest["id"] + "/" + name)
            entry.size, entry.mode, entry.mtime = len(data), mode, 0
            package.addfile(entry, io.BytesIO(data))
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    archive.with_suffix(archive.suffix + ".sha256").write_text(digest + "  " + archive.name + "\n")
    print("Package: " + str(archive), flush=True)
    print("SHA256: " + digest, flush=True)
    return archive


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go")
    build(parser.parse_args().go)
