#!/usr/bin/env bash
# End-to-end test of scripts/bootstrap.sh in a fake HOME with stub gh,
# systemctl, claude, go and ssh-keyscan on PATH, and local bare repos standing
# in for the GitHub remotes. It never touches the real HOME, ~/.ssh, systemd or
# GitHub. Usage: scripts/bootstrap_test.sh [workdir]   (default <tree>/.bin/bootstrap-test;
# it is wiped, and must not be under TMPDIR or /tmp)
#
# claude-memsync is the REAL binary built from this tree (MEMSYNC_BIN and
# MEMMERGE_BIN name prebuilt ones; otherwise it is built with go, or with docker
# on Linux). The "go build" the bootstrap runs installs a thin recording
# wrapper that execs the real binary for every subcommand except:
#   install, start, stop  stubbed (they would register a real service)
#   doctor                stubbed (it calls the live GitHub API)
# and for `init`, whose --private-only check would call the live GitHub API, the
# wrapper drops --private-only before it execs the real binary (the recorded
# log line keeps the original arguments, which the checks assert on). The token
# flags go through, so init saves them in config.json like the real thing.
# app-token is real too: it talks to a loopback fake of the GitHub App API.
#
# BT_QUICK=1 stops after the new-flag sections (prerequisites, pause, token file,
# prebuilt dir), for a fast loop while editing; CI runs everything.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/.." && pwd)"
# The default work dir is inside the tree (untracked), not under TMPDIR: the upgrade
# check needs binaries in a dir the daemon does not take for a throwaway.
BASE="${1:-${BOOTSTRAP_TEST_DIR:-$ROOT/.bin/bootstrap-test}}"
TOKEN="dummy-token-$$-do-not-persist"
ORGTOK="dummy-orgtoken-$$-do-not-persist"
ORG=example-org
PQREC=""   # a post-quantum recovery public key; set once the real binary has made one
PASS=0 FAIL=0 PENDING=0

rm -rf "$BASE"; mkdir -p "$BASE/stubs" "$BASE/remotes"
printf '%s\n' "$ORGTOK" >"$BASE/orgtoken"; chmod 600 "$BASE/orgtoken"
ORGARGS=(--org-token-file "$BASE/orgtoken")

ok()      { PASS=$((PASS + 1)); printf 'PASS    %s\n' "$1"; }
bad()     { FAIL=$((FAIL + 1)); printf 'FAIL    %s\n' "$1"; }
pending() { PENDING=$((PENDING + 1)); printf 'PENDING %s\n' "$1"; }
check()   { if "${@:2}"; then ok "$1"; else bad "$1"; fi; }

# A service in the foreground for so many seconds. Stopped by timeout it leaves
# exit status 124; any other one means that it ended by itself.
service_run() { # seconds logfile command...
  SVC_LOG="$2" SVC_RC=0 SVC_FAIL="$FAIL"
  timeout "$1" "${@:3}" >"$2" 2>&1 || SVC_RC=$?
}
# After the checks of that service: its exit status and last lines, if it ended
# by itself or one of the checks failed.
service_words() {
  if [ "$SVC_RC" -eq 124 ] && [ "$FAIL" -eq "$SVC_FAIL" ]; then return 0; fi
  echo "the service's exit status: $SVC_RC (124: it ran until the test stopped it); its last lines:"
  tail -n 20 "$SVC_LOG" | sed 's/^/    /' || true
}

# --- the real binary ---------------------------------------------------------
REAL="$BASE/real"; mkdir -p "$REAL"
if [ -n "${MEMSYNC_BIN:-}" ] && [ -n "${MEMMERGE_BIN:-}" ]; then
  cp "$MEMSYNC_BIN" "$REAL/claude-memsync"; cp "$MEMMERGE_BIN" "$REAL/claude-memmerge"
elif command -v go >/dev/null; then
  # Stamped, not read from VCS info: a dirty worktree must not make the version "+dirty",
  # and the no-sha checks need a release-shaped version (vX.Y.Z...) that carries the commit.
  LDV="-X github.com/MarimerLLC/claude-utils/internal/version.Override=v0.0.0-test-$(git -C "$ROOT" rev-parse HEAD | cut -c1-12) -X github.com/MarimerLLC/claude-utils/internal/version.Commit=$(git -C "$ROOT" rev-parse HEAD)"
  (cd "$ROOT" && go build -buildvcs=false -ldflags "$LDV" -o "$REAL/claude-memsync" ./cmd/claude-memsync && go build -buildvcs=false -ldflags "$LDV" -o "$REAL/claude-memmerge" ./cmd/claude-memmerge)
elif command -v docker >/dev/null; then
  docker run --rm --user "$(id -u):$(id -g)" -e GOCACHE=/tmp/gocache -e GOPATH=/tmp/gopath -e GOFLAGS=-buildvcs=false \
    -v "$ROOT:/src:ro" -v "$REAL:/out" -w /src golang:1.25 \
    sh -c "go build -ldflags '-X github.com/MarimerLLC/claude-utils/internal/version.Override=v0.0.0-test-$(git -C "$ROOT" rev-parse HEAD | cut -c1-12) -X github.com/MarimerLLC/claude-utils/internal/version.Commit=$(git -C "$ROOT" rev-parse HEAD)' -o /out/claude-memsync ./cmd/claude-memsync && go build -ldflags '-X github.com/MarimerLLC/claude-utils/internal/version.Override=v0.0.0-test-$(git -C "$ROOT" rev-parse HEAD | cut -c1-12) -X github.com/MarimerLLC/claude-utils/internal/version.Commit=$(git -C "$ROOT" rev-parse HEAD)' -o /out/claude-memmerge ./cmd/claude-memmerge"
else
  echo "need MEMSYNC_BIN and MEMMERGE_BIN, go, or docker to build the real claude-memsync" >&2; exit 2
fi
chmod +x "$REAL/claude-memsync" "$REAL/claude-memmerge"

# --- stubs --------------------------------------------------------------------
STUBS="$BASE/stubs"
cat >"$STUBS/gh" <<'EOF'
#!/bin/sh
echo "gh $*" >>"$STUB_DIR/gh.log"
if [ "$GH_TOKEN" = "$STUB_ORG_TOKEN" ]; then m=org; else m=ambient; fi
echo "$* |$m" >>"$STUB_DIR/gh.who"
need_org() { [ "$m" = org ] || { echo "HTTP 401: bad credentials for org call" >&2; exit 1; }; }
S="$STUB_DIR/ghstate"; mkdir -p "$S"
if [ "${STUB_HANG:-0}" = 1 ] && [ "$1" = repo ] && [ "$2" = create ]; then : >"$STUB_DIR/hung"; sleep 20; fi
case "$1 $2" in
  "auth status") exit 0 ;;
  "auth token") echo "$STUB_TOKEN"; exit 0 ;;
esac
case "$1" in
  api)
    if [ "$2" = user/orgs ]; then
      if [ "$m" = org ]; then printf '%s\n' "${STUB_ORG_ORGS:-example-org}"; else printf '%s\n' "${STUB_ORGS:-example-org}"; fi
      exit 0
    fi
    if [ "$2" = installation/repositories ]; then
      need_org
      printf '%s\n' "${STUB_INSTALL_OWNERS:-example-org}"
      exit 0
    fi
    need_org
    # STUB_401=1: the token has expired
    if [ "${STUB_401:-0}" = 1 ]; then echo "HTTP 401: Bad credentials" >&2; exit 1; fi
    if [ "${STUB_401:-0}" = 2 ]; then echo "error: connection reset by peer, port 4010" >&2; exit 1; fi
    if [ "${STUB_401:-0}" = 3 ]; then echo "gh: API rate limit exceeded for user ID 140455. (HTTP 403)" >&2; exit 1; fi
    # repos/<org>/<name>/contents: the root listing in <name>.contents; an empty repo answers 404 with its own text
    case "$2" in repos/*/*/contents)
      n="${2%/contents}"; n="${n##*/}"
      [ "${STUB_NO_CONTENTS:-0}" = 1 ] && { echo "gh: Resource not accessible by personal access token (HTTP 403)" >&2; exit 1; }
      [ -f "$S/$n.contents" ] && { cat "$S/$n.contents"; exit 0; }
      echo "gh: This repository is empty. (HTTP 404)" >&2; exit 1 ;;
    esac
    f="$S/$(basename "$2").json"
    # STUB_LOOK_ERR=<text>: the first STUB_LOOK_N (1) looks at a repo end with this error
    if [ -n "${STUB_LOOK_ERR:-}" ]; then
      echo look >>"$f.looks"
      [ "$(wc -l <"$f.looks")" -gt "${STUB_LOOK_N:-1}" ] || { echo "$STUB_LOOK_ERR" >&2; exit 1; }
    fi
    [ -f "$f" ] && { cat "$f"; exit 0; }
    echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
  repo)
    need_org
    case "$2" in
      create)
        name="$(basename "$3")"
        # STUB_SWAP_TOKEN=<file>: the org token file is replaced by a symlink mid-run (it is no longer a plain file of ours)
        if [ -n "${STUB_SWAP_TOKEN:-}" ]; then rm -f "$STUB_SWAP_TOKEN"; ln -s "$STUB_SWAP_TO" "$STUB_SWAP_TOKEN"; fi
        case "$name" in "${STUB_SLOW:-/}") sleep 2 ;; esac   # a slow repo: output order must not follow finish order
        # STUB_CREATE_ERR=<text>: the first STUB_CREATE_N (1) creates of a repo end with this error;
        # STUB_CREATE_MADE=1: the repo was made all the same, only the answer was lost;
        # STUB_CREATE_ERR2=<text>: the error from the second create on
        if [ -n "${STUB_CREATE_ERR:-}" ]; then
          echo create >>"$S/$name.creates"
          if [ "$(wc -l <"$S/$name.creates")" -le "${STUB_CREATE_N:-1}" ]; then
            [ "${STUB_CREATE_MADE:-0}" = 0 ] || echo '{"private": true, "visibility": "private"}' >"$S/$name.json"
            if [ "$(wc -l <"$S/$name.creates")" -gt 1 ]; then echo "${STUB_CREATE_ERR2:-$STUB_CREATE_ERR}" >&2; exit 1; fi
            echo "$STUB_CREATE_ERR" >&2; exit 1
          fi
        fi
        if [ "${STUB_PUBLIC:-0}" = 1 ]; then
          echo '{"private": false, "visibility": "public"}' >"$S/$name.json"
        else
          echo '{"private": true, "visibility": "private"}' >"$S/$name.json"
        fi ;;
      deploy-key)
        if [ "${STUB_DEPLOYKEY_DISABLED:-0}" = 1 ]; then echo "HTTP 422: deploy keys disabled" >&2; exit 1; fi ;;
    esac ;;
esac
exit 0
EOF
cat >"$STUBS/systemctl" <<'EOF'
#!/bin/sh
echo "systemctl $*" >>"$STUB_DIR/systemctl.log"
# record whether the org token leaked into this process env (count only, never the value)
echo "$(basename "$0"):$(env | grep -v '^STUB_' | grep -cF -- "$STUB_ORG_TOKEN")" >>"$STUB_DIR/env.log"
# `show -p LoadState -p ActiveState -p UnitFileState <unit>`: what the bootstrap asks (an absent unit says not-found)
case "$*" in
  *" show "*)
    # STUB_SYSTEMCTL_HANG=1: the answer never comes (a guard hangs); the pids are logged for the signal tests
    if [ "${STUB_SYSTEMCTL_HANG:-0}" = 1 ]; then echo "$$" >>"$STUB_DIR/hang.pids"; sleep 60 & echo "$!" >>"$STUB_DIR/hang.pids"; wait; fi
    if [ "${STUB_OLD_TIMER:-0}" = 1 ]; then printf 'LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n'; else echo "LoadState=not-found"; fi
    exit 0 ;;
esac
# like the real one: the answer is on stdout, the exit status says enabled/active or not
if [ "${STUB_OLD_TIMER:-0}" = 1 ]; then echo enabled; exit 0; fi
case "$*" in *is-active*) echo inactive ;; *) echo disabled ;; esac
exit 1
EOF
cat >"$STUBS/claude" <<'EOF'
#!/bin/sh
echo "claude $*" >>"$STUB_DIR/claude.log"
# claude.plugins holds what is installed. STUB_PLUGINS=<text>: more that `claude plugin list` prints;
# STUB_PLUGIN_LIST_FAIL=1: it has no such command; =2: it prints nothing
case "$1 $2" in
  "plugin install") echo "  > $3" >>"$STUB_DIR/claude.plugins" ;;
  "plugin list")
    [ "${STUB_PLUGIN_LIST_FAIL:-0}" != 1 ] || { echo "error: unknown command 'list'" >&2; exit 1; }
    [ "${STUB_PLUGIN_LIST_FAIL:-0}" != 2 ] || exit 0
    echo "Installed plugins:"; cat "$STUB_DIR/claude.plugins" 2>/dev/null; printf '%s\n' "${STUB_PLUGINS:-}" ;;
esac
# record whether the org token leaked into this process env (count only, never the value)
echo "$(basename "$0"):$(env | grep -v '^STUB_' | grep -cF -- "$STUB_ORG_TOKEN")" >>"$STUB_DIR/env.log"
EOF
cat >"$STUBS/go" <<'EOF'
#!/bin/sh
if [ "$1" = version ]; then echo "go version go${STUB_GOVER:-1.25.1} linux/amd64"; exit 0; fi
echo "go $*" >>"$STUB_DIR/go.log"
pwd >>"$STUB_DIR/go.cwd"
cksum <"$PWD/go.mod" >>"$STUB_DIR/go.src"
echo "GOWORK=${GOWORK-unset} GOFLAGS=${GOFLAGS-unset} GOTOOLCHAIN=${GOTOOLCHAIN-unset}" >>"$STUB_DIR/go.env"
# go build -o <out> <pkg>: write a stub binary
out="$3"
case "$out" in */claude-memmerge*) [ -z "${STUB_GO_FAIL_MERGE:-}" ] || { echo "go: build failed (injected)" >&2; exit 1; } ;; esac
# record whether the org token leaked into this process env (count only, never the value)
echo "$(basename "$0"):$(env | grep -v '^STUB_' | grep -cF -- "$STUB_ORG_TOKEN")" >>"$STUB_DIR/env.log"
case "$out" in
  */claude-memmerge*) cp "$REAL_DIR/claude-memmerge" "$out" ;;
  *) cp "$STUB_DIR/memsync-wrap" "$out" ;;
esac
chmod +x "$out"
EOF
cat >"$STUBS/memsync-wrap" <<'EOF'
#!/bin/sh
# claude-memsync as the bootstrap sees it: records its arguments (never the
# token) and runs the real binary, except for install/start/stop/doctor.
# record whether the org token leaked into this process env (count only, never the value)
echo "$(basename "$0"):$(env | grep -v '^STUB_' | grep -cF -- "$STUB_ORG_TOKEN")" >>"$STUB_DIR/env.log"
echo "memsync $*" >>"$STUB_DIR/memsync.log"
case "$1" in
  install | start | stop | doctor) exit 0 ;;
  init)
    # init would call the live GitHub API for --private-only; drop it.
    sd=""; prev=""
    for x in "$@"; do [ "$prev" = --sync-dir ] && sd="$x"; prev="$x"; done
    # STUB_SLOW_INIT=<secs> [STUB_SLOW_MATCH=<substring of the sync dir>]: a slow init whose pids are logged (interrupt tests)
    if [ -n "${STUB_SLOW_INIT:-}" ]; then
      case "$sd" in *"${STUB_SLOW_MATCH:-}"*) echo "$$" >>"$STUB_DIR/slow.pids"; sleep "$STUB_SLOW_INIT" & echo "$!" >>"$STUB_DIR/slow.pids"; wait "$!" ;; esac
    fi
    # STUB_IDENTITY_EXCL=1: the host's first init makes the shared identity exclusively (like O_EXCL); a second init that
    # starts while it is being made fails, as two racing first inits would
    if [ "${STUB_IDENTITY_EXCL:-0}" = 1 ] && [ ! -e "$STUB_DIR/identity.made" ]; then
      if mkdir "$STUB_DIR/identity.lock" 2>/dev/null; then
        sleep 2; : >"$STUB_DIR/identity.made"; rmdir "$STUB_DIR/identity.lock"
      else
        echo "init: identity.txt is being created by another process" >&2; exit 1
      fi
    fi
    n=$#; i=0
    while [ "$i" -lt "$n" ]; do
      x="$1"; shift; i=$((i + 1))
      case "$x" in
        --private-only) ;;
        *) set -- "$@" "$x" ;;
      esac
    done
    "$REAL_DIR/claude-memsync" "$@"; rc=$?
    if grep -qE 'githubToken(File|Cmd)' "$sd/config.json" 2>/dev/null; then echo "init-saved-token $sd" >>"$STUB_DIR/memsync.log"; fi
    exit "$rc" ;;
  join)
    # STUB_JOINREQ_ALREADY=1: this host is already a recipient (an earlier run was interrupted after its push)
    if [ "$2" = request ] && [ "${STUB_JOINREQ_ALREADY:-0}" = 1 ]; then echo "this host is already a recipient of this repo; nothing to request"; exit 0; fi
    if [ "$2" = request ] && [ "${STUB_JOINREQ_ALREADY:-0}" = 2 ]; then echo "warning: this host is already a recipient of this repo (not the real message)"; exit 0; fi
    if [ "$2" = request ] && { [ "${STUB_NOFP:-0}" = 1 ] || [ "${STUB_OLDFP:-0}" = 1 ]; }; then
      "$REAL_DIR/claude-memsync" "$@" | if [ "${STUB_NOFP:-0}" = 1 ]; then grep -v '^fingerprint:'; else sed 's/^fingerprint: .*/fingerprint: 0123456789abcdef/'; fi
      exit 0
    fi ;;
esac
exec "$REAL_DIR/claude-memsync" "$@"
EOF
cat >"$STUBS/ssh-keyscan" <<'EOF'
#!/bin/sh
# record whether the org token leaked into this process env (count only, never the value)
echo "$(basename "$0"):$(env | grep -v '^STUB_' | grep -cF -- "$STUB_ORG_TOKEN")" >>"$STUB_DIR/env.log"
for a; do h="$a"; done
if [ "${STUB_BAD_HOSTKEY:-0}" = 1 ]; then k="$(cat "$STUB_DIR/otherkey")"; else k="AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"; fi
echo "$h ssh-ed25519 $k"
EOF
cat >"$STUBS/secret-tool" <<'EOF'
#!/bin/sh
echo "secret-tool $*" >>"$STUB_DIR/tool.log"
echo "secret-tool:$(env | grep -v '^STUB_' | grep -cF -- "$STUB_ORG_TOKEN")" >>"$STUB_DIR/env.log"
echo "$STUB_ORG_TOKEN"
EOF
REAL_GIT="$(command -v git)"; REAL_PY="$(command -v python3)"
# git: STUB_GIT_LS2=fail|huge makes the SECOND ls-remote of a url (the bootstrap's "does the repo have content?") fail, or answer with a huge list
cat >"$STUBS/git" <<GITEOF
#!/bin/sh
if [ -n "\${STUB_GIT_LS2:-}" ] && [ "\$1" = ls-remote ]; then
  f="\$STUB_DIR/ls.\$(printf %s "\$2" | cksum | cut -d' ' -f1)"
  echo x >>"\$f"
  if [ "\$(wc -l <"\$f" | tr -d ' ')" = 2 ]; then
    case "\$STUB_GIT_LS2" in
      fail) echo "fatal: simulated ls-remote failure" >&2; exit 1 ;;
      huge) awk 'BEGIN { for (i = 0; i < 40000; i++) print "0123456789abcdef0123456789abcdef01234567\trefs/heads/b" i }'; exit \$? ;;
    esac
  fi
fi
exec "$REAL_GIT" "\$@"
GITEOF
# python3: STUB_PY_FAIL_REGISTRY=1 fails the one-line registry probe
cat >"$STUBS/python3" <<PYEOF2
#!/bin/sh
case "\$*" in
  *'.get("registry")'*) [ "\${STUB_PY_FAIL_REGISTRY:-0}" = 1 ] && exit 1 ;;
