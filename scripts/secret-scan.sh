#!/usr/bin/env sh
# Pre-release check: ensure no secrets, private keys, or hardcoded third-party IDs enter git.
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
FAIL=0
check() {
  label="$1"
  pattern="$2"
  if git grep -nE "$pattern" -- ':!scripts/secret-scan.sh' ':!docs/' ':!README.md' ':!NOTICE' 2>/dev/null; then
    echo "FAIL: matched $label"
    FAIL=1
  fi
}
check "private key header" "BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY"
check "hardcoded Bearer token" "Authorization: Bearer [A-Za-z0-9._-]{20,}"
check "rclone default OneDrive client_id" "b15665d9-eda6-4092-8539-0eec376afd59"
check "PKCS12 password literal" "MC2OD_PASS=[0-9a-f]{16,}"
if [ "$FAIL" -ne 0 ]; then
  exit 1
fi
echo "OK: secret scan passed"
