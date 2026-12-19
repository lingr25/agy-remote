#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v go >/dev/null 2>&1 && [ -x "$HOME/.local/go/bin/go" ]; then
  export PATH="$HOME/.local/go/bin:$PATH"
fi

VERSION="${VERSION:-$(git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//' || echo '0.5.0')}"
MIN_CLIENT_VERSION="${MIN_CLIENT_VERSION:-0.4.0}"
RELEASE_NOTES="${RELEASE_NOTES:-}"
DEFAULT_SERVER_URL="${DEFAULT_SERVER_URL:-}"

DEPLOY_HOST="${DEPLOY_HOST:-}"
DEPLOY_DIR="${DEPLOY_DIR:-/var/lib/agy-remote}"
DEPLOY_BIN="${DEPLOY_BIN:-/usr/local/bin/agy-remote-server}"
SERVICE_NAME="${SERVICE_NAME:-agy-remote-server}"
LISTEN_ADDR="${LISTEN_ADDR:-127.0.0.1:8624}"

DEPLOY=0
for arg in "$@"; do
  case "$arg" in
    --deploy) DEPLOY=1 ;;
    --no-deploy) DEPLOY=0 ;;
  esac
done

echo "==> [1/5] Checking embedded UI JS syntax"
if command -v node >/dev/null 2>&1; then
  python3 - <<'PY'
import re, subprocess, tempfile, os
html = open("internal/client/ui/index.html").read()
scripts = re.findall(r"<script>([\s\S]*?)</script>", html)
assert len(scripts) == 1, f"expected 1 inline script, got {len(scripts)}"
fd, tmp = tempfile.mkstemp(suffix=".js")
try:
    with os.fdopen(fd, "w") as f:
        f.write(scripts[0])
    subprocess.check_call(["node", "--check", tmp])
finally:
    os.unlink(tmp)
PY
else
  echo "    (node not found; skipping JS syntax check)"
fi

echo "==> [2/5] Running go vet & go test"
go vet ./...
GOOS=linux GOARCH=amd64 go vet ./...
GOOS=windows GOARCH=amd64 go vet ./cmd/agy-remote ./internal/client/... ./internal/proto/...
go test ./...

echo "==> [3/5] Building v${VERSION} binaries into dist/"
mkdir -p dist
LD_COMMON="-s -w -X agy-remote/internal/client.ClientVersion=${VERSION} -X agy-remote/internal/server.ServerVersion=${VERSION}"
if [ -n "$DEFAULT_SERVER_URL" ]; then
  LD_COMMON="${LD_COMMON} -X agy-remote/internal/client.DefaultServerURL=${DEFAULT_SERVER_URL}"
fi
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="${LD_COMMON}"              -o dist/agy-remote-server-linux-amd64 ./cmd/agy-remote-server
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="${LD_COMMON} -H=windowsgui" -o dist/agy-remote-windows-amd64.exe  ./cmd/agy-remote
CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags="${LD_COMMON}"              -o dist/agy-remote-darwin-arm64       ./cmd/agy-remote
CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64 go build -trimpath -ldflags="${LD_COMMON}"              -o dist/agy-remote-darwin-amd64       ./cmd/agy-remote
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="${LD_COMMON}"              -o dist/agy-remote-linux-amd64        ./cmd/agy-remote

echo "==> [4/5] Verifying Windows PE subsystem and writing dist/manifest.json"
VERSION="$VERSION" MIN_CLIENT_VERSION="$MIN_CLIENT_VERSION" RELEASE_NOTES="$RELEASE_NOTES" python3 - <<'PY'
import hashlib, json, os, struct

exe = open("dist/agy-remote-windows-amd64.exe", "rb").read()
pe_off = struct.unpack_from("<I", exe, 0x3C)[0]
subsys = struct.unpack_from("<H", exe, pe_off + 24 + 68)[0]
assert subsys == 2, f"expected WINDOWS_GUI (2), got {subsys}"

targets = {
    "windows-amd64": "agy-remote-windows-amd64.exe",
    "darwin-arm64":  "agy-remote-darwin-arm64",
    "darwin-amd64":  "agy-remote-darwin-amd64",
    "linux-amd64":   "agy-remote-linux-amd64",
}
files = {}
for key, fn in targets.items():
    p = os.path.join("dist", fn)
    raw = open(p, "rb").read()
    files[key] = {
        "filename": fn,
        "sha256": hashlib.sha256(raw).hexdigest(),
        "size": len(raw),
    }

manifest = {
    "latest_version": os.environ["VERSION"],
    "min_version": os.environ["MIN_CLIENT_VERSION"],
    "notes": os.environ.get("RELEASE_NOTES", ""),
    "files": files,
}
with open("dist/manifest.json", "w") as f:
    json.dump(manifest, f, indent=2, ensure_ascii=False)
    f.write("\n")
print("Wrote dist/manifest.json for v" + manifest["latest_version"])
PY
ls -lh dist/

if [ "$DEPLOY" = "1" ]; then
  if [ -z "$DEPLOY_HOST" ]; then
    echo "Error: DEPLOY_HOST is required when using --deploy (e.g. DEPLOY_HOST=user@your-server ./scripts/release.sh --deploy)" >&2
    exit 2
  fi
  echo "==> [5/5] Deploying server + client releases to ${DEPLOY_HOST}"
  COPYFILE_DISABLE=1 tar -C dist -cJf - \
    agy-remote-server-linux-amd64 manifest.json \
    agy-remote-windows-amd64.exe agy-remote-darwin-arm64 agy-remote-darwin-amd64 agy-remote-linux-amd64 \
    | ssh "$DEPLOY_HOST" "
set -euo pipefail
mkdir -p '${DEPLOY_DIR}/releases' /tmp/agy-release-stage
tar -xJf - -C /tmp/agy-release-stage
chmod 755 /tmp/agy-release-stage/agy-remote-server-linux-amd64
mv /tmp/agy-release-stage/agy-remote-server-linux-amd64 '${DEPLOY_BIN}'
mv /tmp/agy-release-stage/agy-remote-windows-amd64.exe /tmp/agy-release-stage/agy-remote-darwin-arm64 /tmp/agy-release-stage/agy-remote-darwin-amd64 /tmp/agy-release-stage/agy-remote-linux-amd64 /tmp/agy-release-stage/manifest.json '${DEPLOY_DIR}/releases/'
rm -rf /tmp/agy-release-stage
systemctl restart '${SERVICE_NAME}'
sleep 1
curl -sf 'http://${LISTEN_ADDR}/health'
echo ''
ls -lh '${DEPLOY_DIR}/releases'
"
else
  echo "==> [5/5] Done (skipped deploy; run with --deploy and DEPLOY_HOST=user@host to publish)"
fi
