#!/usr/bin/env bash
# Prints the Kubernetes secrets. They are kept encrypted in secrets.sops.yaml, and the key next to them
# is a throwaway one for this clone. A team would commit the encrypted file, and only the key would
# stay outside, with the people and the pipeline that deploy.
set -euo pipefail
cd "$(dirname "$0")"
umask 077
export SOPS_AGE_KEY_FILE=$PWD/local-demo.agekey

if [[ ! -f secrets.sops.yaml ]]; then
  [[ -f $SOPS_AGE_KEY_FILE ]] || age-keygen -o "$SOPS_AGE_KEY_FILE" 2>/dev/null
  random() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }
  database=$(random)
  # Only the values are encrypted, so a review still shows which secret changed.
  sops encrypt --age "$(age-keygen -y "$SOPS_AGE_KEY_FILE")" --encrypted-regex '^stringData$' \
    --input-type yaml --output-type yaml --filename-override secrets.sops.yaml /dev/stdin > secrets.tmp <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: shop
  namespace: ticket-platform
stringData:
  TOKEN_KEY: $(random)
  DATABASE_URL: postgres://shop:$database@postgres.ticket-platform.svc:5432/shop
---
apiVersion: v1
kind: Secret
metadata:
  name: postgres
  namespace: ticket-platform
stringData:
  POSTGRES_PASSWORD: $(random)
  SHOP_PASSWORD: $database
---
apiVersion: v1
kind: Secret
metadata:
  name: grafana
  namespace: monitoring
stringData:
  GF_SECURITY_ADMIN_PASSWORD: $(random)
EOF
  mv secrets.tmp secrets.sops.yaml
fi
sops decrypt secrets.sops.yaml
