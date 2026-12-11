#!/usr/bin/env python3
"""Build a self-hosted Workbench distribution from a local checkout."""
import argparse
import gzip
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
from urllib.parse import quote

ROOT = Path(__file__).resolve().parents[1]
GO_VERSION = "go1.27.5"
DOCS = ("native-install.md", "operations.md", "formats.md", "financial.md", "report-controls.md", "legacy-journals.md", "openapi.yaml")


def run(*args, cwd=ROOT, env=None):
    return subprocess.check_output(args, cwd=cwd, env=env, text=True).strip()


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2, sort_keys=True, ensure_ascii=False) + "\n", encoding="utf-8")


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def frontend(stage, work, env):
    source = work / "frontend"
    source.mkdir()
    paths = run("git", "ls-files", "-z", "--", "web/src", "web/public", "web/index.html", "web/package.json",
                "web/package-lock.json", "web/tsconfig.json", "web/vite.config.ts").split("\0")
    for name in filter(None, paths):
        original = ROOT / name
        if original.is_symlink() or not original.resolve().is_relative_to(ROOT / "web"):
            raise ValueError(f"unexpected frontend input: {name}")
        destination = source / original.relative_to(ROOT / "web")
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(original, destination)
    modules = ROOT / "web/node_modules"
    if not (modules / "vite").is_dir():
        raise ValueError("install build dependencies with npm ci --prefix web")
    (source / "node_modules").symlink_to(modules, target_is_directory=True)
    # Vite reads environment files relative to the project. The build directory
    # contains only the enumerated source files and the installed dependencies.
    subprocess.run(["npm", "run", "build", "--", "--outDir", str(stage / "web")],
                   cwd=source, env=env, check=True)
    notices = json.loads((stage / "web/assets/third-party-licenses.json").read_text())
    lock = json.loads((source / "package-lock.json").read_text())["packages"]
    if not notices:
        raise ValueError("frontend build did not emit dependency notices")
    parts = []
    for item in notices:
        name, version = item["name"], item["version"]
        locked = [pkg for key, pkg in lock.items() if key.endswith("node_modules/" + name) and pkg["version"] == version]
        if not locked or not item.get("text"):
            raise ValueError(f"missing lock entry or license text for {name}@{version}")
        parts.append({"type": "library", "name": name, "version": version,
                      "purl": "pkg:npm/" + quote(name, safe="/") + "@" + version,
                      "licenses": [{"license": {"name": item["identifier"]}}]})
    return parts


def collect_notices(directory):
    return sorted(p for p in directory.iterdir()
                  if p.is_file() and p.name.upper().split(".")[0] in {"LICENSE", "COPYING", "NOTICE", "PATENTS", "COPYRIGHT"})


def backend(stage, target, version, env):
    goos, goarch = target.split("/")
    env = dict(env, GOTOOLCHAIN="local", GOOS=goos, GOARCH=goarch, CGO_ENABLED="0",
               GOWORK="off", GOENV="off", GOPROXY="off", GOFLAGS="")
    if run("go", "env", "GOVERSION", env=env) != GO_VERSION:
        raise ValueError("install the Go 1.27.5 toolchain")
    binary = stage / "reconcile"
    subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags",
                    "-s -w -X main.version=" + version, "-o", str(binary), "./cmd/reconcile"],
                   cwd=ROOT, env=env, check=True)
    info = json.loads(run("go", "version", "-m", "-json", str(binary), env=env))
    if info["GoVersion"] != GO_VERSION:
        raise ValueError("compiler version differs from requested version")
    settings = {v["Key"]: v["Value"] for v in info["Settings"]}
    if (settings["GOOS"], settings["GOARCH"], settings["CGO_ENABLED"]) != (goos, goarch, "0"):
        raise ValueError("binary build settings differ from requested target")
    write_json(stage / "go-buildinfo.json", info)
    goroot = Path(run("go", "env", "GOROOT", env=env))
    go_license = goroot / "LICENSE"
    if not go_license.is_file():  # Homebrew installs the license beside libexec.
        go_license = goroot.parent / "LICENSE"
    if not go_license.is_file():
        raise ValueError("Go distribution license is missing")

    notices = {"Go/LICENSE": go_license, "Go/PATENTS": goroot / "PATENTS"}
    parts = [{"type": "framework", "name": "Go standard library", "version": GO_VERSION}]
    modules = {}
    for dep in info.get("Deps", []):
        name, dep_version = dep["Path"], dep["Version"]
        if dep.get("Replace"):
            raise ValueError("replaced modules require an explicit distribution review")
        module = json.loads(run("go", "list", "-m", "-json", name, env=env))
        if module["Version"] != dep_version or module.get("Sum") != dep.get("Sum"):
            raise ValueError(f"module checksum differs for {name}")
        directory = Path(module["Dir"])
        modules[name] = directory
        licenses = collect_notices(directory)
        if not any(p.name.upper().startswith(("LICENSE", "COPYING")) for p in licenses):
            raise ValueError(f"module license missing for {name}")
        for path in licenses:
            notices[name + "/" + path.name] = path
        parts.append({"type": "library", "name": name, "version": dep_version,
                      "purl": "pkg:golang/" + name + "@" + dep_version,
                      "properties": [{"name": "go:moduleSum", "value": dep["Sum"]}]})

    # Include package-local terms along each linked dependency's import path,
    # including vendored libraries in the Go distribution.
    packages = run("go", "list", "-deps", "-f", "{{.Dir}}\t{{if .Module}}{{.Module.Path}}{{else}}stdlib{{end}}",
                   "./cmd/reconcile", env=env)
    directories = set()
    for line in packages.splitlines():
        location, module = line.split("\t")
        if module == "stdlib":
            base, prefix = goroot / "src", "Go/src"
        elif module in modules:
            base, prefix = modules[module], module
        else:
            continue
        directory = Path(location)
        while directory != base:
            directories.add((prefix, base, directory))
            directory = directory.parent if directory.is_relative_to(base) else base
    for prefix, base, directory in directories:
        for path in collect_notices(directory):
            notices[prefix + "/" + str(path.relative_to(base))] = path
    with (stage / "THIRD_PARTY_NOTICES.txt").open("w", encoding="utf-8", newline="\n") as out:
        for name, path in sorted(notices.items()):
            out.write(name + "\n\n" + path.read_text(encoding="utf-8").rstrip() + "\n\n")
    return parts


