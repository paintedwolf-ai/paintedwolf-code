#!/usr/bin/env bash
# Stage a single committed snapshot on an ephemeral Apple silicon runner.
set -euo pipefail
if [[ $# != 1 || "$1" == -* ]]; then
	echo "usage: scripts/toolchain/provision-mac-runner.sh user@host" >&2
	exit 2
fi
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
host=$1
remote() {
	ssh -o BatchMode=yes -o PreferredAuthentications=publickey -o ForwardAgent=no \
		-o StrictHostKeyChecking=yes -o ControlPath=none -o ServerAliveInterval=30 "$host" "$@"
}

commit=$(git rev-parse HEAD)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
# Transfer only manifest-pinned model files from the transferred commit, never the operator's caches or credentials.
manifest="$stage/decision-release.json"
git show "$commit:lycaon/config/packs/painted-wolf/platform/host/decision-release.json" > "$manifest"
python3 scripts/stage-decide-heads.py \
	--manifest "$manifest" \
	--source "${BIALY_HEADS_DIR:-$(python3 scripts/stage-decide-heads.py --cache-dir --manifest "$manifest")}" \
	--destination "$stage/heads"

# The basename is interpolated into remote commands. Accept only our own template.
# shellcheck disable=SC2016  # The target shell expands HOME and uname.
name=$(remote 'set -e; test "$(uname -sm)" = "Darwin arm64"; xcodebuild -version >&2; cd "$HOME"; mktemp -d pw-runner.XXXXXXXX')
[[ $name =~ ^pw-runner\.[a-zA-Z0-9]{8}$ ]] || exit 1
cleanup() {
	rm -rf "$stage"
	remote "cd \"\$HOME\" && rm -rf './$name'" || echo "Remove ~/$name on $host after checking for active jobs" >&2
}
trap cleanup EXIT

echo "==> Provisioning $host from $commit"
git rev-list --objects --no-object-names --no-walk "$commit" | git pack-objects --stdout --quiet |
	remote "set -e; cd '$name'; git init -q -b main repo; cd repo; git index-pack --stdin
		echo '$commit' >.git/shallow; git update-ref refs/heads/main '$commit'; git reset -q --hard HEAD"
COPYFILE_DISABLE=1 tar -C "$stage" -cf - heads | remote "cd '$name' && tar -xf -"
remote "cd '$name' && bash -s" <<'REMOTE'
set -euo pipefail
export REPO_DIR="$PWD/repo"
export PW_ARTIFACT_ROOT="$PWD/artifacts" PW_TEST_CHECKOUT_CACHE="$PWD/lint"
export BIALY_HEADS_DIR="$PWD/heads"
revoke_direnv() {
	if [[ -x /opt/homebrew/bin/direnv ]]; then
		/opt/homebrew/bin/direnv deny "$REPO_DIR"
	fi
}
trap revoke_direnv EXIT
bash repo/scripts/provision-host.sh --runner
REMOTE