esac
exec "$REAL_PY" "\$@"
PYEOF2
# id: slow while $STUB_DIR/slowid.on exists (a clean-up guard that is still running when a second signal comes)
REAL_ID="$(command -v id)"
cat >"$STUBS/id" <<IDEOF
#!/bin/sh
[ -e "\$STUB_DIR/slowid.on" ] && sleep 1.5
exec "$REAL_ID" "\$@"
IDEOF
chmod +x "$STUBS"/*
ssh-keygen -q -t ed25519 -N '' -f "$BASE/other" && awk '{print $2}' "$BASE/other.pub" >"$BASE/otherkey"

# --- a loopback fake of the GitHub App API (installation lookup + token) ---------
ssh-keygen -q -t rsa -b 2048 -m PEM -N '' -f "$BASE/app" && mv "$BASE/app" "$BASE/app.pem" && chmod 600 "$BASE/app.pem"
cat >"$BASE/fakeapi.py" <<'PY'
import datetime, http.server, json, os, sys
tok, logp, portp = os.environ["FAKE_TOKEN"], sys.argv[1], sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def reply(self, code, body):
        b = json.dumps(body).encode()
        self.send_response(code); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_GET(self):
        open(logp, "a").write("GET %s\n" % self.path)
        if self.path == "/orgs/example-org/installation": return self.reply(200, {"id": 7})
        self.reply(404, {})
    def do_POST(self):
        open(logp, "a").write("POST %s\n" % self.path)
        n = int(self.headers.get("Content-Length") or 0); self.rfile.read(n)
        if self.path == "/app/installations/7/access_tokens":
            exp = (datetime.datetime.utcnow() + datetime.timedelta(minutes=59)).strftime("%Y-%m-%dT%H:%M:%SZ")
            return self.reply(201, {"token": tok, "expires_at": exp})
        self.reply(404, {})
s = http.server.HTTPServer(("127.0.0.1", 0), H)
open(portp, "w").write(str(s.server_address[1]))
s.serve_forever()
PY
# The fake API server must not outlive the harness, and must not hold the pipe
# the harness's output goes through (a reader of `bootstrap_test.sh | tee` would
# wait for it forever): its output goes nowhere and one trap kills it.
FAKE_TOKEN="$ORGTOK" python3 "$BASE/fakeapi.py" "$BASE/fakeapi.log" "$BASE/fakeapi.port" </dev/null >/dev/null 2>&1 &
FAKE_PID=$!
cleanup() { kill "$FAKE_PID" 2>/dev/null || true; wait "$FAKE_PID" 2>/dev/null || true; }
trap cleanup EXIT
trap 'cleanup; exit 130' INT TERM
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do [ -s "$BASE/fakeapi.port" ] && break; sleep 0.25; done
[ -s "$BASE/fakeapi.port" ] || { echo "fake GitHub App API did not start" >&2; exit 2; }
APIPORT="$(cat "$BASE/fakeapi.port")"

# --- a commit of this tree to bootstrap from -----------------------------------
git clone -q --bare "$ROOT" "$BASE/utils.git"
SHA="$(git -C "$ROOT" rev-parse HEAD)"

# An age-encrypted mem-personal that already has a member (a seed host, made
# with the real binary), so a new host there has no key and must ask to join.
SEED="$BASE/seed"; mkdir -p "$SEED/home/claude/-proj/memory"
echo "seed note" >"$SEED/home/claude/-proj/memory/note.md"
printf '[init]\n\tdefaultBranch = main\n' >"$SEED/home/.gitconfig"
git init -q --bare -b main "$SEED/mem-personal.git"
HOME="$SEED/home" GIT_CONFIG_NOSYSTEM=1 "$REAL/claude-memsync" init --remote "$SEED/mem-personal.git" \
  --sync-dir "$SEED/home/sync" --claude-dir "$SEED/home/claude" --encrypt --identity "$SEED/id.txt" >/dev/null 2>&1 \
  || { echo "cannot seed the encrypted mem-personal with the real binary" >&2; exit 2; }
# The seed's own (hybrid, post-quantum) public key doubles as the recovery key the tests pass.
PQREC="$(sed -n 's/^# public key: //p' "$SEED/id.txt")"
case "$PQREC" in age1pq1*) ;; *) echo "the seed identity is not post-quantum" >&2; exit 2 ;; esac
REQ=(--org "$ORG" --recovery-recipient "$PQREC")

mkbare() { # name [with-content]
  if [ "${2:-}" = content ]; then cp -a "$SEED/$1.git" "$BASE/remotes/$1.git"; else git init -q --bare -b main "$BASE/remotes/$1.git"; fi
}

# newhome <name>: fresh fake HOME with insteadOf maps for every bare repo.
newhome() {
  H="${HROOT:-$BASE}/$1/home"; STUB_DIR="${HROOT:-$BASE}/$1/stub"
  # The runner's own XDG_CONFIG_HOME (GitHub's ubuntu images export one) must not
  # leak into a fake HOME: the real binary resolves its config dir through it.
  export XDG_CONFIG_HOME="$H/.config"
  rm -rf "${HROOT:-${BASE:?}}/$1"; mkdir -p "$H" "$STUB_DIR"
  cp "$STUBS/memsync-wrap" "$STUB_DIR/"; cp "$BASE/otherkey" "$STUB_DIR/"
  : >"$STUB_DIR/gh.log"; : >"$STUB_DIR/memsync.log"
  rm -rf "$BASE/remotes"; mkdir -p "$BASE/remotes"
  mkbare mem-personal content
  mkdir -p "$STUB_DIR/ghstate"
  echo '{"private": true, "visibility": "private"}' >"$STUB_DIR/ghstate/mem-personal.json"
  for n in mem-infra-homelab mem-project-code-workspace mem-project-ownproj; do mkbare "$n"; done
  printf '[init]\n\tdefaultBranch = main\n' >"$H/.gitconfig"
  for n in mem-personal mem-infra-homelab mem-project-code-workspace mem-project-ownproj; do
    git config --file "$H/.gitconfig" "url.$BASE/remotes/$n.git.insteadOf" "git@gh-$n:$ORG/$n.git"
  done
  git config --file "$H/.gitconfig" "url.$BASE/utils.git.insteadOf" "https://example.invalid/claude-utils.git"
}

# runboot <args...>: run the script in the fake HOME; sets RC and OUT.
runboot() {
  local SHAARGS=(--sha "$SHA"); [ -z "${NO_SHA:-}" ] || SHAARGS=()
  set +e
  OUT="$(HOME="$H" PATH="${BOOT_PATH:-$STUBS:$PATH}" STUB_DIR="$STUB_DIR" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="${REAL_RUN:-$REAL}" GIT_CONFIG_NOSYSTEM=1 \
    BOOTSTRAP_APP_API_BASE="http://127.0.0.1:$APIPORT" CLAUDE_UTILS_URL="https://example.invalid/claude-utils.git" \
    "$BASH" "$ROOT/scripts/bootstrap.sh" ${SHAARGS[@]+"${SHAARGS[@]}"} --deny-owner Acme-Client --deny-term acmeclient ${ORGARGS[@]+"${ORGARGS[@]}"} "${REQ[@]}" "$@" </dev/null 2>&1)"
  RC=$?
  set -e
}

has()    { grep -qE -- "$2" "$1"; }
hasnt()  { ! grep -qE -- "$2" "$1"; }
mode()   { [ "$(stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1")" = "$2" ]; }
jsonok() { python3 -I -c "$1" "$2"; }

# --- helpers for the new-flag sections ----------------------------------------------
# minipath <omit...>: a bin dir holding only the tools the script needs (the
# stubs for gh, go and friends, the real rest), minus the ones named, so a
# missing tool is really missing.
MININ=0
MINI_TOOLS="cmp git python3 ssh-keygen ssh-keyscan gh systemctl launchctl claude go sed awk grep tr cut sort head tail find dirname basename cat id uname stat mktemp chmod mkdir ln rm cp mv touch date env wc tee readlink sleep sh bash shred dd tar sha256sum"
minipath() {
  local d="$BASE/mini.$MININ" t p; MININ=$((MININ + 1))
  rm -rf "$d"; mkdir -p "$d"
  for t in $MINI_TOOLS; do
    case " $* " in *" $t "*) continue ;; esac
    if [ -x "$STUBS/$t" ]; then ln -s "$STUBS/$t" "$d/$t"
    elif p="$(type -P "$t")" && [ -n "$p" ]; then ln -s "$p" "$d/$t"; fi
  done
  printf '%s' "$d"
}
mkgit() { # dir remote
  mkdir -p "$1"; git -C "$1" init -q; git -C "$1" remote add origin "$2"
}
untouched() { [ -z "$(find "$H" -mindepth 1 -not -name .gitconfig | head -1)" ] && [ ! -s "$STUB_DIR/gh.log" ]; }
quick_exit() { # after the new-flag sections, when BT_QUICK is set
  [ -n "${BT_QUICK:-}" ] || return 0
  echo; echo "passed=$PASS failed=$FAIL pending=$PENDING (BT_QUICK: stopped early)"; [ "$FAIL" -eq 0 ]; exit $?
}

# ============================ recovery key validation ==========================
echo "--- valid_pq_recipient: no regex repeat count (BSD grep refuses anything above 255)"
eval "$(sed -n '/^valid_pq_recipient() {/,/^}/p' "$ROOT/scripts/bootstrap.sh")"
invalid() { ! valid_pq_recipient "$1"; }
check "the key made by the real binary is real length (over 1,900 characters)" [ "${#PQREC}" -gt 1900 ]
check "a real-length post-quantum key is accepted" valid_pq_recipient "$PQREC"
check "a wrong prefix is refused" invalid "age1xx${PQREC#age1pq1}"
check "a classic age1 key is refused" invalid "age1$(printf 'q%.0s' $(seq 1 58))"
check "a character outside the bech32 set is refused (uppercase)" invalid "${PQREC%?}Q"
check "a character outside the bech32 set is refused (the digit 1, in the middle)" invalid "${PQREC:0:900}1${PQREC:901}"
check "a short key is refused" invalid "${PQREC:0:500}"
check "the bare prefix is refused" invalid "age1pq1"
check "an empty value is refused" invalid ""
check "no script under scripts/ has a regex repeat bound above 255 or a GNU-only flag" bash "$ROOT/scripts/lint-portability.sh"

# ============================ prerequisites ====================================
echo "--- prerequisites: one line per missing tool, exit 1, nothing changed (also in --dry-run)"
newhome pq0
BOOT_PATH="$(minipath)" runboot --host testhost --role homelab --dry-run
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "control: a minimal PATH with every tool passes a dry run" [ "$RC" -eq 0 ]
case "$(uname -s)" in Darwin) SVC=launchctl ;; *) SVC=systemctl ;; esac
for mode in --dry-run --yes; do
  for t in git python3 ssh-keygen ssh-keyscan gh $SVC go; do
    newhome pq
    BOOT_PATH="$(minipath "$t")" runboot --host testhost --role homelab "$mode"
    check "without $t ($mode): exit 1 and a 'missing prerequisite: $t' line" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -qE '^missing prerequisite: $t( |\$)'" _ "$OUT"
    check "without $t ($mode): nothing was changed" untouched
  done
done
newhome pq
BOOT_PATH="$(minipath git python3 ssh-keygen gh)" runboot --host testhost --role homelab --yes
check "four tools missing: four lines, one each, then exit 1" bash -c "[ $RC -eq 1 ] && [ \$(printf '%s\n' \"\$1\" | grep -c '^missing prerequisite: ') -eq 4 ]" _ "$OUT"
newhome pq
BOOT_PATH="$(minipath)" STUB_GOVER=1.24.0 runboot --host testhost --role homelab --yes
check "go older than go.mod: its own line, exit 1, nothing changed" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -qE '^missing prerequisite: go 1\.24 is too old \(need >= 1\.25' " _ "$OUT"
check "go too old: nothing was changed" untouched

# ============================ pause for a missing check key ====================
echo "--- missing check key: exit 3 (paused, needs a human), exact instructions, nothing changed"
newhome pause
NOKEY="$H/.config/claude-memsync/memsync-check.pem"
ORGARGS=()
runboot --host testhost --role homelab --yes --org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem" \
  --check-app memsync-check --check-app-id 54321 --check-key-file "$NOKEY"
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "missing check key: exit 3" [ "$RC" -eq 3 ]
check "missing check key: the UI path, step by step" bash -c "printf '%s\n' \"\$1\" | grep -qF 'GitHub > Settings > Developer settings > GitHub Apps > memsync-check' && printf '%s\n' \"\$1\" | grep -qF '\"Generate a private key\"'" _ "$OUT"
check "missing check key: copy to the path, chmod 600, delete the download, rerun" bash -c "printf '%s\n' \"\$1\" | grep -qF 'copy the downloaded .pem to $NOKEY' && printf '%s\n' \"\$1\" | grep -qF 'chmod 600 $NOKEY' && printf '%s\n' \"\$1\" | grep -qi 'delete the download' && printf '%s\n' \"\$1\" | grep -qi 'rerun the same command'" _ "$OUT"
check "missing check key: nothing was changed, no gh call, no apps.json" untouched
newhome pause2
ORGARGS=()
runboot --host testhost --role homelab --yes --org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem" \
  --check-app memsync-check --check-app-id 54321 --check-key-file "relative/key.pem"
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "a relative --check-key-file is an error (exit 2), not a pause" bash -c "[ $RC -eq 2 ] && printf '%s\n' \"\$1\" | grep -q 'must be an absolute path'" _ "$OUT"
newhome pause3
NOKEY="$H/.config/claude-memsync/memsync-check.pem"
runboot --host testhost --role homelab --dry-run --check-app memsync-check --check-app-id 54321 --check-key-file "$NOKEY"
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "missing check key (--dry-run): no pause, the whole plan and every later step" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -q '^== Plan' && printf '%s\n' \"\$1\" | grep -q '^== j. Summary'" _ "$OUT"
check "missing check key (--dry-run): the plan says that the real run pauses there, and names the file" bash -c "printf '%s\n' \"\$1\" | sed -n '/^== Plan/,/^== b/p' | grep -F '$NOKEY' | grep -q 'the real run pauses'" _ "$OUT"
check "missing check key (--dry-run): nothing was created" bash -c "[ -z \"\$(find '$H' -mindepth 1 -not -name .gitconfig | head -1)\" ] && ! grep -qE 'repo (create|deploy-key)' '$STUB_DIR/gh.log'"
newhome pause4
mkdir -p "$H/.config/claude-memsync"; NOKEY="$H/.config/claude-memsync/memsync-check.pem"; echo x >"$NOKEY"; chmod 644 "$NOKEY"
runboot --host testhost --role homelab --dry-run --check-app memsync-check --check-app-id 54321 --check-key-file "$NOKEY"
check "a check key that is there but readable by others is still refused in a dry run" bash -c "[ $RC -eq 1 ] && ! printf '%s\n' \"\$1\" | grep -q '^== Plan'" _ "$OUT"
newhome pause5
mkdir -p "$H/.config/claude-memsync"; NOKEY="$H/.config/claude-memsync/memsync-check.pem"; ln -s "$H/nowhere.pem" "$NOKEY"
runboot --host testhost --role homelab --dry-run --check-app memsync-check --check-app-id 54321 --check-key-file "$NOKEY"
check "a check key that is a dangling link is refused in a dry run, not taken for missing" bash -c "[ $RC -eq 1 ] && ! printf '%s\n' \"\$1\" | grep -q '^== Plan'" _ "$OUT"


# ============================ --delete-org-token-file ==========================
echo "--- --delete-org-token-file: read, then shredded on every exit path"
TFN=0
mktok() { # sets TF: a fresh 0600 token file holding the dummy org token
  TFN=$((TFN + 1)); TF="$BASE/tokfile.$TFN"; printf '%s\n' "$ORGTOK" >"$TF"; chmod 600 "$TF"
}
tokrun() { # extra args: runboot with TF as the org token file, DEL flag on
  ORGARGS=(--org-token-file "$TF" --delete-org-token-file)
  runboot --host testhost --role homelab "$@"
  ORGARGS=(--org-token-file "$BASE/orgtoken")
}
notoken() { ! printf '%s' "$OUT" | grep -qF -- "$ORGTOK"; }
newhome td1; mktok
tokrun --dry-run
check "token file deleted: a successful dry run exits 0" [ "$RC" -eq 0 ]
check "dry run: the token file is NOT deleted (a dry run changes nothing), unchanged" bash -c "[ -f '$TF' ] && [ \"\$(cat '$TF')\" = '$ORGTOK' ]"
check "dry run: says the file would be deleted on a real run" bash -c "printf '%s\n' \"\$1\" | grep -qF 'dry run: the org token file would be deleted on a real run'" _ "$OUT"
tokrun --yes
check "the same token file then serves the real run, which deletes it" bash -c "[ $RC -eq 0 ] && [ ! -e '$TF' ]"
check "token file deleted: the token is not in the output" notoken
newhome td2; mktok
tokrun --yes
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "token file deleted: a full run exits 0 and the file is gone" bash -c "[ $RC -eq 0 ] && [ ! -e '$TF' ]"
check "token file deleted: the full run used it (gh calls were made with the org token)" bash -c "grep -q '|org' '$STUB_DIR/gh.who'"
check "the plan of a real run asks GitHub nothing: created if missing" bash -c "printf '%s\n' \"\$1\" | sed -n '/^== Plan/,/^== b/p' | grep -q 'created if missing'" _ "$OUT"
check "token file deleted: the token is not in the output, nor on disk in the fake HOME" bash -c "! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK' && ! grep -rIlF -- '$ORGTOK' '$H' '$STUB_DIR/memsync.log'" _ "$OUT"
newhome td3; mktok
STUB_PUBLIC=1 tokrun --yes
check "token file deleted: gone after a forced failure (public repo)" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'NOT private' && [ ! -e '$TF' ]" _ "$OUT"
check "token file deleted: the token is not in the failing output" notoken
newhome td4; mktok
BOOT_PATH="$(minipath shred)" STUB_PUBLIC=1 tokrun --yes
check "token file deleted: without shred the overwrite-and-remove fallback still removes it" bash -c "[ $RC -ne 0 ] && [ ! -e '$TF' ]"
newhome td5; mktok; chmod 644 "$TF"
tokrun --dry-run
check "token file with a loose mode is refused, and left alone" bash -c "[ $RC -eq 1 ] && printf '%s' \"\$1\" | grep -q 'must be mode 0600 (is 644)' && [ -e '$TF' ]" _ "$OUT"
check "bad mode: the token is not in the output, nothing was changed" bash -c "! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK'" _ "$OUT"
newhome td6; mktok; ln "$TF" "$TF.link"
tokrun --dry-run
check "token file with two hard links is refused, and left alone" bash -c "[ $RC -eq 1 ] && printf '%s' \"\$1\" | grep -q 'one hard link' && [ -e '$TF' ] && [ -e '$TF.link' ]" _ "$OUT"
newhome td7; mktok; ln -s "$TF" "$TF.sym"
ORGARGS=(--org-token-file "$TF.sym" --delete-org-token-file); runboot --host testhost --role homelab --dry-run; ORGARGS=(--org-token-file "$BASE/orgtoken")
check "token file that is a symlink is refused, and left alone" bash -c "[ $RC -eq 1 ] && printf '%s' \"\$1\" | grep -q 'not a plain file' && [ -e '$TF' ]" _ "$OUT"
newhome td8
ORGARGS=(--org-token-cmd "secret-tool read x" --delete-org-token-file); runboot --host testhost --role homelab --dry-run; ORGARGS=(--org-token-file "$BASE/orgtoken")
check "--delete-org-token-file without --org-token-file is a usage error (exit 2)" bash -c "[ $RC -eq 2 ] && printf '%s' \"\$1\" | grep -q 'only valid with --org-token-file'" _ "$OUT"
check "usage error: the shared test token file was not touched" [ -e "$BASE/orgtoken" ]
newhome td10; mktok
tokrun --dry-run --check-app memsync-check --check-app-id 54321 --check-key-file "$H/.config/claude-memsync/memsync-check.pem"
check "missing check key (--dry-run): the plan says that the pause of a real run deletes the token file, and keeps it now" bash -c "[ -f '$TF' ] && printf '%s\n' \"\$1\" | grep 'the real run pauses' | grep -q 'deletes the org token file'" _ "$OUT"
tokrun --yes --check-app memsync-check --check-app-id 54321 --check-key-file "$H/.config/claude-memsync/memsync-check.pem"
check "token file deleted: gone after a pause for a missing check key too" bash -c "[ $RC -eq 3 ] && [ ! -e '$TF' ]"
check "a pause that deletes the token file says so, and that the rerun needs a new one" bash -c "printf '%s\n' \"\$1\" | grep -F '$TF' | grep -q 'is deleted now.*copy a new one'" _ "$OUT"
check "a pause that deletes the token file: the token is not in the output" notoken
newhome td9; mktok
SH_OUT="$BASE/sig.out"; rm -f "$SH_OUT"
(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_HANG=1 STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" GIT_CONFIG_NOSYSTEM=1 \
  BOOTSTRAP_APP_API_BASE="http://127.0.0.1:$APIPORT" CLAUDE_UTILS_URL="https://example.invalid/claude-utils.git" \
  exec "$BASH" "$ROOT/scripts/bootstrap.sh" --sha "$SHA" "${REQ[@]}" --host testhost --role homelab --yes --org-token-file "$TF" --delete-org-token-file </dev/null >"$SH_OUT" 2>&1) &
SIGPID=$!
for _ in $(seq 1 120); do [ -e "$STUB_DIR/hung" ] && break; sleep 0.25; done
kill -TERM "$SIGPID" 2>/dev/null || true
pkill -TERM -P "$SIGPID" 2>/dev/null || true   # the stuck child; the trap runs once it is gone
set +e; wait "$SIGPID"; SIGRC=$?; set -e
check "token file deleted: gone after SIGTERM mid-run (exit 143)" bash -c "[ $SIGRC -eq 143 ] && [ ! -e '$TF' ]"
check "token file deleted: the token is not in the signalled run's output" bash -c "! grep -qF -- '$ORGTOK' '$SH_OUT'"


echo "--- XDG_CONFIG_HOME: a non-default config dir holds routes.json, apps.json and the denylists"
newhome xdg
export XDG_CONFIG_HOME="$H/elsewhere"
mkdir -p "$XDG_CONFIG_HOME/claude-memsync"
cp "$BASE/app.pem" "$XDG_CONFIG_HOME/claude-memsync/app.pem"; chmod 600 "$XDG_CONFIG_HOME/claude-memsync/app.pem"
printf '[{"name":"testapp","appId":"12345","org":"example-org","keyFile":"%s","apiBase":"http://127.0.0.1:%s"}]\n' \
  "$XDG_CONFIG_HOME/claude-memsync/app.pem" "$APIPORT" >"$XDG_CONFIG_HOME/claude-memsync/apps.json"
chmod 600 "$XDG_CONFIG_HOME/claude-memsync/apps.json"
ORGARGS=(--org-app testapp)
runboot --host testhost --role homelab --yes
ORGARGS=(--org-token-file "$BASE/orgtoken")
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "XDG_CONFIG_HOME set: the run reads apps.json from there and exits 0" [ "$RC" -eq 0 ]
check "XDG_CONFIG_HOME set: routes.json and the denylists are written there, 0600" bash -c "[ -f '$XDG_CONFIG_HOME/claude-memsync/routes.json' ] && [ -f '$XDG_CONFIG_HOME/claude-memsync/denylist-personal.txt' ]"
check "XDG_CONFIG_HOME set: nothing was written to \$HOME/.config" bash -c "[ ! -e '$H/.config' ]"
check "XDG_CONFIG_HOME set: the daemon-side configs are consistent with it (the binary found routes.json there)" bash -c "grep -q 'route home infra-homelab' '$STUB_DIR/memsync.log'"
newhome xdg2
export XDG_CONFIG_HOME="$H/elsewhere"
mkdir -p "$XDG_CONFIG_HOME/memsync"; echo '{"repo":"git@x:y/z.git"}' >"$XDG_CONFIG_HOME/memsync/config.json"
runboot --host testhost --role homelab --yes
check "XDG_CONFIG_HOME set: the old memsync config is looked for there too, and refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'old memsync is configured'" _ "$OUT"
newhome xdg3

# ============================ Mac UX: move-aside, denylist merge, tally ========
echo "--- an existing standalone binary in ~/.local/bin is moved aside, never overwritten or refused"
newhome mv1
mkdir -p "$H/.local/bin"
printf '#!/bin/sh\necho standalone-sync\n' >"$H/.local/bin/claude-memsync"; chmod +x "$H/.local/bin/claude-memsync"
printf '#!/bin/sh\necho standalone-merge\n' >"$H/.local/bin/claude-memmerge"; chmod +x "$H/.local/bin/claude-memmerge"
runboot --host testhost --role homelab --dry-run
check "dry run: the planned move-aside is listed, both files, with a UTC time" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -qE 'mv .*/claude-memsync .*/claude-memsync\.pre-bootstrap-[0-9]{8}T[0-9]{6}Z' && printf '%s\n' \"\$1\" | grep -qE 'claude-memmerge\.pre-bootstrap-'" _ "$OUT"
check "dry run: the standalone binaries are untouched" bash -c "[ ! -L '$H/.local/bin/claude-memsync' ] && grep -q standalone-sync '$H/.local/bin/claude-memsync'"
runboot --host testhost --role homelab --yes
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "real run: exits 0 and says it moved them aside" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -q 'moving it aside'" _ "$OUT"
check "real run: the originals are kept as <name>.pre-bootstrap-<UTC time>, content intact" bash -c "cat '$H'/.local/bin/claude-memsync.pre-bootstrap-* | grep -q standalone-sync && cat '$H'/.local/bin/claude-memmerge.pre-bootstrap-* | grep -q standalone-merge"
check "real run: ~/.local/bin now has symlinks into the lib dir" bash -c "[ -L '$H/.local/bin/claude-memsync' ] && [ -L '$H/.local/bin/claude-memmerge' ]"
runboot --host testhost --role homelab --yes
check "a re-run (symlinks now) moves nothing" bash -c "[ $RC -eq 0 ] && [ \$(ls '$H'/.local/bin/claude-memsync.pre-bootstrap-* | wc -l) -eq 1 ]"
echo "--- a second move-aside within the same second never overwrites the first"
newhome mv1b
mkdir -p "$H/.local/bin"
printf '#!/bin/sh\necho newer\n' >"$H/.local/bin/claude-memsync"; chmod +x "$H/.local/bin/claude-memsync"
printf 'earlier\n' >"$H/.local/bin/claude-memsync.pre-bootstrap-20261026T000000Z"
export BOOTSTRAP_ASIDE_STAMP=20261026T000000Z; runboot --host testhost --role homelab --yes; unset BOOTSTRAP_ASIDE_STAMP
check "same-second move-aside: the earlier backup is kept and the new one gets a numbered name" bash -c "[ $RC -eq 0 ] && [ \"\$(cat '$H/.local/bin/claude-memsync.pre-bootstrap-20261026T000000Z')\" = earlier ] && grep -q newer '$H/.local/bin/claude-memsync.pre-bootstrap-20261026T000000Z.1'"
newhome mv2
mkdir -p "$H/.local/bin" "$H/elsewhere"; printf 'x\n' >"$H/elsewhere/old"; ln -s "$H/elsewhere/old" "$H/.local/bin/claude-memsync"
runboot --host testhost --role homelab --yes
check "a symlink is replaced as before: nothing moved aside, its target untouched" bash -c "[ $RC -eq 0 ] && ! ls '$H'/.local/bin/*.pre-bootstrap-* >/dev/null 2>&1 && [ \"\$(cat '$H/elsewhere/old')\" = x ] && [ \"\$(readlink '$H/.local/bin/claude-memsync')\" != '$H/elsewhere/old' ]"
newhome mv3
mkdir -p "$H/.local/bin/claude-memsync"
runboot --host testhost --role homelab --yes
check "anything else (a directory) is still refused" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'is not a regular file or a symlink'" _ "$OUT"

echo "--- a re-run adds new keep-out terms to the existing denylists (never removes a line)"
newhome dn
runboot --host testhost --role homelab --yes --keep-out-term alpha
DLF="$H/.config/claude-memsync/denylist-personal.txt"
printf 'hand-added-line\n' >>"$DLF"
runboot --host testhost --role homelab --yes --keep-out-term alpha --keep-out-term 'beta.x'
check "rerun with A and B: the file holds both, A once, the hand-added line kept" bash -c "[ \$(grep -cx alpha '$DLF') -eq 1 ] && grep -qxF 'beta\\.x' '$DLF' && grep -qx hand-added-line '$DLF'"
check "rerun: says how many terms it added" bash -c "printf '%s\n' \"\$1\" | grep -q 'added 1 keep-out term' " _ "$OUT"
DLN="$(wc -l <"$DLF")"
runboot --host testhost --role homelab --yes --keep-out-term alpha --keep-out-term 'beta.x'
check "a second rerun adds nothing and says so" bash -c "[ \$(wc -l <'$DLF') -eq $DLN ] && printf '%s\n' \"\$1\" | grep -q 'denylist-personal.txt: no new keep-out terms'" _ "$OUT"
check "the file stays 0600" mode "$DLF" 600

echo "--- a reachable org with empty keep-out owners: the plan suggests KEEP_OUT_OWNERS"
newhome sug
set +e
SUGOUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" GIT_CONFIG_NOSYSTEM=1 STUB_ORGS="$(printf 'example-org\nAcme-Client\nSomeOther')" \
  "$BASH" "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --org-token-file "$BASE/orgtoken" "${REQ[@]}" --host testhost --role homelab --dry-run </dev/null 2>&1)"
set -e
check "the dry-run plan suggests KEEP_OUT_OWNERS naming the reachable orgs" bash -c "printf '%s\n' \"\$1\" | sed -n '/== Plan/,\$p' | grep -qF 'KEEP_OUT_OWNERS=\"Acme-Client SomeOther\"'" _ "$SUGOUT"
runboot --host testhost --role homelab --dry-run
check "with a keep-out owner given there is no suggestion" bash -c "! printf '%s\n' \"\$1\" | grep -q 'KEEP_OUT_OWNERS='" _ "$OUT"

echo "--- the plan's repo list is the list the real run creates"
newhome tl
runboot --host testhost --role homelab --dry-run
PLANN="$(printf '%s\n' "$OUT" | sed -n '/repos (private, in/,/deploy keys/p' | grep -c '^    mem-')"
runboot --host testhost --role homelab --yes
REALPLAN="$(printf '%s\n' "$OUT" | sed -n '/repos (private, in/,/deploy keys/p' | grep -c '^    mem-')"
REALN2="$(printf '%s\n' "$OUT" | grep -c '^  mem-.* is private$')"
check "dry-run plan tally ($PLANN) = real-run plan tally ($REALPLAN) = repos checked private ($REALN2)" bash -c "[ $PLANN -ge 2 ] && [ $PLANN -eq $REALPLAN ] && [ $PLANN -eq $REALN2 ]"
check "no stale 'host check-key' note when there is no registry; the summary names /reload-plugins" bash -c "! printf '%s\n' \"\$1\" | grep -q 'when a registry is configured' && printf '%s\n' \"\$1\" | grep -q '/reload-plugins'" _ "$OUT"
check "the docs: step 0 asks to keep the password manager unlocked, in both app prompts" bash -c "[ \$(grep -ci 'keep your password manager unlocked and in view' '$ROOT/docs/bootstrap.md') -ge 2 ]"
check "the docs: the app-registration build uses bootstrap's own layout" bash -c "sed -n '/## Register the GitHub Apps/,/## Usage/p' '$ROOT/docs/bootstrap.md' | grep -q '.local/lib/claude-memsync/'"

# ============================ keep-out (was: client) ===========================
echo "--- keep-out flags: new names, old names, wording"
newhome ko0
set +e; OUTNONE="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" "$BASH" "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --org-token-file "$BASE/orgtoken" "${REQ[@]}" --host testhost --role homelab --dry-run </dev/null 2>&1)"; NRC=$?; set -e
check "no keep-out flags: exit 0 and exactly the calm note" bash -c "[ $NRC -eq 0 ] && printf '%s\n' \"\$1\" | grep -qx 'keep-out lists: none (routing alone decides what syncs)'" _ "$OUTNONE"
check "no keep-out flags: nothing reads as a warning or an error" bash -c "! printf '%s\n' \"\$1\" | grep -E 'keep-out|client owners' | grep -qE 'WARNING|ERROR|!!!'" _ "$OUTNONE"
HELPOUT="$("$BASH" "$ROOT/scripts/bootstrap.sh" --help 2>&1 || true)"
check "usage text names --keep-out-owner and --keep-out-term, not client owners" bash -c "printf '%s\n' \"\$1\" | grep -q -- '--keep-out-owner' && printf '%s\n' \"\$1\" | grep -q -- '--keep-out-term' && ! printf '%s\n' \"\$1\" | grep -qi 'client owner'" _ "$HELPOUT"
check "the script says keep-out, not client, except for the mem-client-* repo kind" bash -c "! grep -i client '$ROOT/scripts/bootstrap.sh' | grep -viE 'mem-client|coordination'"
for how in old new; do
  newhome "ko-$how"
  if [ "$how" = old ]; then KOF=(--deny-owner Some-Owner --deny-term 'a.b' --deny-term other); else KOF=(--keep-out-owner Some-Owner --keep-out-term 'a.b' --keep-out-term other); fi
  runboot --host testhost --role homelab --yes "${KOF[@]}"
  sed "s#$H#HOME#g; s#ko-$how#ko#g" "$XDG_CONFIG_HOME/claude-memsync/routes.json" >"$BASE/ko-$how.routes" 2>/dev/null || : >"$BASE/ko-$how.routes.missing"
  for k in personal infra; do cp "$H/.config/claude-memsync/denylist-$k.txt" "$BASE/ko-$how.deny-$k" 2>/dev/null || :; done
done
check "--keep-out-owner/-term and --deny-owner/-term give an identical routes.json" bash -c "[ -s '$BASE/ko-old.routes' ] && cmp -s '$BASE/ko-old.routes' '$BASE/ko-new.routes'"
check "... and identical denylist files (terms only, regex-escaped)" bash -c "cmp -s '$BASE/ko-old.deny-personal' '$BASE/ko-new.deny-personal' && cmp -s '$BASE/ko-old.deny-infra' '$BASE/ko-new.deny-infra' && grep -qxF 'a\\.b' '$BASE/ko-new.deny-personal' && grep -qx other '$BASE/ko-new.deny-personal' && ! grep -qi some-owner '$BASE/ko-new.deny-personal'"
newhome ko-pd
mkdir -p "$H/code"
mkgit "$H/code/keepme" "git@github.com:example-org/keepme.git"
mkgit "$H/code/byowner" "git@github.com:Some-Owner/byowner.git"
mkgit "$H/code/byterm" "git@github.com:example-org/has-secretword-inside.git"
runboot --host testmac --role personal-dev --workspace "$H/code" --all-projects --dry-run --keep-out-owner some-owner --keep-out-term SecretWord
check "keep-out owner (any case) and term (substring, any case) skip a checkout; others are kept" bash -c "printf '%s\n' \"\$1\" | grep -q 'byowner.*REFUSED (keep-out)' && printf '%s\n' \"\$1\" | grep -q 'byterm.*REFUSED (keep-out)' && printf '%s\n' \"\$1\" | grep -q 'mem-project-keepme'" _ "$OUT"


# ============================ --prebuilt-dir ====================================
echo "--- --prebuilt-dir: install given binaries, no clone, no build, no Go"
PB="$BASE/prebuilt"; rm -rf "$PB"; mkdir -p "$PB/real" "$PB/wrap" "$PB/onlyone" "$PB/noexec" "$PB/dev"
cp "$REAL/claude-memsync" "$REAL/claude-memmerge" "$PB/real/"
cp "$STUBS/memsync-wrap" "$PB/wrap/claude-memsync"; cp "$REAL/claude-memmerge" "$PB/wrap/"
cp "$REAL/claude-memsync" "$PB/onlyone/"
cp "$REAL/claude-memsync" "$REAL/claude-memmerge" "$PB/noexec/"; chmod -x "$PB/noexec/claude-memmerge"
printf '#!/bin/sh\necho "claude-memsync dev+0123456789ab"\n' >"$PB/dev/claude-memsync"; cp "$REAL/claude-memmerge" "$PB/dev/"; chmod +x "$PB/dev/claude-memsync"
PBVER="$("$REAL/claude-memsync" version | sed 's/^claude-memsync //')"
PBSHORT="$(printf '%s' "$PBVER" | sed -nE 's/.*[-+]([0-9a-f]{12})(\+dirty|-dirty)?$/\1/p')"
BSHA=""; [ -z "$PBSHORT" ] || BSHA="$(git -C "$ROOT" rev-parse --verify -q "$PBSHORT^{commit}" || true)"
if [ -z "$BSHA" ]; then
  pending "prebuilt: the test binary's version ($PBVER) carries no commit of this tree"