def archive(stage, work, output):
    name = stage.name + ".tar.gz"
    compressed = work / name
    with compressed.open("xb") as stream, gzip.GzipFile(filename="", mode="wb", fileobj=stream, mtime=0) as gz:
        with tarfile.open(mode="w|", fileobj=gz, format=tarfile.USTAR_FORMAT) as tar:
            for path in sorted(stage.rglob("*")):
                if path.is_symlink():
                    raise ValueError("symlink in distribution")
                if not path.is_file():
                    continue
                entry = tarfile.TarInfo(str(path.relative_to(stage.parent)))
                entry.size = path.stat().st_size
                entry.mode = 0o755 if path == stage / "reconcile" else 0o644
                with path.open("rb") as src:
                    tar.addfile(entry, src)
    sidecar = work / (name + ".sha256")
    sidecar.write_text(digest(compressed) + "  " + name + "\n")
    os.link(compressed, output / name)
    os.link(sidecar, output / sidecar.name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--target", choices=["darwin/arm64", "linux/amd64"], required=True)
    parser.add_argument("--output-dir", type=Path, required=True, help="new directory on a local filesystem")
    parser.add_argument("--allow-dirty", action="store_true", help="mark local acceptance builds as dirty")
    args = parser.parse_args()
    dirty = bool(run("git", "status", "--porcelain=v1", "--untracked-files=normal"))
    if dirty and not args.allow_dirty:
        parser.error("release packaging requires a clean checkout; use --allow-dirty for local acceptance")
    version = json.loads((ROOT / "web/package.json").read_text())["version"]
    revision = run("git", "rev-parse", "HEAD")
    output = args.output_dir.expanduser().absolute()
    try:
        output.mkdir(mode=0o700)
    except FileExistsError:
        parser.error("output directory already exists; choose a new directory")
    # Do not pass database credentials, setup tokens, VITE_* values or .env files to build tools.
    env = {key: os.environ[key] for key in ("HOME", "PATH", "TMPDIR", "SYSTEMROOT", "GOPATH", "GOCACHE", "GOMODCACHE") if key in os.environ}
    env.update(TZ="UTC", LC_ALL="C", NODE_ENV="production", npm_config_audit="false", npm_config_fund="false")
    with tempfile.TemporaryDirectory(dir=output, prefix=".build-") as temp:
        work = Path(temp)
        stage = work / f"reconcile-v{version}-{args.target.replace('/', '-')}"
        stage.mkdir()
        (stage / "docs").mkdir()
        shutil.copyfile(ROOT / "LICENSE", stage / "LICENSE")
        for filename in DOCS:
            shutil.copyfile(ROOT / "docs" / filename, stage / "docs" / filename)
        components = frontend(stage, work, env) + backend(stage, args.target, version, env)
        app = {"type": "application", "name": "payment-reconciliation-workbench", "version": version}
        write_json(stage / "sbom.cdx.json", {"bomFormat": "CycloneDX", "specVersion": "1.5", "version": 1,
                   "metadata": {"component": app}, "components": sorted(components, key=lambda c: c["name"])})
        files = {str(path.relative_to(stage)): digest(path) for path in sorted(stage.rglob("*")) if path.is_file()}
        write_json(stage / "build.json", {"application": app["name"], "version": version, "target": args.target,
                   "revision": revision, "working_tree_dirty": dirty, "go": GO_VERSION,
                   "node": run("node", "--version", env=env), "npm": run("npm", "--version", env=env),
                   "lockfile_sha256": digest(ROOT / "web/package-lock.json"), "files_sha256": files})
        archive(stage, work, output)
    print(output)


if __name__ == "__main__":
    main()
