#!/usr/bin/env bash
# Stage the NVIDIA Container Toolkit apt source + pinned signing key under <dir>
# (as <dir>/etc/apt/...). Runs on the build host; both mkosi and debos consume the tree.
set -euo pipefail
dir=${1:?usage: nvidia-toolkit-repo.sh <dir>}
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../versions.env
. "$here/../versions.env"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL --retry 3 -o "$tmp/key.asc" "$NVIDIA_CTK_KEY_URL"

# Pin by fingerprint: the primary key(s) in the file must be exactly the expected one.
fprs=$(gpg --show-keys --with-colons "$tmp/key.asc" | awk -F: '$1=="pub"{p=1;next} p&&$1=="fpr"{print $10;p=0}')
if [ "$fprs" != "$NVIDIA_CTK_KEY_FPR" ]; then
  echo "NVIDIA key fingerprint mismatch: got '$fprs', want '$NVIDIA_CTK_KEY_FPR'" >&2
  exit 1
fi

install -d "$dir/etc/apt/keyrings" "$dir/etc/apt/sources.list.d"
gpg --dearmor <"$tmp/key.asc" >"$dir/etc/apt/keyrings/nvidia-container-toolkit.gpg"
cat >"$dir/etc/apt/sources.list.d/nvidia-container-toolkit.sources" <<SRC
Types: deb
URIs: $NVIDIA_CTK_REPO_URL
Suites: /
Signed-By: /etc/apt/keyrings/nvidia-container-toolkit.gpg
SRC
echo "nvidia toolkit repo staged in $dir (key $NVIDIA_CTK_KEY_FPR)"
