#!/bin/sh
# Install or upgrade svcman from a GitHub release. Run as root:
#
#   curl -fsSLO https://github.com/dintel/svcman/releases/latest/download/install.sh
#   sh install.sh            # latest release
#   sh install.sh v0.1.0     # a specific release
#
# Installs /usr/local/bin/svcman and /etc/systemd/system/svcman.service, creates
# /etc/svcman/config.yaml from the example if it doesn't exist (never overwrites it),
# and restarts svcman if it is already running. A fresh install is not enabled or
# started: edit the config and run `svcman trust-host` first.
set -eu

REPO=https://github.com/dintel/svcman
version=${1:-latest}

[ "$(id -u)" -eq 0 ] || { echo "install.sh: run as root" >&2; exit 1; }

case $(uname -m) in
	x86_64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) echo "install.sh: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

if [ "$version" = latest ]; then
	base=$REPO/releases/latest/download
else
	base=$REPO/releases/download/$version
fi
pkg=svcman_linux_$arch

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "downloading $pkg.tar.gz ($version)"
curl -fsSL -o "$tmp/$pkg.tar.gz" "$base/$pkg.tar.gz"
curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS"
(cd "$tmp" && grep " $pkg.tar.gz\$" SHA256SUMS | sha256sum -c -)
tar -C "$tmp" -xzf "$tmp/$pkg.tar.gz"

install -m 0755 "$tmp/$pkg/svcman" /usr/local/bin/svcman
install -m 0644 "$tmp/$pkg/svcman.service" /etc/systemd/system/svcman.service
install -d -m 0700 /etc/svcman
if [ -e /etc/svcman/config.yaml ]; then
	echo "keeping existing /etc/svcman/config.yaml"
else
	install -m 0600 "$tmp/$pkg/config.example.yaml" /etc/svcman/config.yaml
	echo "created /etc/svcman/config.yaml from the example"
fi

systemctl daemon-reload
if systemctl is-active --quiet svcman; then
	systemctl restart svcman
	echo "restarted svcman"
fi

echo "installed $(/usr/local/bin/svcman version)"
if ! systemctl is-enabled --quiet svcman 2>/dev/null; then
	cat <<'EOF'

next steps:
  1. edit /etc/svcman/config.yaml (repo url, auth, webhook)
  2. ssh-keygen -t ed25519 -N '' -f /etc/svcman/deploy_key   # add the .pub as a read-only deploy key
  3. svcman trust-host                                        # SSH repos only
  4. systemctl enable --now svcman
EOF
fi