else
  newhome pb1
  BOOT_PATH="$(minipath go)" runboot --host testhost --role homelab --dry-run --sha "$BSHA" --prebuilt-dir "$PB/real"
  check "prebuilt dry run without Go on PATH exits 0" [ "$RC" -eq 0 ]
  check "prebuilt dry run says it installs from the dir, to the sha dir, and clones nothing" bash -c "printf '%s\n' \"\$1\" | grep -q 'Install prebuilt binaries from $PB/real' && printf '%s\n' \"\$1\" | grep -q '.local/lib/claude-memsync/$BSHA' && ! printf '%s\n' \"\$1\" | grep -q 'git clone'" _ "$OUT"
  check "prebuilt dry run changes nothing" bash -c "[ -z \"\$(find '$H' -mindepth 1 -not -name .gitconfig | head -1)\" ] && ! grep -qE 'repo (create|deploy-key)' '$STUB_DIR/gh.log'"
  newhome pb2
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  [ "$RC" -eq 0 ] || echo "$OUT" | tail -8
  check "prebuilt full run exits 0" [ "$RC" -eq 0 ]
  LIBD="$H/.local/lib/claude-memsync/$BSHA"
  check "prebuilt: both binaries installed in the sha dir, executable" bash -c "[ -x '$LIBD/claude-memsync' ] && [ -x '$LIBD/claude-memmerge' ] && cmp -s '$PB/wrap/claude-memmerge' '$LIBD/claude-memmerge'"
  check "prebuilt: ~/.local/bin links point into that dir" bash -c "[ \"\$(readlink '$H/.local/bin/claude-memsync')\" = '$LIBD/claude-memsync' ] && [ \"\$(readlink '$H/.local/bin/claude-memmerge')\" = '$LIBD/claude-memmerge' ]"
  check "prebuilt: no clone, no go build" bash -c "[ ! -e '$H/.local/src' ] && [ ! -e '$STUB_DIR/go.log' ]"
  check "prebuilt: no clone means no plugin step, and the next-step note says so" bash -c "! grep -qsE 'plugin (marketplace|install)' '$STUB_DIR/claude.log' && printf '%s\n' \"\$1\" | grep -q 'plugin step skipped'" _ "$OUT"
  # --- the lib tree under umask 002 (Ubuntu, Fedora) and tampering ---------
  m_()  { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
  ino_() { stat -c %i "$1" 2>/dev/null || stat -f %i "$1"; }
  # fresh home: what bootstrap creates comes out 0755
  newhome pbum
  OLDUMASK="$(umask)"; umask 002
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  umask "$OLDUMASK"
  LIBU="$H/.local/lib/claude-memsync"
  check "umask 002, fresh home: the run exits 0" [ "$RC" -eq 0 ]
  check "umask 002, fresh home: the levels bootstrap created and the binaries are 0755" bash -c "[ \"\$(stat -c %a '$H/.local/lib' 2>/dev/null || stat -f %Lp '$H/.local/lib')\" = 755 ] && [ \"\$(stat -c %a '$LIBU/$BSHA' 2>/dev/null || stat -f %Lp '$LIBU/$BSHA')\" = 755 ] && [ \"\$(stat -c %a '$LIBU/$BSHA/claude-memsync' 2>/dev/null || stat -f %Lp '$LIBU/$BSHA/claude-memsync')\" = 755 ]"
  # an earlier run left a 0775 tree with identical binaries: they are rewritten fresh, never chmod-blessed
  newhome pbum2
  umask 002
  mkdir -p "$H/.local/lib/claude-memsync/$BSHA"
  cp "$PB/wrap/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; cp "$PB/wrap/claude-memmerge" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  chmod 775 "$H/.local/lib/claude-memsync/$BSHA/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  chmod 755 "$H/.local" "$H/.local/lib"   # the user's own layout is fine
  LIBU="$H/.local/lib/claude-memsync"; INO0="$(ino_ "$LIBU/$BSHA/claude-memsync")"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  umask "$OLDUMASK"
  check "0775 tree: the run exits 0" [ "$RC" -eq 0 ]
  check "0775 tree: the binary is a fresh file (new inode), mode 0755, not chmod-blessed" bash -c "[ '$(ino_ "$LIBU/$BSHA/claude-memsync")' != '$INO0' ] && [ '$(m_ "$LIBU/$BSHA/claude-memsync")' = 755 ] && [ '$(m_ "$LIBU/$BSHA/claude-memmerge")' = 755 ]"
  check "0775 tree: the memsync dirs lost group/world write" bash -c "[ '$(m_ "$LIBU")' = 755 ] && [ '$(m_ "$LIBU/$BSHA")' = 755 ]"
  # a tampered binary in a 0775 tree is refused, never blessed
  newhome pbum3
  umask 002
  mkdir -p "$H/.local/lib/claude-memsync/$BSHA"
  cp "$PB/wrap/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; cp "$PB/wrap/claude-memmerge" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  printf '# tampered\n' >>"$H/.local/lib/claude-memsync/$BSHA/claude-memsync"
  chmod 775 "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; chmod 755 "$H/.local" "$H/.local/lib"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  umask "$OLDUMASK"
  check "tampered binary in a 0775 tree: refused, still tampered and not chmodded" bash -c "[ $RC -ne 0 ] && grep -q tampered '$H/.local/lib/claude-memsync/$BSHA/claude-memsync' && [ '$(m_ "$H/.local/lib/claude-memsync/$BSHA/claude-memsync")' = 775 ]"
  # tight modes (0755), tampered content, prebuilt: the cmp against the archive refuses it
  newhome pbum6
  mkdir -p "$H/.local/lib/claude-memsync/$BSHA"
  cp "$PB/wrap/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; cp "$PB/wrap/claude-memmerge" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  printf '# tampered\n' >>"$H/.local/lib/claude-memsync/$BSHA/claude-memsync"
  chmod 755 "$H/.local/lib/claude-memsync/$BSHA/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "prebuilt, tight modes, tampered binary: refused by the cmp, still tampered" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'differs from' && grep -q tampered '$H/.local/lib/claude-memsync/$BSHA/claude-memsync'" _ "$OUT"
  # >>> umask-rerun
  # a prebuilt run under umask 002 and then a re-run (the normal upgrade path) both succeed:
  # nothing bootstrap itself creates (the state dir included) is group-writable
  m_()  { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
  OLDUMASK="$(umask)"
  newhome pbrr
  umask 002
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"; RC1=$RC; OUT1="$OUT"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  umask "$OLDUMASK"
  check "umask 002, prebuilt: the first run succeeds" [ "$RC1" -eq 0 ]
  check "umask 002, prebuilt: the re-run succeeds (bootstrap's own dirs are not group-writable)" bash -c "[ $RC -eq 0 ] || { printf '%s\n' \"\$1\" | tail -3; exit 1; }" _ "$OUT"
  check "umask 002, prebuilt: ~/.local/state is 0755" bash -c "[ '$(m_ "$H/.local/state")' = 755 ]"
  # a symlinked \$LIB, and separately a symlinked parent of \$LIB, are refused with nothing written
  newhome pbsl2
  mkdir -p "$H/.local/lib/claude-memsync" "$H/elsewhere"
  ln -s "$H/elsewhere" "$H/.local/lib/claude-memsync/$BSHA"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "a symlinked lib dir (\$LIB) is refused and nothing is written through it" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'not a plain directory' && [ -z \"\$(ls -A '$H/elsewhere')\" ] && [ ! -e '$H/.local/bin' ]" _ "$OUT"
  newhome pbsl3
  mkdir -p "$H/.local/lib" "$H/elsewhere2"
  ln -s "$H/elsewhere2" "$H/.local/lib/claude-memsync"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "a symlinked parent of the lib dir is refused and nothing is written through it" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'not a plain directory' && [ -z \"\$(ls -A '$H/elsewhere2')\" ] && [ ! -e '$H/.local/bin' ]" _ "$OUT"
  # <<< umask-rerun
  # a symlinked binary is refused before any chmod
  newhome pbum4
  mkdir -p "$H/.local/lib/claude-memsync/$BSHA"; cp "$PB/wrap/claude-memsync" "$H/victim"
  ln -s "$H/victim" "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; cp "$PB/wrap/claude-memmerge" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  chmod 600 "$H/victim"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "symlinked binary: refused, the link and its target are untouched" bash -c "[ $RC -ne 0 ] && [ -L '$H/.local/lib/claude-memsync/$BSHA/claude-memsync' ] && [ '$(m_ "$H/victim")' = 600 ]"
  # a group-writable ~/.local is a hard stop: nothing is kept, run or changed
  newhome pbum5
  umask 002
  mkdir -p "$H/.local/lib/claude-memsync/$BSHA"
  cp "$PB/wrap/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; cp "$PB/wrap/claude-memmerge" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
  chmod 755 "$H/.local/lib/claude-memsync/$BSHA/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge" "$H/.local/lib/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA"
  INO5="$(ino_ "$H/.local/lib/claude-memsync/$BSHA/claude-memsync")"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  umask "$OLDUMASK"
  check "group-writable ~/.local: bootstrap dies with the chmod-and-re-run advice" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -qF '$H/.local is group- or world-writable; run: chmod go-w $H/.local, then re-run bootstrap (the tree will be reinstalled)'" _ "$OUT"
  check "group-writable ~/.local: nothing changed (mode, binary, no links)" bash -c "[ '$(m_ "$H/.local")' = 775 ] && [ '$(ino_ "$H/.local/lib/claude-memsync/$BSHA/claude-memsync")' = '$INO5' ] && [ ! -e '$H/.local/bin' ]"
  # a foreign-owned lib dir or binary is refused (a stat shim reports another uid)
  SHIM="$BASE/statshim"; mkdir -p "$SHIM"
  REALSTAT="$(command -v stat)"
  printf '%s\n' '#!/bin/sh' 'for a; do last="$a"; done' 'case "$*" in *%u*) [ "$last" = "${STAT_FOREIGN:-}" ] && { echo 4242; exit 0; } ;; esac' "exec $REALSTAT \"\$@\"" >"$SHIM/stat"; chmod +x "$SHIM/stat"
  for what in dir binary; do
    newhome "pbfo-$what"
    mkdir -p "$H/.local/lib/claude-memsync/$BSHA"
    cp "$PB/wrap/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memsync"; cp "$PB/wrap/claude-memmerge" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
    chmod 755 "$H/.local/lib/claude-memsync/$BSHA/claude-memsync" "$H/.local/lib/claude-memsync/$BSHA/claude-memmerge"
    FO="$H/.local/lib/claude-memsync/$BSHA"; [ "$what" = dir ] || FO="$FO/claude-memsync"
    INOF="$(ino_ "$H/.local/lib/claude-memsync/$BSHA/claude-memsync")"
    STAT_FOREIGN="$FO" BOOT_PATH="$SHIM:$STUBS:$PATH" runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
    check "foreign-owned $what: refused naming the uid, and nothing is replaced" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'is owned by uid 4242' && [ '$(ino_ "$H/.local/lib/claude-memsync/$BSHA/claude-memsync")' = '$INOF' ] && [ ! -e '$H/.local/bin' ]" _ "$OUT"
  done
  # home_guard: $HOME owner, a symlinked ~/.local, and a group-writable bin dir
  newhome pbfh
  STAT_FOREIGN="$H" BOOT_PATH="$SHIM:$STUBS:$PATH" runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "foreign-owned \$HOME: refused naming the uid, nothing created" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -qF '$H is owned by uid 4242' && [ ! -e '$H/.local' ]" _ "$OUT"
  newhome pbsl
  mkdir -p "$H/real-local"; chmod 775 "$H/real-local"; ln -s "$H/real-local" "$H/.local"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "a .local symlinked to a group-writable dir: refused, nothing created inside it" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -qF '$H/.local is group- or world-writable' && [ -z \"\$(ls -A '$H/real-local')\" ]" _ "$OUT"
  newhome pbsp
  mkdir -p "$H/area/real"; chmod 755 "$H/area/real"; chmod 775 "$H/area"; ln -s "$H/area/real" "$H/.local"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "a .local symlinked into a dir whose PARENT is group-writable: refused, nothing created" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'group- or world-writable' && [ -z \"\$(ls -A '$H/area/real')\" ]" _ "$OUT"
  newhome pbbin
  mkdir -p "$H/.local/bin"; chmod 755 "$H/.local"; chmod 775 "$H/.local/bin"
  runboot --host testhost --role homelab --yes --sha "$BSHA" --prebuilt-dir "$PB/wrap"
  check "group-writable ~/.local/bin: refused before anything is installed" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -qF '$H/.local/bin is group- or world-writable' && [ ! -e '$H/.local/lib' ]" _ "$OUT"
  # created under umask 002: the clone's parent, the state dir and the bin dir are 0755
  newhome srcu
  umask 002
  runboot --host testhost --role homelab --yes
  umask "$OLDUMASK"
  check "umask 002, source build: ~/.local/src, ~/.local/state/claude-memsync and ~/.local/bin are created 0755" bash -c "[ '$(m_ "$H/.local/src")' = 755 ] && [ '$(m_ "$H/.local/state/claude-memsync")' = 755 ] && [ '$(m_ "$H/.local/bin")' = 755 ] && [ '$(m_ "$H/.local/src/claude-utils-$SHA")' = 755 ]"
  # the source build runs in a throwaway archive dir, never in the clone
  newhome srcb
  GOFLAGS=-tags=evil GOWORK=/evil/go.work runboot --host testhost --role homelab --yes
  check "source build: go ran in a private build dir under ~/.local/state, from git archive, never in the clone, and that dir is gone" bash -c "[ -s '$STUB_DIR/go.cwd' ] && ! grep -qF '$H/.local/src' '$STUB_DIR/go.cwd' && ! grep -qv '^$H/.local/state/claude-memsync/build\\.' '$STUB_DIR/go.cwd' && while read -r d; do [ ! -e \"\$d\" ] || exit 1; done <'$STUB_DIR/go.cwd'"
  check "source build: a hostile GOFLAGS and GOWORK in the environment never reach go (GOWORK=off, GOFLAGS=-mod=readonly, GOTOOLCHAIN=local)" bash -c "[ -s '$STUB_DIR/go.env' ] && ! grep -qv '^GOWORK=off GOFLAGS=-mod=readonly GOTOOLCHAIN=local\$' '$STUB_DIR/go.env'"
  # a failing second build leaves no .new file behind (and a retry succeeds)
  newhome srcb2
  STUB_GO_FAIL_MERGE=1 runboot --host testhost --role homelab --yes
  check "failing second build: the run fails and no .new temp file is left in the lib dir" bash -c "[ $RC -ne 0 ] && [ -z \"\$(find '$H/.local/lib/claude-memsync' -name '*.new*' 2>/dev/null)\" ]"
  runboot --host testhost --role homelab --yes
  check "failing second build: the retry succeeds and leaves no .new files" bash -c "[ $RC -eq 0 ] && [ -z \"\$(find '$H/.local/lib/claude-memsync' -name '*.new*' 2>/dev/null)\" ]"
  # modes already tight, content tampered: a re-run verifies by content and replaces it
  LB="$H/.local/lib/claude-memsync/$SHA"
  cp "$LB/claude-memsync" "$H/good-memsync"
  printf '# tampered\n' >>"$LB/claude-memsync"
  runboot --host testhost --role homelab --yes
  check "source build, tight modes, tampered binary: replaced by the verified build, and the output says so" bash -c "[ $RC -eq 0 ] && cmp -s '$H/good-memsync' '$LB/claude-memsync' && [ '$(m_ "$LB/claude-memsync")' = 755 ] && printf '%s\n' \"\$1\" | grep -qi 'replac'" _ "$OUT"
  check "source build: the verified commit is stamped as the version's commit field" bash -c "grep -qF 'internal/version.Commit=$SHA' '$STUB_DIR/go.log'"
  # a planted refs/replace in the clone does not change what is built
  newhome srcr
  mkdir -p "$H/.local/src"
  git clone -q "$BASE/utils.git" "$H/.local/src/claude-utils-$SHA" && git -C "$H/.local/src/claude-utils-$SHA" checkout -q "$SHA"
  git -C "$H/.local/src/claude-utils-$SHA" replace -f "$(git -C "$H/.local/src/claude-utils-$SHA" rev-parse "$SHA:go.mod")" "$(git -C "$H/.local/src/claude-utils-$SHA" rev-parse "$SHA:README.md")"
  runboot --host testhost --role homelab --yes
  check "a planted git replace does not change the built content (go.mod is the commit's own)" bash -c "[ -s '$STUB_DIR/go.src' ] && [ \"\$(sort -u '$STUB_DIR/go.src')\" = \"\$(git -C '$ROOT' show '$SHA:go.mod' | cksum)\" ]"
  check "source build: the version is stamped with the commit (the archive has no .git)" bash -c "grep -q 'internal/version.Override=dev+' '$STUB_DIR/go.log'"
  newhome pb3
  NO_SHA=1 BOOT_PATH="$(minipath go)" runboot --host testhost --role homelab --dry-run --prebuilt-dir "$PB/real"
  check "prebuilt without --sha: a release-shaped version is the dir name; no git checkout needed" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -qF '.local/lib/claude-memsync/$PBVER'" _ "$OUT"
  newhome pb4
  runboot --host testhost --role homelab --yes --sha aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --prebuilt-dir "$PB/real"
  check "prebuilt: a version that does not match --sha is refused, nothing installed" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'does not match --sha' && [ ! -e '$H/.local/lib' ] && [ ! -s '$STUB_DIR/gh.log' ]" _ "$OUT"
fi
# gw_p reads any mode, short ones too (a mode like 55 is 055)
GWP="$(sed -n '/^gw_p() {/,/^}/p' "$ROOT/scripts/bootstrap.sh")"
for pair in 55:1 5:1 775:0 757:0 755:1 2:0 20:0 0:1; do
  check "gw_p: mode ${pair%%:*} gives status ${pair##*:} and no error" bash -c "$GWP
stat() { echo ${pair%%:*}; }
out=\$(gw_p x 2>&1); rc=\$?; [ -z \"\$out\" ] && [ \$rc -eq ${pair##*:} ]"
done
newhome pb5
runboot --host testhost --role homelab --yes --prebuilt-dir "$PB/onlyone"
check "prebuilt: a missing claude-memmerge is refused" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'claude-memmerge is missing or not executable'" _ "$OUT"
newhome pb6
runboot --host testhost --role homelab --yes --prebuilt-dir "$PB/noexec"
check "prebuilt: a non-executable binary is refused" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'claude-memmerge is missing or not executable'" _ "$OUT"
newhome pb7
NO_SHA=1 runboot --host testhost --role homelab --yes --prebuilt-dir "$PB/dev"
check "prebuilt without --sha: a dev build is refused (not a release version)" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'not a release version'" _ "$OUT"
newhome pb8
runboot --host testhost --role homelab --yes --prebuilt-dir "$PB/does-not-exist"
check "prebuilt: a directory that does not exist is refused" bash -c "[ $RC -eq 2 ] && printf '%s\n' \"\$1\" | grep -q 'is not a directory'" _ "$OUT"

# ============== the paste prompts in docs/bootstrap.md, as written =============
# Each prompt is taken from the doc (<!-- prompt: id --> then its ```text
# fence): the INPUTS names get test values, the ALREADY SET lines run as written,
# and the boot() function plus its "boot --dry-run" / "boot --yes" lines run as a
# real shell snippet with `set -u`, with the prompt's own step 1 (the clone) done
# by hand. A flag the script does not know fails the run (exit 2); an input the
# steps do not use, or a name the steps use but INPUTS does not list, fails a
# check below. The doc and this test cannot drift apart.
ssh-keygen -q -t rsa -b 2048 -m PEM -N '' -f "$BASE/check" && mv "$BASE/check" "$BASE/check.pem" && chmod 600 "$BASE/check.pem"
ADMIN_MARK="$(sed -n 2p "$BASE/app.pem")"
docprompt() { # id: the lines of that prompt's fenced block
  awk -v id="$1" '$0 == "<!-- prompt: " id " -->" {f=1; next} f==1 && /^```text/ {f=2; next} f==2 && /^```/ {exit} f==2 {print}' "$ROOT/docs/bootstrap.md"
}
docsec() { # id start-regex end-regex: the "NAME = value" bullets of a section
  docprompt "$1" | awk -v s="$2" -v e="$3" '$0 ~ s {f=1; next} $0 ~ e {f=0} f && /^- [A-Z_]+ = / {sub(/^- /, ""); print}'
}
docfunc() { docprompt "$1" | awk '/^boot\(\) \{/ {f=1} f {print} f && /^\}/ {exit}'; }
docsteps() { docprompt "$1" | awk '/^STEPS/ {f=1} f'; }
docvalue() { # input name -> test value (the keep-out and workspace lists come from DOC_OWNERS, DOC_TERMS, DOC_WS)
  case "$1" in
    COMMIT) printf '%s' "$SHA" ;; HOST_LABEL) printf testhost ;; ORG) printf '%s' "$ORG" ;; RECOVERY) printf '%s' "$PQREC" ;;
    GITHUB_USER) printf example-user ;; WORKSPACES) printf '%s' "${DOC_WS:-}" ;;
    PROJECTS) printf '%s' "${DOC_PROJECTS:-}" ;; SKIP_PROJECTS) printf '%s' "${DOC_SKIP:-}" ;;
    KEEP_OUT_OWNERS) printf '%s' "${DOC_OWNERS:-}" ;; KEEP_OUT_TERMS) printf '%s' "${DOC_TERMS:-}" ;;
    ADMIN_APP_ID) printf 12345 ;; ADMIN_KEY_CMD) printf 'cat %s' "$BASE/app.pem" ;;
    CHECK_APP_ID) printf 54321 ;; CHECK_KEY_FILE) printf '%s' "$H/.config/claude-memsync/memsync-check.pem" ;;
    TOKEN_FILE) printf '%s' "${TF:-/nonexistent-token}" ;; TAG) printf v0.0.0-doc ;; PLATFORM) printf linux-amd64 ;;
    *) printf 'NO-TEST-VALUE-FOR-%s' "$1" ;;
  esac
}
docsnippet() { # id mode(dry|real): the prompt as a shell snippet
  local line n
  printf 'set -u\n'
  while IFS= read -r line; do
    n="${line%% = *}"
    if [ -n "${DOC_LITERAL:-}" ] && case "$n" in KEEP_OUT_*|WORKSPACES|PROJECTS|SKIP_PROJECTS) true ;; *) false ;; esac; then printf '%s=%s\n' "$n" "${line#* = }"   # the doc's own default
    else printf '%s=%q\n' "$n" "$(docvalue "$n")"; fi
  done < <(docsec "$1" '^INPUTS' '^ALREADY SET')
  while IFS= read -r line; do printf '%s=%s\n' "${line%% = *}" "${line#* = }"; done < <(docsec "$1" '^ALREADY SET' '^STEPS')
  docfunc "$1"
  if [ "$2" = dry ]; then docprompt "$1" | grep -x 'boot --dry-run'; else docprompt "$1" | grep -x 'boot --yes'; fi
}
doc_unused() { # id: every INPUTS name is used (as $NAME or ${NAME}) in the steps or in an ALREADY SET derivation
  local n text
  text="$( { docsec "$1" '^ALREADY SET' '^STEPS'; docsteps "$1"; } )"   # a variable, not a pipe: grep -q under pipefail can SIGPIPE its writer
  for n in $(docsec "$1" '^INPUTS' '^ALREADY SET' | sed 's/ = .*//'); do
    grep -qE "\\\$\{?$n([^A-Za-z0-9_]|\$)" <<<"$text" || { echo "unused input $n"; return 1; }
  done
}
doc_undefined() { # id: every $NAME in the steps is defined by INPUTS or ALREADY SET
  local def n used
  def="$( { docsec "$1" '^INPUTS' '^ALREADY SET'; docsec "$1" '^ALREADY SET' '^STEPS'; } | sed 's/ = .*//')"
  used="$(docsteps "$1" | grep -o '\$[A-Z][A-Z_]*' | tr -d '$' | sort -u)"
  for n in $used; do
    grep -qx "$n" <<<"$def" || { echo "undefined $n"; return 1; }
  done
}
DOC_IDS=(homelab-app personal-dev-app homelab-tokenfile crewkit)
docnum() { case "$1" in 1) echo "homelab-app dry" ;; 2) echo "homelab-app real" ;; 3) echo "personal-dev-app dry" ;; 4) echo "personal-dev-app real" ;; esac; }
rundoc() { # n | "id mode": run that prompt in the fake HOME; sets RC and OUT
  local spec snip
  case "$1" in [0-9]) spec="$(docnum "$1")" ;; *) spec="$1" ;; esac
  # shellcheck disable=SC2086
  snip="$(docsnippet $spec || true)"
  [ -n "$snip" ] && printf '%s\n' "$snip" | grep -q '^boot --' || { RC=99; OUT="prompt $spec not found in docs/bootstrap.md"; return; }
  set +e
  OUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" GIT_CONFIG_NOSYSTEM=1 \
    BOOTSTRAP_APP_API_BASE="http://127.0.0.1:$APIPORT" CLAUDE_UTILS_URL="https://example.invalid/claude-utils.git" \
    bash -c "$snip" </dev/null 2>&1)"
  RC=$?
  set -e
}
prompt_setup() { # step 1 of the prompt (the clone) and the host's own check key
  mkdir -p "$H/.local/src" "$H/.config/claude-memsync"
  git clone -q "$BASE/utils.git" "$H/.local/src/claude-utils-$SHA" && git -C "$H/.local/src/claude-utils-$SHA" checkout -q "$SHA"
  cp "$BASE/check.pem" "$H/.config/claude-memsync/memsync-check.pem"; chmod 600 "$H/.config/claude-memsync/memsync-check.pem"
}

