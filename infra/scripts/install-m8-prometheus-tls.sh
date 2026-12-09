#!/usr/bin/env bash
set -Eeuo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
source "$ROOT/bin/m8-setup/cloud.env"
CERT_DIR="$ROOT/bin/m8-setup/prometheus-tls"
mkdir -p "$CERT_DIR"
chmod 700 "$CERT_DIR"
if [[ ! -f "$CERT_DIR/ca.crt" ]]; then
  openssl req -x509 -nodes -days 2 -newkey rsa:2048 -keyout "$CERT_DIR/ca.key" -out "$CERT_DIR/ca.crt" -subj "/CN=m8-prometheus-ca" -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1
  openssl req -new -nodes -newkey rsa:2048 -keyout "$CERT_DIR/tls.key" -out "$CERT_DIR/tls.csr" -subj "/CN=m8-prometheus-tls.monitoring.svc" -addext "subjectAltName=DNS:m8-prometheus-tls.monitoring.svc" -addext "extendedKeyUsage=serverAuth" >/dev/null 2>&1
  openssl x509 -req -copy_extensions copy -days 2 -sha256 -in "$CERT_DIR/tls.csr" -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" -CAcreateserial -out "$CERT_DIR/tls.crt" >/dev/null 2>&1
  openssl req -new -nodes -newkey rsa:2048 -keyout "$CERT_DIR/client.key" -out "$CERT_DIR/client.csr" -subj "/CN=keda-m8-prometheus-client" -addext "extendedKeyUsage=clientAuth" >/dev/null 2>&1
  openssl x509 -req -copy_extensions copy -days 2 -sha256 -in "$CERT_DIR/client.csr" -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" -CAcreateserial -out "$CERT_DIR/client.crt" >/dev/null 2>&1
fi
kubectl --context "$KUBE_CONTEXT" -n monitoring create secret tls m8-prometheus-tls-proxy --cert="$CERT_DIR/tls.crt" --key="$CERT_DIR/tls.key" --dry-run=client -o yaml | kubectl --context "$KUBE_CONTEXT" apply -f -
kubectl --context "$KUBE_CONTEXT" -n m8 create secret generic m8-prometheus-keda-client --from-file=ca="$CERT_DIR/ca.crt" --from-file=cert="$CERT_DIR/client.crt" --from-file=key="$CERT_DIR/client.key" --dry-run=client -o yaml | kubectl --context "$KUBE_CONTEXT" apply -f -
kubectl --context "$KUBE_CONTEXT" apply -f deploy/m8/prometheus-tls-proxy.yaml
kubectl --context "$KUBE_CONTEXT" -n monitoring rollout status deployment/m8-prometheus-tls-proxy --timeout=5m
