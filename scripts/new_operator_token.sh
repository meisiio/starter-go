#!/usr/bin/env bash
# Creates a personal operator token: bash scripts/new_operator_token.sh <name>
# The token goes to the person (password manager), only the hash line goes to RCN_OPERATORS.
set -euo pipefail
name=${1:?usage: bash scripts/new_operator_token.sh <name>}
token=$(openssl rand -hex 32)
echo "token (give it to $name, do not store it in the repository): $token"
echo "RCN_OPERATORS entry: $name:$(printf %s "$token" | sha256sum | cut -d' ' -f1)"