echo "--- paste prompts: structure, and the doc against the script's flags"
for id in "${DOC_IDS[@]}"; do
  check "$id: prompt found, with INPUTS, ALREADY SET, STEPS and a boot() function" bash -c "[ -n \"\$1\" ] && printf '%s\n' \"\$2\" | grep -q '^boot() {'" _ "$(docsec "$id" '^INPUTS' '^ALREADY SET')" "$(docfunc "$id")"
  check "$id: the real run line is 'boot --yes' and the dry run line is 'boot --dry-run'" bash -c "printf '%s\n' \"\$1\" | grep -qx 'boot --dry-run' && printf '%s\n' \"\$1\" | grep -qx 'boot --yes'" _ "$(docprompt "$id")"
  check "$id: every input is used by the steps" doc_unused "$id"
  check "$id: the steps use only names that INPUTS or ALREADY SET define" doc_undefined "$id"
  check "$id: every flag in boot() is one the script knows" bash -c "
    for f in \$(printf '%s\n' \"\$1\" | grep -o -- '--[a-z][a-z-]*' | sort -u); do grep -qE -- \"(^|[ |])\$f[ |)]\" '$ROOT/scripts/bootstrap.sh' || { echo \"unknown flag \$f\"; exit 1; }; done" _ "$(docfunc "$id")"
  check "$id: both keep-out lists default to empty and are marked optional" bash -c "printf '%s\n' \"\$1\" | grep -qx -- '- KEEP_OUT_OWNERS = \"\"' && printf '%s\n' \"\$1\" | grep -qx -- '- KEEP_OUT_TERMS = \"\"' && [ \$(printf '%s\n' \"\$1\" | grep -c '(optional; leave empty for none)') -ge 2 ]" _ "$(docprompt "$id")"
  check "$id: the recovery or other long value is not written inline twice" bash -c "[ \$(printf '%s\n' \"\$1\" | grep -c 'age1pq1') -le 1 ]" _ "$(docprompt "$id")"
done
check "the doc tells the reader to use bash, not zsh" grep -q 'bash, not zsh' "$ROOT/docs/bootstrap.md"
check "a flag the script does not know fails the run (the test would notice drift)" bash -c "
  s=\$(printf 'set -u\nboot() { bash \"$ROOT/scripts/bootstrap.sh\" --no-such-flag; }\nboot\n'); out=\$(bash -c \"\$s\" 2>&1); [ \$? -eq 2 ] && printf '%s' \"\$out\" | grep -q 'unknown argument'"

for P in "homelab-app:1:2:personal infra-homelab" "personal-dev-app:3:4:personal"; do
  IFS=: read -r ROLEN DRYN REALN KEYSN <<<"$P"
  echo "--- paste prompt: $ROLEN"
  newhome "doc-$ROLEN"
  prompt_setup
  rundoc "$DRYN"
  [ "$RC" -eq 0 ] || echo "$OUT" | tail -20
  check "$ROLEN prompt: dry run succeeds and shows the plan" bash -c "[ $RC -eq 0 ] && printf '%s' \"\$1\" | grep -q '== Plan' && printf '%s' \"\$1\" | grep -q 'would add the app entry memsync-admin' && printf '%s' \"\$1\" | grep -q 'githubApp=memsync-check'" _ "$OUT"
  check "$ROLEN prompt: empty keep-out lists give the calm note" bash -c "printf '%s\n' \"\$1\" | grep -qx 'keep-out lists: none (routing alone decides what syncs)'" _ "$OUT"
  check "$ROLEN prompt: dry run changes nothing" bash -c "[ ! -e '$H/.config/claude-memsync/apps.json' ] && [ ! -e '$H/.ssh' ] && ! grep -qE 'repo (create|deploy-key)' '$STUB_DIR/gh.log' && [ ! -e '$H/.local/bin/claude-memsync' ]"
  rundoc "$REALN"
  [ "$RC" -eq 0 ] || echo "$OUT" | tail -30
  check "$ROLEN prompt: real run succeeds" [ "$RC" -eq 0 ]
  check "$ROLEN prompt: admin entry gone, check entry kept (key file, fingerprint, no key command), apps.json 0600" jsonok '
import json,sys
a=json.load(open(sys.argv[1]))
assert [x["name"] for x in a]==["memsync-check"], a
e=a[0]
assert e["appId"]=="54321" and e["org"]=="example-org" and e["keyFile"].endswith("/memsync-check.pem") and "keyCmd" not in e
assert e["keyFingerprint"].startswith("SHA256:") and e["apiBase"].startswith("http://127.0.0.1:")' "$H/.config/claude-memsync/apps.json"
  check "$ROLEN prompt: apps.json mode 0600" mode "$H/.config/claude-memsync/apps.json" 600
  check "$ROLEN prompt: recorded fingerprint is the check key's" bash -c "[ \"\$(python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1]))[0][\"keyFingerprint\"])' '$H/.config/claude-memsync/apps.json')\" = \"\$('$REAL/claude-memsync' app key-fingerprint --key-file '$BASE/check.pem')\" ]"
  for k in $KEYSN; do
    check "$ROLEN prompt: $k config re-checks through the check app, no PAT file or token command" jsonok '
import json,sys
d=json.load(open(sys.argv[1]))
assert d["githubApp"]=="memsync-check" and d["recheckTokenCmd"] is False
assert not any(x in d for x in ("githubTokenFile","githubTokenCmd"))' "$H/.claudesync.d/$k/config.json"
  done
  check "$ROLEN prompt: the admin app minted the org token once for the run (key command once), and doctor got it as a token file" bash -c "[ \$(grep -c 'memsync app-token --app memsync-admin' '$STUB_DIR/memsync.log') -eq 1 ] && grep -qE 'doctor --org example-org --token-file [^ ]*/org-token' '$STUB_DIR/memsync.log'"
  check "$ROLEN prompt: every org call used the org token" bash -c "grep -qE '^(repo|api repos)' '$STUB_DIR/gh.who' && ! grep -E '^(repo|api repos)' '$STUB_DIR/gh.who' | grep -v '|org'"
  check "$ROLEN prompt: admin key and org token nowhere on disk, in logs or output" bash -c "! grep -rIlF -- '$ADMIN_MARK' '$H' '$STUB_DIR/memsync.log' '$STUB_DIR/gh.log' && ! printf '%s' \"\$1\" | grep -qF -- '$ADMIN_MARK' && ! grep -rIl -- '$ORGTOK' '$H' '$STUB_DIR/memsync.log' && ! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK' && ! printf '%s' \"\$1\" | grep -q 'BEGIN '" _ "$OUT"
  check "$ROLEN prompt: no daemon-read config names the admin app" bash -c "! grep -rIl 'memsync-admin' '$H/.claudesync.d'"
done

echo "--- paste prompt: the two-item keep-out lists expand into repeated flags"
newhome doc-ko
prompt_setup
DOC_OWNERS="Acme-Client other-owner" DOC_TERMS="acmeclient other.term" rundoc 4
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "two-item lists: the real run succeeds" [ "$RC" -eq 0 ]
DL="$H/.config/claude-memsync/denylist-personal.txt"
check "two-item lists: both terms are in the denylist (regex-escaped)" bash -c "grep -qx acmeclient '$DL' && grep -qxF 'other\\.term' '$DL'"
check "two-item lists: no keep-out owner is in the denylist" bash -c "! grep -qiE 'acme-client|other-owner' '$DL'"
check "two-item lists: no keep-out note about empty lists" bash -c "! printf '%s\n' \"\$1\" | grep -q 'keep-out lists: none'" _ "$OUT"
newhome doc-ws
prompt_setup
mkdir -p "$H/code"
DOC_WS="$H/code" DOC_LITERAL='' rundoc 3
check "WORKSPACES expands into --workspace (dry run, personal-dev)" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -q 'workspace $H/code -> mem-project-code-workspace'" _ "$OUT"
newhome doc-lit
prompt_setup
DOC_LITERAL=1 rundoc 2
check "the doc's own empty defaults (KEEP_OUT_OWNERS=\"\", KEEP_OUT_TERMS=\"\") run as written" bash -c "[ $RC -eq 0 ] || exit 1; printf '%s\n' \"\$1\" | grep -qx 'keep-out lists: none (routing alone decides what syncs)'" _ "$OUT"

echo "--- paste prompt: homelab with an org token file"
newhome doc-tf
prompt_setup
mktok; rundoc homelab-tokenfile\ dry
check "token-file prompt: dry run succeeds and keeps the token file for the real run" bash -c "[ $RC -eq 0 ] && [ -f '$TF' ]"
rundoc homelab-tokenfile\ real
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "token-file prompt: real run succeeds, the file is gone" bash -c "[ $RC -eq 0 ] && [ ! -e '$TF' ]"
check "token-file prompt: org calls used the token, and it is nowhere in the output or on disk" bash -c "grep -qE '^(repo|api repos)' '$STUB_DIR/gh.who' && ! grep -E '^(repo|api repos)' '$STUB_DIR/gh.who' | grep -v '|org' && ! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK' && ! grep -rIlF -- '$ORGTOK' '$H'" _ "$OUT"
check "token-file prompt: init and doctor were handed a token file (never the token)" has "$STUB_DIR/memsync.log" 'doctor --org example-org --token-file '
newhome doc-tf2
prompt_setup
rm -f "$H/.config/claude-memsync/memsync-check.pem"
mktok; rundoc homelab-tokenfile\ real
check "token-file prompt: without the check key it pauses (exit 3) and the token file is still deleted" bash -c "[ $RC -eq 3 ] && [ ! -e '$TF' ]"

echo "--- paste prompt: crewkit (release archive, --prebuilt-dir)"
newhome doc-ck
prompt_setup
CKX="$(bash -c "set -u; HOME='$H'; TAG=v0.0.0-doc; PLATFORM=linux-amd64; $(docsec crewkit '^ALREADY SET' '^STEPS' | sed 's/ = /=/'); printf '%s' \"\$X\"")"
mkdir -p "$CKX/scripts"; cp "$ROOT/scripts/bootstrap.sh" "$CKX/scripts/"; cp "$PB/wrap/claude-memsync" "$PB/wrap/claude-memmerge" "$CKX/"
rm -rf "$H/.local/src/claude-utils-$SHA"
mktok; rundoc crewkit\ dry
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "crewkit prompt: dry run succeeds with no Go, no clone" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -q 'Install prebuilt binaries from'" _ "$OUT"
check "crewkit prompt: the dry run left the token file for the real run" [ -f "$TF" ]
rundoc crewkit\ real
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "crewkit prompt: real run succeeds and installs the extracted binaries into the version dir" bash -c "[ $RC -eq 0 ] && [ -x '$H/.local/bin/claude-memsync' ] && readlink '$H/.local/bin/claude-memsync' | grep -q '/lib/claude-memsync/v' && [ ! -e '$H/.local/src/claude-utils-$SHA' ]"
check "crewkit prompt: no go build, token file deleted" bash -c "[ ! -e '$STUB_DIR/go.log' ] && [ ! -e '$TF' ]"

# ============================ passing GitHub errors =============================
echo "--- a GitHub error that passes while a repo is looked up or made"
export BOOTSTRAP_RETRY_WAITS="0 0"
WRONG="GraphQL: Something went wrong while executing your query. This may be the result of a timeout, or it could be a GitHub bug."
creates() { grep -c 'repo create' "$STUB_DIR/gh.log" || true; }
homelab() { runboot --host testhost --role homelab --yes; }
newhome gp1
# GitHub sends this error without a word of a timeout too.
STUB_CREATE_ERR="GraphQL: Something went wrong while executing your query. Please include 0A1B:2C3D:4E5F when reporting this issue." homelab
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "a create that fails once with a passing error is made again, and the run completes" bash -c "[ $RC -eq 0 ] && [ $(creates) -eq 2 ]"
newhome gp2
STUB_CREATE_ERR="HTTP 502: Bad Gateway" STUB_CREATE_MADE=1 homelab
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "a create whose answer was lost is not made a second time: the repo is found and used" bash -c "[ $RC -eq 0 ] && [ $(creates) -eq 1 ]"
newhome gp3
STUB_CREATE_ERR="$WRONG" STUB_CREATE_N=9 homelab
check "a create that goes on failing is given up after the second time, before any key; the end says that a rerun is safe" bash -c "[ $RC -eq 1 ] && [ $(creates) -eq 2 ] && [ ! -e '$H/.ssh/mem-infra-homelab_ed25519' ] && grep -q 'Something went wrong' <<<\"\$1\" && grep -q 'safe to run the same command again' <<<\"\$1\"" _ "$OUT"
newhome gp4
STUB_CREATE_ERR="HTTP 403: secondary rate limit; the request timed out" homelab
check "a refusal is final, whatever else its text says: one create" bash -c "[ $RC -eq 1 ] && [ $(creates) -eq 1 ] && grep -q 'secondary rate limit' <<<\"\$1\"" _ "$OUT"
newhome gp5
STUB_LOOK_ERR="HTTP 503: Service Unavailable" homelab
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "a look that fails once with a passing error is made again, and the run completes" bash -c "[ $RC -eq 0 ] && [ $(creates) -eq 1 ]"
newhome gp6
STUB_LOOK_ERR="HTTP 502: Bad Gateway (request 14041)" STUB_LOOK_N=9 homelab
check "no answer to the look is never taken for a missing repo: nothing is made" bash -c "[ $RC -eq 1 ] && [ $(creates) -eq 0 ] && grep -q 'cannot look up' <<<\"\$1\"" _ "$OUT"
newhome gp7
# GitHub shows the new repo only after the second create, which it refuses because the name is taken.
STUB_CREATE_ERR="HTTP 502: Bad Gateway" STUB_CREATE_MADE=1 STUB_CREATE_N=9 STUB_CREATE_ERR2="GraphQL: Name already exists on this account (createRepository)" STUB_LOOK_ERR="gh: Not Found (HTTP 404)" STUB_LOOK_N=2 homelab
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "a repo that GitHub shows late is found after the second create, and the run completes" bash -c "[ $RC -eq 0 ] && [ $(grep -c 'mem-infra-homelab --private' "$STUB_DIR/gh.log") -eq 2 ] && grep -q 'the create had gone through' <<<\"\$1\"" _ "$OUT"
newhome gp8
STUB_CREATE_ERR='Post "https://api.github.com/graphql": EOF' STUB_CREATE_MADE=1 homelab
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "a connection closed before the answer to the create: the repo is found and used" bash -c "[ $RC -eq 0 ] && [ $(creates) -eq 1 ]"
newhome gp9
STUB_CREATE_ERR="HTTP 502: Bad Gateway" STUB_CREATE_N=9 STUB_CREATE_ERR2="GraphQL: Name already exists on this account (createRepository)" homelab
check "a create given up does not claim that the repo is not there, and ends with GitHub's last answer" bash -c "[ $RC -eq 1 ] && [ $(creates) -eq 2 ] && grep -q 'GitHub does not show it to this token: GraphQL: Name already exists' <<<\"\$1\"" _ "$OUT"
gpw=0
for w in soon "5 -1" " "; do
  gpw=$((gpw + 1)); newhome "gpw$gpw"
  BOOTSTRAP_RETRY_WAITS="$w" homelab
  check "waits that are not whole seconds are refused before anything is made (BOOTSTRAP_RETRY_WAITS='$w')" bash -c "[ $RC -eq 2 ] && grep -q 'BOOTSTRAP_RETRY_WAITS' <<<\"\$1\" && ! grep -qs 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
done
unset BOOTSTRAP_RETRY_WAITS

# ============================ the plugin step ==================================
echo "--- the plugin step: --no-plugin, and a copy from another marketplace"
plugcalls() { grep -cE 'plugin (marketplace|install)' "$STUB_DIR/claude.log" 2>/dev/null || true; }
planpart() { printf '%s\n' "$OUT" | sed -n '/^== Plan$/,/^== b/p'; }
sumpart() { printf '%s\n' "$OUT" | sed -n '/^== j. Summary/,$p'; }
PMARK=.local/state/claude-memsync-bootstrap/testhost.plugin
newhome np1
runboot --host testhost --role homelab --yes --no-plugin
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "--no-plugin: the run completes and never calls claude" bash -c "[ $RC -eq 0 ] && [ ! -s '$STUB_DIR/claude.log' ]"
check "--no-plugin: plan and summary say that the step was left out" bash -c "grep -qF 'plugin: left out (--no-plugin)' <<<\"\$1\" && grep -qF 'plugin: left out (--no-plugin)' <<<\"\$2\"" _ "$(planpart)" "$(sumpart)"
check "--no-plugin: no next step speaks of the plugin, and the step is not marked as done" bash -c "[ $RC -eq 0 ] && ! grep -qE 'reload-plugins|plugin install' <<<\"\$1\" && [ ! -e '$H/$PMARK' ]" _ "$(sumpart)"
runboot --host testhost --role homelab --yes
check "a later run without the flag installs it" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 2 ] && [ -e '$H/$PMARK' ]"
: >"$STUB_DIR/claude.log"
runboot --host testhost --role homelab --yes --no-plugin
check "--no-plugin after an install says that the installed copy stays, and calls nothing" bash -c "[ $RC -eq 0 ] && [ ! -s '$STUB_DIR/claude.log' ] && [ -e '$H/$PMARK' ] && grep -q 'an earlier run installed it; it stays' <<<\"\$1\"" _ "$OUT"
runboot --host testhost --role homelab --yes
check "a rerun with our copy there installs nothing again" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 0 ] && grep -q '^  already installed' <<<\"\$1\"" _ "$OUT"
check "... and the summary says how to see whether our copy is switched on, and for every project" bash -c "grep -q 'claude plugin list.*memory-notices@claude-utils is enabled.*Scope: user' <<<\"\$1\"" _ "$(sumpart)"
STUB_PLUGINS="  > memory-notices@other-market" runboot --host testhost --role homelab --yes
check "a rerun with our copy and another one: a warning, and the summary names both" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 0 ] && grep -q 'WARNING: .*every hook runs twice if both are enabled' <<<\"\$1\" && grep -qF 'plugin: installed twice, memory-notices@claude-utils and memory-notices@other-market' <<<\"\$2\" && grep -q 'keep one that is enabled' <<<\"\$2\"" _ "$OUT" "$(sumpart)"
# claude plugin uninstall, as the script says after --no-plugin
: >"$STUB_DIR/claude.plugins"; : >"$STUB_DIR/claude.log"
STUB_PLUGIN_LIST_FAIL=1 runboot --host testhost --role homelab --yes
check "the mark alone, with no list to be had: nothing is installed, and the summary says that it is not certain" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 0 ] && grep -qF 'plugin: installed by an earlier run, not checked' <<<\"\$1\"" _ "$(sumpart)"
: >"$STUB_DIR/claude.plugins"; : >"$STUB_DIR/claude.log"
runboot --host testhost --role homelab --yes
check "a copy that was uninstalled is installed again by a run without the flag, which says so" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 2 ] && grep -q 'it is not there any more' <<<\"\$1\"" _ "$OUT"
newhome np2
runboot --host testhost --role homelab --dry-run --no-plugin
check "--no-plugin in a dry run: plan and summary say so, no plugin command is shown" bash -c "[ $RC -eq 0 ] && [ \$(grep -cF 'plugin: left out (--no-plugin)' <<<\"\$1\") -eq 2 ] && ! grep -q 'claude plugin' <<<\"\$1\"" _ "$OUT"
newhome np3
STUB_PLUGINS="$(printf 'Installed plugins:\n\n  > memory-notices@other-market\n    Version: 1.0.0\n    Scope: user\n    Status: enabled')" runboot --host testhost --role homelab --yes
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "a memory-notices from another marketplace: nothing is installed, the step is not marked as done" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 0 ] && [ ! -e '$H/$PMARK' ]"
check "... and the summary names the copy that is there" bash -c "grep -qF 'plugin: left out, memory-notices@other-market is installed already' <<<\"\$1\"" _ "$(sumpart)"
check "... and says how to see whether that copy is switched on, and for every project" bash -c "grep -q 'claude plugin list.*enabled.*Scope: user' <<<\"\$1\"" _ "$(sumpart)"
check "the plan doesn't promise the plugin" bash -c "grep -q 'plugin: memory-notices@claude-utils, unless' <<<\"\$1\"" _ "$(planpart)"
newhome np4
STUB_PLUGINS="$(printf '  > memory-notices@claude-utils\n  > my-memory-notices@other-market\n  > memory-notices-extra@other-market')" runboot --host testhost --role homelab --yes
check "our own copy and plugins with a longer name don't count as another copy" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 2 ] && grep -qF 'plugin: memory-notices@claude-utils' <<<\"\$1\"" _ "$(sumpart)"
newhome np5
STUB_PLUGIN_LIST_FAIL=1 runboot --host testhost --role homelab --yes
check "claude can't list its plugins: a warning, and the install goes on as before" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 2 ] && grep -q 'WARNING: .*cannot tell whether another memory-notices' <<<\"\$1\" && grep -q 'look for a second memory-notices' <<<\"\$2\"" _ "$OUT" "$(sumpart)"
newhome np7
STUB_PLUGIN_LIST_FAIL=2 runboot --host testhost --role homelab --yes
check "an empty list counts as no list" bash -c "[ $RC -eq 0 ] && [ $(plugcalls) -eq 2 ] && grep -q 'WARNING: .*cannot tell whether another memory-notices' <<<\"\$1\"" _ "$OUT"
newhome np6
runboot --host testhost --role homelab --dry-run
check "a dry run asks claude nothing and says that a real run looks first" bash -c "[ $RC -eq 0 ] && [ ! -s '$STUB_DIR/claude.log' ] && grep -q 'would look first whether another marketplace' <<<\"\$1\" && grep -q 'plugin: would be memory-notices@claude-utils' <<<\"\$2\"" _ "$OUT" "$(sumpart)"
check "usage text and docs name --no-plugin" bash -c "grep -q -- '--no-plugin' <<<\"\$1\" && grep -q -- '\[--no-plugin\]' '$ROOT/docs/bootstrap.md'" _ "$HELPOUT"

quick_exit

# ============================ homelab ==========================================
echo "--- homelab run"
newhome homelab
runboot --host testhost --role homelab --yes
[ "$RC" -eq 0 ] || { echo "$OUT" | tail -20; }
check "homelab run exits 0" [ "$RC" -eq 0 ]
check "private repo created with --private" has "$STUB_DIR/gh.log" 'repo create example-org/mem-infra-homelab --private'
check "existing mem-personal not re-created" hasnt "$STUB_DIR/gh.log" 'repo create example-org/mem-personal'
check "deploy key added with host title" has "$STUB_DIR/gh.log" 'deploy-key add .*mem-infra-homelab_ed25519.pub -R example-org/mem-infra-homelab -w -t testhost'
check "private key 0600 (personal)" mode "$H/.ssh/mem-personal_ed25519" 600
check "private key 0600 (infra)" mode "$H/.ssh/mem-infra-homelab_ed25519" 600
check "ssh alias on 443 with IdentitiesOnly" bash -c "grep -q 'Host gh-mem-personal' '$H/.ssh/config' && grep -q 'Port 443' '$H/.ssh/config' && grep -q 'IdentitiesOnly yes' '$H/.ssh/config'"
check "github host keys added" bash -c "grep -q '^github.com ssh-ed25519' '$H/.ssh/known_hosts' && grep -q '^\[ssh.github.com\]:443 ssh-ed25519' '$H/.ssh/known_hosts'"
check "routes.json 0600" mode "$H/.config/claude-memsync/routes.json" 600
check "routes.json content" jsonok '
import json,sys
d=json.load(open(sys.argv[1]))
assert d["default"]=="deny" and d["personal"]=="personal"
assert d["repos"]["personal"]["kind"]=="personal" and d["repos"]["infra-homelab"]["kind"]=="infra"
fw=json.dumps(d["foreignWriters"])
for s in ("jsonKeyNonEmpty","memsync.timer","memsync.service","memsync/bin/memsync","memsync@memsync","onlyIfFile"): assert s in fw, s
assert d["routes"][0]["repo"]=="infra-homelab"' "$H/.config/claude-memsync/routes.json"
check "denylists contain the deny term" bash -c "grep -qix acmeclient '$H/.config/claude-memsync/denylist-personal.txt' && grep -qix acmeclient '$H/.config/claude-memsync/denylist-infra.txt'"
check "init has age recovery recipient and private-only" has "$STUB_DIR/memsync.log" "init .*--recovery-recipient $PQREC.*--private-only"
check "home pinned to infra-homelab" has "$STUB_DIR/memsync.log" 'route home infra-homelab --yes'
check "claude plugin calls" bash -c "grep -q 'plugin marketplace add .*claude-utils-$SHA' '$STUB_DIR/claude.log' && grep -q 'plugin install memory-notices@claude-utils' '$STUB_DIR/claude.log'"
check "service install/start/status/doctor" bash -c "grep -q 'memsync install' '$STUB_DIR/memsync.log' && grep -q 'memsync start' '$STUB_DIR/memsync.log' && grep -q 'doctor --org example-org' '$STUB_DIR/memsync.log'"
check "binaries symlinked into ~/.local/bin" [ -L "$H/.local/bin/claude-memsync" ]
check "no client/orch names anywhere" bash -c "! grep -rIiE 'mem-(client|orch)|orch-' '$H/.config' '$H/.ssh/config' '$STUB_DIR/gh.log' '$STUB_DIR/memsync.log'"
check "dummy token never on disk" bash -c "! grep -rIl -- '$TOKEN' '$H' '$STUB_DIR/gh.log' '$STUB_DIR/memsync.log' '$STUB_DIR/claude.log'"
check "output has no private key material" bash -c "! printf '%s' \"\$1\" | grep -q 'BEGIN OPENSSH'" _ "$OUT"
check "join request issued for existing repo" has "$STUB_DIR/memsync.log" 'join request --repo personal --label testhost'
check "init passes the org token file" has "$STUB_DIR/memsync.log" 'init .*--token-file .*/orgtoken'
check "join accept one-liner printed with the grouped fingerprint" bash -c "printf '%s' \"\$1\" | grep -qE 'claude-memsync join accept testhost --repo personal --fingerprint \"([0-9a-f]{4} ){7}[0-9a-f]{4}\"'" _ "$OUT"
check "real init made an encrypted, keyless clone and the join request is in the remote" bash -c "[ -f '$H/.claudesync.d/personal/.age-recipients' ] && git -C '$BASE/remotes/mem-personal.git' ls-tree -r main --name-only | grep -q '^joins/testhost'"
check "init gets the host label and a marked recovery recipient" has "$STUB_DIR/memsync.log" "init .*--host-label testhost --recovery-recipient $PQREC --archive-deletes"
check "first host of a new repo is labelled in its recipients and config" bash -c "grep -q '# host:testhost' '$H/.claudesync.d/infra-homelab/.age-recipients' && grep -q '# recovery' '$H/.claudesync.d/infra-homelab/.age-recipients' && grep -q '$PQREC' '$H/.claudesync.d/infra-homelab/config.json' && grep -q '\"hostLabel\": \"testhost\"' '$H/.claudesync.d/infra-homelab/config.json'"
check "the real init did save the token source (so its removal below means something)" has "$STUB_DIR/memsync.log" '^init-saved-token '
check "after a real init with a token file, no daemon-read config keeps githubTokenCmd or githubTokenFile" bash -c "! grep -rIlE 'githubTokenCmd|githubTokenFile' '$H/.claudesync.d'"
check "real route home pinned the home folder" jsonok '
import json,sys
d=json.load(open(sys.argv[1])); assert d["routes"][0]["repo"]=="infra-homelab" and "folder" in d["routes"][0]' "$H/.config/claude-memsync/routes.json"

echo "--- homelab idempotent re-run"
K1="$(ssh-keygen -lf "$H/.ssh/mem-personal_ed25519.pub")"
INITS1="$(grep -c ' init ' "$STUB_DIR/memsync.log")"; CREATES1="$(grep -c 'repo create' "$STUB_DIR/gh.log")"; DK1="$(grep -c deploy-key "$STUB_DIR/gh.log")"
runboot --host testhost --role homelab --yes
check "re-run exits 0" [ "$RC" -eq 0 ]
check "re-run keeps keys" [ "$K1" = "$(ssh-keygen -lf "$H/.ssh/mem-personal_ed25519.pub")" ]
check "re-run does not init again" [ "$INITS1" = "$(grep -c ' init ' "$STUB_DIR/memsync.log")" ]
check "re-run does not create repos again" [ "$CREATES1" = "$(grep -c 'repo create' "$STUB_DIR/gh.log")" ]
check "re-run leaves routes.json alone (no .bak)" bash -c "[ ! -e '$H/.config/claude-memsync/routes.json.bak' ]"
check "re-run does not add deploy keys again" [ "$DK1" = "$(grep -c deploy-key "$STUB_DIR/gh.log")" ]

echo "--- dry run"
newhome dry
runboot --host testhost --role homelab --dry-run
check "dry run exits 0" [ "$RC" -eq 0 ]
check "dry run creates nothing" bash -c "[ -z \"\$(find '$H' -mindepth 1 -not -name .gitconfig | head -1)\" ]"
check "dry run makes no repo or key calls" hasnt "$STUB_DIR/gh.log" 'repo (create|deploy-key)'

echo "--- org scope"
newhome orgs
STUB_ORGS="$(printf 'example-org\nAcme-Client\nSomeOther')" runboot --host testhost --role homelab --yes
check "extra orgs: warns and proceeds" [ "$RC" -eq 0 ]
check "banner names every extra org and the client org" bash -c "printf '%s' \"\$1\" | grep -q \"WARNING: this host's gh login can reach Acme-Client, SomeOther. An agent host holds an owner-level token with reach beyond the memory repos.\" && printf '%s' \"\$1\" | grep -q 'KEEP-OUT ORG(S) reachable through the gh login: Acme-Client'" _ "$OUT"
check "banner in plan and again in summary" bash -c "[ \$(printf '%s' \"\$1\" | grep -c \"WARNING: this host's gh login can reach\") -ge 3 ]" _ "$OUT"
check "summary repeats the warning" bash -c "printf '%s' \"\$1\" | sed -n '/== j. Summary/,\$p' | grep -q 'WARNING: this host'" _ "$OUT"
check "zero gh calls against any other org" bash -c "! grep -v 'user/orgs' '$STUB_DIR/gh.log' | grep -iE 'acme-client|someother'; [ \$(grep -E 'repo|api repos' '$STUB_DIR/gh.log' | grep -vc 'example-org') -eq 0 ]"
newhome orgs2
STUB_ORGS="$(printf 'example-org\nSomeOther')" runboot --host testhost --role homelab --yes --allow-org someother
check "--allow-org accepts an extra org" [ "$RC" -eq 0 ]
check "the script holds no built-in allowed org or own owner: only --org (and flags) feed the lists" bash -c "! grep -nE '(ALLOW_ORGS|OWN_OWNERS)\\+?=\\([a-z-]' '$ROOT/scripts/bootstrap.sh'"

echo "--- token split"
newhome tok1
runboot --host testhost --role homelab --yes
check "no PAT file: recheckTokenCmd false, no githubTokenFile" jsonok '
import json,sys
d=json.load(open(sys.argv[1])); assert d["recheckTokenCmd"] is False and "githubTokenFile" not in d' "$H/.claudesync.d/personal/config.json"
check "no PAT file: warning printed, file not created" bash -c "printf '%s' \"\$1\" | grep -q 'holds every privateOnly repo' && [ ! -e '$H/.config/claude-memsync/github-token' ]" _ "$OUT"
check "gh token not in any config" bash -c "! grep -rIl -- '$TOKEN' '$H/.claudesync.d' '$H/.config'"
newhome tok2
mkdir -p "$H/.config/claude-memsync"; printf 'pat-not-the-gh-token\n' >"$H/.config/claude-memsync/github-token"; chmod 600 "$H/.config/claude-memsync/github-token"
runboot --host testhost --role homelab --yes
check "PAT file: githubTokenFile set, recheckTokenCmd false" jsonok '
import json,sys,os
d=json.load(open(sys.argv[1])); assert d["recheckTokenCmd"] is False and d["githubTokenFile"].endswith("/.config/claude-memsync/github-token")' "$H/.claudesync.d/infra-homelab/config.json"
check "no org token file/command saved in a daemon-read config" bash -c "! grep -rIlE 'githubTokenCmd|orgtoken' '$H/.claudesync.d'"
check "PAT file untouched" bash -c "[ \"\$(cat '$H/.config/claude-memsync/github-token')\" = pat-not-the-gh-token ]"
check "PAT case: gh token not in any config" bash -c "! grep -rIl -- '$TOKEN' '$H/.claudesync.d' '$H/.config'"

echo "--- org token"
newhome ot1
STUB_ORGS="$(printf 'example-org\nAcme-Client')" runboot --host testhost --role homelab --yes
check "ambient login sees client org: its own banner line" bash -c "printf '%s' \"\$1\" | grep -q \"WARNING: this host's gh login can reach Acme-Client\"" _ "$OUT"
check "org token cannot reach it: no org-token banner" bash -c "! printf '%s' \"\$1\" | grep -q \"this host's org token can reach\"" _ "$OUT"
check "ambient banner repeated in summary" bash -c "printf '%s' \"\$1\" | sed -n '/== j. Summary/,\$p' | grep -q \"gh login can reach Acme-Client\"" _ "$OUT"
check "every org operation used the org token" bash -c "! grep -E '^(repo|api repos)' '$STUB_DIR/gh.who' | grep -v '|org'"
check "ambient login used only for auth status and its own org listing" bash -c "[ \$(grep -c '|ambient' '$STUB_DIR/gh.who') -le 2 ] && ! grep '|ambient' '$STUB_DIR/gh.who' | grep -E '^(repo|api repos)'"
check "memsync got --token-file, not a token" has "$STUB_DIR/memsync.log" 'doctor --org example-org --token-file .*/orgtoken'
check "org token not in any file, log or output" bash -c "! grep -rIl -- '$ORGTOK' '$H' '$STUB_DIR/gh.log' '$STUB_DIR/gh.who' '$STUB_DIR/memsync.log' '$STUB_DIR/claude.log' && ! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK'" _ "$OUT"
check "org token absent from every non-gh process env" bash -c "[ \$(grep -v ':0\$' '$STUB_DIR/env.log' | wc -l) -eq 0 ]"

newhome ot2
STUB_ORGS="$(printf 'example-org\nAcme-Client')" STUB_ORG_ORGS="$(printf 'example-org\nSomeOther')" runboot --host testhost --role homelab --yes
check "two distinct warnings" bash -c "printf '%s' \"\$1\" | grep -q \"gh login can reach Acme-Client\" && printf '%s' \"\$1\" | grep -q \"org token can reach SomeOther\"" _ "$OUT"
check "summary repeats both" bash -c "printf '%s' \"\$1\" | sed -n '/== j. Summary/,\$p' | grep -c 'WARNING: this host' | grep -qx 2" _ "$OUT"
check "zero gh calls against any other org" bash -c "! grep -v 'user/orgs' '$STUB_DIR/gh.log' | grep -iE 'acme-client|someother'"

newhome ot3
ORGARGS=(--org-token-cmd "secret-tool read vault://vault/item/field")
runboot --host testhost --role homelab --yes
check "cmd variant runs" [ "$RC" -eq 0 ]
check "cmd variant: secret-tool run without a shell, once; memsync gets the minted --token-file" bash -c "[ \$(grep -c 'secret-tool read vault://vault/item/field' '$STUB_DIR/tool.log') -eq 1 ] && grep -qE 'doctor --org example-org --token-file [^ ]*/org-token' '$STUB_DIR/memsync.log'"
check "cmd variant: org token not on disk, output or other envs" bash -c "! grep -rIl -- '$ORGTOK' '$H' '$STUB_DIR/gh.log' '$STUB_DIR/memsync.log' && ! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK' && [ \$(grep -v ':0\$' '$STUB_DIR/env.log' | wc -l) -eq 0 ]" _ "$OUT"
check "cmd variant: org calls used the token" bash -c "! grep -E '^(repo|api repos)' '$STUB_DIR/gh.who' | grep -v '|org'"
ORGARGS=()
runboot --host testhost --role homelab --yes
check "org token flag required" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'org-token-file'" _ "$OUT"
check "cmd variant: githubTokenCmd removed from configs, recheckTokenCmd false" bash -c "! grep -rIl githubTokenCmd '$H/.claudesync.d' && grep -q '\"recheckTokenCmd\": false' '$H/.claudesync.d/personal/config.json'"
ORGARGS=(--org-token-file "$BASE/orgtoken")
newhome nofp
STUB_NOFP=1 runboot --host testhost --role homelab --yes
check "missing fingerprint line refuses" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'printed no .fingerprint'" _ "$OUT"
newhome oldfp
STUB_OLDFP=1 runboot --host testhost --role homelab --yes
check "ungrouped 16-hex fingerprint refuses" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'printed no .fingerprint'" _ "$OUT"

