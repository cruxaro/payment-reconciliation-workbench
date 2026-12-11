# Native installation

The candidate targets macOS on Apple Silicon and Linux on x86-64. It includes the server and worker executable, the built browser application in `web/`, the database migrations embedded in the executable, and the operating guides in `docs/`. The host needs PostgreSQL 18, an IANA time zone database for named import zones, and a supported browser. Node.js and Go are build-time dependencies.

## Verify and unpack

Obtain the archive and its SHA-256 through your release channel. Check the digest against an independently trusted release record. In a new private install directory, run the following commands with the name of your platform's archive. On Linux use `sha256sum -c` in place of `shasum -a 256 -c`.

```sh
umask 077
archive=reconcile-v0.2.0-darwin-arm64.tar.gz
shasum -a 256 -c "$archive.sha256"
tar -xzf "$archive"
cd "${archive%.tar.gz}"
./reconcile version
```

Use the matching Linux archive on a Linux host. The version command prints `0.2.0`. Keep the whole extracted directory together. Set `RECONCILE_ASSETS` to its absolute `web` directory whenever starting the application.

## Provision a dedicated database

Use a new database on a trusted PostgreSQL 18 installation. Configure local or TLS-protected database connections. As the database administrator, create an owner and the runtime login. Use a separate installation for testing on a host where these role names are already in use. The password prompts avoid entering secrets in command arguments.

```sh
createuser --pwprompt --no-superuser --no-createdb --no-createrole workbench_owner
createuser --pwprompt --no-superuser --no-createdb --no-createrole reconcile_runtime
createdb --owner=workbench_owner workbench
psql -X --set ON_ERROR_STOP=1 --dbname=workbench \
  --command='REVOKE ALL ON DATABASE workbench FROM PUBLIC' \
  --command='GRANT CONNECT ON DATABASE workbench TO reconcile_runtime' \
  --command='REVOKE CREATE ON SCHEMA public FROM PUBLIC'
```

Configure each login through your secret manager or a private PostgreSQL password file on the host. Restrict any password file to mode 0600. Run the migration as `workbench_owner`. It installs forward migrations and grants `reconcile_runtime` the required table and sequence access in the public schema. Then switch to the restricted login. The local examples below assume that the PostgreSQL server accepts TCP on loopback.

```sh
DATABASE_URL='postgres://workbench_owner@127.0.0.1/workbench?sslmode=disable' \
  RECONCILE_GRANT_RUNTIME=1 ./reconcile migrate
export DATABASE_URL='postgres://reconcile_runtime@127.0.0.1/workbench?sslmode=disable'
export RECONCILE_ASSETS="$PWD/web"
./reconcile doctor
./reconcile serve
```

The default server runs the worker in the same process. Open `http://127.0.0.1:8074` and create the initial administrator. In a second terminal, `curl --fail http://127.0.0.1:8074/readyz` should return a ready response. For a synthetic smoke test, run `./reconcile generate --days 1 --transactions-per-day 2 --output /private/new-scenario` with a new output directory under a writable private parent. Import the generated files only into your disposable workspace.

For separate supervised processes set `RECONCILE_EXTERNAL_WORKER=1` on the server and launch `./reconcile worker` with the runtime database connection in the worker environment. Give both processes a dedicated OS account. For network access, put a TLS reverse proxy in front of the loopback listener, set the exact public HTTPS origin in `RECONCILE_ORIGIN`, and supply a unique `RECONCILE_SETUP_TOKEN` of at least 24 characters through your secret manager. Preserve the browser's Origin header. [Deployment and recovery](operations.md)

## Upgrade

Pause imports, drain active jobs, stop the server and workers, and take a protected PostgreSQL custom-format backup. Restore it into a separate database and check the pre-upgrade audit checkpoint before proceeding. Unpack the new archive into its own directory, run its owner migration, then run its doctor command as the runtime user. Point the service and worker at that version and verify readiness. Keep the prior archive and verified backup for rollback. Rolling back an applied forward migration requires the matching prior database backup. Writes accepted after that backup need separate reconciliation.

## Distribution records

`build.json` records the build tools, target, source revision, working-tree state and file checksums. `go-buildinfo.json` contains the executable's embedded Go module and build settings. `sbom.cdx.json` lists linked Go modules, the Go standard library and browser libraries emitted by Vite. The project license is in `LICENSE`. Backend third-party texts appear in `THIRD_PARTY_NOTICES.txt` and frontend license texts appear in `web/assets/third-party-licenses.json`.

From a clean checkout of the release revision, use Go 1.27.5, Python 3.10 or newer, and the CI Node.js version 24.14.1. Install the locked build dependencies, then build each target in its own new output directory under an existing private parent.

```sh
go mod download
npm ci --prefix web --no-audit --no-fund
python3 scripts/package-native.py --target darwin/arm64 --output-dir /private/release/darwin
python3 scripts/package-native.py --target linux/amd64 --output-dir /private/release/linux
```

The final archive has normalized file order, ownership, modes and timestamps. To reproduce its digest use the same source revision, target, dependencies and build tool versions. The optional `--allow-dirty` flag marks a working-tree build for local acceptance.

Before upgrading an existing database, run the [historical journal preflight](legacy-journals.md). Migration 009 preserves historical snapshots and blocks new closes that include an affected posting.
