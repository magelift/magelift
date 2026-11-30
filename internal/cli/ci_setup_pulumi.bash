set -eu
version=v3.278.0
case "$(uname -m)" in
  x86_64) arch=x64; checksum=bc1b25c6ae82793ba1f0b890b2a6c0d380652694e42e8a2556736071eda9f583 ;;
  aarch64|arm64) arch=arm64; checksum=35de8596e629caf1556ac7560cdbd5b09a07a096dda0e0dd035d09bb5a3287cb ;;
  *) echo "Unsupported Linux architecture: $(uname -m)" >&2; exit 1 ;;
esac
install_dir="$(mktemp -d "$RUNNER_TEMP/magelift-pulumi.XXXXXX")"
cd "$install_dir"
curl --fail --silent --show-error --location --retry 3 \
  "https://github.com/pulumi/pulumi/releases/download/$version/pulumi-$version-linux-$arch.tar.gz" -o pulumi.tar.gz
printf '%s  pulumi.tar.gz\n' "$checksum" | sha256sum --check -
tar -xzf pulumi.tar.gz pulumi/pulumi
printf '%s\n' "$install_dir/pulumi" >> "$GITHUB_PATH"