echo "--- org app"
appsetup() { # apps.json + key in the fake HOME; the app's apiBase is the loopback fake
  mkdir -p "$H/.config/claude-memsync"
  cp "$BASE/app.pem" "$H/.config/claude-memsync/app.pem"; chmod 600 "$H/.config/claude-memsync/app.pem"
  printf '[{"name":"testapp","appId":"12345","org":"example-org","keyFile":"%s","apiBase":"http://127.0.0.1:%s"}]\n' \
    "$H/.config/claude-memsync/app.pem" "$APIPORT" >"$H/.config/claude-memsync/apps.json"
  chmod 600 "$H/.config/claude-memsync/apps.json"
}
newhome oa1
appsetup
: >"$BASE/fakeapi.log"
ORGARGS=(--org-app testapp)
STUB_ORGS="$(printf 'example-org\nAcme-Client')" runboot --host testhost --role homelab --yes
[ "$RC" -eq 0 ] || { echo "$OUT" | tail -20; }
check "app variant runs" [ "$RC" -eq 0 ]
check "app variant: app-token runs once for the whole run, via the real binary" bash -c "[ \$(grep -c 'memsync app-token --app testapp' '$STUB_DIR/memsync.log') -eq 1 ] && [ \$(grep -c 'POST /app/installations/7/access_tokens' '$BASE/fakeapi.log') -eq 1 ]"
check "app variant: every org operation used the app's token" bash -c "grep -qE '^repo create' '$STUB_DIR/gh.who' && ! grep -E '^(repo|api repos)' '$STUB_DIR/gh.who' | grep -v '|org'"
check "app variant: ambient banner, org-token banner computed after the build" bash -c "printf '%s' \"\$1\" | grep -q \"gh login can reach Acme-Client\" && printf '%s' \"\$1\" | grep -q 'b2. Org token from app testapp'" _ "$OUT"
check "app variant: init and doctor get the minted --token-file" bash -c "grep -qE 'init .*--token-file [^ ]*/org-token' '$STUB_DIR/memsync.log' && grep -qE 'doctor --org example-org --token-file [^ ]*/org-token' '$STUB_DIR/memsync.log'"
check "app variant: org token not on disk, output or other envs" bash -c "! grep -rIl -- '$ORGTOK' '$H' '$STUB_DIR/gh.log' '$STUB_DIR/gh.who' '$STUB_DIR/memsync.log' && ! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK' && [ \$(grep -v ':0\$' '$STUB_DIR/env.log' | wc -l) -eq 0 ]" _ "$OUT"
check "app variant: no token command left in a daemon-read config" bash -c "! grep -rIlE 'githubTokenCmd|app-token' '$H/.claudesync.d'"
: >"$BASE/fakeapi.log"; : >"$STUB_DIR/memsync.log"
runboot --host testhost --role homelab --dry-run
check "app dry run on a host that has the binary: mints no token" bash -c "! grep -q POST '$BASE/fakeapi.log' && ! grep -q app-token '$STUB_DIR/memsync.log'"
check "app dry run on a host that has the binary: the plan says the repos were not checked" bash -c "printf '%s\n' \"\$1\" | grep '^    mem-personal ' | grep -q 'not checked: .*app'" _ "$OUT"
newhome oa5
appsetup
STUB_INSTALL_OWNERS="$(printf 'example-org\nAcme-Client')" runboot --host testhost --role homelab --yes --org-app testapp
check "app reach: owners of the installation's repositories, not /user/orgs, and it warns" bash -c "grep -q '^api installation/repositories .*|org' '$STUB_DIR/gh.who' && ! grep 'user/orgs' '$STUB_DIR/gh.who' | grep -q '|org' && printf '%s' \"\$1\" | grep -q \"org token can reach Acme-Client\"" _ "$OUT"
newhome oa2
appsetup
ORGARGS=(--org-app testapp)
runboot --host testhost --role homelab --dry-run
check "app dry run: exits 0, would mint, mints nothing" bash -c "[ $RC -eq 0 ] && printf '%s' \"\$1\" | grep -q 'would mint the org token with: claude-memsync app-token --app testapp' && [ ! -e '$H/.local/bin/claude-memsync' ]" _ "$OUT"
newhome oa3
ORGARGS=(--org-app testapp --org-token-file "$BASE/orgtoken")
runboot --host testhost --role homelab --yes
check "app plus token file refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'only one of'" _ "$OUT"
newhome oa4
ORGARGS=(--org-app testapp)
runboot --host testhost --role homelab --yes
check "app without apps.json stops before any repo or key is made" bash -c "[ $RC -ne 0 ] && ! grep -q 'repo create\|deploy-key' '$STUB_DIR/gh.log' && [ ! -e '$H/.ssh/mem-personal_ed25519' ]"
ORGARGS=(--org-token-file "$BASE/orgtoken")
ORGARGS=(--org-token-file "$BASE/does-not-exist")
runboot --host testhost --role homelab --yes
check "unreadable org token stops clearly" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'cannot read the org token'" _ "$OUT"
ORGARGS=(--org-token-file "$BASE/orgtoken")

echo "--- host label, org, xtrace, denylist, quoting"
newhome hl
mid() { # run with the given extra args but without REQ
  set +e
  OUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" bash "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --org-token-file "$BASE/orgtoken" --host testhost --role homelab --yes "$@" </dev/null 2>&1)"
  RC=$?
  set -e
}
mid --recovery-recipient "$PQREC"
check "missing --org is refused, nothing created" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q -- '--org <org> is required' && [ ! -s '$STUB_DIR/gh.log' ] && [ ! -e '$H/.ssh' ]" _ "$OUT"
mid --org "$ORG"
check "missing --recovery-recipient is refused, nothing created" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q -- '--recovery-recipient <age1pq1...> is required' && [ ! -s '$STUB_DIR/gh.log' ] && [ ! -e '$H/.ssh' ]" _ "$OUT"
CLASSIC="age1$(printf 'q%.0s' $(seq 1 58))"
for badrec in "$CLASSIC" "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHcbV3DnP0R7ZqzuZXlzJ4W0eKgQh8WZ1xX3nYF8mO6c" "age1pq1short"; do
  mid --org "$ORG" --recovery-recipient "$badrec"
  check "recovery recipient '${badrec:0:12}...' (not a full age1pq1 key) is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'must be a post-quantum age1pq1' && [ ! -s '$STUB_DIR/gh.log' ]" _ "$OUT"
done
check "the script holds no default org or recovery key" bash -c "! grep -nE 'AGE_RECOVERY=\"age1|ORG=\"[A-Za-z]' '$ROOT/scripts/bootstrap.sh'"
for bad in TestHost a_b -x "$(printf 'a%.0s' $(seq 1 33))"; do
  runboot --host "$bad" --role homelab --yes
  check "bad --host '$bad' refused before anything is created" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'bad --host label' && [ ! -s '$STUB_DIR/gh.log' ] && [ ! -e '$H/.ssh' ]" _ "$OUT"
done
runboot --host testhost --role homelab --yes --org acme-client
check "--org equal to a keep-out owner (any case) is refused in preflight" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'also a keep-out owner' && [ ! -s '$STUB_DIR/gh.log' ]" _ "$OUT"

newhome xt
for how in "bash -x" "env SHELLOPTS=xtrace bash"; do
  set +e
  XOUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" $how "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --org-token-file "$BASE/orgtoken" "${REQ[@]}" --host testhost --role homelab --yes </dev/null 2>&1)"
  XRC=$?
  set -e
  check "xtrace ($how): refused, and the org token is nowhere in the output" bash -c "[ $XRC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'refusing to run with xtrace' && ! printf '%s' \"\$1\" | grep -qF -- '$ORGTOK' && [ ! -s '$STUB_DIR/gh.log' ]" _ "$XOUT"
done

newhome dl
runboot --host testhost --role homelab --yes --deny-term 'c++' --deny-term '#x' --deny-term 'a.b(c)'
check "deny terms are written as literal RE2 regexes; a leading # is escaped" bash -c "[ $RC -eq 0 ] && grep -qxF 'c\\+\\+' '$H/.config/claude-memsync/denylist-personal.txt' && grep -qxF '\\#x' '$H/.config/claude-memsync/denylist-personal.txt' && grep -qxF 'a\\.b\\(c\\)' '$H/.config/claude-memsync/denylist-personal.txt' && ! grep -q '^#' '$H/.config/claude-memsync/denylist-personal.txt'"
check "the real init accepted that denylist" bash -c "grep -q 'c\\\\+\\\\+' '$H/.claudesync.d/personal/denylist.txt'"

echo "--- shell-style quoting, one table with the Go test"
while IFS="$(printf '\t')" read -r input want; do
  case "$input$want" in '#'*) continue ;; esac
  [ -n "$want" ] || continue
  set +e; got="$(bash "$ROOT/scripts/bootstrap.sh" --split-args-json "$input" 2>/dev/null)"; grc=$?; set -e
  if [ "$want" = ERR ]; then
    check "split '$input' is an error" [ "$grc" -ne 0 ]
  else
    check "split '$input'" python3 -I -c 'import json,sys; sys.exit(0 if json.loads(sys.argv[1]) == json.loads(sys.argv[2]) else 1)' "$got" "$want"
  fi
done <"$ROOT/internal/secretcmd/testdata/splitargs.tsv"
newhome qc
: >"$BASE/tool.log" 2>/dev/null || true
ORGARGS=(--org-token-cmd "secret-tool read 'vault://My Vault/item'")
runboot --host testhost --role homelab --yes
check "quoted --org-token-cmd: the argument with a space reaches the tool whole" bash -c "[ $RC -eq 0 ] && grep -qx 'secret-tool read vault://My Vault/item' '$STUB_DIR/tool.log'"
ORGARGS=(--org-token-cmd "secret-tool read 'unbalanced")
runboot --host testhost --role homelab --yes
check "unbalanced quote in --org-token-cmd is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'unbalanced quote'" _ "$OUT"
ORGARGS=(--org-token-file "$BASE/orgtoken")

echo "--- deny flags"
newhome nodeny
set +e
NODENY="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" GIT_CONFIG_NOSYSTEM=1 \
  bash "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --repo-url "https://example.invalid/other.git" ${ORGARGS[@]+"${ORGARGS[@]}"} "${REQ[@]}" --host testhost --role homelab --dry-run </dev/null 2>&1)"
set -e
check "no keep-out flags: a calm one-line note, no warning prefix" bash -c "printf '%s' \"\$1\" | grep -qx 'keep-out lists: none (routing alone decides what syncs)' && ! printf '%s' \"\$1\" | grep -q 'client owners'" _ "$NODENY"
check "--repo-url is accepted" bash -c "! printf '%s' \"\$1\" | grep -q 'unknown argument'" _ "$NODENY"
echo "--- refusals"
newhome pub
STUB_PUBLIC=1 runboot --host testhost --role homelab --yes
check "public repo aborts" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'NOT private'" _ "$OUT"
check "public repo: no deploy key, no key generated" bash -c "! grep -q deploy-key '$STUB_DIR/gh.log' && [ ! -e '$H/.ssh/mem-infra-homelab_ed25519' ]"

newhome role1
runboot --host testhost --role client-acme --yes
check "unknown client role refused" [ "$RC" -ne 0 ]
runboot --host testhost --role orch --yes
check "orch role refused" [ "$RC" -ne 0 ]

newhome exist
mkdir -p "$H/.claudesync.d/personal"
runboot --host testhost --role homelab --yes
check "existing sync dir refused" bash -c "[ $RC -ne 0 ] && [ ! -e '$H/.ssh/mem-personal_ed25519' ]"

newhome old
mkdir -p "$H/.config/memsync"; echo '{"repo":"git@x:y/z.git"}' >"$H/.config/memsync/config.json"
runboot --host testhost --role homelab --yes
check "old memsync config refused" [ "$RC" -ne 0 ]

newhome oldtimer
STUB_OLD_TIMER=1 runboot --host testhost --role homelab --yes
check "active memsync.timer refused" [ "$RC" -ne 0 ]

newhome hk
STUB_BAD_HOSTKEY=1 runboot --host testhost --role homelab --yes
check "wrong GitHub host key fingerprint refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'expected SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU'" _ "$OUT"

newhome dk
STUB_DEPLOYKEY_DISABLED=1 runboot --host testhost --role homelab --yes
check "deploy keys disabled gives the org hint" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'deploy_keys_enabled_for_repositories'" _ "$OUT"


# ============================ personal-dev ======================================
echo "--- personal-dev run"
newhome pdev
mkdir -p "$H/code/notes"
mkgit "$H/code/ownproj" "git@github.com:gitgat/ownproj.git"
mkgit "$H/code/thirdlib" "https://github.com/someoneelse/thirdlib.git"
mkgit "$H/code/clientapp" "https://github.com/Acme-Client/clientapp.git"
export H
runboot --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --all-projects --yes
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "personal-dev run exits 0" [ "$RC" -eq 0 ]
check "only the own repo gets a mem-project repo" bash -c "grep 'repo create' '$STUB_DIR/gh.log' | grep -c 'mem-project-' | grep -qx 2 && grep -q 'create example-org/mem-project-ownproj --private' '$STUB_DIR/gh.log' && grep -q 'create example-org/mem-project-code-workspace --private' '$STUB_DIR/gh.log' && ! grep -qE 'thirdlib|clientapp' '$STUB_DIR/gh.log'"
check "third-party repo listed as not synced" bash -c "printf '%s' \"\$1\" | grep -q 'thirdlib.*not synced (third-party)'" _ "$OUT"
check "client-owner repo refused" bash -c "printf '%s' \"\$1\" | grep -q 'clientapp.*REFUSED (keep-out)'" _ "$OUT"
check "home pinned to personal and code pinned to the workspace repo" jsonok '
import json,sys,re,os
d=json.load(open(sys.argv[1]))
esc=lambda p: re.sub(r"[^A-Za-z0-9]","-",p)
home=os.environ["H"]
pins={r["folder"]:r["repo"] for r in d["routes"] if "folder" in r}
assert pins[esc(home)]=="personal", pins
assert pins[esc(home+"/code")]=="project-code-workspace", pins
assert pins.get(esc(home+"/code/notes")) is None
rem={r["remote"]:r["repo"] for r in d["routes"] if "remote" in r}
assert rem=={"github.com/gitgat/ownproj":"project-ownproj"}, rem
assert d["default"]=="deny"
assert set(d["repos"])=={"personal","project-code-workspace","project-ownproj"}, set(d["repos"])' "$H/.config/claude-memsync/routes.json"
check "home pin call recorded" has "$STUB_DIR/memsync.log" 'route home personal --yes'
check "project kind denylist has the deny term" bash -c "grep -qix acmeclient '$H/.config/claude-memsync/denylist-project.txt'"
check "no client/orch/acmeclient repo names" bash -c "! grep -rIiE 'mem-(client|orch)|mem-[a-z-]*acmeclient' '$H/.config' '$H/.ssh/config' '$STUB_DIR/gh.log'"
check "related suggestions placeholder printed" bash -c "printf '%s' \"\$1\" | grep -q 'related suggestions: not built yet'" _ "$OUT"
check "non-tty without --yes refuses" bash -c "
  HOME='$H' PATH='$STUBS:$PATH' STUB_DIR='$STUB_DIR' STUB_TOKEN=x STUB_ORG_TOKEN=$ORGTOK CLAUDE_UTILS_URL=https://example.invalid/claude-utils.git bash '$ROOT/scripts/bootstrap.sh' --sha $SHA --org-token-file '$BASE/orgtoken' --org $ORG --recovery-recipient $PQREC --host m2 --role personal-dev --workspace '$H/code' </dev/null >/dev/null 2>&1; [ \$? -ne 0 ]"

echo "--- personal-dev re-run with a new project"
mkgit "$H/code/extra" "git@github.com:gitgat/extra.git"
git init -q --bare -b main "$BASE/remotes/mem-project-extra.git"
git config --file "$H/.gitconfig" "url.$BASE/remotes/mem-project-extra.git.insteadOf" "git@gh-mem-project-extra:$ORG/mem-project-extra.git"
CREATES2="$(grep -c 'repo create' "$STUB_DIR/gh.log")"
runboot --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --all-projects --yes
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "re-run with a new project exits 0" [ "$RC" -eq 0 ]
check "routes.json regenerated from the plan: new repo and remote route, old ones kept, backup kept" jsonok '
import json,sys,os
d=json.load(open(sys.argv[1]))
rem={r["remote"]:r["repo"] for r in d["routes"] if "remote" in r}
assert rem=={"github.com/gitgat/ownproj":"project-ownproj","github.com/gitgat/extra":"project-extra"}, rem
assert set(d["repos"])=={"personal","project-code-workspace","project-ownproj","project-extra"}, set(d["repos"])
import glob; assert glob.glob(sys.argv[1]+".bak.*")' "$H/.config/claude-memsync/routes.json"
check "the home pin is back after the regeneration" jsonok '
import json,sys,re,os
d=json.load(open(sys.argv[1]))
pins={r["folder"]:r["repo"] for r in d["routes"] if "folder" in r}
assert pins[re.sub(r"[^A-Za-z0-9]","-",os.environ["H"])]=="personal", pins' "$H/.config/claude-memsync/routes.json"
check "only the new project repo was created, private, and inited" bash -c "[ \$(grep -c 'repo create' '$STUB_DIR/gh.log') -eq $((CREATES2 + 1)) ] && grep -q 'create example-org/mem-project-extra --private' '$STUB_DIR/gh.log' && grep -q 'init --remote git@gh-mem-project-extra' '$STUB_DIR/memsync.log' && [ -d '$H/.claudesync.d/project-extra' ]"
echo "--- personal-dev with no --own-owner: only --org is own"
newhome pdevdef
mkdir -p "$H/code"
mkgit "$H/code/ownproj" "git@github.com:example-org/ownproj.git"
mkgit "$H/code/gitproj" "git@github.com:gitgat/gitproj.git"
mkgit "$H/code/otherproj" "git@github.com:some-other-owner/otherproj.git"
export H
runboot --host testmac --role personal-dev --workspace "$H/code" --all-projects --yes
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "no-own-owner run exits 0" [ "$RC" -eq 0 ]
check "no built-in own owner in routes: only the --org remote is routed" jsonok '
import json,sys
d=json.load(open(sys.argv[1]))
rem={r["remote"]:r["repo"] for r in d["routes"] if "remote" in r}
assert rem=={"github.com/example-org/ownproj":"project-ownproj"}, rem
assert set(d["repos"])=={"personal","project-code-workspace","project-ownproj"}, set(d["repos"])' "$H/.config/claude-memsync/routes.json"
check "other owners are listed third-party and get no repo" bash -c "printf '%s' \"\$1\" | grep -q 'gitproj.*not synced (third-party)' && printf '%s' \"\$1\" | grep -q 'otherproj.*not synced (third-party)' && ! grep -qE 'gitproj|otherproj' '$STUB_DIR/gh.log'" _ "$OUT"
check "no built-in owner name in the generated config" bash -c "! grep -rIiE 'gitgat' '$H/.config/claude-memsync'"

# >>> fast-setup (#4): project selection and parallel per-repo steps
# pjhome <name> <project>...: a fresh personal-dev HOME with one own checkout per
# project and a bare remote for its memory repo. A "!" in front of a name leaves
# the bare remote out, so that repo's ls-remote (and so its run) fails.
pjhome() {
  local n w; n="$1"; shift
  newhome "$n"; mkdir -p "$H/code"
  for w in "$@"; do
    mkgit "$H/code/${w#!}" "git@github.com:gitgat/${w#!}.git"
    case "$w" in !*) ;; *) mkbare "mem-project-$w" ;; esac
    git config --file "$H/.gitconfig" "url.$BASE/remotes/mem-project-${w#!}.git.insteadOf" "git@gh-mem-project-${w#!}:$ORG/mem-project-${w#!}.git"
  done
}
FTN=0
fstok() { FTN=$((FTN + 1)); TF="$BASE/fstok.$FTN"; printf '%s\n' "$ORGTOK" >"$TF"; chmod 600 "$TF"; }   # a fresh 0600 org token file in TF
pjrun() { runboot --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --yes "$@"; }
pjall() { pjrun --all-projects "$@"; }   # for checks about something else that need every checkout
created() { grep 'repo create' "$STUB_DIR/gh.log" | sed 's/.*create example-org\///; s/ --private//' | sort | tr '\n' ' '; }
routed() { python3 -I -c '
import json,sys
d=json.load(open(sys.argv[1]))
print(" ".join(sorted(r["remote"].split("/")[-1] for r in d["routes"] if "remote" in r)))' "$H/.config/claude-memsync/routes.json"; }
snapshot() { set +e; # the end state of a run, in a form two runs can be diffed on
  {
    echo "created: $(created)"
    echo "keys: $(find "$H/.ssh" -name '*_ed25519' | sed 's#.*/##' | sort | tr '\n' ' ')"
    echo "sshconfig:"; cat "$H/.ssh/config"
    echo "syncdirs: $(find "$H/.claudesync.d" -mindepth 1 -maxdepth 1 | sed 's#.*/##' | sort | tr '\n' ' ')"
    echo "state: $(find "$H/.local/state/claude-memsync-bootstrap" -type f | sed 's#.*/##' | sort | tr '\n' ' ')"
    echo "routes:"; cat "$H/.config/claude-memsync/routes.json"
    echo "memsync:"; grep -v '^init-saved' "$STUB_DIR/memsync.log" | sort
  } 2>&1 | sed -E "s#$BASE#BASE#g"; set -e
}
blocks() { printf '%s\n' "$1" | { grep '^-- mem-' || true; } | tr '\n' ' '; }

echo "--- found is not chosen: a checkout gets a repo only if it is named, synced here already, or all are asked for"
pjremote() { # name: the bare remote of mem-project-<name>
  mkbare "mem-project-$1"
  git config --file "$H/.gitconfig" "url.$BASE/remotes/mem-project-$1.git.insteadOf" "git@gh-mem-project-$1:$ORG/mem-project-$1.git"
}
sshkeys() { find "$H/.ssh" -name '*_ed25519' | sed 's#.*/##' | sort | tr '\n' ' '; }
syncdirs() { find "$H/.claudesync.d" -mindepth 1 -maxdepth 1 | sed 's#.*/##' | sort | tr '\n' ' '; }
creates() { grep -c 'repo create' "$STUB_DIR/gh.log" || true; }
remotes() { python3 -I -c '
import json,sys
d=json.load(open(sys.argv[1]))
print(" ".join(sorted(r["remote"] for r in d["routes"] if "remote" in r)))' "$H/.config/claude-memsync/routes.json"; }
outline() { grep -qxF -- "$1" <<<"$OUT"; }   # this whole line is in the output
outcount() { grep -cxF -- "$1" <<<"$OUT" || true; }
listed() { outline "    $H/code/$1  --project $2"; }   # dir name: found, not chosen
kept_out() { grep -qF -- "  $H/code/$1: not synced (there is one memory repo per repo name, " <<<"$OUT"; }   # dir: another owner's of that name is listed
handroutes() { # rules: a routes.json with these rules, not written by the script
  mkdir -p "$H/.config/claude-memsync"
  printf '{"repos":{},"routes":[%s],"default":"deny"}\n' "$1" >"$H/.config/claude-memsync/routes.json"
}

# the danger of this rule: a host that is set up must neither lose a project nor gain one by a rerun
pjhome fnc1 alpha beta
pjrun --project alpha --project beta
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "set up with two projects" [ "$RC|$(routed)" = "0|alpha beta" ]
mkgit "$H/code/gamma" "git@github.com:gitgat/gamma.git"; pjremote gamma
C0="$(creates)"
pjrun
check "rerun without a flag, a third checkout has come: the two keep their routes, sync dirs and keys, no new repo" \
  [ "$RC|$(routed)|$(syncdirs)|$(sshkeys)|$(creates)" = "0|alpha beta|personal project-alpha project-beta project-code-workspace |mem-personal_ed25519 mem-project-alpha_ed25519 mem-project-beta_ed25519 mem-project-code-workspace_ed25519 |$C0" ]
check "... the third is not taken and is listed with its path and flag, in the plan and in the summary" \
  [ "$(outcount "    $H/code/gamma  --project gamma")" -eq 2 ]
check "... and nothing is said to lose its route" bash -c '! grep -q "loses its route" <<<"$1"' _ "$OUT"
pjrun --project gamma
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "rerun with --project for the third keeps the two and adds it" [ "$RC|$(routed)" = "0|alpha beta gamma" ]
pjrun --skip-project beta
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "rerun with --skip-project drops only that one" [ "$RC|$(routed)" = "0|alpha gamma" ]
check "... and says that it loses its route, in the plan and in the summary" \
  [ "$(outcount "  loses its route on this host: beta")" -eq 2 ]

pjhome fnc2 alpha beta
pjrun
check "a new host without flags: exit 0, only the workspace and personal repos, no project key, sync dir or route" \
  [ "$RC|$(created)|$(sshkeys)|$(syncdirs)|$(routed)" = "0|mem-project-code-workspace |mem-personal_ed25519 mem-project-code-workspace_ed25519 |personal project-code-workspace |" ]
check "... the plan says that none is selected" outline "  selected projects: none"
check "... and lists the first checkout" listed alpha alpha
check "... and the second" listed beta beta

pjhome fnc3 alpha beta
pjrun --all-projects
check "--all-projects on a new host takes all" [ "$RC|$(routed)" = "0|alpha beta" ]
pjhome fnc4 alpha beta
pjrun --all-projects --skip-project alpha
check "--all-projects with --skip-project: all but the skipped one" [ "$RC|$(routed)" = "0|beta" ]
pjhome fnc5 alpha
pjrun --all-projects --project alpha
check "--all-projects with --project is a usage error that says why, and nothing is created" \
  bash -c "[ $RC -eq 2 ] && [ \$(grep -c '^ERROR: ' <<<\"\$1\") -eq 1 ] && grep -q 'give only one of the two' <<<\"\$1\" && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
runboot --host testhost --role homelab --yes --all-projects
check "--all-projects with another role is a usage error" \
  bash -c "[ $RC -eq 2 ] && grep -q -- '--all-projects .*only --role personal-dev' <<<\"\$1\"" _ "$OUT"

pjhome fnc6; pjremote app
mkgit "$H/code/mine" "git@github.com:gitgat/app.git"
pjrun --project app
check "set up with the first owner's checkout" [ "$RC|$(remotes)" = "0|github.com/gitgat/app" ]
git -C "$H/code/mine" remote set-url origin "git@github.com:example-org/app.git"
pjrun
check "the same name with another owner, while the key is routed to the first one: not taken" [ "$RC|$(remotes)" = "0|" ]
check "... it is listed" listed mine app
check "... with a word on whose notes the repo holds" outline "      (mem-project-app holds the notes of github.com/gitgat/app; naming this one puts its notes there too)"
check "... and the plan says that the route goes" outline "  loses its route on this host: app"
# the rule is gone from routes.json now; whose notes the repo holds must not be forgotten with it
HOLDS="      (mem-project-app holds the notes of github.com/gitgat/app; naming this one puts its notes there too)"
pjrun --all-projects
check "... a later --all-projects still leaves the other owner's checkout out" [ "$RC|$(remotes)|$(outcount "$HOLDS")" = "0||2" ]
pjrun --all-projects
check "... and the one after it too" [ "$RC|$(remotes)|$(outcount "$HOLDS")" = "0||2" ]
pjrun --project app
check "... --project takes it, and plan and summary say that the repo changes hands" \
  [ "$RC|$(remotes)|$(outcount "  mem-project-app changes from github.com/gitgat/app to github.com/example-org/app; the notes in it stay")" = "0|github.com/example-org/app|2" ]
pjhome fnc18; pjremote app
mkgit "$H/code/mine" "git@github.com:gitgat/app.git"
pjrun --project app; pjrun --skip-project app
pjrun --all-projects
check "the same owner's checkout, left out by one run, comes back with --all-projects" [ "$RC|$(remotes)" = "0|github.com/gitgat/app" ]
pjrun --skip-project app
check "the run has left a record of whose notes mem-project-app holds" mv "$H/.local/state/claude-memsync-bootstrap/testmac.owner.project-app" "$BASE/fnc18.owner"
pjrun --all-projects
check "a repo set up here with neither rule nor record: --all-projects leaves it alone and says so" \
  [ "$RC|$(remotes)|$(outcount "      (mem-project-app holds the notes of an earlier project of that name; naming this one puts its notes there too)")" = "0||2" ]
pjhome fnc16 beta; pjremote app
handroutes '{"remote":"github.com/gitgat/app","repo":"project-app"}'
mkgit "$H/code/other" "git@github.com:example-org/app.git"
pjrun --all-projects
check "--all-projects does not put another owner's checkout into a repo that is taken: it is listed, the others are chosen" \
  [ "$RC|$(remotes)|$(outcount "    $H/code/other  --project app")" = "0|github.com/gitgat/beta|2" ]
pjrun --project app
check "... --project does, because it names it" [ "$RC|$(remotes)" = "0|github.com/example-org/app github.com/gitgat/beta" ]
pjhome fnc17; pjremote app
handroutes '{"remote":"github.com/gitgat/app","repo":"project-app"}'
mkgit "$H/code/other" "git@github.com:example-org/app.git"
pjrun --project app
check "a named checkout of another owner: plan and summary say that the repo changes hands" \
  [ "$RC|$(outcount "  mem-project-app changes from github.com/gitgat/app to github.com/example-org/app; the notes in it stay")" = "0|2" ]

pjhome fnc7; pjremote app
mkgit "$H/code/b-mine" "git@github.com:gitgat/app.git"
pjrun --project app
mkgit "$H/code/a-other" "git@github.com:example-org/app.git"
pjrun
check "two owners, the unrouted checkout found first: the routed one stays" [ "$RC|$(remotes)" = "0|github.com/gitgat/app" ]
OTHERL="  $H/code/a-other: not synced (there is one memory repo per repo name, and another owner's app is the one listed; to take this one instead, put a rule for this remote in routes.json, in place of the other's if it has one; its notes then go into the same memory repo as the other's)"
check "... and the other one is listed as not synced" outline "$OTHERL"
# neither is routed any more: the project whose notes the repo holds still comes before the one found first
pjrun --skip-project app
pjrun --all-projects
check "... left out by one run, it comes back with --all-projects" [ "$RC|$(remotes)" = "0|github.com/gitgat/app" ]
pjrun --skip-project app; pjrun
check "... and a run without a flag lists it, not the other owner's" \
  bash -c '! grep -qF "a-other  --project app" <<<"$1" && grep -q "  --project app$" <<<"$1"' _ "$OUT"
pjrun --project app
check "... its name brings it back, and the repo does not change hands" \
  bash -c '[ "$1" = "0|github.com/gitgat/app" ] && ! grep -q "changes from" <<<"$2"' _ "$RC|$(remotes)" "$OUT"
# what that line says to do, with the other's rule there, whichever of the two is found first
for pair in "fnc30 a-other b-mine" "fnc31 b-other a-mine"; do
  read -r w other mine <<<"$pair"
  pjhome "$w"; pjremote app
  mkgit "$H/code/$mine" "git@github.com:gitgat/app.git"
  pjrun --project app
  mkgit "$H/code/$other" "git@github.com:example-org/app.git"
  handroutes '{"remote":"github.com/example-org/app","repo":"project-app"}'
  pjrun
  check "a rule put in place of the other's takes this one instead ($other, $mine)" [ "$RC|$(remotes)" = "0|github.com/example-org/app" ]
  check "... and now the other one is not synced ($other, $mine)" kept_out "$mine"
done
# ... and on a new host, where neither has a rule
pjhome fnc32; pjremote app
mkgit "$H/code/a-other" "git@github.com:example-org/app.git"
mkgit "$H/code/b-mine" "git@github.com:gitgat/app.git"
pjrun
check "a new host, two owners: the line does not count on a rule of the other's" \
  outline "  $H/code/b-mine: not synced (there is one memory repo per repo name, and another owner's app is the one listed; to take this one instead, put a rule for this remote in routes.json, in place of the other's if it has one; its notes then go into the same memory repo as the other's)"
handroutes '{"remote":"github.com/gitgat/app","repo":"project-app"}'
pjrun
check "... a rule for this one takes it, and the other is not synced" \
  bash -c '[ "$1" = "0|github.com/gitgat/app" ] && grep -qF -- "$2: not synced (" <<<"$3"' _ "$RC|$(remotes)" "$H/code/a-other" "$OUT"
pjhome fnc19; pjremote app
handroutes '{"remote":"github.com/example-org/app","repo":"project-app"},{"remote":"github.com/gitgat/app","repo":"project-app"}'
mkgit "$H/code/a-other" "git@github.com:example-org/app.git"; mkgit "$H/code/b-mine" "git@github.com:gitgat/app.git"
pjrun
check "two owners routed to one repo by hand: one stays, and the route of the other is named as lost" \
  [ "$RC|$(remotes)|$(outcount "  loses its route on this host: app (github.com/gitgat/app)")" = "0|github.com/example-org/app|2" ]

esc() { printf '%s' "$1" | sed 's/[^A-Za-z0-9]/-/g'; }
pjhome fnc20; mkdir -p "$H/ws2"
pjrun; runboot --host testmac --role personal-dev --workspace "$H/ws2" --own-owner gitgat --yes
check "a rerun with another workspace folder: the pin of the first one is named as lost, in plan and summary" \
  [ "$RC|$(outcount "  loses its route on this host: code-workspace (folder $(esc "$H/code"))")" = "0|2" ]
check "... and the next step names --workspace too" grep -q 'run again with the flag that covers it (.*--workspace' <<<"$OUT"
pjhome fnc21 alpha
pjrun --project alpha
runboot --host testmac --role homelab --dry-run
check "another role leaves the project routes out: that is said too" outline "  loses its route on this host: code-workspace, alpha"

pjhome fnc8 alpha beta
handroutes "{\"folder\":\"$(esc "$H/code/alpha")\",\"repo\":\"project-alpha\"}"
pjrun
check "a folder rule made by hand for this very checkout counts as routed" [ "$RC|$(routed)" = "0|alpha" ]
check "... and is not said to go: the checkout stays" bash -c '! grep -q "loses its route" <<<"$1"' _ "$OUT"
pjhome fnc29; pjremote app
mkgit "$H/code/a-other" "git@github.com:example-org/app.git"
pjrun --project app
mkgit "$H/code/b-mine" "git@github.com:gitgat/app.git"
handroutes "{\"folder\":\"$(esc "$H/code/b-mine")\",\"repo\":\"project-app\"}"
pjrun
check "a checkout routed by a folder rule comes before one whose notes the repo holds, also when that one is found first" [ "$RC|$(remotes)" = "0|github.com/gitgat/app" ]
pjhome fnc22 alpha
handroutes '{"folder":"-made-by-hand","repo":"project-alpha"}'
pjrun
check "a folder rule for another folder lets no checkout in: listed, and the rule is named as lost" \
  [ "$RC|$(routed)|$(outcount "    $H/code/alpha  --project alpha")|$(outcount "  loses its route on this host: alpha")" = "0||2|2" ]
pjrun --all-projects
check "... the rule is gone now, but not whose notes the repo holds: --all-projects leaves the checkout out" \
  [ "$RC|$(remotes)|$(outcount "      (mem-project-alpha holds the notes of folder -made-by-hand; naming this one puts its notes there too)")" = "0||2" ]
pjhome fnc23 alpha
handroutes '{"remote":"github.com/old-owner/alpha","aliases":["github.com/GitGat/alpha"],"repo":"project-alpha"}'
pjrun
check "an alias in the rule counts as routed, as after a transfer" [ "$RC|$(remotes)" = "0|github.com/gitgat/alpha" ]
check "... and the old name, which the new rule leaves out, is named as lost" \
  [ "$(outcount "  loses its route on this host: alpha (github.com/old-owner/alpha)")" -eq 2 ]
pjhome fnc24 alpha
handroutes '{"remote":"github.com/gitgat/alpha","aliases":["github.com/gitgat/alpha-old"],"repo":"project-alpha"}'
pjrun
check "an alias that the new rule leaves out is named as lost" \
  [ "$RC|$(remotes)|$(outcount "  loses its route on this host: alpha (alias github.com/gitgat/alpha-old)")" = "0|github.com/gitgat/alpha|2" ]
pjrun
check "the run has left a record of whose notes mem-project-alpha holds" mv "$H/.local/state/claude-memsync-bootstrap/testmac.owner.project-alpha" "$BASE/fnc24.owner"
pjrun
check "a rerun that changes nothing still records whose notes the repo holds, as for a host set up earlier" \
  bash -c '[ "$1" = 0 ] && [ "$(cat "$2")" = github.com/gitgat/alpha ]' _ "$RC" "$H/.local/state/claude-memsync-bootstrap/testmac.owner.project-alpha"
# the route goes before any plain run: the record must still know every name the rules had
n=25
for rules in '{"remote":"github.com/old-owner/app","aliases":["github.com/GitGat/app"],"repo":"project-app"}' \
  '{"remote":"github.com/old-owner/app","repo":"project-app"},{"remote":"github.com/gitgat/app","repo":"project-app"}'; do
  n=$((n + 1)); pjhome "fnc$n"; pjremote app; handroutes "$rules"
  mkgit "$H/code/a-other" "git@github.com:example-org/app.git"; mkgit "$H/code/b-mine" "git@github.com:gitgat/app.git"
  pjrun --skip-project app; pjrun --project app
  check "a hand-made rule knew the owner as a second name (fnc$n), and the route went: the name still brings that checkout" \
    bash -c '[ "$1" = "0|github.com/gitgat/app" ] && ! grep -q "changes from" <<<"$2"' _ "$RC|$(remotes)" "$OUT"
done
pjhome fnc28 alpha
pjrun --project alpha
handroutes '{"folder":"-made-by-hand","repo":"project-alpha"}'
pjrun --all-projects
check "a folder rule made later does not outweigh the recorded owner" [ "$RC|$(remotes)" = "0|github.com/gitgat/alpha" ]
pjhome fnc25
handroutes '{"folder":"-q","repo":"project-1"},{"folder":"-r","repo":"project-b"}'
pjrun
check "two lost routes, one of a project called 1: both are named" [ "$RC|$(outcount "  loses its route on this host: 1, b")" = "0|2" ]

MIXED='{"remote":"github.com/gitgat/app","repo":"project-app"},{"folder":"-made-by-hand","repo":"project-app"}'
pjhome fnc9; pjremote app; handroutes "$MIXED"
mkgit "$H/code/other" "git@github.com:example-org/app.git"
pjrun
check "a remote rule and a folder rule for one key: the other owner's checkout alone is not taken" [ "$RC|$(remotes)" = "0|" ]
check "... it is listed" listed other app
pjhome fnc10; pjremote app; handroutes "$MIXED"
mkgit "$H/code/a-other" "git@github.com:example-org/app.git"; mkgit "$H/code/b-mine" "git@github.com:gitgat/app.git"
pjrun
MIX1="$RC|$(remotes || true)"
pjhome fnc11; pjremote app; handroutes "$MIXED"
mkgit "$H/code/a-mine" "git@github.com:gitgat/app.git"; mkgit "$H/code/b-other" "git@github.com:example-org/app.git"
pjrun
check "the mixed pair with both checkouts: the routed one stays, whichever is found first" \
  [ "$MIX1 $RC|$(remotes)" = "0|github.com/gitgat/app 0|github.com/gitgat/app" ]

pjhome fnc12 alpha beta
handroutes '{"remote":"GitHub.com/GitGat/Alpha","repo":"project-alpha"}'
pjrun
check "letter case in the remote of a rule makes no difference" [ "$RC|$(routed)" = "0|alpha" ]

nothing_made() { [ ! -e "$H/.ssh" ] && [ ! -e "$H/.claudesync.d" ] && ! grep -qE 'repo (create|deploy-key)' "$STUB_DIR/gh.log" && [ -z "$(find "$H/.config/claude-memsync" -mindepth 1 ! -name routes.json)" ]; }
rules_refused() {
  [ "$RC" -eq 1 ] && cmp -s "$BASE/fnc.orig" "$H/.config/claude-memsync/routes.json" && [ "$(grep -c '^ERROR: ' <<<"$OUT")" -eq 1 ] \
    && grep -qE '^ERROR: cannot read the rules in .*routes\.json .*left as it is$' <<<"$OUT" && nothing_made
}
BADN=0
for body in '{ not json' '{"routes":{}}' '{"routes":["x"]}' '{"routes":null}' '{"routes":[{"repo":1}]}' '{"routes":[{"repo":"project-alpha","remote":null}]}' \
  '{"Routes":[{"remote":"github.com/gitgat/alpha","repo":"project-alpha"}]}' '{"routes":[{"remote":"github.com/gitgat/alpha","Repo":"project-alpha"}]}' \
  '{"routes":[{"remote":"github.com/gitgat/alpha","aliases":"x","repo":"project-alpha"}]}' '{"routes":[{"repo":"project-alpha"}]}' \
  '{"routes":[{"folder":"-x","aliases":["github.com/gitgat/alpha"],"repo":"project-alpha"}]}'; do
  BADN=$((BADN + 1))
  pjhome "fnc-bad$BADN" alpha
  mkdir -p "$H/.config/claude-memsync"; printf '%s\n' "$body" >"$H/.config/claude-memsync/routes.json"
  cp "$H/.config/claude-memsync/routes.json" "$BASE/fnc.orig"
  pjrun --dry-run
  check "routes.json $body (dry run): exit 1, one line, file unchanged, nothing made" rules_refused
  pjrun
  check "routes.json $body (real run): the same" rules_refused
done
pjhome fnc13 alpha
mkdir -p "$H/.config/claude-memsync"; ln -s "$H/nowhere.json" "$H/.config/claude-memsync/routes.json"
pjrun --dry-run
check "routes.json as a dangling symlink ends the run before anything is planned" \
  bash -c "[ $RC -eq 1 ] && grep -q 'routes.json is a dangling symlink; it is left as it is' <<<\"\$1\" && ! grep -qx '== Plan' <<<\"\$1\"" _ "$OUT"
pjhome fnc14 alpha
mkdir -p "$H/.config/claude-memsync"; printf '{"repos":{}}\n' >"$H/.config/claude-memsync/routes.json"
pjrun --dry-run
check "a routes.json with no \"routes\" key has no rules" [ "$RC|$(outcount "  selected projects: none")" = "0|1" ]

chosen_lines() { grep -E '^  (selected projects|skipped by choice|found, not chosen)|^    .*  --project ' <<<"$(sed -n '/^== Plan: workspaces/,/^== Plan$/p' <<<"$OUT")" || true; }
pjhome fnc15 alpha beta gamma
pjrun --dry-run --project beta
DRYL="$(chosen_lines)"
pjrun --project beta
check "a dry run and a real run print the same selected and not-chosen lines" \
  bash -c '[ "$1" = "$2" ] && grep -qx "  selected projects: beta" <<<"$1" && grep -q -- "--project alpha\$" <<<"$1" && grep -q -- "--project gamma\$" <<<"$1"' _ "$DRYL" "$(chosen_lines)"

echo "--- selection: --project / --skip-project"
pjhome sel alpha beta gamma delta
pjrun --dry-run --project beta --project gamma
check "dry run with --project: the plan shows what was selected and what was found and not chosen" bash -c "[ $RC -eq 0 ] && grep -qx '  selected projects: beta gamma' <<<\"\$1\" && ! grep -q 'skipped by choice' <<<\"\$1\" && grep -qxF '    $H/code/alpha  --project alpha' <<<\"\$1\" && grep -qxF '    $H/code/delta  --project delta' <<<\"\$1\" && ! grep -q 'would check example-org/mem-project-alpha' <<<\"\$1\"" _ "$OUT"
check "dry run with --project changes nothing" bash -c "[ ! -e '$H/.ssh' ] && [ ! -e '$H/.claudesync.d' ] && ! grep -qE 'repo (create|deploy-key)' '$STUB_DIR/gh.log'"
pjrun --project beta --project gamma
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "--project: exits 0 and only the named projects (and the workspace repo) get repos" bash -c "[ $RC -eq 0 ] && [ \"$(created)\" = 'mem-project-beta mem-project-code-workspace mem-project-gamma ' ]"
check "--project: only the named projects get routes" bash -c "[ \"$(routed)\" = 'beta gamma' ]"
check "--project: skipped projects get no key and no sync dir" bash -c "[ ! -e '$H/.ssh/mem-project-alpha_ed25519' ] && [ ! -e '$H/.claudesync.d/project-delta' ] && [ -e '$H/.claudesync.d/project-beta' ]"
pjhome sel2 alpha beta gamma delta
pjall --dry-run --skip-project alpha --skip-project delta
check "--skip-project (dry run): the plan selects every project but the skipped ones" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -qE 'selected projects: beta gamma' && printf '%s\n' \"\$1\" | grep -qE 'skipped by choice: alpha delta'" _ "$OUT"
pjhome sel4 alpha beta
pjall --skip-project alpha
check "--skip-project (real run): the skipped project gets no repo, key, sync dir or route" bash -c "[ $RC -eq 0 ] && [ \"$(created)\" = 'mem-project-beta mem-project-code-workspace ' ] && [ \"$(routed)\" = 'beta' ] && [ ! -e '$H/.ssh/mem-project-alpha_ed25519' ] && [ ! -e '$H/.claudesync.d/project-alpha' ]"
pjhome sel3 alpha beta
pjrun --dry-run
check "neither flag on a new host: none is selected, each is listed, nothing is said to be skipped by choice" bash -c "[ $RC -eq 0 ] && grep -qx '  selected projects: none' <<<\"\$1\" && grep -qxF '    $H/code/alpha  --project alpha' <<<\"\$1\" && grep -qxF '    $H/code/beta  --project beta' <<<\"\$1\" && ! grep -q 'skipped by choice' <<<\"\$1\" && grep -q 'own projects found: alpha beta' <<<\"\$1\"" _ "$OUT"
pjrun --project nosuch --project beta
check "an unknown --project name is an error that lists the known names, and nothing is created" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -qE \"unknown project 'nosuch' .*alpha.*beta\" && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
pjrun --skip-project nosuch
check "an unknown --skip-project name is an error too" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -qE \"unknown project 'nosuch' .*alpha\"" _ "$OUT"
selected() { # selected skipped: what the plan says was chosen, to the end of the line
  [ "$RC" -eq 0 ] && grep -qx "  selected projects: $1" <<<"$OUT" && grep -qx "  skipped by choice: $2" <<<"$OUT"
}
pjhome sel6 alpha beta gamma
pjrun --dry-run --project alpha --project beta --skip-project beta
check "--project with --skip-project: the named ones, less the skipped one" selected alpha beta
pjrun --dry-run --skip-project Beta --project alpha --project beta
check "--skip-project before --project, in another case: the same choice" selected alpha beta
pjrun --dry-run --project alpha --skip-project beta
check "--skip-project of a project that --project does not name: no error, it stays out" selected alpha beta
pjrun --dry-run --project alpha --skip-project alpha
check "one name in both flags: --skip-project wins" selected none alpha
check "... and the checkout that neither flag names is listed as not chosen" grep -qxF "    $H/code/beta  --project beta" <<<"$OUT"
check "... and so is the third one" grep -qxF "    $H/code/gamma  --project gamma" <<<"$OUT"
pjrun --project alpha --skip-project nosuch
check "both flags, one name unknown: an error that lists the known names, and nothing is created" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -qE \"unknown project 'nosuch' .*alpha\" && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
pjrun --project Alpha --dry-run
check "project names match case-insensitively, as repo names are lowercased" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -q 'selected projects: alpha'" _ "$OUT"
pjhome sel5 alpha beta gamma
pjrun --project alpha --project beta --skip-project beta
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "both flags (real run): only what is named and not skipped gets a repo, a key, a sync dir and a route" bash -c "[ $RC -eq 0 ] && [ \"$(created)\" = 'mem-project-alpha mem-project-code-workspace ' ] && [ \"$(routed)\" = 'alpha' ] && [ -e '$H/.ssh/mem-project-alpha_ed25519' ] && [ -e '$H/.claudesync.d/project-alpha' ] && [ ! -e '$H/.ssh/mem-project-beta_ed25519' ] && [ ! -e '$H/.claudesync.d/project-beta' ] && [ ! -e '$H/.ssh/mem-project-gamma_ed25519' ] && [ ! -e '$H/.claudesync.d/project-gamma' ]"

echo "--- the dry run's plan says for every repo what would happen to it"
planline() { printf '%s\n' "$OUT" | sed -n '/repos (private, in/,/deploy keys/p' | grep "^    $1 "; }
planned() { planline "$1" | grep -qF -- "; $2"; }
repostate() { # name [file...]: the repo exists; with files, they are its root listing
  local n="$1" f sep=""; shift
  echo '{"private": true, "visibility": "private"}' >"$STUB_DIR/ghstate/$n.json"
  [ $# -gt 0 ] || return 0
  { printf '['; for f in "$@"; do printf '%s{"name": "%s"}' "$sep" "$f"; sep=", "; done; printf ']\n'; } >"$STUB_DIR/ghstate/$n.contents"
}
pjhome lbl alpha beta gamma delta epsilon zeta eta theta iota kappa lambda
repostate mem-personal .age-recipients .gitattributes .gitignore projects
repostate mem-project-epsilon .age-recipients .gitattributes .gitignore
repostate mem-project-zeta .age-recipients projects
echo '{"private": false, "visibility": "public"}' >"$STUB_DIR/ghstate/mem-project-zeta.json"
repostate mem-project-eta; echo 'no list' >"$STUB_DIR/ghstate/mem-project-eta.contents"
repostate mem-project-theta .age-recipients .gitattributes .gitignore
repostate mem-project-kappa .age-recipients .gitattributes .gitignore joins
repostate mem-project-lambda .age-recipients projects
repostate mem-project-beta
repostate mem-project-gamma .age-recipients .gitattributes .gitignore
repostate mem-project-delta README.md
mkdir -p "$H/.local/state/claude-memsync-bootstrap"; : >"$H/.local/state/claude-memsync-bootstrap/testmac.init.project-epsilon"
: >"$H/.local/state/claude-memsync-bootstrap/testmac.init.project-iota"; : >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-theta"
: >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-lambda"
mkdir -p "$H/.claudesync.d/project-epsilon" "$H/.claudesync.d/project-iota"
for w in epsilon iota; do echo "github.com/gitgat/$w" >"$H/.local/state/claude-memsync-bootstrap/testmac.owner.project-$w"; done   # as the run that set them up leaves it
ORGARGS=(--org-token-cmd "secret-tool read x"); pjall --dry-run; ORGARGS=(--org-token-file "$BASE/orgtoken")
[ "$RC" -eq 0 ] || echo "$OUT" | tail -8
check "a repo with recipients and notes: would join" planned mem-personal "would join"
check "a repo that is not there: would create" planned mem-project-alpha "would create"
check "a repo that is there and empty: would set up" planned mem-project-beta "would set up"
check "a repo with nothing but init files: likely to fail" planned mem-project-gamma "likely to fail"
check "a repo with files and no recipient list: will fail" planned mem-project-delta "will fail"
check "a repo this script has set up on this host: already set up" planned mem-project-epsilon "already set up"
check "a repo that is not private: will fail, whatever it holds" planned mem-project-zeta "will fail: it is not private"
check "a file list that is no list: not checked" planned mem-project-eta "not checked"
check "a repo whose set-up here did not finish: the reason stays, and the line says that the host may be this one" planned mem-project-theta "likely to fail: another host set it up but has pushed no notes yet (an earlier run here did not finish, so that host may be this one)"
check "a repo with notes whose set-up here did not finish: would join, and the line says so" planned mem-project-lambda "would join: a member host has to accept (an earlier run here did not finish)"
check "a repo that was set up here and is gone: would create it again, then likely fail" planned mem-project-iota "would create it again, then likely fail: it was set up on this host"
check "join requests are not notes: likely to fail" planned mem-project-kappa "likely to fail"
check "the plan does not print the org token, nor pass it as an argument" bash -c "! printf '%s\n' \"\$1\" | grep -qF -- '$ORGTOK' && ! grep -qF -- '$ORGTOK' '$STUB_DIR/gh.log'" _ "$OUT"
check "no line of a dry run's plan says 'created if missing'" bash -c "[ $RC -eq 0 ] && ! printf '%s\n' \"\$1\" | grep -q 'created if missing'" _ "$OUT"
check "the token command does not run once per repo" bash -c "[ \$(wc -l <'$STUB_DIR/tool.log') -le 3 ]"
check "the labels come from reads only: every gh call of the dry run is one of the known reads" bash -c "grep -q '^gh api repos/' '$STUB_DIR/gh.log' && ! grep -vE '^gh (auth status|api user/orgs --paginate --jq [^ ]+|api repos/example-org/[a-z-]+(/contents)?)\$' '$STUB_DIR/gh.log'"
STUB_NO_CONTENTS=1 pjall --dry-run
check "a token that may not read contents: not checked, and the dry run goes on" bash -c "[ $RC -eq 0 ]"
check "a token that may not read contents: the line says so" planned mem-personal "not checked"
STUB_401=1 pjall --dry-run
check "GitHub does not answer: not checked, never 'would create'" bash -c "[ $RC -eq 0 ]"
check "GitHub does not answer: the line of a repo says so" planned mem-project-alpha "not checked"
STUB_401=3 pjall --dry-run
check "a rate limit whose text holds the digits 404: not checked" planned mem-project-alpha "not checked"
newhome lblapp
ORGARGS=(); runboot --host testhost --role homelab --dry-run --org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem"; ORGARGS=(--org-token-file "$BASE/orgtoken")
check "--org-app before the first build: no token yet, so not checked" planned mem-personal "not checked"

echo "--- --jobs: bounds"
pjhome jb alpha
for J in 0 9 x -1 ''; do
  pjrun --dry-run --jobs "$J"
  check "--jobs '$J' is a usage error (exit 2)" bash -c "[ $RC -eq 2 ] && printf '%s\n' \"\$1\" | grep -q -- '--jobs must be'" _ "$OUT"
done
pjrun --dry-run --jobs 8
check "--jobs 8 (the maximum) is accepted" [ "$RC" -eq 0 ]

echo "--- parallel: --jobs 4 ends in the same state as --jobs 1, in plan order, and the first init runs alone"
PLAN6="-- mem-personal -- mem-project-code-workspace -- mem-project-alpha -- mem-project-beta -- mem-project-delta -- mem-project-epsilon -- mem-project-gamma -- mem-project-zeta "
pjhome par alpha beta gamma delta epsilon zeta
STUB_SLOW=mem-project-alpha STUB_IDENTITY_EXCL=1 pjall --jobs 1
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
OUT1="$OUT"; RC1=$RC; snapshot >"$BASE/par1.snap"
pjhome par alpha beta gamma delta epsilon zeta
STUB_SLOW=mem-project-alpha STUB_IDENTITY_EXCL=1 pjall --jobs 4
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
OUT4="$OUT"; snapshot >"$BASE/par4.snap"
check "--jobs 1 and --jobs 4 both exit 0, although two racing first inits would fail (the first init runs alone)" bash -c "[ $RC1 -eq 0 ] && [ $RC -eq 0 ]"
check "--jobs 4: all six projects have a repo, a key, a sync dir and a route" bash -c "grep -q '^created: mem-project-alpha mem-project-beta mem-project-code-workspace mem-project-delta mem-project-epsilon mem-project-gamma mem-project-zeta ' '$BASE/par4.snap' && [ \"$(routed)\" = 'alpha beta delta epsilon gamma zeta' ]"
check "--jobs 4: repos, keys, ssh config, sync dirs, state marks, routes and memsync calls are identical to --jobs 1" bash -c "grep -q '^created: mem-project' '$BASE/par4.snap' && diff '$BASE/par1.snap' '$BASE/par4.snap'"
check "--jobs 4: the blocks come in plan order, once per phase, although the first project is the slowest" bash -c "[ \"$(blocks "$OUT4")\" = '$PLAN6$PLAN6' ]"
check "a block is contiguous: nothing of another repo between a header and its last line" bash -c "printf '%s\n' \"\$1\" | awk '/^== / {cur=\"\"; next} /^-- mem-/ {cur=\$2; next} cur != \"\" && /mem-(personal|project-[a-z-]+)/ { for (i=1;i<=NF;i++) if (\$i ~ /^mem-(personal|project-)/ && \$i != cur) bad=1 } END {exit bad}'" _ "$OUT4"
NORM='s/age1[a-z0-9]+/AGE/g; s/fingerprint: .*/fingerprint: FP/; s/--fingerprint "[0-9a-f ]+"/--fingerprint FP/; s/up to [0-9]+ at once/up to N at once/; s,/claude-memsync/build\.[A-Za-z0-9]{6},/claude-memsync/build.X,g'
printf '%s\n' "$OUT4" | sed -E "$NORM" >"$BASE/ord4.txt"; printf '%s\n' "$OUT1" | sed -E "$NORM" >"$BASE/ord1.txt"
check "the output of --jobs 4 and --jobs 1 is the same text (apart from generated keys)" diff "$BASE/ord1.txt" "$BASE/ord4.txt"

echo "--- parallel: nothing new starts once a finished job has failed"
pjhome npa '!abad' zlater
pjall --jobs 2
check "a repo that failed while another was still running: the next repo is not started" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'not attempted after the failure: mem-project-zlater' && [ ! -e '$H/.ssh/mem-project-zlater_ed25519' ]" _ "$OUT"

echo "--- interrupts: INT and TERM stop the jobs, leave nothing running, and a re-run resumes"
sigcase() { # name jobs signal expected-rc [second-signal, 0.1 s later] [file|app: how the org token is given]
  local nm="$1" jb="$2" sg="$3" erc="$4" sg2="${5:-}" mode="${6:-file}" want pid rc n alive t AUTH
  pjhome "$nm" alpha beta gamma; fstok
  mkdir -p "$BASE/$nm.tmp"; rm -f "$STUB_DIR/slow.pids"
  if [ "$mode" = app ]; then AUTH=(--org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem")
  else AUTH=(--org-token-file "$TF" --delete-org-token-file); fi
  want=$((jb * 2)); [ "$want" -le 8 ] || want=8
  set -m
  (HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_SLOW_INIT=60 STUB_SLOW_MATCH=project- TMPDIR="$BASE/$nm.tmp" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" GIT_CONFIG_NOSYSTEM=1 \
    BOOTSTRAP_APP_API_BASE="http://127.0.0.1:$APIPORT" CLAUDE_UTILS_URL="https://example.invalid/claude-utils.git" \
    exec python3 -I -c 'import os, signal, sys; signal.signal(signal.SIGINT, signal.SIG_DFL); os.execvp(sys.argv[1], sys.argv[1:])' \
    "$BASH" "$ROOT/scripts/bootstrap.sh" --sha "$SHA" "${REQ[@]}" --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat \
    --all-projects --yes --jobs "$jb" "${AUTH[@]}" </dev/null >"$BASE/$nm.out" 2>&1) &
  pid=$!
  set +m
  for _ in $(seq 1 480); do n="$({ wc -l <"$STUB_DIR/slow.pids"; } 2>/dev/null || echo 0)"; [ "${n:-0}" -ge "$want" ] && break; sleep 0.5; done
  kill -"$sg" "$pid" 2>/dev/null || true
  if [ -n "$sg2" ]; then sleep 0.1; kill -"$sg2" "$pid" 2>/dev/null || true; fi
  set +e; wait "$pid"; rc=$?; set -e
  alive=0
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    alive=0
    for t in $(cat "$STUB_DIR/slow.pids" 2>/dev/null); do kill -0 "$t" 2>/dev/null && alive=$((alive + 1)); done
    [ "$alive" -eq 0 ] && break; sleep 0.5
  done
  SIG_PIDS="$(wc -l <"$STUB_DIR/slow.pids" 2>/dev/null || echo 0)"
  local tag="$sg${sg2:+ then $sg2 0.1 s later} at --jobs $jb ($mode)"
  check "$tag: exits $erc with ${SIG_PIDS//[[:space:]]/} stub processes started (at least $want)" bash -c "[ $rc -eq $erc ] && [ ${SIG_PIDS//[[:space:]]/} -ge $want ]"
  check "$tag: no job process (stub, sleep) is left running" [ "$alive" -eq 0 ]
  check "$tag: the run's temp dir (job output, minted org token) is gone" bash -c "[ -z \"\$(ls -A '$BASE/$nm.tmp')\" ]"
  if [ "$mode" = app ]; then
    check "$tag: the admin app entry is removed from apps.json" bash -c "! grep -qs memsync-admin '$H/.config/claude-memsync/apps.json'"
  else
    check "$tag: the --delete-org-token-file file is deleted" bash -c "[ ! -e '$TF' ]"
  fi
}
sigcase sg4 4 INT 130
runboot --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --all-projects --yes --jobs 2
check "after INT at --jobs 4 the same command resumes and completes" bash -c "[ $RC -eq 0 ] && [ -d '$H/.claudesync.d/project-gamma' ] && [ -d '$H/.claudesync.d/project-alpha' ]"
sigcase sg1 1 TERM 143
mkdir -p "$H/.claudesync.d/project-alpha/half" "$H/.local/state/claude-memsync-bootstrap"; : >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-alpha"
# without --yes (here: no terminal) and on a dry run the dir is not touched
runboot --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --all-projects --jobs 2 --dry-run
set +e; OUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" "$BASH" "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --org-token-file "$BASE/orgtoken" "${REQ[@]}" --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --all-projects </dev/null 2>&1)"; RC=$?; set -e
check "a dry run and a refused confirmation leave the half-made sync dir exactly where it is" bash -c "[ $RC -ne 0 ] && [ -d '$H/.claudesync.d/project-alpha/half' ] && ! ls -d '$H/.claudesync.d'/project-alpha.half-made.* >/dev/null 2>&1"
runboot --host testmac --role personal-dev --workspace "$H/code" --own-owner gitgat --all-projects --yes --jobs 2
check "after TERM at --jobs 1 (with a half-made sync dir of an interrupted init) the same command resumes and completes" bash -c "[ $RC -eq 0 ] && [ -d '$H/.claudesync.d/project-gamma' ] && [ ! -e '$H/.claudesync.d/project-alpha/half' ] && printf '%s\n' \"\$1\" | grep -q 'half-made'" _ "$OUT"
check "... and the half-made dir was moved aside, not deleted" bash -c "[ -d \"\$(ls -d '$H/.claudesync.d'/project-alpha.half-made.* | head -n1)/half\" ]"

echo "--- a half-made sync dir that holds work is never moved"
pjhome hm alpha
mkdir -p "$H/.claudesync.d/project-alpha" "$H/.local/state/claude-memsync-bootstrap"
git -C "$H/.claudesync.d/project-alpha" init -q -b main; echo work >"$H/.claudesync.d/project-alpha/note.md"; git -C "$H/.claudesync.d/project-alpha" add -A
git -C "$H/.claudesync.d/project-alpha" -c user.name=t -c user.email=t@example.invalid commit -q -m "unpushed work"
: >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-alpha"   # a stale mark
UNP="$(git -C "$H/.claudesync.d/project-alpha" log --branches --not --remotes --format=%H)"
pjall --jobs 2
check "a stale initing mark next to a dir with an unpushed commit: refused, with a clear message, nothing created" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -qi 'not on any remote' && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
check "... the dir and the commit are intact, and nothing was moved aside" bash -c "[ \"\$(git -C '$H/.claudesync.d/project-alpha' log --branches --not --remotes --format=%H)\" = '$UNP' ] && [ -f '$H/.claudesync.d/project-alpha/note.md' ] && ! ls -d '$H/.claudesync.d'/project-alpha.half-made.* >/dev/null 2>&1"
pjhome hm2 alpha
mkdir -p "$H/.claudesync.d/project-alpha/half" "$H/.local/state/claude-memsync-bootstrap" "$H/.config/claude-memsync"
: >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-alpha"
printf '{"repos":{"project-alpha":{"config":"%s/.claudesync.d/project-alpha/config.json","kind":"project","remote":"mem-project-alpha"}},"routes":[],"default":"deny"}\n' "$H" >"$H/.config/claude-memsync/routes.json"
pjall --jobs 2
check "a dir that a routes.json this script did not write refers to: refused, left alone" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'routes.json' && [ -d '$H/.claudesync.d/project-alpha/half' ]" _ "$OUT"

echo "--- a half-made sync dir: the guard fails closed"
hmprep() { # name: a HOME with a stale initing mark for project-alpha; sets D
  pjhome "$1" alpha; D="$H/.claudesync.d/project-alpha"
  mkdir -p "$H/.claudesync.d" "$H/.local/state/claude-memsync-bootstrap"
  : >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-alpha"
}
hmrefused() { # label: the run was refused and the dir is still where it was
  check "$1" bash -c "[ $RC -ne 0 ] && [ -d '$D' ] && ! ls -d '$H/.claudesync.d'/project-alpha.half-made.* >/dev/null 2>&1 && ! grep -q 'repo create' '$STUB_DIR/gh.log'"
}
gitq() { git -C "$D" -c user.name=t -c user.email=t@example.invalid "$@"; }
hmprep hc1; mkdir -p "$D/.git"; : >"$D/note"
pjall --jobs 2
hmrefused "a corrupt .git (git cannot read it; an enclosing repo must not be consulted): refused, dir left alone"
check "... with a message that says why" bash -c "printf '%s\n' \"\$1\" | grep -q 'cannot read its git state'" _ "$OUT"
hmprep hc2; git init -q -b main "$D"; echo a >"$D/f"; gitq add f; gitq commit -q -m c; git -C "$D" remote add origin "$BASE/remotes/mem-project-alpha.git"
git -C "$D" push -q origin main 2>/dev/null; git -C "$D" fetch -q origin 2>/dev/null; echo b >"$D/f"; gitq stash -q
pjall --jobs 2
hmrefused "a stash (work that only exists there): refused, dir left alone"
check "... naming the stash" bash -c "printf '%s\n' \"\$1\" | grep -qi 'stash'" _ "$OUT"
hmprep hc3; git clone -q "$BASE/remotes/mem-project-alpha.git" "$D" 2>/dev/null; echo x >"$D/untracked"
pjall --jobs 2
hmrefused "an uncommitted file in the dir: refused, dir left alone"
check "... naming the uncommitted changes" bash -c "printf '%s\n' \"\$1\" | grep -qi 'uncommitted'" _ "$OUT"
hmprep hc4; mkdir -p "$D/.state"; : >"$D/.state/daemon.lock"
python3 -I -c 'import fcntl, sys, time; f = open(sys.argv[1], "w"); fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB); print("held", flush=True); time.sleep(120)' "$D/.state/daemon.lock" >"$BASE/lockheld.out" &
LKPID=$!
for _ in $(seq 1 50); do [ -s "$BASE/lockheld.out" ] && break; sleep 0.1; done
pjall --jobs 2
kill "$LKPID" 2>/dev/null || true; wait "$LKPID" 2>/dev/null || true
hmrefused "a sync dir whose daemon lock is held: refused, dir left alone"
check "... naming the lock" bash -c "printf '%s\n' \"\$1\" | grep -qi 'lock'" _ "$OUT"
hmprep hc5; git clone -q "$BASE/remotes/mem-project-alpha.git" "$D" 2>/dev/null
pjall --jobs 2
check "a clean clone with nothing unpushed is moved aside (not deleted) and the run completes" bash -c "[ $RC -eq 0 ] && ls -d '$H/.claudesync.d'/project-alpha.half-made.* >/dev/null 2>&1 && [ -d '$H/.claudesync.d/project-alpha' ]"
for form in tilde symlink; do
  hmprep "hr$form"; mkdir -p "$D/half"
  mkdir -p "$H/.config/claude-memsync"
  # shellcheck disable=SC2088  # the literal ~ is the point: the script must expand it
  if [ "$form" = tilde ]; then ref='~/.claudesync.d/project-alpha/config.json'; else ln -s "$H/.claudesync.d" "$H/linkd"; ref="$H/linkd/project-alpha/config.json"; fi
  printf '{"repos":{"project-alpha":{"config":"%s","kind":"project","remote":"mem-project-alpha"}},"routes":[],"default":"deny"}\n' "$ref" >"$H/.config/claude-memsync/routes.json"
  pjall --jobs 2
  hmrefused "a routes.json that names the dir as $form is recognised: refused, dir left alone"
done
hmprep hr4; mkdir -p "$D/half" "$H/.config/claude-memsync"
printf '{"x":"/\\u0000bad","repos":{"project-alpha":{"config":"%s/.claudesync.d/project-alpha/config.json"}}}\n' "$H" >"$H/.config/claude-memsync/routes.json"
pjall --jobs 2
hmrefused "a routes.json with a string Python cannot resolve (a null byte) still names the dir: refused, dir left alone"
check "... by the guard, which names routes.json" grep -q 'routes.json.*refusing to move it' <<<"$OUT"
hmprep hr5; mkdir -p "$D/half" "$H/.config/claude-memsync"
printf '{"repos":{"project-alpha":{"config":"project-alpha/config.json"}}}\n' >"$H/.config/claude-memsync/routes.json"
pjall --jobs 2
hmrefused "a relative config path (resolved against the daemon's directory, so unknowable here): refused, dir left alone"
check "... by the guard too" grep -q 'routes.json.*refusing to move it' <<<"$OUT"
hmprep hr6; mkdir -p "$D/half" "$H/.config/claude-memsync"; ln -s "$H/no-such-routes" "$H/.config/claude-memsync/routes.json"
pjall --jobs 2
hmrefused "a dangling symlink as routes.json is not skipped: refused, dir left alone"
check "... naming the dangling routes.json" grep -q 'routes.json is a dangling symlink' <<<"$OUT"
hmprep hl2; mkdir -p "$D/.state"; ln -s "$H/no-such-lock" "$D/.state/daemon.lock"
pjall --jobs 2
hmrefused "a dangling symlink as daemon.lock is not skipped: refused, dir left alone"
hmprep hl3; mkdir -p "$D/.state/daemon.lock"
pjall --jobs 2
hmrefused "a daemon.lock that cannot be opened: refused, dir left alone"
check "... saying the lock could not be checked" bash -c "printf '%s\n' \"\$1\" | grep -q 'could not check the daemon lock'" _ "$OUT"
hmprep hd1; git init -q -b main "$D"; echo a >"$D/f"; gitq add f; gitq commit -q -m c1; git -C "$D" remote add origin "$BASE/remotes/mem-project-alpha.git"
git -C "$D" push -q origin main 2>/dev/null; git -C "$D" fetch -q origin 2>/dev/null; gitq checkout -q --detach; echo b >>"$D/f"; gitq commit -q -am c2
pjall --jobs 2
hmrefused "a detached HEAD with a commit on no branch and no remote: refused, dir left alone"
for st in rebase-merge rebase-apply MERGE_HEAD; do
  hmprep "hs$st"; git clone -q "$BASE/remotes/mem-project-alpha.git" "$D" 2>/dev/null
  if [ "$st" = MERGE_HEAD ]; then : >"$D/.git/MERGE_HEAD"; else mkdir -p "$D/.git/$st"; fi
  pjall --jobs 2
  hmrefused "a dir in the middle of a $st: refused, dir left alone"
done
hmprep hr3; mkdir -p "$D/half" "$H/.config/claude-memsync"
printf '%s\n' "{ not json" >"$H/.config/claude-memsync/routes.json"
pjall --jobs 2
hmrefused "a routes.json that cannot be parsed (not written by this script) is not trusted: refused, dir left alone"
check "... saying that its rules cannot be read" grep -q 'cannot read the rules in .*routes.json' <<<"$OUT"
# personal-dev ends at discovery; a role without it reaches the half-made guard's own refusal
newhome hr7; D="$H/.claudesync.d/personal"
mkdir -p "$D/half" "$H/.local/state/claude-memsync-bootstrap" "$H/.config/claude-memsync"
: >"$H/.local/state/claude-memsync-bootstrap/testhost.initing.personal"
printf '%s\n' "{ not json" >"$H/.config/claude-memsync/routes.json"
runboot --host testhost --role homelab --yes
check "homelab, a half-made dir and a routes.json that cannot be parsed: the guard refuses, dir left alone" \
  bash -c "[ $RC -ne 0 ] && [ -d '$D/half' ] && ! ls -d '$H/.claudesync.d'/personal.half-made.* >/dev/null 2>&1 && ! grep -q 'repo create' '$STUB_DIR/gh.log' && grep -q 'cannot tell whether .*routes.json (which this bootstrap did not write) names' <<<\"\$1\"" _ "$OUT"

newhome hr8; D="$H/.claudesync.d/personal"
mkdir -p "$D/half" "$H/.local/state/claude-memsync-bootstrap" "$H/.config/claude-memsync"
: >"$H/.local/state/claude-memsync-bootstrap/testhost.initing.personal"
ln -s "$H/no-such-routes" "$H/.config/claude-memsync/routes.json"
runboot --host testhost --role homelab --yes
check "homelab, a half-made dir and a dangling routes.json: the guard refuses, dir left alone" \
  bash -c "[ $RC -ne 0 ] && [ -d '$D/half' ] && ! ls -d '$H/.claudesync.d'/personal.half-made.* >/dev/null 2>&1 && grep -q 'routes.json.*refusing to move' <<<\"\$1\"" _ "$OUT"

echo "--- routes.json backups are timestamped and never overwritten"
pjhome rb alpha
BOOTSTRAP_ASIDE_STAMP=20260101T000000Z pjall --jobs 4
mkgit "$H/code/beta" "git@github.com:gitgat/beta.git"; mkbare mem-project-beta
git config --file "$H/.gitconfig" "url.$BASE/remotes/mem-project-beta.git.insteadOf" "git@gh-mem-project-beta:$ORG/mem-project-beta.git"
BOOTSTRAP_ASIDE_STAMP=20260101T000000Z pjall --jobs 4
mkgit "$H/code/gamma" "git@github.com:gitgat/gamma.git"; mkbare mem-project-gamma
git config --file "$H/.gitconfig" "url.$BASE/remotes/mem-project-gamma.git.insteadOf" "git@gh-mem-project-gamma:$ORG/mem-project-gamma.git"
BOOTSTRAP_ASIDE_STAMP=20260101T000000Z pjall --jobs 4
RB="$H/.config/claude-memsync/routes.json"
check "two regenerations leave two backups, the second never overwriting the first, and no bare routes.json.bak" bash -c "[ -f '$RB.bak.20260101T000000Z' ] && [ -f '$RB.bak.20260101T000000Z.1' ] && [ ! -e '$RB.bak' ] && ! grep -q project-beta '$RB.bak.20260101T000000Z' && grep -q project-beta '$RB.bak.20260101T000000Z.1' && ! grep -q project-gamma '$RB.bak.20260101T000000Z.1'"

echo "--- patterns are anchored"
newhome an1
STUB_JOINREQ_ALREADY=2 runboot --host testhost --role homelab --yes
check "a line that merely contains the already-a-recipient words is not taken for the real message" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'printed no .fingerprint'" _ "$OUT"
newhome an2
ORGARGS=(--org-token-cmd "secret-tool read vault://vault/item/field")
STUB_401=2 BOOTSTRAP_RETRY_WAITS="0 0" BOOTSTRAP_TOKEN_AGE_BONUS=3600 runboot --host testhost --role homelab --yes
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "a failure that merely contains 401 inside another number (port 4010) is not an expired token" bash -c "[ $RC -ne 0 ] && ! printf '%s\n' \"\$1\" | grep -q 'probably expired'" _ "$OUT"

echo "--- an init interrupted after its push: the re-run finds the host already a recipient"
newhome jr
STUB_JOINREQ_ALREADY=1 runboot --host testhost --role homelab --yes
check "join request says already a recipient: that counts as joined, the run completes, no pending join is listed" bash -c "[ $RC -eq 0 ] && [ -e '$H/.local/state/claude-memsync-bootstrap/testhost.join.personal' ] && ! printf '%s\n' \"\$1\" | grep -q 'pending join requests'" _ "$OUT"

echo "--- an expired org token is named as such"
newhome tx
ORGARGS=(--org-token-cmd "secret-tool read vault://vault/item/field")
STUB_401=1 BOOTSTRAP_TOKEN_AGE_BONUS=3600 runboot --host testhost --role homelab --yes
check "a 401 an hour after the token was minted says the token has probably expired and the run resumes" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'org token has probably expired'" _ "$OUT"
newhome tx2
STUB_401=1 runboot --host testhost --role homelab --yes
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "a 401 on a fresh token does not claim it expired" bash -c "[ $RC -ne 0 ] && ! printf '%s\n' \"\$1\" | grep -q 'probably expired'" _ "$OUT"

echo "--- a second signal during the clean-up does not cut it short"
sigcase dsA 2 INT 130 INT file
sigcase dsB 2 INT 130 TERM app
sigcase dsC 2 INT 130 HUP file

echo "--- the org token is minted once, and a dry run creates nothing"
pjhome tk alpha beta gamma
KC="$BASE/keycount"; : >"$KC"
ORGARGS=(--org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "sh -c 'echo run >>$KC; cat $BASE/app.pem'")
pjall --jobs 4
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "--jobs 4 with an admin app: the key command ran exactly once for the whole run" bash -c "[ $RC -eq 0 ] && [ \$(wc -l <'$KC' | tr -d ' ') -eq 1 ]"
pjhome tmpd alpha
mkdir -p "$BASE/tmpd.tmp"; chmod 555 "$BASE/tmpd.tmp"
TMPDIR="$BASE/tmpd.tmp" pjall --dry-run --jobs 2
chmod 755 "$BASE/tmpd.tmp"
check "a dry run creates no temp dir or file (it works with an unwritable TMPDIR)" bash -c "[ $RC -eq 0 ] && [ -z \"\$(ls -A '$BASE/tmpd.tmp')\" ]"

echo "--- parallel: one repo fails, the others finish, every failure is reported"
pjhome fl alpha '!bad' beta '!worse' gamma
pjall --jobs 4
check "a failing repo makes the run exit nonzero" [ "$RC" -ne 0 ]
check "the failure is reported, by repo, in the summary" bash -c "printf '%s\n' \"\$1\" | grep -q 'ls-remote over gh-mem-project-bad failed' && printf '%s\n' \"\$1\" | grep -qE 'repo\(s\) failed: .*mem-project-bad'" _ "$OUT"
check "every repo is accounted for: finished, reported failed, or listed as not attempted" bash -c "for p in alpha beta gamma worse; do [ -d '$H/.claudesync.d/project-'\$p ] || printf '%s\n' \"\$1\" | grep -qE \"(failed:.*|not attempted after the failure:.*)mem-project-\$p\" || exit 1; done" _ "$OUT"
check "a repo started before the failure finished its steps (repo, deploy key, init)" bash -c "[ -d '$H/.claudesync.d/project-alpha' ]"
check "the failed repos were not marked initialised" bash -c "[ ! -e '$H/.local/state/claude-memsync-bootstrap/testmac.init.project-bad' ] && [ ! -e '$H/.claudesync.d/project-bad' ]"
check "a failed run does not go on to the service step" bash -c "! printf '%s\n' \"\$1\" | grep -q '== i. Service'" _ "$OUT"
mkbare mem-project-bad; mkbare mem-project-worse
CRE="$(grep -c 'repo create' "$STUB_DIR/gh.log" || true)"
pjall --jobs 4
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "after the cause is fixed the same command completes (exit 0)" [ "$RC" -eq 0 ]
check "... and the re-run creates nothing twice: no second repo create, no second deploy key for the ones that were done" bash -c "[ \$(grep -c 'repo create' '$STUB_DIR/gh.log') -eq $CRE ] && [ \$(grep -c 'deploy-key add' '$STUB_DIR/gh.log') -eq \$(ls '$H/.ssh' | grep -c '_ed25519\$') ] && printf '%s\n' \"\$1\" | grep -q 'project-alpha already initialised'" _ "$OUT"

echo "--- paste prompt: PROJECTS and SKIP_PROJECTS expand into repeated flags"
check "personal-dev-app: PROJECTS and SKIP_PROJECTS default to empty and are marked optional" bash -c "printf '%s\n' \"\$1\" | grep -qx -- '- PROJECTS = \"\"' && printf '%s\n' \"\$1\" | grep -qx -- '- SKIP_PROJECTS = \"\"' && [ \$(printf '%s\n' \"\$1\" | grep -A1 -E '^- (SKIP_)?PROJECTS = ' | grep -c 'optional; leave empty for none') -eq 2 ]" _ "$(docprompt personal-dev-app)"
pjdoc() { # name: a HOME for the personal-dev prompt with three own checkouts under a workspace
  newhome "$1"; prompt_setup; mkdir -p "$H/code"
  for w in alpha beta gamma; do mkgit "$H/code/$w" "git@github.com:example-user/$w.git"; done
}
pjdoc doc-pj1
DOC_WS="$H/code" DOC_PROJECTS="alpha beta" rundoc 3
check "PROJECTS=\"alpha beta\" becomes two --project flags: those two are selected, the third is found and not chosen" bash -c "[ $RC -eq 0 ] && grep -qx '  selected projects: alpha beta' <<<\"\$1\" && ! grep -q 'skipped by choice' <<<\"\$1\" && grep -qxF '    $H/code/gamma  --project gamma' <<<\"\$1\"" _ "$OUT"
pjdoc doc-pj2
DOC_WS="$H/code" DOC_SKIP="alpha" rundoc 3
check "SKIP_PROJECTS=\"alpha\" becomes --skip-project: alpha is skipped by choice, the other two are not chosen by that alone" bash -c "[ $RC -eq 0 ] && grep -qx '  selected projects: none' <<<\"\$1\" && grep -qx '  skipped by choice: alpha' <<<\"\$1\" && grep -qxF '    $H/code/beta  --project beta' <<<\"\$1\" && grep -qxF '    $H/code/gamma  --project gamma' <<<\"\$1\"" _ "$OUT"
pjdoc doc-pj3
DOC_WS="$H/code" DOC_PROJECTS="alpha beta" DOC_SKIP="beta" rundoc 3
check "PROJECTS=\"alpha beta\" with SKIP_PROJECTS=\"beta\": alpha is selected, beta is skipped by choice" selected alpha beta
check "... and the third is found and not chosen" grep -qxF "    $H/code/gamma  --project gamma" <<<"$OUT"
pjdoc doc-pj4
DOC_WS="$H/code" DOC_LITERAL=1 rundoc 3
check "the doc's own empty defaults (PROJECTS=\"\", SKIP_PROJECTS=\"\") run as written: none is chosen on a new host, nothing skipped by choice" bash -c "[ $RC -eq 0 ] && grep -qx '  selected projects: none' <<<\"\$1\" && grep -qxF '    $H/code/alpha  --project alpha' <<<\"\$1\" && ! grep -q 'skipped by choice' <<<\"\$1\"" _ "$OUT"

echo "--- exit codes: a missing, malformed or conflicting flag is a usage error (2); a runtime failure is 1"
newhome xc
# rawboot <args...>: the script with exactly these arguments (no defaults added); RAWSCRIPT names another copy of it
rawboot() {
  set +e
  OUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" GIT_CONFIG_NOSYSTEM=1 \
    CLAUDE_UTILS_URL="https://example.invalid/claude-utils.git" "$BASH" "${RAWSCRIPT:-$ROOT/scripts/bootstrap.sh}" "$@" </dev/null 2>&1)"
  RC=$?
  set -e
}
XB=(--host testhost --role homelab --sha "$SHA" --org-token-file "$BASE/orgtoken" --org "$ORG" --recovery-recipient "$PQREC")
without() { # flag: XB minus that flag and its value, into XA
  XA=(); local skip=0 a
  for a in "${XB[@]}"; do
    if [ "$skip" -eq 1 ]; then skip=0; continue; fi
    if [ "$a" = "$1" ]; then skip=1; continue; fi
    XA+=("$a")
  done
}
NOGIT="$(mktemp -d)"; mkdir "$NOGIT/scripts"; cp "$ROOT/scripts/bootstrap.sh" "$NOGIT/scripts/bootstrap.sh"   # outside any git checkout
for f in --host --role --org --recovery-recipient; do
  without "$f"; rawboot "${XA[@]}" --dry-run
  check "omitting $f exits 2 (usage), with a message naming it" bash -c "[ $RC -eq 2 ] && printf '%s\n' \"\$1\" | grep -q -- '$f'" _ "$OUT"
done
without --sha; RAWSCRIPT="$NOGIT/scripts/bootstrap.sh" rawboot "${XA[@]}" --dry-run
rm -f "$NOGIT/scripts/bootstrap.sh"; rmdir "$NOGIT/scripts" "$NOGIT"
check "omitting --sha outside a git checkout exits 2" bash -c "[ $RC -eq 2 ] && printf '%s\n' \"\$1\" | grep -q -- '--sha is required'" _ "$OUT"
rawboot "${XB[@]}" --host 'Bad_Host' --dry-run
check "a malformed --host exits 2" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --org 'bad org!' --dry-run
check "a malformed --org exits 2" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --sha zzz --dry-run
check "a malformed --sha exits 2" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --recovery-recipient age1classic --dry-run
check "a classic (non post-quantum) --recovery-recipient exits 2" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --role nosuch --dry-run
check "an unknown --role exits 2" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --keep-out-owner "$ORG" --dry-run
check "--org that is also a keep-out owner exits 2" [ "$RC" -eq 2 ]
rawboot --host testhost --role homelab --sha "$SHA" --org "$ORG" --recovery-recipient "$PQREC" --org-app 'bad name' --dry-run
check "a malformed --org-app exits 2" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --check-app memsync-check --check-app-id notnumeric --check-key-file "$BASE/check.pem" --dry-run
check "a malformed --check-app-id exits 2" [ "$RC" -eq 2 ]
rawboot --host testhost --role homelab --sha "$SHA" --org "$ORG" --recovery-recipient "$PQREC" --delete-org-token-file --org-token-cmd 'echo x' --dry-run
check "--delete-org-token-file with a token command and no token file exits 2" [ "$RC" -eq 2 ]
rawboot --host testhost --role homelab --sha "$SHA" --org "$ORG" --recovery-recipient "$PQREC" --org-token-cmd 'echo "x' --dry-run
check "an unbalanced quote in --org-token-cmd exits 2" [ "$RC" -eq 2 ]
# usage errors are found before the pause (exit 3) and before the token file is looked at (exit 1)
MISSING_KEY=(--check-app memsync-check --check-app-id 1 --check-key-file "$H/no-such-check.pem")
rawboot "${XB[@]}" --role personal-dev --workspace "$H/no-such-dir" "${MISSING_KEY[@]}" --dry-run
check "a --workspace that is not a directory plus a missing check key: exit 2, not the pause" [ "$RC" -eq 2 ]
mkdir -p "$H/wsgit/.git"
rawboot "${XB[@]}" --role personal-dev --workspace "$H/wsgit" "${MISSING_KEY[@]}" --dry-run
check "a --workspace that is itself a git checkout plus a missing check key: exit 2, not the pause" [ "$RC" -eq 2 ]
rawboot --host testhost --sha "$SHA" --org "$ORG" --recovery-recipient "$PQREC" --org-token-file "$BASE/orgtoken" "${MISSING_KEY[@]}" --dry-run
check "no --role plus a missing check key: exit 2, not the pause" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --host 'Bad_Host' "${MISSING_KEY[@]}" --dry-run
check "a bad --host plus a missing check key: exit 2, not the pause" [ "$RC" -eq 2 ]
rawboot "${XB[@]}" --project alpha "${MISSING_KEY[@]}" --dry-run
check "homelab with --project plus a missing check key: exit 2, not the pause" [ "$RC" -eq 2 ]
fstok; chmod 644 "$TF"
rawboot --host testhost --sha "$SHA" --org "$ORG" --recovery-recipient "$PQREC" --org-token-file "$TF" --delete-org-token-file --dry-run
check "no --role plus a token file with a bad mode: exit 2, not the token-file refusal" bash -c "[ $RC -eq 2 ] && [ -e '$TF' ]"
newhome xc2
STUB_PUBLIC=1 rawboot "${XB[@]}" --yes
check "a runtime failure (a repo that is not private) still exits 1" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'NOT private'" _ "$OUT"
check "a refused (public) repo gets no ssh alias" bash -c "! grep -qs 'Host gh-mem-infra-homelab' '$H/.ssh/config'"
pjhome wsg alpha; mkgit "$H/wsrepo" "git@github.com:gitgat/wsrepo.git"
runboot --host testmac --role personal-dev --workspace "$H/wsrepo" --own-owner gitgat --dry-run
check "a --workspace that is itself a git checkout (a bad flag value) exits 2" bash -c "[ $RC -eq 2 ] && printf '%s\n' \"\$1\" | grep -q 'is itself a git checkout'" _ "$OUT"

echo "--- positive confirmation: the same shape, everywhere"
PVB="$BASE/pvprebuilt"; mkdir -p "$PVB/twoline"; cp "$REAL/claude-memmerge" "$PVB/twoline/"
printf '#!/bin/sh\necho "claude-memsync v0.0.1"\necho "claude-memsync v9.9.9"\n' >"$PVB/twoline/claude-memsync"; chmod +x "$PVB/twoline/claude-memsync"
newhome pv1
NO_SHA=1 runboot --host testhost --role homelab --yes --prebuilt-dir "$PVB/twoline"
check "a prebuilt claude-memsync that prints more than one version line is refused" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'exactly one line' && [ ! -e '$H/.local/lib' ]" _ "$OUT"
newhome pv2
STUB_GIT_LS2=fail runboot --host testhost --role homelab --yes
check "an ls-remote that fails when the bootstrap asks if the repo has content stops the run (it is not read as empty)" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'cannot tell whether'" _ "$OUT"
newhome pv3
STUB_GIT_LS2=huge runboot --host testhost --role homelab --yes
check "an ls-remote with a long answer (SIGPIPE for a head-of-pipe reader) still means the repo has content: a join is requested" bash -c "[ $RC -eq 0 ] && grep -q 'join request --repo personal' '$STUB_DIR/memsync.log'" _ "$OUT"
newhome pv4
prompt_setup
STUB_PY_FAIL_REGISTRY=1 rundoc 2
check "a python error reading the registry from routes.json is a refusal, not 'no registry'" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -qi 'registry'" _ "$OUT"
newhome pv5
mkdir -p "$H/.config/claude-memsync"; printf 'pat\n' >"$BASE/realpat"; chmod 600 "$BASE/realpat"; ln -s "$BASE/realpat" "$H/.config/claude-memsync/github-token"
runboot --host testhost --role homelab --yes
check "a Metadata-read PAT file that is a symlink is not used (same checks as the other secret files)" bash -c "[ $RC -eq 0 ] && ! grep -rq githubTokenFile '$H/.claudesync.d' && printf '%s\n' \"\$1\" | grep -q 'no Metadata-read PAT'" _ "$OUT"
newhome pv6; TF="$BASE/pv6tok"; printf '%s\n' "$ORGTOK" >"$TF"; chmod 600 "$TF"
ORGARGS=(--org-token-file "$TF" --delete-org-token-file)
STUB_SWAP_TOKEN="$TF" STUB_SWAP_TO="$BASE/orgtoken" runboot --host testhost --role homelab --yes
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "an org token file that was swapped for a symlink during the run is not deleted at exit (it is no longer ours)" bash -c "[ -L '$TF' ] && [ -f '$BASE/orgtoken' ] && printf '%s\n' \"\$1\" | grep -q 'not deleting'" _ "$OUT"
newhome pv7
mkdir -p "$H/.config/claude-memsync"; ln -s "$H/not-created" "$H/.config/claude-memsync/denylist-personal.txt"
runboot --host testhost --role homelab --yes
check "a denylist that is a dangling symlink is refused and not written through" bash -c "[ $RC -ne 0 ] && [ ! -e '$H/not-created' ]" _ "$OUT"
newhome pv8
mkdir -p "$H/.config/claude-memsync"; printf 'this is not json\n' >"$H/.config/claude-memsync/apps.json"; chmod 600 "$H/.config/claude-memsync/apps.json"
ORGARGS=(--org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem")
runboot --host testhost --role homelab --yes
ORGARGS=(--org-token-file "$BASE/orgtoken")
check "an apps.json that cannot be read is a refusal that says so (not 'no entry')" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'cannot read .*apps.json' && ! grep -q Traceback <<<\"\$1\"" _ "$OUT"
if [ "$(id -u)" -ne 0 ]; then
  pjhome sd alpha; D="$H/.claudesync.d/project-alpha"
  mkdir -p "$D" "$H/.local/state/claude-memsync-bootstrap"; : >"$H/.local/state/claude-memsync-bootstrap/testmac.initing.project-alpha"; chmod 000 "$D"
  pjall --jobs 2
  chmod 755 "$D"
  check "a half-made dir that is mode 000 (its .git cannot be looked at) is not moved: all the guards run, one refuses" bash -c "[ $RC -ne 0 ] && [ -d '$D' ] && ! ls -d '$H/.claudesync.d'/project-alpha.half-made.* >/dev/null 2>&1" _ "$OUT"
else
  echo "SKIP    mode-000 half-made dir: chmod 000 does not block root"
fi
newhome pv9
BOOT_PATH="$(minipath sleep)"   # every tool but sleep; then a sleep that refuses fractions
printf '#!/bin/sh\ncase "$1" in *.*) echo "sleep: invalid time interval" >&2; exit 1 ;; esac\nexec "%s" "$@"\n' "$(type -P sleep)" >"$BOOT_PATH/sleep"; chmod +x "$BOOT_PATH/sleep"
runboot --host testhost --role homelab --dry-run
check "a sleep that cannot do fractional seconds is a missing prerequisite (the guard runner polls with sleep 0.05)" bash -c "[ $RC -eq 1 ] && printf '%s\n' \"\$1\" | grep -q 'missing prerequisite: sleep'" _ "$OUT"
BOOT_PATH=""

echo "--- routes.json: no answer, or a file that cannot be read, is a refusal"
newhome rj1
mkdir -p "$H/.config/claude-memsync"; ln -s "$H/nowhere/routes.json" "$H/.config/claude-memsync/routes.json"
runboot --host testhost --role homelab --yes
check "a routes.json that is a dangling symlink is refused, left as it is, and nothing is written through it" bash -c "[ $RC -ne 0 ] && [ -L '$H/.config/claude-memsync/routes.json' ] && [ ! -e '$H/nowhere' ] && ! ls '$H/.config/claude-memsync'/routes.json.bak* >/dev/null 2>&1 && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
if [ "$(id -u)" -ne 0 ]; then
  newhome rj2
  mkdir -p "$H/.config/claude-memsync" "$H/locked"; printf '{"registry":"x"}\n' >"$H/locked/r.json"; chmod 000 "$H/locked"
  ln -s "$H/locked/r.json" "$H/.config/claude-memsync/routes.json"
  runboot --host testhost --role homelab --yes
  chmod 755 "$H/locked"
  check "a routes.json behind an unsearchable directory (stat fails with EACCES) is refused and left as it is" bash -c "[ $RC -ne 0 ] && [ -L '$H/.config/claude-memsync/routes.json' ] && grep -q registry '$H/locked/r.json' && ! ls '$H/.config/claude-memsync'/routes.json.bak* >/dev/null 2>&1 && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"
fi
newhome rj3
mkdir -p "$H/.config/claude-memsync"; printf '{"registry": "git@example.invalid:me/registry.git", \n garbage' >"$H/.config/claude-memsync/routes.json"
cp "$H/.config/claude-memsync/routes.json" "$BASE/rj3.orig"
runboot --host testhost --role homelab --yes
check "an unparseable routes.json (with a registry in it) is refused, not replaced without its registry, and no backup is made" bash -c "[ $RC -ne 0 ] && cmp -s '$BASE/rj3.orig' '$H/.config/claude-memsync/routes.json' && ! ls '$H/.config/claude-memsync'/routes.json.bak* >/dev/null 2>&1 && ! grep -q 'repo create' '$STUB_DIR/gh.log'" _ "$OUT"

echo "--- marks, workspaces and known_hosts: an unreadable one is not an absent one"
if [ "$(id -u)" -ne 0 ]; then
  newhome nj1
  mkdir -p "$H/.local/state/claude-memsync-bootstrap" "$H/locked"; chmod 000 "$H/locked"
  : >"$H/.local/state/claude-memsync-bootstrap/testhost.init.personal"   # the init is done; the join step comes next
  ln -s "$H/locked/x" "$H/.local/state/claude-memsync-bootstrap/testhost.needjoin.personal"
  runboot --host testhost --role homelab --yes
  chmod 755 "$H/locked"
  check "a needjoin mark that cannot be read stops the run (the join request is not skipped)" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'cannot tell whether'" _ "$OUT"
  newhome wg1
  mkdir -p "$H/ws" "$H/locked"; chmod 000 "$H/locked"; ln -s "$H/locked/g" "$H/ws/.git"
  runboot --host testmac --role personal-dev --workspace "$H/ws" --own-owner gitgat --dry-run
  chmod 755 "$H/locked"
  check "a workspace whose .git cannot be looked at is refused (it is not assumed to be a plain folder)" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'cannot tell'" _ "$OUT"
fi
newhome kh1
mkdir -p "$H/.ssh"; chmod 700 "$H/.ssh"; printf 'github.com ssh-ed25519 %s\n' "$(cat "$BASE/otherkey")" >"$H/.ssh/known_hosts"; chmod 600 "$H/.ssh/known_hosts"
runboot --host testhost --role homelab --yes
check "a github.com entry in known_hosts with another key than GitHub's is not trusted: refused" bash -c "[ $RC -ne 0 ] && printf '%s\n' \"\$1\" | grep -q 'host key fingerprint'" _ "$OUT"
newhome kh2
mkdir -p "$H/.ssh"; chmod 700 "$H/.ssh"; printf 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n' >"$H/.ssh/known_hosts"; chmod 600 "$H/.ssh/known_hosts"
runboot --host testhost --role homelab --yes
check "a github.com entry with GitHub's key is accepted as already there" bash -c "[ $RC -eq 0 ] && printf '%s\n' \"\$1\" | grep -q 'known_hosts already has github.com:22'" _ "$OUT"

echo "--- the real script's traps: a signal while a guard hangs"
trapcase() { # name signal expected-rc mode(app|file) [second-signal-to-the-group]
  local nm="$1" sg="$2" erc="$3" mode="$4" sg2="${5:-}" pid rc t0 took n alive t AUTH
  newhome "$nm"; mkdir -p "$BASE/$nm.tmp"; rm -f "$STUB_DIR/hang.pids" "$STUB_DIR/slowid.on"
  printf '%s\n' "$ORGTOK" >"$BASE/$nm.tok"; chmod 600 "$BASE/$nm.tok"
  if [ "$mode" = app ]; then AUTH=(--org-app memsync-admin --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem")
  else AUTH=(--org-token-file "$BASE/$nm.tok" --delete-org-token-file); fi
  set -m
  (HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_SYSTEMCTL_HANG=1 TMPDIR="$BASE/$nm.tmp" STUB_TOKEN="$TOKEN" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" GIT_CONFIG_NOSYSTEM=1 \
    BOOTSTRAP_APP_API_BASE="http://127.0.0.1:$APIPORT" CLAUDE_UTILS_URL="https://example.invalid/claude-utils.git" \
    exec python3 -I -c 'import os, signal, sys; signal.signal(signal.SIGINT, signal.SIG_DFL); os.execvp(sys.argv[1], sys.argv[1:])' \
    "$BASH" "$ROOT/scripts/bootstrap.sh" --sha "$SHA" "${REQ[@]}" --host testhost --role homelab --yes "${AUTH[@]}" </dev/null >"$BASE/$nm.out" 2>&1) &
  pid=$!
  set +m
  for _ in $(seq 1 200); do n="$({ wc -l <"$STUB_DIR/hang.pids"; } 2>/dev/null || echo 0)"; [ "${n:-0}" -ge 2 ] && break; sleep 0.1; done
  : >"$STUB_DIR/slowid.on"
  t0=$SECONDS
  if [ -n "$sg2" ]; then
    kill -"$sg" -- "-$pid" 2>/dev/null || true
    sleep 0.4
    kill -"$sg2" -- "-$pid" 2>/dev/null || true
  else
    kill -"$sg" "$pid" 2>/dev/null || true
  fi
  set +e; wait "$pid"; rc=$?; set -e
  took=$((SECONDS - t0))
  rm -f "$STUB_DIR/slowid.on"
  alive=0
  for _ in 1 2 3 4 5 6 7 8; do
    alive=0
    for t in $(cat "$STUB_DIR/hang.pids" 2>/dev/null); do kill -0 "$t" 2>/dev/null && alive=$((alive + 1)); done
    [ "$alive" -eq 0 ] && break; sleep 0.25
  done
  local tag="$sg${sg2:+ then $sg2 to the group} while a guard hangs ($mode)"
  check "$tag: exit $erc, within 6 s, no process left" bash -c "[ $rc -eq $erc ] && [ $took -le 6 ] && [ $alive -eq 0 ]"
  check "$tag: the run's temp dir is gone" bash -c "[ -z \"\$(ls -A '$BASE/$nm.tmp')\" ]"
  if [ "$mode" = app ]; then check "$tag: the admin app entry is removed" bash -c "! grep -qs memsync-admin '$H/.config/claude-memsync/apps.json'"
  else check "$tag: the --delete-org-token-file file is deleted (and no 'not deleting' warning)" bash -c "[ ! -e '$BASE/$nm.tok' ] && ! grep -q 'not deleting' '$BASE/$nm.out'"; fi
}
trapcase tc1 INT 130 app
trapcase tc2 TERM 143 file
trapcase tc3 INT 130 file INT
# <<< fast-setup

newhome rtdiff
mkdir -p "$H/.config/claude-memsync"; echo '{"repos":{},"routes":[],"default":"deny"}' >"$H/.config/claude-memsync/routes.json"
set +e
RTOUT="$(HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" STUB_ORG_TOKEN="$ORGTOK" REAL_DIR="$REAL" bash "$ROOT/scripts/bootstrap.sh" --sha "$SHA" --org-token-file "$BASE/orgtoken" "${REQ[@]}" --host testhost --role homelab --yes --dry-run </dev/null 2>&1)"
set -e
check "dry run with a differing routes.json says what it would do and leaves the file alone" bash -c "printf '%s' \"\$1\" | grep -q 'writing .*routes.json' && [ \$(cat '$H/.config/claude-memsync/routes.json' | tr -d ' \n') = '{\"repos\":{},\"routes\":[],\"default\":\"deny\"}' ] && [ ! -e '$H/.config/claude-memsync/routes.json.bak' ]" _ "$RTOUT"

echo "--- check app and admin entry: refusals and clean-up"
newhome ck1
prompt_setup
chmod 644 "$H/.config/claude-memsync/memsync-check.pem"
rundoc 2
check "check key file with a loose mode is refused before anything changes" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'must be mode 0600' && ! grep -q 'repo create' '$STUB_DIR/gh.log' && [ ! -e '$H/.config/claude-memsync/apps.json' ]" _ "$OUT"
newhome ck2
prompt_setup
ln "$H/.config/claude-memsync/memsync-check.pem" "$H/.config/claude-memsync/second-link.pem"
rundoc 2
check "check key file with two hard links is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'one hard link'" _ "$OUT"
newhome ck3
prompt_setup
rm "$H/.config/claude-memsync/memsync-check.pem"; ln -s "$BASE/check.pem" "$H/.config/claude-memsync/memsync-check.pem"
rundoc 2
check "check key file that is a symlink is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'not a plain file'" _ "$OUT"
newhome ck4
prompt_setup
STUB_PUBLIC=1 rundoc 2
check "a failed run still removes the admin entry" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'NOT private' && ! grep -qs memsync-admin '$H/.config/claude-memsync/apps.json'" _ "$OUT"
newhome ck5
prompt_setup
ORGARGS=()
runboot --host testhost --role homelab --yes --org-app memsync-admin --check-app memsync-check --check-key-file "$H/.config/claude-memsync/memsync-check.pem"
check "--check-app without --check-app-id is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'together'" _ "$OUT"
ORGARGS=(--org-token-file "$BASE/orgtoken")
newhome ck6
runboot --host testhost --role homelab --yes --org-app-id 12345 --org-app-key-cmd "cat $BASE/app.pem"
check "--org-app-id without --org-app is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'go with --org-app'" _ "$OUT"

newhome ck7
prompt_setup
printf '[{"name":"memsync-admin","appId":"999","org":"example-org","keyCmd":["cat","/nonexistent"]}]\n' >"$H/.config/claude-memsync/apps.json"; chmod 600 "$H/.config/claude-memsync/apps.json"
rundoc 1
check "dry run with a pre-existing admin entry is refused" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'already has an entry named memsync-admin'" _ "$OUT"
rundoc 2
check "pre-existing admin entry: refused, nothing created, the entry is neither replaced nor deleted" bash -c "[ $RC -ne 0 ] && printf '%s' \"\$1\" | grep -q 'already has an entry named memsync-admin' && ! grep -q 'repo create' '$STUB_DIR/gh.log' && grep -q '\"999\"' '$H/.config/claude-memsync/apps.json' && grep -q /nonexistent '$H/.config/claude-memsync/apps.json'" _ "$OUT"

echo "--- check key recorded in the registry"
newhome reg
prompt_setup
mkdir -p "$H/registry"; git -C "$H/registry" init -q -b main
git config --file "$H/.gitconfig" user.name tester; git config --file "$H/.gitconfig" user.email tester@example.invalid
git -C "$H/registry" -c user.name=tester -c user.email=tester@example.invalid commit -q --allow-empty -m init
printf '{"repos":{},"routes":[],"default":"deny","registry":"%s"}\n' "$H/registry" >"$H/.config/claude-memsync/routes.json"
rundoc 2
[ "$RC" -eq 0 ] || echo "$OUT" | tail -20
check "registry configured: the run keeps it and exits 0" bash -c "[ $RC -eq 0 ] && grep -q '\"registry\"' '$H/.config/claude-memsync/routes.json'" _ "$OUT"
check "registry configured: host check-key called with the fingerprint and the app slug" has "$STUB_DIR/memsync.log" 'host check-key --fingerprint SHA256:[^ ]+ --app memsync-check'
check "registry configured: hosts/testhost/check-key committed with the fingerprint, no key" bash -c "git -C '$H/registry' show HEAD:hosts/testhost/check-key | grep -qE 'SHA256:[A-Za-z0-9+/]{43}=' && git -C '$H/registry' show HEAD:hosts/testhost/check-key | grep -q memsync-check && ! git -C '$H/registry' log -p | grep -qF -- '$(sed -n 2p "$BASE/check.pem")'"

# `recipients rekey-pq --all` over two classic repos, end to end with the real
# binary: every note must read back, after the rekey, exactly as it was written,
# from the work-tree re-smudged through the new hybrid filter, and the remotes
# must hold one root commit of hybrid ciphertext.
echo "--- rekey-pq --all: classic repos, plaintext equality"
newhome rk
RKC="$H/claude/projects"
mkdir -p "$RKC/-p1/memory" "$RKC/-p2/memory"
printf 'first note\n' >"$RKC/-p1/memory/one.md"
printf 'second note\nwith two lines\n' >"$RKC/-p1/memory/two.md"
printf -- '- [one](one.md)\n' >"$RKC/-p1/memory/MEMORY.md"
printf 'other project\n' >"$RKC/-p2/memory/three.md"
RKROUTES="$H/routes-rk.json"
RKOK=1
for n in alpha beta; do
  git init -q --bare -b main "$BASE/remotes/rk-$n.git"
  HOME="$H" GIT_CONFIG_NOSYSTEM=1 "$REAL/claude-memsync" init --remote "$BASE/remotes/rk-$n.git" \
    --sync-dir "$H/.claudesync.d/$n" --claude-dir "$RKC" --encrypt --encryption-scheme classic \
    --identity "$H/id-$n.txt" >"$BASE/rk-init-$n.log" 2>&1 || RKOK=0
done
check "rekey: two classic repos initialised with the real binary" [ "$RKOK" -eq 1 ]
printf '{"repos":{"alpha":{"config":"%s","kind":"personal"},"beta":{"config":"%s","kind":"project"}},"routes":[],"default":"deny","personal":"alpha"}\n' \
  "$H/.claudesync.d/alpha/config.json" "$H/.claudesync.d/beta/config.json" >"$RKROUTES"
chmod 600 "$RKROUTES"
recipients_labelled() { # file-text host-label recovery-key: the labels are trailing comments on the key lines
  printf '%s\n' "$1" | awk -v host="$2" -v key="$3" '
    $1 ~ /^age1pq1/ && $0 ~ (" # host:" host "$") { h = 1 }
    $1 == key && $0 ~ / # recovery$/ { r = 1 }
    END { exit !(h && r) }'
}
RL_GOOD="$(printf '# Public age recipients of this memory repo. Public keys only.\n%s # host:rk\n%s # recovery\n' "age1pq1hostkey" "$PQREC")"
RL_STRIPPED="$(printf '# Public age recipients of this memory repo. Public keys only.\n%s\n%s\n' "age1pq1hostkey" "$PQREC")"
RL_WRONGKEY="$(printf '%s # host:rk\n%s # recovery\n' "age1pq1hostkey" "age1pq1someotherkey")"
RL_OLDSTYLE="$(printf '# host:rk\n# recovery\n%s\n' "$PQREC")"
check "label check: a file with the trailing labels passes" recipients_labelled "$RL_GOOD" rk "$PQREC"
not_labelled() { ! recipients_labelled "$@"; }
check "label check: the same file with the labels stripped fails" not_labelled "$RL_STRIPPED" rk "$PQREC"
check "label check: a recovery label on some other key fails" not_labelled "$RL_WRONGKEY" rk "$PQREC"
check "label check: comment-line labels (not on the key lines) fail" not_labelled "$RL_OLDSTYLE" rk "$PQREC"
check "label check: the wrong host label fails" not_labelled "$RL_GOOD" other "$PQREC"
rkhash() { # repo: hash of every note in the repo's work-tree
  (cd "$H/.claudesync.d/$1/projects" && find . -type f | LC_ALL=C sort | while read -r f; do printf '%s ' "$f"; cksum <"$f"; done)
}
rkhash_origin() { # repo: the same lines, from origin's ciphertext decrypted with the repo's new identity
  local f t="$BASE/rk-origin.blob"
  git -C "$BASE/remotes/rk-$1.git" ls-tree -r --name-only main | grep '^projects/' | LC_ALL=C sort | while read -r f; do
    git -C "$BASE/remotes/rk-$1.git" cat-file blob "main:$f" >"$t"
    printf './%s ' "${f#projects/}"; (cd "$H/.claudesync.d/$1" && HOME="$H" "$REAL/claude-memsync" age-textconv "$t") | cksum
  done
}
RKB_A="$(rkhash alpha)"; RKB_B="$(rkhash beta)"
check "rekey: the work-trees hold the notes" bash -c "[ -n \"\$1\" ] && [ -n \"\$2\" ]" _ "$RKB_A" "$RKB_B"
set +e
RKOUT="$(HOME="$H" GIT_CONFIG_NOSYSTEM=1 CLAUDE_MEMSYNC_ROUTES="$RKROUTES" "$REAL/claude-memsync" recipients rekey-pq --all \
  --recovery-recipient "$PQREC" --host rk --fresh-root --apply 2>&1)"
RKRC=$?
set -e
[ "$RKRC" -eq 0 ] || echo "$RKOUT" | tail -20
check "rekey --all exits 0" [ "$RKRC" -eq 0 ]
for n in alpha beta; do
  SY="$H/.claudesync.d/$n"; OR="$BASE/remotes/rk-$n.git"
  check "rekey $n: scheme pq, new identity in use, classic identity retired" bash -c "[ \"\$(git -C '$SY' config memage.scheme)\" = pq ] && git -C '$SY' config memage.identity | grep -q 'id-$n-pq.txt' && [ -e '$H/id-$n.txt.classic-retired' ] && [ ! -e '$H/id-$n.txt' ]"
  check "rekey $n: origin has one root commit" bash -c "[ \"\$(git -C '$OR' rev-list --count main)\" = 1 ]"
  check "rekey $n: every note on origin is hybrid-only ciphertext" bash -c "
    files=\$(git -C '$OR' ls-tree -r --name-only main | grep '^projects/'); [ -n \"\$files\" ] || exit 1
    for f in \$files; do b=\$(git -C '$OR' cat-file blob main:\$f | head -c 600); printf '%s' \"\$b\" | grep -aq -- '-> mlkem768x25519' || exit 1; printf '%s' \"\$b\" | grep -aq -- '-> X25519' && exit 1; done; exit 0"
  # re-smudge: remove the notes from the work-tree and check them out again,
  # which decrypts the origin's ciphertext with the new identity.
  rm -rf "$SY/projects"; git -C "$SY" checkout -q -- projects
  if [ "$n" = alpha ]; then WANT="$RKB_A"; else WANT="$RKB_B"; fi
  check "rekey $n: every note decrypts to exactly what it was" [ "$(rkhash "$n")" = "$WANT" ]
  # The same comparison against what origin holds: its blobs decrypted
  # (age-textconv), not the local index or work-tree.
  check "rekey $n: origin's blobs, decrypted, equal the original plaintext" [ "$(rkhash_origin "$n")" = "$WANT" ]
  check "rekey $n: origin's .age-recipients carry the host and recovery labels (trailing comments on the key lines)" recipients_labelled "$(git -C "$OR" show main:.age-recipients)" rk "$PQREC"
  check "rekey $n: the work-tree is clean" bash -c "[ -z \"\$(git -C '$SY' status --porcelain)\" ]"
done
# Restart the daemon (a foreground run, stopped by timeout, as in the upgrade
# section) on the rekeyed repo, drop one new note in the Claude tree, and check
# it lands on origin as hybrid ciphertext that decrypts back.
echo "--- rekey-pq --all: the restarted daemon syncs a new note as hybrid ciphertext"
printf 'written after the rekey\n' >"$RKC/-p1/memory/after-rekey.md"
HOME="$H" GIT_CONFIG_NOSYSTEM=1 service_run 25 "$BASE/rk-run.log" "$REAL/claude-memsync" run -config "$H/.claudesync.d/alpha/config.json" -skip-quiet-window
RKN="projects/-p1/memory/after-rekey.md"
check "rekey: the new note reached origin" bash -c "git -C '$BASE/remotes/rk-alpha.git' cat-file -e main:$RKN"
check "rekey: ... as hybrid-only ciphertext" bash -c "b=\$(git -C '$BASE/remotes/rk-alpha.git' cat-file blob main:$RKN | head -c 600); printf '%s' \"\$b\" | grep -aq -- '-> mlkem768x25519' && ! printf '%s' \"\$b\" | grep -aq -- '-> X25519'"
check "rekey: ... which decrypts to the note" bash -c "git -C '$BASE/remotes/rk-alpha.git' cat-file blob main:$RKN >'$BASE/rk-new.blob' && [ \"\$(cd '$H/.claudesync.d/alpha' && HOME='$H' '$REAL/claude-memsync' age-textconv '$BASE/rk-new.blob')\" = 'written after the rekey' ]"
check "rekey: the notes read back byte for byte" bash -c "diff <(cat '$RKC/-p1/memory/two.md') '$H/.claudesync.d/alpha/projects/-p1/memory/two.md'"
service_words

# An upgrade: a second build is bootstrapped over the first and the daemon
# restarts. git runs whatever program the clone's config names, so the filters
# must end up on the new build, or a newer on-disk format (host labels in
# .age-recipients) makes every clean filter of the old build fail. Both builds
# live outside the temp dirs, which the daemon never writes into git config.
echo "--- upgrade: filters follow the new build"
LDV="github.com/MarimerLLC/claude-utils/internal/version.Override"
buildver() { # outdir version: claude-memsync and claude-memmerge reporting that version
  mkdir -p "$1"
  if command -v go >/dev/null; then
    (cd "$ROOT" && go build -ldflags "-X $LDV=$2" -o "$1/claude-memsync" ./cmd/claude-memsync \
      && go build -ldflags "-X $LDV=$2" -o "$1/claude-memmerge" ./cmd/claude-memmerge)
  elif command -v docker >/dev/null; then
    docker run --rm --user "$(id -u):$(id -g)" -e GOCACHE=/tmp/gocache -e GOPATH=/tmp/gopath -e GOFLAGS=-buildvcs=false \
      -v "$ROOT:/src:ro" -v "$1:/out" -w /src golang:1.25 \
      sh -c "go build -ldflags '-X $LDV=$2' -o /out/claude-memsync ./cmd/claude-memsync && go build -ldflags '-X $LDV=$2' -o /out/claude-memmerge ./cmd/claude-memmerge"
  else
    return 1
  fi
}
under_temp() { # the daemon never repoints git config at a binary under a temp dir
  case "$1" in /tmp | /tmp/* | "${TMPDIR:-/tmp}" | "${TMPDIR:-/tmp}"/*) return 0 ;; *) return 1 ;; esac
}
if ! command -v go >/dev/null && ! command -v docker >/dev/null; then
  pending "upgrade check needs go or docker to build two versions of claude-memsync"
elif under_temp "$BASE"; then
  bad "upgrade check needs the work dir outside TMPDIR and /tmp (the daemon treats binaries there as throwaways): pass one, e.g. scripts/bootstrap_test.sh \$PWD/.bin/bt"
else
  UPD="$BASE/upgrade"; mkdir -p "$UPD"
  for v in A B; do buildver "$UPD/real$v" "harness-$v"; done
  git clone -q "$BASE/utils.git" "$UPD/second"
  git -C "$UPD/second" -c user.name=tester -c user.email=tester@example.invalid commit -q --allow-empty -m "second build"
  SHA2="$(git -C "$UPD/second" rev-parse HEAD)"
  git -C "$UPD/second" push -q origin HEAD:refs/heads/second
  HROOT="$UPD" REAL_RUN="$UPD/realA"
  newhome up
  runboot --host testhost --role homelab --yes
  [ "$RC" -eq 0 ] || echo "$OUT" | tail -20
  check "upgrade: first bootstrap exits 0" [ "$RC" -eq 0 ]
  SYNC="$H/.claudesync.d/infra-homelab"
  check "upgrade: filters start on build A" bash -c "git -C '$SYNC' config --get filter.memage.process | grep -q '$UPD/realA/claude-memsync'"
  REAL_RUN="$UPD/realB" SHA="$SHA2"
  runboot --host testhost --role homelab --yes
  [ "$RC" -eq 0 ] || echo "$OUT" | tail -20
  check "upgrade: second bootstrap exits 0" [ "$RC" -eq 0 ]
  check "upgrade: status warns that the filters run the old build" bash -c "printf '%s' \"\$1\" | grep -q 'harness-A'" _ "$OUT"
  # The daemon's start-up refresh (a foreground run, stopped once it is up).
  HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" service_run 10 "$UPD/run.log" "$UPD/realB/claude-memsync" run --skip-quiet-window
  check "upgrade: the restarted daemon repoints the filter at build B" bash -c "git -C '$SYNC' config --get filter.memage.process | grep -q '$UPD/realB/claude-memsync'"
  check "upgrade: the merge drivers follow" bash -c "git -C '$SYNC' config --get merge.memtext.driver | grep -q '$UPD/realB/claude-memmerge'"
  service_words
  # After the upgrade a commit and a sync must work end to end through the new
  # build's filter, against recipients that carry "# host:" labels.
  check "upgrade: the recipients file carries a host label" bash -c "grep -q '# host:testhost' '$SYNC/.age-recipients'"
  check "upgrade: a note written through the filter commits" bash -c "
    mkdir -p '$SYNC/projects/-upg/memory' && printf 'written after the upgrade\\n' >'$SYNC/projects/-upg/memory/after.md' &&
    git -C '$SYNC' add -A && git -C '$SYNC' -c user.name=t -c user.email=t@example.invalid commit -q -m 'after upgrade' &&
    git -C '$SYNC' cat-file blob HEAD:projects/-upg/memory/after.md | head -c 40 | grep -aq 'age-encryption.org'"
  check "upgrade: ... and pushes (the push guard accepts it)" bash -c "export HOME='$H' GIT_CONFIG_NOSYSTEM=1; git -C '$SYNC' push -q origin main && git -C '$BASE/remotes/mem-infra-homelab.git' cat-file -e main:projects/-upg/memory/after.md"
  check "upgrade: ... and a pull --rebase finds nothing to do, with the work-tree clean" bash -c "export HOME='$H' GIT_CONFIG_NOSYSTEM=1; git -C '$SYNC' pull -q --rebase origin main && [ -z \"\$(git -C '$SYNC' status --porcelain)\" ]"
  # The daemon itself: a note dropped in the Claude tree is mirrored, committed and pushed.
  FOLD="$(printf '%s' "$H" | sed 's/[^A-Za-z0-9]/-/g')"
  mkdir -p "$H/.claude/projects/$FOLD/memory"
  printf 'synced by the upgraded daemon\n' >"$H/.claude/projects/$FOLD/memory/daemon.md"
  HOME="$H" PATH="$STUBS:$PATH" STUB_DIR="$STUB_DIR" service_run 25 "$UPD/run2.log" "$UPD/realB/claude-memsync" run --skip-quiet-window
  check "upgrade: the daemon on build B syncs a new note to the remote as ciphertext" bash -c "
    git -C '$BASE/remotes/mem-infra-homelab.git' cat-file -e main:projects/$FOLD/memory/daemon.md &&
    git -C '$BASE/remotes/mem-infra-homelab.git' cat-file blob main:projects/$FOLD/memory/daemon.md | head -c 40 | grep -aq 'age-encryption.org'"
  check "upgrade: ... which decrypts back to the note" bash -c "
    git -C '$BASE/remotes/mem-infra-homelab.git' cat-file blob main:projects/$FOLD/memory/daemon.md >'$UPD/daemon.blob' &&
    [ \"\$(cd '$SYNC' && '$UPD/realB/claude-memsync' age-textconv '$UPD/daemon.blob')\" = 'synced by the upgraded daemon' ]"
  service_words
  unset HROOT REAL_RUN
fi

echo
echo "passed=$PASS failed=$FAIL pending=$PENDING"
[ "$FAIL" -eq 0 ]
